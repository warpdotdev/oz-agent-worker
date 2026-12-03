package worker

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/warpdotdev/oz-agent-worker/internal/types"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

func durationPtr(value time.Duration) *time.Duration {
	return &value
}

func TestKubernetesTaskAndStandbyRespectOperatorResources(t *testing.T) {
	for _, standby := range []bool{false, true} {
		t.Run(fmt.Sprintf("standby=%t", standby), func(t *testing.T) {
			config := KubernetesBackendConfig{
				Namespace: "agents", WorkerID: "worker-123",
				PodTemplate: &corev1.PodSpec{Containers: []corev1.Container{{
					Name: kubernetesTaskContainerName,
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("8")},
					},
				}}},
			}
			params := &TaskParams{
				TaskID: "task-1", DockerImage: "ubuntu:22.04",
				InstanceShape: &types.InstanceShape{Vcpus: 2, MemoryGb: 4},
			}
			if standby {
				params.TaskID = ""
				params.StandbyID = "sb-1"
			}
			job := executeTaskWithConfigAndCaptureJob(t, config, params)
			resources := job.Spec.Template.Spec.Containers[0].Resources
			if cpu := resources.Requests[corev1.ResourceCPU]; cpu.Value() != 8 {
				t.Fatalf("cpu request = %s, want operator's 8", cpu.String())
			}
			if _, ok := resources.Limits[corev1.ResourceCPU]; ok {
				t.Fatal("operator request must not be capped by the default shape")
			}
			if memory := resources.Limits[corev1.ResourceMemory]; memory.Value() != 4<<30 {
				t.Fatalf("memory limit = %s, want default 4Gi", memory.String())
			}
		})
	}
}

func workerBoolPtr(value bool) *bool {
	return &value
}

func TestKubernetesTaskJobNameEmbedsFullRunIDAndExecSuffix(t *testing.T) {
	runID := "019f5de4-bfd1-762e-92ed-199c971abcba"
	execID := "019f5df0-aaaa-bbbb-cccc-abcdef012345"

	name := kubernetesTaskJobName(runID, execID)
	want := "oz-task-019f5de4-bfd1-762e-92ed-199c971abcba-exec-ef012345"
	if name != want {
		t.Fatalf("job name = %q, want %q", name, want)
	}
	if !strings.Contains(name, runID) {
		t.Fatalf("expected full run ID %q in job name %q", runID, name)
	}
	if len(name) > 63 {
		t.Fatalf("job name too long: %d", len(name))
	}
	if strings.ContainsAny(name, "_.") {
		t.Fatalf("job name contains invalid DNS label characters: %q", name)
	}
}

func TestTaskResourceRequirementsOperatorOwnsConfiguredAxis(t *testing.T) {
	container := corev1.Container{}
	applyInstanceShapeToContainer(&container, &types.InstanceShape{Vcpus: 2, MemoryGb: 4})
	operator := corev1.ResourceRequirements{
		Limits: corev1.ResourceList{
			corev1.ResourceCPU:              resource.MustParse("1"),
			corev1.ResourceEphemeralStorage: resource.MustParse("10Gi"),
		},
	}
	got := taskResourceRequirements(container.Resources, operator)
	if _, ok := got.Requests[corev1.ResourceCPU]; ok {
		t.Fatal("operator CPU limit must not inherit a larger shape request")
	}
	if cpu := got.Limits[corev1.ResourceCPU]; cpu.Value() != 1 {
		t.Fatalf("cpu limit = %s, want 1", cpu.String())
	}
	if memory := got.Requests[corev1.ResourceMemory]; memory.Value() != 4<<30 {
		t.Fatalf("memory request = %s, want 4Gi", memory.String())
	}
	if storage := got.Limits[corev1.ResourceEphemeralStorage]; storage.Value() != 10<<30 {
		t.Fatalf("storage limit = %s, want 10Gi", storage.String())
	}
	if cpu := container.Resources.Requests[corev1.ResourceCPU]; cpu.Value() != 2 {
		t.Fatal("merging mutated the input shape")
	}
}

func TestKubernetesTaskJobNameFallsBackForEmptyIDs(t *testing.T) {
	if name := kubernetesTaskJobName("", ""); name != "oz-task-run-exec-exec" {
		t.Fatalf("job name = %q, want %q", name, "oz-task-run-exec-exec")
	}
}

func TestKubernetesTaskJobNameSanitizesIDs(t *testing.T) {
	// Uppercase and non-DNS characters are lowercased/replaced; short IDs are used in full.
	if name := kubernetesTaskJobName("RUN_1", "exec.2"); name != "oz-task-run-1-exec-exec-2" {
		t.Fatalf("job name = %q, want %q", name, "oz-task-run-1-exec-exec-2")
	}
}

func TestKubernetesTaskJobNameTruncatesOverlongRunID(t *testing.T) {
	// A pathologically long run ID is truncated so the Job name fits in 63 chars,
	// but the execution suffix (the uniqueness discriminator) is preserved.
	longRunID := strings.Repeat("a", 100)
	name := kubernetesTaskJobName(longRunID, "019f5df0-aaaa-bbbb-cccc-abcdef012345")
	if len(name) > 63 {
		t.Fatalf("job name too long: %d (%q)", len(name), name)
	}
	if !strings.HasSuffix(name, "-exec-ef012345") {
		t.Fatalf("expected execution suffix preserved, got %q", name)
	}
}

func TestKubernetesBackendBaseLabelsIncludeStableHashes(t *testing.T) {
	backend := &KubernetesBackend{
		config: KubernetesBackendConfig{
			WorkerID: "Worker A",
		},
	}

	labels := backend.baseLabels("Task A", "Execution A")
	if labels[kubernetesWorkerIDLabel] != "worker-a" {
		t.Fatalf("worker label = %q, want %q", labels[kubernetesWorkerIDLabel], "worker-a")
	}
	if labels[kubernetesTaskIDLabel] != "task-a" {
		t.Fatalf("task label = %q, want %q", labels[kubernetesTaskIDLabel], "task-a")
	}
	if labels[kubernetesExecutionIDLabel] != "execution-a" {
		t.Fatalf("execution label = %q, want %q", labels[kubernetesExecutionIDLabel], "execution-a")
	}
	if labels[kubernetesWorkerHashLabel] != kubernetesLabelHash("Worker A") {
		t.Fatalf("worker hash = %q, want %q", labels[kubernetesWorkerHashLabel], kubernetesLabelHash("Worker A"))
	}
	if labels[kubernetesTaskHashLabel] != kubernetesLabelHash("Task A") {
		t.Fatalf("task hash = %q, want %q", labels[kubernetesTaskHashLabel], kubernetesLabelHash("Task A"))
	}
	if labels[kubernetesExecutionHashLabel] != kubernetesLabelHash("Execution A") {
		t.Fatalf("execution hash = %q, want %q", labels[kubernetesExecutionHashLabel], kubernetesLabelHash("Execution A"))
	}
}

func TestTaskExecutionIDFallsBackToTaskID(t *testing.T) {
	if got := taskExecutionID(&TaskParams{TaskID: "task-1", ExecutionID: " execution-1 "}); got != "execution-1" {
		t.Fatalf("execution ID = %q, want %q", got, "execution-1")
	}
	if got := taskExecutionID(&TaskParams{TaskID: "task-1"}); got != "task-1" {
		t.Fatalf("fallback execution ID = %q, want %q", got, "task-1")
	}
}

func TestKubernetesSidecarMaterializationScriptMatchesExpectedShell(t *testing.T) {
	expected := strings.Join([]string{
		"tar \\",
		"  --exclude=./target \\",
		"  --exclude=./proc \\",
		"  --exclude=./sys \\",
		"  --exclude=./dev \\",
		"  --exclude=./.dockerenv \\",
		"  --exclude=./var/run/secrets \\",
		"  --exclude=./run/secrets \\",
		"  -C / -cf - . | tar --no-same-owner --no-same-permissions -C /target -xf -",
	}, "\n")
	if script := kubernetesSidecarMaterializationScript(); script != expected {
		t.Fatalf("unexpected materialization script:\n%s", script)
	}
}

func TestKubernetesTaskWrapperScriptDelegatesToEntrypoint(t *testing.T) {
	script := kubernetesTaskWrapperScript(nil)
	requiredSnippets := []string{
		". \"$OZ_ENVIRONMENT_FILE\"",
		"exec /agent/entrypoint.sh \"$@\"",
	}
	for _, snippet := range requiredSnippets {
		if !strings.Contains(script, snippet) {
			t.Fatalf("expected wrapper script to contain %q, got:\n%s", snippet, script)
		}
	}
	if strings.Contains(script, "report-shutdown") {
		t.Fatalf("expected wrapper script to rely on entrypoint shutdown reporting, got:\n%s", script)
	}
}
func TestInspectPodFailureRespectsUnschedulableTimeout(t *testing.T) {
	fakeClient := fake.NewSimpleClientset()
	ctx := context.Background()
	unschedulableCondition := corev1.PodCondition{
		Type:    corev1.PodScheduled,
		Status:  corev1.ConditionFalse,
		Reason:  corev1.PodReasonUnschedulable,
		Message: "no nodes available",
	}

	t.Run("fails after timeout", func(t *testing.T) {
		backend := &KubernetesBackend{
			config: KubernetesBackendConfig{
				Namespace:            "agents",
				UnschedulableTimeout: durationPtr(30 * time.Second),
			},
			clientset: fakeClient,
		}

		err := backend.inspectPodFailureAt(ctx, &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:              "task-pod",
				Namespace:         "agents",
				CreationTimestamp: metav1.NewTime(time.Now().Add(-31 * time.Second)),
			},
			Status: corev1.PodStatus{
				Conditions: []corev1.PodCondition{unschedulableCondition},
			},
		}, nil, "testing")
		if err == nil || !strings.Contains(err.Error(), "unschedulable") {
			t.Fatalf("expected unschedulable error, got %v", err)
		}
	})

	t.Run("does not fail before timeout", func(t *testing.T) {
		backend := &KubernetesBackend{
			config: KubernetesBackendConfig{
				Namespace:            "agents",
				UnschedulableTimeout: durationPtr(30 * time.Second),
			},
			clientset: fakeClient,
		}

		err := backend.inspectPodFailureAt(ctx, &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:              "task-pod",
				Namespace:         "agents",
				CreationTimestamp: metav1.NewTime(time.Now().Add(-10 * time.Second)),
			},
			Status: corev1.PodStatus{
				Conditions: []corev1.PodCondition{unschedulableCondition},
			},
		}, nil, "testing")
		if err != nil {
			t.Fatalf("expected no error before timeout, got %v", err)
		}
	})

	t.Run("does not fail when disabled", func(t *testing.T) {
		backend := &KubernetesBackend{
			config: KubernetesBackendConfig{
				Namespace:            "agents",
				UnschedulableTimeout: durationPtr(0),
			},
			clientset: fakeClient,
		}

		err := backend.inspectPodFailureAt(ctx, &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:              "task-pod",
				Namespace:         "agents",
				CreationTimestamp: metav1.NewTime(time.Now().Add(-5 * time.Minute)),
			},
			Status: corev1.PodStatus{
				Conditions: []corev1.PodCondition{unschedulableCondition},
			},
		}, nil, "testing")
		if err != nil {
			t.Fatalf("expected no error when timeout is disabled, got %v", err)
		}
	})
}

func TestInspectPodFailureReportsContainerExitDiagnostics(t *testing.T) {
	backend := &KubernetesBackend{
		config: KubernetesBackendConfig{
			Namespace: "agents",
		},
		clientset: fake.NewSimpleClientset(),
	}

	err := backend.inspectPodFailureAt(context.Background(), &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "task-pod",
			Namespace: "agents",
			Labels: map[string]string{
				"job-name": "task-job",
			},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodFailed,
			ContainerStatuses: []corev1.ContainerStatus{
				{
					Name: kubernetesTaskContainerName,
					State: corev1.ContainerState{
						Terminated: &corev1.ContainerStateTerminated{
							ExitCode: 143,
						},
					},
				},
			},
		},
	}, nil, "testing")
	if err == nil {
		t.Fatal("expected container termination error")
	}

	message := err.Error()
	for _, want := range []string{
		"container task",
		"pod task-pod",
		"namespace agents",
		"job task-job",
		"exited with code 143",
		"SIGTERM",
		"Pod phase: Failed",
		"check pod events and node activity",
		"eviction, preemption, node drain, activeDeadlineSeconds, or manual deletion",
	} {
		if !strings.Contains(message, want) {
			t.Fatalf("expected error message to contain %q, got %q", want, message)
		}
	}
}

func TestInspectPodFailureIgnoresRestartableSidecarExitCodes(t *testing.T) {
	sidecarPolicy := corev1.ContainerRestartPolicyAlways
	backend := &KubernetesBackend{
		config: KubernetesBackendConfig{
			Namespace: "agents",
		},
		clientset: fake.NewSimpleClientset(),
	}
	podSpec := corev1.PodSpec{
		InitContainers: []corev1.Container{
			{Name: kubernetesSidecarInitPrefix + "0"},
			{Name: "zookeeper", RestartPolicy: &sidecarPolicy},
		},
	}

	t.Run("restartable sidecar SIGTERM exit does not fail the task", func(t *testing.T) {
		err := backend.inspectPodFailureAt(context.Background(), &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "task-pod", Namespace: "agents"},
			Spec:       podSpec,
			Status: corev1.PodStatus{
				Phase: corev1.PodRunning,
				InitContainerStatuses: []corev1.ContainerStatus{
					{
						Name: "zookeeper",
						State: corev1.ContainerState{
							Terminated: &corev1.ContainerStateTerminated{ExitCode: 143},
						},
					},
				},
			},
		}, nil, "testing")
		if err != nil {
			t.Fatalf("expected no failure for terminated restartable sidecar, got %v", err)
		}
	})

	t.Run("plain init container exit still fails the task", func(t *testing.T) {
		err := backend.inspectPodFailureAt(context.Background(), &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "task-pod", Namespace: "agents"},
			Spec:       podSpec,
			Status: corev1.PodStatus{
				InitContainerStatuses: []corev1.ContainerStatus{
					{
						Name: kubernetesSidecarInitPrefix + "0",
						State: corev1.ContainerState{
							Terminated: &corev1.ContainerStateTerminated{ExitCode: 1},
						},
					},
				},
			},
		}, nil, "testing")
		if err == nil || !strings.Contains(err.Error(), "init container copy-sidecar-0") {
			t.Fatalf("expected init container failure, got %v", err)
		}
	})

	t.Run("sidecar exit does not mask task container failure", func(t *testing.T) {
		err := backend.inspectPodFailureAt(context.Background(), &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "task-pod", Namespace: "agents"},
			Spec:       podSpec,
			Status: corev1.PodStatus{
				Phase: corev1.PodFailed,
				InitContainerStatuses: []corev1.ContainerStatus{
					{
						Name: "zookeeper",
						State: corev1.ContainerState{
							Terminated: &corev1.ContainerStateTerminated{ExitCode: 143},
						},
					},
				},
				ContainerStatuses: []corev1.ContainerStatus{
					{
						Name: kubernetesTaskContainerName,
						State: corev1.ContainerState{
							Terminated: &corev1.ContainerStateTerminated{ExitCode: 2},
						},
					},
				},
			},
		}, nil, "testing")
		if err == nil || !strings.Contains(err.Error(), "container task") || !strings.Contains(err.Error(), "exited with code 2") {
			t.Fatalf("expected task container failure attribution, got %v", err)
		}
	})

	t.Run("sidecar image pull failure still fails the task", func(t *testing.T) {
		err := backend.inspectPodFailureAt(context.Background(), &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "task-pod", Namespace: "agents"},
			Spec:       podSpec,
			Status: corev1.PodStatus{
				Phase: corev1.PodPending,
				InitContainerStatuses: []corev1.ContainerStatus{
					{
						Name: "zookeeper",
						State: corev1.ContainerState{
							Waiting: &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff", Message: "pull failed"},
						},
					},
				},
			},
		}, nil, "testing")
		if err == nil || !strings.Contains(err.Error(), "ImagePullBackOff") {
			t.Fatalf("expected image pull failure, got %v", err)
		}
	})
}

// End-to-end regression test for the wind-down race that misreported
// successful tasks as failed: the pod watch delivers the pod state carrying a
// restartable sidecar's SIGTERM termination (exit 143) before the Job
// controller stamps JobComplete. inspectPodFailure must ignore the sidecar
// exit so the watch loop keeps waiting for the Job Complete event.
func TestExecuteTaskSucceedsWhenSidecarExitsBeforeJobComplete(t *testing.T) {
	sidecarPolicy := corev1.ContainerRestartPolicyAlways
	fakeClient := fake.NewSimpleClientset()
	jobWatch := watch.NewFake()
	podWatch := watch.NewFake()
	defer jobWatch.Stop()
	defer podWatch.Stop()

	var createdJob *batchv1.Job
	fakeClient.PrependReactor("create", "jobs", func(action k8stesting.Action) (bool, runtime.Object, error) {
		createAction, ok := action.(k8stesting.CreateActionImpl)
		if !ok {
			t.Fatalf("expected create action, got %T", action)
		}
		job, ok := createAction.GetObject().(*batchv1.Job)
		if !ok {
			t.Fatalf("expected Job object, got %T", createAction.GetObject())
		}
		createdJob = job.DeepCopy()
		return false, nil, nil
	})
	// The Job Complete condition arrives only after the pod wind-down event
	// below has been delivered and inspected.
	fakeClient.PrependWatchReactor("jobs", func(action k8stesting.Action) (bool, watch.Interface, error) {
		go func() {
			time.Sleep(60 * time.Millisecond)
			if createdJob == nil {
				return
			}
			completedJob := createdJob.DeepCopy()
			completedJob.Status.Conditions = []batchv1.JobCondition{
				{Type: batchv1.JobComplete, Status: corev1.ConditionTrue},
			}
			jobWatch.Modify(completedJob)
		}()
		return true, jobWatch, nil
	})
	// The pod watch fires first with the wind-down state: task container
	// exited 0, restartable sidecar SIGTERM'd with exit 143.
	fakeClient.PrependWatchReactor("pods", func(action k8stesting.Action) (bool, watch.Interface, error) {
		go func() {
			time.Sleep(10 * time.Millisecond)
			podWatch.Modify(&corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "task-pod",
					Namespace: "agents",
					Labels:    map[string]string{"job-name": "task-job"},
				},
				Spec: corev1.PodSpec{
					InitContainers: []corev1.Container{
						{Name: "zookeeper", RestartPolicy: &sidecarPolicy},
					},
				},
				Status: corev1.PodStatus{
					Phase: corev1.PodSucceeded,
					InitContainerStatuses: []corev1.ContainerStatus{
						{
							Name: "zookeeper",
							State: corev1.ContainerState{
								Terminated: &corev1.ContainerStateTerminated{ExitCode: 143},
							},
						},
					},
					ContainerStatuses: []corev1.ContainerStatus{
						{
							Name: kubernetesTaskContainerName,
							State: corev1.ContainerState{
								Terminated: &corev1.ContainerStateTerminated{ExitCode: 0},
							},
						},
					},
				},
			})
		}()
		return true, podWatch, nil
	})

	backend := &KubernetesBackend{
		config: KubernetesBackendConfig{
			WorkerID:  "worker-123",
			Namespace: "agents",
		},
		clientset: fakeClient,
	}

	result := backend.ExecuteTask(context.Background(), &TaskParams{
		TaskID:      "task-1",
		ExecutionID: "execution-1",
		DockerImage: "ubuntu:22.04",
		BaseArgs:    []string{"run"},
	})
	if result.Error != nil {
		t.Fatalf("expected success when sidecar exits 143 before Job Complete, got error: %v", result.Error)
	}
	if result.Outcome != ExecuteOutcomeCompleted {
		t.Fatalf("ExecuteTask outcome = %v, want ExecuteOutcomeCompleted", result.Outcome)
	}
}

func TestHandleJobStateDetectsCompletion(t *testing.T) {
	fakeClient := fake.NewSimpleClientset()
	backend := &KubernetesBackend{
		config: KubernetesBackendConfig{
			Namespace: "agents",
			WorkerID:  "worker-123",
		},
		clientset: fakeClient,
	}
	ctx := context.Background()

	t.Run("returns nil for in-progress job", func(t *testing.T) {
		job := &batchv1.Job{
			ObjectMeta: metav1.ObjectMeta{Name: "test-job", Namespace: "agents"},
			Status:     batchv1.JobStatus{},
		}
		if result := backend.handleJobState(ctx, job, "task-1", "execution-1"); result != nil {
			t.Fatalf("expected nil for in-progress job, got %v", result.err)
		}
	})

	t.Run("returns nil error for completed job", func(t *testing.T) {
		job := &batchv1.Job{
			ObjectMeta: metav1.ObjectMeta{Name: "test-job", Namespace: "agents"},
			Status: batchv1.JobStatus{
				Conditions: []batchv1.JobCondition{
					{Type: batchv1.JobComplete, Status: corev1.ConditionTrue},
				},
			},
		}
		result := backend.handleJobState(ctx, job, "task-1", "execution-1")
		if result == nil {
			t.Fatal("expected non-nil result for completed job")
		}
		if result.err != nil {
			t.Fatalf("expected nil error for completed job, got %v", result.err)
		}
	})

	t.Run("returns error for failed job", func(t *testing.T) {
		job := &batchv1.Job{
			ObjectMeta: metav1.ObjectMeta{Name: "test-job", Namespace: "agents"},
			Status: batchv1.JobStatus{
				Conditions: []batchv1.JobCondition{
					{Type: batchv1.JobFailed, Status: corev1.ConditionTrue},
				},
			},
		}
		result := backend.handleJobState(ctx, job, "task-1", "execution-1")
		if result == nil {
			t.Fatal("expected non-nil result for failed job")
		}
		if result.err == nil || !strings.Contains(result.err.Error(), "failed") {
			t.Fatalf("expected failure error, got %v", result.err)
		}
	})
}

func TestWatchJobReturnsWatchInterface(t *testing.T) {
	fakeClient := fake.NewSimpleClientset()
	backend := &KubernetesBackend{
		config: KubernetesBackendConfig{
			Namespace: "agents",
		},
		clientset: fakeClient,
	}

	watcher, err := backend.watchJob(context.Background(), "my-job")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	defer watcher.Stop()

	// The fake client's watch should be open (channel not closed).
	select {
	case _, ok := <-watcher.ResultChan():
		if !ok {
			t.Fatal("watch channel unexpectedly closed")
		}
	case <-time.After(50 * time.Millisecond):
		// No events yet — expected for an empty cluster.
	}
}

func TestWatchReconnectsOnChannelClose(t *testing.T) {
	// Verify that closing a watch channel and reopening works with the fake client.
	fakeClient := fake.NewSimpleClientset()
	backend := &KubernetesBackend{
		config: KubernetesBackendConfig{
			Namespace: "agents",
		},
		clientset: fakeClient,
	}

	watcher1, err := backend.watchJob(context.Background(), "my-job")
	if err != nil {
		t.Fatalf("unexpected error on first watch: %v", err)
	}
	watcher1.Stop()

	// After stopping, ResultChan should be closed.
	_, ok := <-watcher1.ResultChan()
	if ok {
		t.Fatal("expected channel to be closed after Stop")
	}

	// Reopening should succeed.
	watcher2, err := backend.watchJob(context.Background(), "my-job")
	if err != nil {
		t.Fatalf("unexpected error on re-watch: %v", err)
	}
	defer watcher2.Stop()
}

func TestMergeKubernetesEnvVars(t *testing.T) {
	t.Run("override wins on key conflict", func(t *testing.T) {
		base := []corev1.EnvVar{
			{Name: "FOO", Value: "base-foo"},
			{Name: "BAR", Value: "base-bar"},
		}
		override := []corev1.EnvVar{
			{Name: "FOO", Value: "override-foo"},
			{Name: "BAZ", Value: "override-baz"},
		}
		result := mergeKubernetesEnvVars(base, override)
		resultMap := make(map[string]string, len(result))
		for _, e := range result {
			resultMap[e.Name] = e.Value
		}
		if resultMap["FOO"] != "override-foo" {
			t.Errorf("FOO = %q, want %q", resultMap["FOO"], "override-foo")
		}
		if resultMap["BAR"] != "base-bar" {
			t.Errorf("BAR = %q, want %q", resultMap["BAR"], "base-bar")
		}
		if resultMap["BAZ"] != "override-baz" {
			t.Errorf("BAZ = %q, want %q", resultMap["BAZ"], "override-baz")
		}
		if len(result) != 3 {
			t.Errorf("result length = %d, want 3", len(result))
		}
	})

	t.Run("empty slices", func(t *testing.T) {
		result := mergeKubernetesEnvVars(nil, nil)
		if len(result) != 0 {
			t.Errorf("expected empty result, got %v", result)
		}
	})

	t.Run("only base", func(t *testing.T) {
		base := []corev1.EnvVar{{Name: "A", Value: "1"}}
		result := mergeKubernetesEnvVars(base, nil)
		if len(result) != 1 || result[0].Value != "1" {
			t.Errorf("unexpected result: %v", result)
		}
	})

	t.Run("only override", func(t *testing.T) {
		override := []corev1.EnvVar{{Name: "B", Value: "2"}}
		result := mergeKubernetesEnvVars(nil, override)
		if len(result) != 1 || result[0].Value != "2" {
			t.Errorf("unexpected result: %v", result)
		}
	})
}

func TestBuildTaskPodSpecUsesPodTemplateFieldsAndCLIEnv(t *testing.T) {
	backend := &KubernetesBackend{
		config: KubernetesBackendConfig{
			PodTemplate: &corev1.PodSpec{
				ServiceAccountName: "task-runner",
				ImagePullSecrets: []corev1.LocalObjectReference{
					{Name: "registry-creds"},
				},
				NodeSelector: map[string]string{
					"pool": "agents",
				},
				Containers: []corev1.Container{
					{
						Name:            kubernetesTaskContainerName,
						ImagePullPolicy: corev1.PullAlways,
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{
								corev1.ResourceCPU: resource.MustParse("500m"),
							},
						},
						Env: []corev1.EnvVar{
							{Name: "FROM_TEMPLATE", Value: "1"},
						},
					},
				},
			},
			TaskEnv: map[string]string{
				"FROM_CLI": "1",
			},
		},
	}

	mainContainer := corev1.Container{
		Name:            kubernetesTaskContainerName,
		Image:           "ubuntu:22.04",
		ImagePullPolicy: corev1.PullIfNotPresent,
		Command:         []string{"/bin/sh", "-c", "run-task"},
		Args:            []string{"arg1"},
		Env: []corev1.EnvVar{
			{Name: "FROM_CLI", Value: "1"},
		},
		WorkingDir: "/workspace",
		VolumeMounts: []corev1.VolumeMount{
			{Name: "workspace", MountPath: "/workspace"},
		},
	}

	podSpec := backend.buildTaskPodSpec(nil, []corev1.Volume{{Name: "workspace"}}, mainContainer)

	if podSpec.RestartPolicy != corev1.RestartPolicyNever {
		t.Fatalf("RestartPolicy = %q, want %q", podSpec.RestartPolicy, corev1.RestartPolicyNever)
	}
	if podSpec.ServiceAccountName != "task-runner" {
		t.Fatalf("ServiceAccountName = %q, want %q", podSpec.ServiceAccountName, "task-runner")
	}
	if len(podSpec.ImagePullSecrets) != 1 || podSpec.ImagePullSecrets[0].Name != "registry-creds" {
		t.Fatalf("ImagePullSecrets = %+v, want registry-creds", podSpec.ImagePullSecrets)
	}
	if podSpec.NodeSelector["pool"] != "agents" {
		t.Fatalf("NodeSelector[pool] = %q, want %q", podSpec.NodeSelector["pool"], "agents")
	}

	var taskContainer *corev1.Container
	for i := range podSpec.Containers {
		if podSpec.Containers[i].Name == kubernetesTaskContainerName {
			taskContainer = &podSpec.Containers[i]
			break
		}
	}
	if taskContainer == nil {
		t.Fatal("expected task container to be present")
	}
	if taskContainer.Image != "ubuntu:22.04" {
		t.Fatalf("task image = %q, want %q", taskContainer.Image, "ubuntu:22.04")
	}
	if taskContainer.ImagePullPolicy != corev1.PullAlways {
		t.Fatalf("task imagePullPolicy = %q, want %q", taskContainer.ImagePullPolicy, corev1.PullAlways)
	}
	cpuRequest := taskContainer.Resources.Requests[corev1.ResourceCPU]
	if got := cpuRequest.String(); got != "500m" {
		t.Fatalf("task cpu request = %q, want %q", got, "500m")
	}

	envMap := make(map[string]string, len(taskContainer.Env))
	for _, env := range taskContainer.Env {
		envMap[env.Name] = env.Value
	}
	if envMap["FROM_TEMPLATE"] != "1" {
		t.Fatalf("FROM_TEMPLATE = %q, want %q", envMap["FROM_TEMPLATE"], "1")
	}
	if envMap["FROM_CLI"] != "1" {
		t.Fatalf("FROM_CLI = %q, want %q", envMap["FROM_CLI"], "1")
	}
}
func TestApplyInstanceShapeToContainer(t *testing.T) {
	const giB = int64(1) << 30

	t.Run("nil shape is a no-op", func(t *testing.T) {
		c := &corev1.Container{
			Resources: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("250m")},
			},
		}
		applyInstanceShapeToContainer(c, nil)
		if got := c.Resources.Requests[corev1.ResourceCPU]; got.String() != "250m" {
			t.Fatalf("cpu request = %q, want 250m (unchanged)", got.String())
		}
		if c.Resources.Limits != nil {
			t.Fatalf("limits should remain nil, got %v", c.Resources.Limits)
		}
	})

	t.Run("full shape sets requests and limits", func(t *testing.T) {
		c := &corev1.Container{}
		applyInstanceShapeToContainer(c, &types.InstanceShape{Vcpus: 2, MemoryGb: 8})
		if got := c.Resources.Requests[corev1.ResourceCPU]; got.Value() != 2 {
			t.Fatalf("cpu request = %d, want 2", got.Value())
		}
		if got := c.Resources.Limits[corev1.ResourceCPU]; got.Value() != 2 {
			t.Fatalf("cpu limit = %d, want 2", got.Value())
		}
		if got := c.Resources.Requests[corev1.ResourceMemory]; got.Value() != 8*giB {
			t.Fatalf("memory request = %d, want %d", got.Value(), 8*giB)
		}
		if got := c.Resources.Limits[corev1.ResourceMemory]; got.Value() != 8*giB {
			t.Fatalf("memory limit = %d, want %d", got.Value(), 8*giB)
		}
	})

	t.Run("cpu-only shape leaves memory unset", func(t *testing.T) {
		c := &corev1.Container{}
		applyInstanceShapeToContainer(c, &types.InstanceShape{Vcpus: 1})
		if got := c.Resources.Requests[corev1.ResourceCPU]; got.Value() != 1 {
			t.Fatalf("cpu request = %d, want 1", got.Value())
		}
		if _, ok := c.Resources.Requests[corev1.ResourceMemory]; ok {
			t.Fatal("expected no memory request for cpu-only shape")
		}
		if _, ok := c.Resources.Limits[corev1.ResourceMemory]; ok {
			t.Fatal("expected no memory limit for cpu-only shape")
		}
	})
}

func TestMergeResourceRequirements(t *testing.T) {
	base := corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("500m"),
			corev1.ResourceMemory: resource.MustParse("1Gi"),
		},
		Limits: corev1.ResourceList{
			corev1.ResourceCPU: resource.MustParse("500m"),
		},
	}
	override := corev1.ResourceRequirements{
		Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4")},
		Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4")},
	}
	merged := mergeResourceRequirements(base, override)

	if got := merged.Requests[corev1.ResourceCPU]; got.Value() != 4 {
		t.Fatalf("cpu request = %d, want 4 (override wins)", got.Value())
	}
	if got := merged.Limits[corev1.ResourceCPU]; got.Value() != 4 {
		t.Fatalf("cpu limit = %d, want 4 (override wins)", got.Value())
	}
	// Memory request is preserved from base since the override does not set it.
	if got := merged.Requests[corev1.ResourceMemory]; got.Value() != int64(1)<<30 {
		t.Fatalf("memory request = %d, want %d (preserved from base)", got.Value(), int64(1)<<30)
	}
}

func TestBuildTaskPodSpecPodTemplateOverridesRunnerShape(t *testing.T) {
	backend := &KubernetesBackend{
		config: KubernetesBackendConfig{
			PodTemplate: &corev1.PodSpec{
				Containers: []corev1.Container{
					{
						Name: kubernetesTaskContainerName,
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{
								corev1.ResourceCPU:    resource.MustParse("500m"),
								corev1.ResourceMemory: resource.MustParse("1Gi"),
							},
							Limits: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("500m")},
						},
					},
				},
			},
		},
	}

	mainContainer := corev1.Container{Name: kubernetesTaskContainerName, Image: "ubuntu:22.04"}
	applyInstanceShapeToContainer(&mainContainer, &types.InstanceShape{Vcpus: 4, MemoryGb: 16})

	podSpec := backend.buildTaskPodSpec(nil, nil, mainContainer)

	var tc *corev1.Container
	for i := range podSpec.Containers {
		if podSpec.Containers[i].Name == kubernetesTaskContainerName {
			tc = &podSpec.Containers[i]
			break
		}
	}
	if tc == nil {
		t.Fatal("expected task container")
	}
	if got := tc.Resources.Requests[corev1.ResourceCPU]; got.MilliValue() != 500 {
		t.Fatalf("cpu request = %s, want 500m", got.String())
	}
	if got := tc.Resources.Limits[corev1.ResourceCPU]; got.MilliValue() != 500 {
		t.Fatalf("cpu limit = %s, want 500m", got.String())
	}
	if got := tc.Resources.Requests[corev1.ResourceMemory]; got.Value() != int64(1)<<30 {
		t.Fatalf("memory request = %s, want 1Gi", got.String())
	}
	if _, ok := tc.Resources.Limits[corev1.ResourceMemory]; ok {
		t.Fatal("operator memory request must not inherit a shape limit")
	}
}

func TestApplyPlatformScheduling(t *testing.T) {
	t.Run("architecture-only platform yields a soft arch preference", func(t *testing.T) {
		podSpec := corev1.PodSpec{}
		applyPlatformScheduling(&podSpec, &types.Platform{Architecture: "arm64"})
		terms := podSpec.Affinity.NodeAffinity.PreferredDuringSchedulingIgnoredDuringExecution
		if len(terms) != 1 || terms[0].Weight != platformAffinityWeight {
			t.Fatalf("expected one preferred term with weight %d, got %+v", platformAffinityWeight, terms)
		}
		exprs := terms[0].Preference.MatchExpressions
		if len(exprs) != 1 || exprs[0].Key != corev1.LabelArchStable || exprs[0].Values[0] != "arm64" {
			t.Fatalf("expected only arch=arm64 expression, got %+v", exprs)
		}
		if podSpec.NodeSelector != nil || podSpec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution != nil {
			t.Fatal("non-strict platform must not become a hard constraint")
		}
	})

	t.Run("appends to operator affinity", func(t *testing.T) {
		operatorRequired := &corev1.NodeSelector{}
		podSpec := corev1.PodSpec{
			NodeSelector: map[string]string{"disktype": "ssd"},
			Affinity: &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{
				RequiredDuringSchedulingIgnoredDuringExecution:  operatorRequired,
				PreferredDuringSchedulingIgnoredDuringExecution: []corev1.PreferredSchedulingTerm{{Weight: 10}},
			}},
		}
		applyPlatformScheduling(&podSpec, &types.Platform{OS: "linux", Architecture: "amd64"})

		terms := podSpec.Affinity.NodeAffinity.PreferredDuringSchedulingIgnoredDuringExecution
		if len(terms) != 2 || terms[0].Weight != 10 {
			t.Fatalf("expected operator term preserved before platform term, got %+v", terms)
		}
		if podSpec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution != operatorRequired || podSpec.NodeSelector["disktype"] != "ssd" {
			t.Fatal("operator required affinity and nodeSelector must be left untouched")
		}
	})

	t.Run("strict platform yields a single required term", func(t *testing.T) {
		podSpec := corev1.PodSpec{}
		applyPlatformScheduling(&podSpec, &types.Platform{OS: "linux", Architecture: "arm64", Strict: true})

		nodeAffinity := podSpec.Affinity.NodeAffinity
		if len(nodeAffinity.PreferredDuringSchedulingIgnoredDuringExecution) != 0 {
			t.Fatalf("strict platform must not add a preferred term, got %+v", nodeAffinity.PreferredDuringSchedulingIgnoredDuringExecution)
		}
		required := nodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution
		if required == nil || len(required.NodeSelectorTerms) != 1 {
			t.Fatalf("expected one required term, got %+v", required)
		}
		exprs := required.NodeSelectorTerms[0].MatchExpressions
		if len(exprs) != 2 || exprs[0].Key != corev1.LabelOSStable || exprs[0].Values[0] != "linux" ||
			exprs[1].Key != corev1.LabelArchStable || exprs[1].Values[0] != "arm64" {
			t.Fatalf("expected os=linux and arch=arm64 expressions, got %+v", exprs)
		}
	})

	t.Run("strict platform constrains every operator required term", func(t *testing.T) {
		zoneA := corev1.NodeSelectorRequirement{Key: "topology.kubernetes.io/zone", Operator: corev1.NodeSelectorOpIn, Values: []string{"a"}}
		poolGPU := corev1.NodeSelectorRequirement{Key: "pool", Operator: corev1.NodeSelectorOpIn, Values: []string{"gpu"}}
		podSpec := corev1.PodSpec{
			NodeSelector: map[string]string{"disktype": "ssd"},
			Affinity: &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{
				RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
					NodeSelectorTerms: []corev1.NodeSelectorTerm{
						{MatchExpressions: []corev1.NodeSelectorRequirement{zoneA}},
						{MatchExpressions: []corev1.NodeSelectorRequirement{poolGPU}},
					},
				},
				PreferredDuringSchedulingIgnoredDuringExecution: []corev1.PreferredSchedulingTerm{{Weight: 10}},
			}},
		}
		applyPlatformScheduling(&podSpec, &types.Platform{Architecture: "arm64", Strict: true})

		nodeAffinity := podSpec.Affinity.NodeAffinity
		terms := nodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms
		if len(terms) != 2 {
			t.Fatalf("expected operator required terms to be kept, got %+v", terms)
		}
		for i, operatorExpr := range []corev1.NodeSelectorRequirement{zoneA, poolGPU} {
			exprs := terms[i].MatchExpressions
			if len(exprs) != 2 || exprs[0].Key != operatorExpr.Key || exprs[1].Key != corev1.LabelArchStable || exprs[1].Values[0] != "arm64" {
				t.Fatalf("term %d: expected operator expression followed by arch=arm64, got %+v", i, exprs)
			}
		}
		preferred := nodeAffinity.PreferredDuringSchedulingIgnoredDuringExecution
		if len(preferred) != 1 || preferred[0].Weight != 10 {
			t.Fatalf("expected only the operator preferred term, got %+v", preferred)
		}
		if podSpec.NodeSelector["disktype"] != "ssd" {
			t.Fatal("operator nodeSelector must be left untouched")
		}
	})
}

func TestExecuteTaskMixesImageAndCopyVolumes(t *testing.T) {
	fakeClient := fake.NewSimpleClientset()
	jobWatch := watch.NewFake()
	podWatch := watch.NewFake()
	defer jobWatch.Stop()
	defer podWatch.Stop()

	var createdJob *batchv1.Job
	fakeClient.PrependReactor("create", "jobs", func(action k8stesting.Action) (bool, runtime.Object, error) {
		createAction, ok := action.(k8stesting.CreateActionImpl)
		if !ok {
			t.Fatalf("expected create action, got %T", action)
		}
		job, ok := createAction.GetObject().(*batchv1.Job)
		if !ok {
			t.Fatalf("expected Job object, got %T", createAction.GetObject())
		}
		createdJob = job.DeepCopy()
		return false, nil, nil
	})
	fakeClient.PrependWatchReactor("jobs", func(action k8stesting.Action) (bool, watch.Interface, error) {
		go func() {
			time.Sleep(10 * time.Millisecond)
			if createdJob == nil {
				return
			}
			completedJob := createdJob.DeepCopy()
			completedJob.Status.Conditions = []batchv1.JobCondition{
				{
					Type:   batchv1.JobComplete,
					Status: corev1.ConditionTrue,
				},
			}
			jobWatch.Modify(completedJob)
		}()
		return true, jobWatch, nil
	})
	fakeClient.PrependWatchReactor("pods", func(action k8stesting.Action) (bool, watch.Interface, error) {
		return true, podWatch, nil
	})

	backend := &KubernetesBackend{
		config: KubernetesBackendConfig{
			WorkerID:        "worker-123",
			Namespace:       "agents",
			ImagePullPolicy: string(corev1.PullAlways),
			SetupCommand:    "true",
			UseImageVolumes: workerBoolPtr(true),
		},
		clientset:       fakeClient,
		useImageVolumes: true,
	}

	result := backend.ExecuteTask(context.Background(), &TaskParams{
		TaskID:      "task-1",
		ExecutionID: "execution-1",
		DockerImage: "ubuntu:22.04",
		BaseArgs:    []string{"run"},
		Sidecars: []types.SidecarMount{
			{
				Image:     "registry.internal/agent:1.0",
				MountPath: "/agent",
			},
			{
				Image:     "registry.internal/tools:1.0",
				MountPath: "/tools",
				ReadWrite: true,
			},
		},
	})
	if result.Error != nil {
		t.Fatalf("unexpected ExecuteTask error: %v", result.Error)
	}
	if result.Outcome != ExecuteOutcomeCompleted {
		t.Fatalf("ExecuteTask outcome = %v, want ExecuteOutcomeCompleted", result.Outcome)
	}
	if createdJob == nil {
		t.Fatal("expected task job to be created")
	}
	if createdJob.Name != kubernetesTaskJobName("task-1", "execution-1") {
		t.Fatalf("job name = %q, want %q", createdJob.Name, kubernetesTaskJobName("task-1", "execution-1"))
	}
	if createdJob.Name == kubernetesTaskJobName("task-1", "task-1") {
		t.Fatalf("job name should include the execution ID, got %q", createdJob.Name)
	}
	if createdJob.Labels[kubernetesTaskIDLabel] != "task-1" {
		t.Fatalf("task label = %q, want %q", createdJob.Labels[kubernetesTaskIDLabel], "task-1")
	}
	if createdJob.Labels[kubernetesTaskHashLabel] != kubernetesLabelHash("task-1") {
		t.Fatalf("task hash label = %q, want %q", createdJob.Labels[kubernetesTaskHashLabel], kubernetesLabelHash("task-1"))
	}
	if createdJob.Labels[kubernetesExecutionIDLabel] != "execution-1" {
		t.Fatalf("execution label = %q, want %q", createdJob.Labels[kubernetesExecutionIDLabel], "execution-1")
	}
	if createdJob.Labels[kubernetesExecutionHashLabel] != kubernetesLabelHash("execution-1") {
		t.Fatalf("execution hash label = %q, want %q", createdJob.Labels[kubernetesExecutionHashLabel], kubernetesLabelHash("execution-1"))
	}

	if len(createdJob.Spec.Template.Spec.InitContainers) != 2 {
		t.Fatalf("expected writable-sidecar copy and setup init containers, got %d", len(createdJob.Spec.Template.Spec.InitContainers))
	}
	copyContainer := createdJob.Spec.Template.Spec.InitContainers[0]
	if copyContainer.Name != "copy-sidecar-1" || copyContainer.Image != "registry.internal/tools:1.0" {
		t.Fatalf("expected only the writable sidecar to be copied, got %+v", copyContainer)
	}
	if len(copyContainer.VolumeMounts) != 1 || copyContainer.VolumeMounts[0].Name != "sidecar-1-data" {
		t.Fatalf("expected copy output in the writable sidecar volume, got %+v", copyContainer.VolumeMounts)
	}
	if createdJob.Spec.Template.Spec.InitContainers[1].Name != kubernetesSetupContainerName {
		t.Fatalf("expected setup after the sidecar copy, got %q", createdJob.Spec.Template.Spec.InitContainers[1].Name)
	}
	if len(createdJob.Spec.Template.Spec.Volumes) != 3 {
		t.Fatalf("expected workspace, image, and writable data volumes, got %d", len(createdJob.Spec.Template.Spec.Volumes))
	}

	var sidecarVolume *corev1.Volume
	for i := range createdJob.Spec.Template.Spec.Volumes {
		if createdJob.Spec.Template.Spec.Volumes[i].Name == "sidecar-0-image" {
			sidecarVolume = &createdJob.Spec.Template.Spec.Volumes[i]
			break
		}
	}
	if sidecarVolume == nil {
		t.Fatal("expected sidecar image volume to be present")
	}
	if sidecarVolume.Image == nil {
		t.Fatalf("expected image volume source, got %+v", sidecarVolume.VolumeSource)
	}
	if sidecarVolume.Image.Reference != "registry.internal/agent:1.0" {
		t.Fatalf("image volume reference = %q, want %q", sidecarVolume.Image.Reference, "registry.internal/agent:1.0")
	}
	if sidecarVolume.Image.PullPolicy != corev1.PullAlways {
		t.Fatalf("image volume pullPolicy = %q, want %q", sidecarVolume.Image.PullPolicy, corev1.PullAlways)
	}
	writableVolume := createdJob.Spec.Template.Spec.Volumes[2]
	if writableVolume.Name != "sidecar-1-data" || writableVolume.EmptyDir == nil {
		t.Fatalf("expected an emptyDir for the writable sidecar, got %+v", writableVolume)
	}

	taskContainer := createdJob.Spec.Template.Spec.Containers[0]
	envMap := make(map[string]string, len(taskContainer.Env))
	for _, env := range taskContainer.Env {
		envMap[env.Name] = env.Value
	}
	if envMap["OZ_RUN_ID"] != "task-1" {
		t.Fatalf("OZ_RUN_ID = %q, want %q", envMap["OZ_RUN_ID"], "task-1")
	}
	// Every well-known OZ_ variable on the Job's task container carries a WARP_ alias with
	// the same value; the setup init container inherits this env, so it is covered too.
	for _, name := range []string{"OZ_RUN_ID", "OZ_WORKER_BACKEND", "OZ_WORKSPACE_ROOT", "OZ_ENVIRONMENT_FILE"} {
		if envMap[name] == "" {
			t.Fatalf("%s is unset, so its alias proves nothing", name)
		}
		if alias := "WARP_" + strings.TrimPrefix(name, "OZ_"); envMap[alias] != envMap[name] {
			t.Fatalf("%s = %q, want it to mirror %s = %q", alias, envMap[alias], name, envMap[name])
		}
	}
	if _, ok := envMap["OZ_EXECUTION_ID"]; ok {
		t.Fatal("expected OZ_EXECUTION_ID to be omitted from task container env")
	}
	var taskSidecarMount *corev1.VolumeMount
	for i := range taskContainer.VolumeMounts {
		if taskContainer.VolumeMounts[i].Name == "sidecar-0-image" {
			taskSidecarMount = &taskContainer.VolumeMounts[i]
			break
		}
	}
	if taskSidecarMount == nil {
		t.Fatal("expected task container sidecar mount")
	}
	if taskSidecarMount.MountPath != "/agent" {
		t.Fatalf("task sidecar mount path = %q, want %q", taskSidecarMount.MountPath, "/agent")
	}
	if !taskSidecarMount.ReadOnly {
		t.Fatal("expected task sidecar mount to be read-only")
	}

	setupContainer := createdJob.Spec.Template.Spec.InitContainers[1]
	var setupSidecarMount *corev1.VolumeMount
	for i := range setupContainer.VolumeMounts {
		if setupContainer.VolumeMounts[i].Name == "sidecar-0-image" {
			setupSidecarMount = &setupContainer.VolumeMounts[i]
			break
		}
	}
	if setupSidecarMount == nil {
		t.Fatal("expected setup init container sidecar mount")
	}
	if !setupSidecarMount.ReadOnly {
		t.Fatal("expected setup sidecar mount to be read-only")
	}
	for _, container := range []corev1.Container{taskContainer, setupContainer} {
		found := false
		for _, mount := range container.VolumeMounts {
			if mount.MountPath == "/tools" {
				found = true
				if mount.Name != "sidecar-1-data" || mount.ReadOnly {
					t.Fatalf("expected a writable copied-sidecar mount in %s, got %+v", container.Name, mount)
				}
			}
		}
		if !found {
			t.Fatalf("missing writable sidecar mount in %s", container.Name)
		}
	}
}

func TestExecuteTaskUsesCopyInitContainersByDefault(t *testing.T) {
	fakeClient := fake.NewSimpleClientset()
	jobWatch := watch.NewFake()
	podWatch := watch.NewFake()
	defer jobWatch.Stop()
	defer podWatch.Stop()

	var createdJob *batchv1.Job
	fakeClient.PrependReactor("create", "jobs", func(action k8stesting.Action) (bool, runtime.Object, error) {
		createAction, ok := action.(k8stesting.CreateActionImpl)
		if !ok {
			t.Fatalf("expected create action, got %T", action)
		}
		job, ok := createAction.GetObject().(*batchv1.Job)
		if !ok {
			t.Fatalf("expected Job object, got %T", createAction.GetObject())
		}
		createdJob = job.DeepCopy()
		return false, nil, nil
	})
	fakeClient.PrependWatchReactor("jobs", func(action k8stesting.Action) (bool, watch.Interface, error) {
		go func() {
			time.Sleep(10 * time.Millisecond)
			if createdJob == nil {
				return
			}
			completedJob := createdJob.DeepCopy()
			completedJob.Status.Conditions = []batchv1.JobCondition{
				{
					Type:   batchv1.JobComplete,
					Status: corev1.ConditionTrue,
				},
			}
			jobWatch.Modify(completedJob)
		}()
		return true, jobWatch, nil
	})
	fakeClient.PrependWatchReactor("pods", func(action k8stesting.Action) (bool, watch.Interface, error) {
		return true, podWatch, nil
	})

	backend := &KubernetesBackend{
		config: KubernetesBackendConfig{
			WorkerID:        "worker-123",
			Namespace:       "agents",
			ImagePullPolicy: string(corev1.PullAlways),
			SetupCommand:    "true",
		},
		clientset: fakeClient,
	}

	result := backend.ExecuteTask(context.Background(), &TaskParams{
		TaskID:      "task-1",
		DockerImage: "ubuntu:22.04",
		BaseArgs:    []string{"run"},
		Sidecars: []types.SidecarMount{
			{
				Image:     "registry.internal/agent:1.0",
				MountPath: "/agent",
				ReadWrite: true,
			},
		},
	})
	if result.Error != nil {
		t.Fatalf("unexpected ExecuteTask error: %v", result.Error)
	}
	if result.Outcome != ExecuteOutcomeCompleted {
		t.Fatalf("ExecuteTask outcome = %v, want ExecuteOutcomeCompleted", result.Outcome)
	}
	if createdJob == nil {
		t.Fatal("expected task job to be created")
	}
	if createdJob.Name != kubernetesTaskJobName("task-1", "task-1") {
		t.Fatalf("job name = %q, want %q", createdJob.Name, kubernetesTaskJobName("task-1", "task-1"))
	}
	if createdJob.Labels[kubernetesExecutionIDLabel] != "task-1" {
		t.Fatalf("fallback execution label = %q, want %q", createdJob.Labels[kubernetesExecutionIDLabel], "task-1")
	}
	if createdJob.Labels[kubernetesExecutionHashLabel] != kubernetesLabelHash("task-1") {
		t.Fatalf("fallback execution hash label = %q, want %q", createdJob.Labels[kubernetesExecutionHashLabel], kubernetesLabelHash("task-1"))
	}
	if createdJob.Spec.TTLSecondsAfterFinished == nil || *createdJob.Spec.TTLSecondsAfterFinished != defaultJobTTLSecondsAfterFinish {
		t.Fatalf("expected default ttlSecondsAfterFinished %d, got %v", defaultJobTTLSecondsAfterFinish, createdJob.Spec.TTLSecondsAfterFinished)
	}

	if len(createdJob.Spec.Template.Spec.InitContainers) != 2 {
		t.Fatalf("expected copy init container plus setup, got %d", len(createdJob.Spec.Template.Spec.InitContainers))
	}
	copyInit := createdJob.Spec.Template.Spec.InitContainers[0]
	if copyInit.Name != kubernetesSidecarInitPrefix+"0" {
		t.Fatalf("expected copy-sidecar init container, got %q", copyInit.Name)
	}
	if copyInit.Image != "registry.internal/agent:1.0" {
		t.Fatalf("copy init image = %q, want %q", copyInit.Image, "registry.internal/agent:1.0")
	}
	if copyInit.SecurityContext == nil || copyInit.SecurityContext.RunAsUser == nil || *copyInit.SecurityContext.RunAsUser != 0 {
		t.Fatalf("expected root copy init security context, got %+v", copyInit.SecurityContext)
	}
	if len(copyInit.VolumeMounts) != 1 || copyInit.VolumeMounts[0].MountPath != sidecarCopyTargetMountPath {
		t.Fatalf("expected copy init to mount %q, got %+v", sidecarCopyTargetMountPath, copyInit.VolumeMounts)
	}

	if len(createdJob.Spec.Template.Spec.Volumes) != 2 {
		t.Fatalf("expected workspace and copied sidecar data volumes, got %d", len(createdJob.Spec.Template.Spec.Volumes))
	}
	var sidecarVolume *corev1.Volume
	for i := range createdJob.Spec.Template.Spec.Volumes {
		if createdJob.Spec.Template.Spec.Volumes[i].Name == "sidecar-0-data" {
			sidecarVolume = &createdJob.Spec.Template.Spec.Volumes[i]
			break
		}
	}
	if sidecarVolume == nil {
		t.Fatal("expected copied sidecar data volume to be present")
	}
	if sidecarVolume.EmptyDir == nil {
		t.Fatalf("expected emptyDir sidecar volume, got %+v", sidecarVolume.VolumeSource)
	}
	if sidecarVolume.Image != nil {
		t.Fatalf("expected no image volume on default path, got %+v", sidecarVolume.Image)
	}

	taskContainer := createdJob.Spec.Template.Spec.Containers[0]
	envMap := make(map[string]string, len(taskContainer.Env))
	for _, env := range taskContainer.Env {
		envMap[env.Name] = env.Value
	}
	if _, ok := envMap["OZ_EXECUTION_ID"]; ok {
		t.Fatal("expected fallback OZ_EXECUTION_ID to be omitted from task container env")
	}
	var taskSidecarMount *corev1.VolumeMount
	for i := range taskContainer.VolumeMounts {
		if taskContainer.VolumeMounts[i].Name == "sidecar-0-data" {
			taskSidecarMount = &taskContainer.VolumeMounts[i]
			break
		}
	}
	if taskSidecarMount == nil {
		t.Fatal("expected task container copied sidecar mount")
	}
	if taskSidecarMount.MountPath != "/agent" {
		t.Fatalf("task sidecar mount path = %q, want %q", taskSidecarMount.MountPath, "/agent")
	}
	if taskSidecarMount.ReadOnly {
		t.Fatal("expected task sidecar mount to remain writable on default path")
	}
}

// executeTaskAndCaptureJob runs params through a KubernetesBackend with no pod_template
// against a fake clientset that completes the Job immediately, and returns the Job the
// backend created.
func executeTaskAndCaptureJob(t *testing.T, params *TaskParams) *batchv1.Job {
	t.Helper()
	return executeTaskWithConfigAndCaptureJob(t, KubernetesBackendConfig{
		WorkerID:  "worker-123",
		Namespace: "agents",
	}, params)
}

// executeTaskWithConfigAndCaptureJob is executeTaskAndCaptureJob for a backend with the
// given config.
func executeTaskWithConfigAndCaptureJob(t *testing.T, config KubernetesBackendConfig, params *TaskParams) *batchv1.Job {
	t.Helper()
	return executeTaskOnBackendAndCaptureJob(t, &KubernetesBackend{config: config}, params)
}

// executeTaskOnBackendAndCaptureJob is executeTaskAndCaptureJob for the given backend,
// whose clientset it replaces with the fake.
func executeTaskOnBackendAndCaptureJob(t *testing.T, backend *KubernetesBackend, params *TaskParams) *batchv1.Job {
	t.Helper()
	fakeClient := fake.NewSimpleClientset()
	jobWatch := watch.NewFake()
	podWatch := watch.NewFake()
	defer jobWatch.Stop()
	defer podWatch.Stop()

	var createdJob *batchv1.Job
	fakeClient.PrependReactor("create", "jobs", func(action k8stesting.Action) (bool, runtime.Object, error) {
		createAction, ok := action.(k8stesting.CreateActionImpl)
		if !ok {
			t.Fatalf("expected create action, got %T", action)
		}
		job, ok := createAction.GetObject().(*batchv1.Job)
		if !ok {
			t.Fatalf("expected Job object, got %T", createAction.GetObject())
		}
		createdJob = job.DeepCopy()
		return false, nil, nil
	})
	fakeClient.PrependWatchReactor("jobs", func(action k8stesting.Action) (bool, watch.Interface, error) {
		go func() {
			time.Sleep(10 * time.Millisecond)
			if createdJob == nil {
				return
			}
			completedJob := createdJob.DeepCopy()
			completedJob.Status.Conditions = []batchv1.JobCondition{
				{Type: batchv1.JobComplete, Status: corev1.ConditionTrue},
			}
			jobWatch.Modify(completedJob)
		}()
		return true, jobWatch, nil
	})
	fakeClient.PrependWatchReactor("pods", func(action k8stesting.Action) (bool, watch.Interface, error) {
		return true, podWatch, nil
	})

	backend.clientset = fakeClient

	result := backend.ExecuteTask(context.Background(), params)
	if result.Error != nil {
		t.Fatalf("unexpected ExecuteTask error: %v", result.Error)
	}
	if createdJob == nil {
		t.Fatal("expected task job to be created")
	}
	return createdJob
}

func mountAt(t *testing.T, container corev1.Container, mountPath string) corev1.VolumeMount {
	t.Helper()
	for _, mount := range container.VolumeMounts {
		if mount.MountPath == mountPath {
			return mount
		}
	}
	t.Fatalf("expected container %s to mount %s, got %+v", container.Name, mountPath, container.VolumeMounts)
	return corev1.VolumeMount{}
}

func initContainerNames(podSpec corev1.PodSpec) []string {
	names := make([]string, 0, len(podSpec.InitContainers))
	for _, container := range podSpec.InitContainers {
		names = append(names, container.Name)
	}
	return names
}

func workspaceVolumeOf(t *testing.T, podSpec corev1.PodSpec) corev1.Volume {
	t.Helper()
	for _, volume := range podSpec.Volumes {
		if volume.Name == workspaceVolumeName() {
			return volume
		}
	}
	t.Fatalf("expected a workspace volume, got %+v", podSpec.Volumes)
	return corev1.Volume{}
}

func workspaceMountOf(t *testing.T, container corev1.Container) corev1.VolumeMount {
	t.Helper()
	for _, mount := range container.VolumeMounts {
		if mount.Name == workspaceVolumeName() {
			return mount
		}
	}
	t.Fatalf("expected container %s to mount the workspace, got %+v", container.Name, container.VolumeMounts)
	return corev1.VolumeMount{}
}

func TestExecuteTaskUsesEmptyDirWorkspaceByDefault(t *testing.T) {
	createdJob := executeTaskAndCaptureJob(t, &TaskParams{
		TaskID:        "task-1",
		DockerImage:   "ubuntu:22.04",
		BaseArgs:      []string{"run"},
		InstanceShape: &types.InstanceShape{Vcpus: 8, MemoryGb: 32},
	})
	podSpec := createdJob.Spec.Template.Spec

	volume := workspaceVolumeOf(t, podSpec)
	if volume.EmptyDir == nil || volume.Ephemeral != nil {
		t.Fatalf("expected an emptyDir workspace, got %+v", volume.VolumeSource)
	}
	if len(podSpec.InitContainers) != 0 {
		t.Fatalf("expected no init containers, got %+v", podSpec.InitContainers)
	}
	mount := workspaceMountOf(t, podSpec.Containers[0])
	if mount.MountPath != defaultWorkspaceMountPath || mount.SubPath != "" {
		t.Fatalf("workspace mount = %+v, want %s with no subPath", mount, defaultWorkspaceMountPath)
	}
}

func TestExecuteTaskMountsTaskVolume(t *testing.T) {
	createdJob := executeTaskWithConfigAndCaptureJob(t, KubernetesBackendConfig{
		WorkerID:     "worker-123",
		Namespace:    "agents",
		SetupCommand: "echo setup",
		TaskVolume: &KubernetesTaskVolumeConfig{
			StorageClass:       "fast",
			BaseSize:           resource.MustParse("32Gi"),
			SizePerComputeUnit: resource.MustParse("8Gi"),
		},
	}, &TaskParams{
		TaskID:        "task-1",
		DockerImage:   "ubuntu:22.04",
		BaseArgs:      []string{"run"},
		InstanceShape: &types.InstanceShape{Vcpus: 8, MemoryGb: 32},
	})
	podSpec := createdJob.Spec.Template.Spec

	volume := workspaceVolumeOf(t, podSpec)
	if volume.EmptyDir != nil || volume.Ephemeral == nil || volume.Ephemeral.VolumeClaimTemplate == nil {
		t.Fatalf("expected a generic ephemeral workspace volume, got %+v", volume.VolumeSource)
	}
	claim := volume.Ephemeral.VolumeClaimTemplate
	if claim.Spec.StorageClassName == nil || *claim.Spec.StorageClassName != "fast" {
		t.Fatalf("storage class = %v, want fast", claim.Spec.StorageClassName)
	}
	if len(claim.Spec.AccessModes) != 1 || claim.Spec.AccessModes[0] != corev1.ReadWriteOnce {
		t.Fatalf("access modes = %v, want [ReadWriteOnce]", claim.Spec.AccessModes)
	}
	// 8 vCPU / 32 GiB is 16 compute units: 32Gi + 16 * 8Gi.
	if got := claim.Spec.Resources.Requests[corev1.ResourceStorage]; got.Cmp(resource.MustParse("160Gi")) != 0 {
		t.Fatalf("storage request = %s, want 160Gi", got.String())
	}
	if claim.Labels[kubernetesTaskHashLabel] != kubernetesLabelHash("task-1") {
		t.Fatalf("expected the claim to carry the task labels, got %v", claim.Labels)
	}

	if len(podSpec.InitContainers) != 2 {
		t.Fatalf("expected prepare-workspace and setup init containers, got %+v", podSpec.InitContainers)
	}
	prepare := podSpec.InitContainers[0]
	if prepare.Name != kubernetesWorkspaceInitContainerName {
		t.Fatalf("first init container = %q, want %q so the workspace exists before setup runs", prepare.Name, kubernetesWorkspaceInitContainerName)
	}
	if prepare.Image != "ubuntu:22.04" {
		t.Fatalf("prepare-workspace image = %q, want the task image", prepare.Image)
	}
	if prepare.SecurityContext == nil || prepare.SecurityContext.RunAsUser == nil || *prepare.SecurityContext.RunAsUser != 0 {
		t.Fatalf("expected prepare-workspace to run as root, got %+v", prepare.SecurityContext)
	}
	prepareMount := workspaceMountOf(t, prepare)
	if prepareMount.MountPath != taskVolumeRootMountPath || prepareMount.SubPath != "" {
		t.Fatalf("prepare-workspace mount = %+v, want the volume root at %s", prepareMount, taskVolumeRootMountPath)
	}
	wantScript := "set -e\nmkdir -p '/oz-task-volume/workspace'\nchmod 0777 '/oz-task-volume/workspace'"
	if got := prepare.Command[len(prepare.Command)-1]; got != wantScript {
		t.Fatalf("prepare-workspace script = %q, want %q", got, wantScript)
	}

	for _, container := range []corev1.Container{podSpec.InitContainers[1], podSpec.Containers[0]} {
		mount := workspaceMountOf(t, container)
		if mount.MountPath != defaultWorkspaceMountPath || mount.SubPath != taskVolumeWorkspaceSubPath {
			t.Fatalf("%s workspace mount = %+v, want %s from subPath %s", container.Name, mount, defaultWorkspaceMountPath, taskVolumeWorkspaceSubPath)
		}
	}
}

func TestExecuteTaskBacksPathsWithTaskVolume(t *testing.T) {
	createdJob := executeTaskWithConfigAndCaptureJob(t, KubernetesBackendConfig{
		WorkerID:     "worker-123",
		Namespace:    "agents",
		SetupCommand: "echo setup",
		TaskVolume: &KubernetesTaskVolumeConfig{
			BaseSize: resource.MustParse("32Gi"),
			Paths:    []string{"/workspace", "/home/agent", "/tmp"},
		},
	}, &TaskParams{
		TaskID:      "task-1",
		DockerImage: "ubuntu:22.04",
		BaseArgs:    []string{"run"},
	})
	podSpec := createdJob.Spec.Template.Spec

	if len(podSpec.Volumes) != 1 {
		t.Fatalf("expected the workspace volume alone to back the additional paths, got %+v", podSpec.Volumes)
	}
	if got := initContainerNames(podSpec); len(got) != 2 || got[0] != kubernetesWorkspaceInitContainerName || got[1] != kubernetesSetupContainerName {
		t.Fatalf("init containers = %v, want prepare-workspace then setup", got)
	}
	script := podSpec.InitContainers[0].Command[2]
	for _, want := range []string{
		"seed '/home/agent' '/oz-task-volume/paths/0'",
		"seed '/tmp' '/oz-task-volume/paths/1'",
	} {
		if !strings.Contains(script, want) {
			t.Fatalf("expected prepare-workspace script to contain %q, got:\n%s", want, script)
		}
	}
	if strings.Contains(script, "seed '/workspace'") {
		t.Fatalf("expected the workspace to start empty rather than be copied from the image, got:\n%s", script)
	}

	for _, container := range []corev1.Container{podSpec.InitContainers[1], podSpec.Containers[0]} {
		if mount := mountAt(t, container, defaultWorkspaceMountPath); mount.SubPath != taskVolumeWorkspaceSubPath {
			t.Fatalf("%s workspace mount = %+v, want subPath %s", container.Name, mount, taskVolumeWorkspaceSubPath)
		}
		for i, additionalPath := range []string{"/home/agent", "/tmp"} {
			mount := mountAt(t, container, additionalPath)
			if mount.Name != workspaceVolumeName() || mount.SubPath != taskVolumePathSubPath(i) || mount.ReadOnly {
				t.Fatalf("%s mount of %s = %+v, want a writable mount of workspace subPath %s", container.Name, additionalPath, mount, taskVolumePathSubPath(i))
			}
		}
	}
}

func TestExecuteTaskCopiesSidecarsOntoTaskVolume(t *testing.T) {
	sidecars := []types.SidecarMount{
		{Image: "registry.internal/agent:1.0", MountPath: "/agent"},
		{Image: "registry.internal/tools:1.0", MountPath: "/tools", ReadWrite: true},
	}
	newBackend := func(useImageVolumes bool) *KubernetesBackend {
		return &KubernetesBackend{
			config: KubernetesBackendConfig{
				WorkerID:     "worker-123",
				Namespace:    "agents",
				SetupCommand: "echo setup",
				TaskVolume:   &KubernetesTaskVolumeConfig{BaseSize: resource.MustParse("32Gi")},
			},
			useImageVolumes: useImageVolumes,
		}
	}
	params := func() *TaskParams {
		return &TaskParams{TaskID: "task-1", DockerImage: "ubuntu:22.04", BaseArgs: []string{"run"}, Sidecars: sidecars}
	}

	t.Run("copied sidecars", func(t *testing.T) {
		podSpec := executeTaskOnBackendAndCaptureJob(t, newBackend(false), params()).Spec.Template.Spec

		if len(podSpec.Volumes) != 1 || podSpec.Volumes[0].Name != workspaceVolumeName() {
			t.Fatalf("expected no per-sidecar volumes beside the workspace volume, got %+v", podSpec.Volumes)
		}
		wantInit := []string{kubernetesWorkspaceInitContainerName, "copy-sidecar-0", "copy-sidecar-1", kubernetesSetupContainerName}
		if got := initContainerNames(podSpec); strings.Join(got, ",") != strings.Join(wantInit, ",") {
			t.Fatalf("init containers = %v, want %v so the sidecar directories exist before they are filled", got, wantInit)
		}
		script := podSpec.InitContainers[0].Command[2]
		for i := range sidecars {
			subPath := taskVolumeSidecarSubPath(i)
			if want := "mkdir -p '/oz-task-volume/" + subPath + "'"; !strings.Contains(script, want) {
				t.Fatalf("expected prepare-workspace script to contain %q, got:\n%s", want, script)
			}
			copyContainer := podSpec.InitContainers[1+i]
			if len(copyContainer.VolumeMounts) != 1 {
				t.Fatalf("expected %s to mount only its target, got %+v", copyContainer.Name, copyContainer.VolumeMounts)
			}
			target := copyContainer.VolumeMounts[0]
			if target.Name != workspaceVolumeName() || target.MountPath != sidecarCopyTargetMountPath || target.SubPath != subPath || target.ReadOnly {
				t.Fatalf("%s target = %+v, want a writable mount of workspace subPath %s at %s", copyContainer.Name, target, subPath, sidecarCopyTargetMountPath)
			}
		}
		for _, container := range []corev1.Container{podSpec.InitContainers[3], podSpec.Containers[0]} {
			for i, sidecar := range sidecars {
				mount := mountAt(t, container, sidecar.MountPath)
				if mount.Name != workspaceVolumeName() || mount.SubPath != taskVolumeSidecarSubPath(i) || mount.ReadOnly == sidecar.ReadWrite {
					t.Fatalf("%s mount of %s = %+v, want workspace subPath %s with readOnly=%t", container.Name, sidecar.MountPath, mount, taskVolumeSidecarSubPath(i), !sidecar.ReadWrite)
				}
			}
		}
	})

	t.Run("image volumes still serve read-only sidecars", func(t *testing.T) {
		podSpec := executeTaskOnBackendAndCaptureJob(t, newBackend(true), params()).Spec.Template.Spec

		wantInit := []string{kubernetesWorkspaceInitContainerName, "copy-sidecar-1", kubernetesSetupContainerName}
		if got := initContainerNames(podSpec); strings.Join(got, ",") != strings.Join(wantInit, ",") {
			t.Fatalf("init containers = %v, want %v", got, wantInit)
		}
		task := podSpec.Containers[0]
		if mount := mountAt(t, task, "/agent"); mount.Name != "sidecar-0-image" || !mount.ReadOnly {
			t.Fatalf("read-only sidecar mount = %+v, want the image volume", mount)
		}
		if mount := mountAt(t, task, "/tools"); mount.Name != workspaceVolumeName() || mount.SubPath != taskVolumeSidecarSubPath(1) || mount.ReadOnly {
			t.Fatalf("writable sidecar mount = %+v, want workspace subPath %s", mount, taskVolumeSidecarSubPath(1))
		}
		if script := podSpec.InitContainers[0].Command[2]; strings.Contains(script, taskVolumeSidecarSubPath(0)) {
			t.Fatalf("expected no directory for the image-volume sidecar, got:\n%s", script)
		}
	})
}

// The script is run for real, because its job is file ownership and modes that a string
// comparison cannot check.
func TestTaskVolumeInitScriptLaysOutVolume(t *testing.T) {
	if err := exec.Command("stat", "-c", "%a", ".").Run(); err != nil {
		t.Skip("needs a stat that accepts -c, as GNU coreutils and BusyBox provide")
	}
	mode := func(path string) os.FileMode {
		t.Helper()
		info, err := os.Stat(path)
		if err != nil {
			t.Fatalf("stat %s: %v", path, err)
		}
		return info.Mode() & (os.ModePerm | os.ModeSticky)
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}

	image := t.TempDir()
	home := filepath.Join(image, "home")
	// Modes are set with chmod, which the umask of the test process does not alter.
	must(os.MkdirAll(filepath.Join(home, ".config"), 0o755))
	must(os.Chmod(filepath.Join(home, ".config"), 0o755))
	must(os.WriteFile(filepath.Join(home, ".profile"), []byte("from the image"), 0o600))
	must(os.Chmod(home, 0o750))
	tmp := filepath.Join(image, "tmp")
	must(os.Mkdir(tmp, 0o755))
	must(os.Chmod(tmp, 0o777|os.ModeSticky))
	absent := filepath.Join(image, "absent")

	volume := t.TempDir()
	script := taskVolumeInitScript(volume, []string{home, tmp, absent}, []string{taskVolumeSidecarSubPath(0)})
	run := func() {
		t.Helper()
		if output, err := exec.Command("/bin/sh", "-c", script).CombinedOutput(); err != nil {
			t.Fatalf("script failed: %v\n%s\nscript:\n%s", err, output, script)
		}
	}
	run()

	seededHome := filepath.Join(volume, taskVolumePathSubPath(0))
	for path, want := range map[string]os.FileMode{
		filepath.Join(volume, taskVolumeWorkspaceSubPath): 0o777,
		seededHome:                                         0o750,
		filepath.Join(seededHome, ".config"):               0o755,
		filepath.Join(seededHome, ".profile"):              0o600,
		filepath.Join(volume, taskVolumePathSubPath(1)):    0o777 | os.ModeSticky,
		filepath.Join(volume, taskVolumePathSubPath(2)):    0o755,
		filepath.Join(volume, taskVolumeSidecarSubPath(0)): 0o755,
	} {
		if got := mode(path); got != want {
			t.Errorf("mode of %s = %v, want %v", path, got, want)
		}
	}
	profile := filepath.Join(seededHome, ".profile")
	if content, err := os.ReadFile(profile); err != nil || string(content) != "from the image" {
		t.Fatalf("seeded .profile = %q, %v; want the image's content", content, err)
	}

	must(os.WriteFile(profile, []byte("written by the task"), 0o600))
	run()
	if content, err := os.ReadFile(profile); err != nil || string(content) != "written by the task" {
		t.Fatalf(".profile after a rerun = %q, %v; want the task's content left alone", content, err)
	}
}

func TestValidateTaskVolumePaths(t *testing.T) {
	for _, tt := range []struct {
		name      string
		paths     []string
		wantError string
	}{
		{name: "the workspace alone", paths: []string{"/workspace"}},
		{name: "workspace, home and tmp", paths: []string{"/workspace", "/home/agent", "/tmp"}},
		{name: "workspace listed last", paths: []string{"/tmp", "/workspace"}},
		{name: "sibling with a shared prefix", paths: []string{"/workspace", "/home/agent", "/home/agent2"}},
		{name: "none", wantError: "must include /workspace"},
		{name: "without the workspace", paths: []string{"/home/agent", "/tmp"}, wantError: "must include /workspace"},
		{name: "relative", paths: []string{"/workspace", "home/agent"}, wantError: "clean absolute path"},
		{name: "empty", paths: []string{"/workspace", ""}, wantError: "clean absolute path"},
		{name: "trailing slash", paths: []string{"/workspace", "/tmp/"}, wantError: "clean absolute path"},
		{name: "dot segments", paths: []string{"/workspace", "/home/../tmp"}, wantError: "clean absolute path"},
		{name: "filesystem root", paths: []string{"/workspace", "/"}, wantError: "filesystem root"},
		{name: "inside the workspace", paths: []string{"/workspace", "/workspace/cache"}, wantError: "overlaps"},
		{name: "the workspace twice", paths: []string{"/workspace", "/workspace"}, wantError: "overlaps"},
		{name: "the volume mount point", paths: []string{"/workspace", "/oz-task-volume"}, wantError: "reserved path /oz-task-volume"},
		{name: "duplicate", paths: []string{"/workspace", "/tmp", "/tmp"}, wantError: "overlaps"},
		{name: "nested", paths: []string{"/workspace", "/home", "/home/agent"}, wantError: "overlaps"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateTaskVolumePaths(tt.paths)
			if tt.wantError == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantError) {
				t.Fatalf("error = %v, want one containing %q", err, tt.wantError)
			}
		})
	}
}

func TestValidateTaskSidecarsRejectsTaskVolumePathOverlap(t *testing.T) {
	additionalPaths := []string{"/home/agent", "/tmp"}
	for _, tt := range []struct {
		mountPath string
		wantError bool
	}{
		{mountPath: "/agent"},
		{mountPath: "/mnt/tools"},
		{mountPath: "/tmp", wantError: true},
		{mountPath: "/tmp/", wantError: true},
		{mountPath: "/home/agent/tools", wantError: true},
		{mountPath: "/home", wantError: true},
	} {
		err := validateTaskSidecars([]types.SidecarMount{{Image: "registry.internal/tools:1.0", MountPath: tt.mountPath}}, additionalPaths)
		if (err != nil) != tt.wantError {
			t.Errorf("validateTaskSidecars(%s) error = %v, wantError %t", tt.mountPath, err, tt.wantError)
		}
	}
}

func TestTaskWorkspaceVolumeSize(t *testing.T) {
	podTemplate := &corev1.PodSpec{
		Containers: []corev1.Container{
			{
				Name: kubernetesTaskContainerName,
				Resources: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("4"),
						corev1.ResourceMemory: resource.MustParse("8Gi"),
					},
				},
			},
		},
	}

	for _, tt := range []struct {
		name        string
		podTemplate *corev1.PodSpec
		perUnit     string
		shape       *types.InstanceShape
		want        string
	}{
		{name: "fixed size ignores the shape", perUnit: "0", shape: &types.InstanceShape{Vcpus: 8, MemoryGb: 32}, want: "32Gi"},
		{name: "no shape and no pod template is the base size", perUnit: "8Gi", want: "32Gi"},
		{name: "shape scales the size", perUnit: "8Gi", shape: &types.InstanceShape{Vcpus: 2, MemoryGb: 4}, want: "48Gi"},
		{name: "pod template resources scale the size without a shape", podTemplate: podTemplate, perUnit: "8Gi", want: "64Gi"},
		{name: "pod template overrides shape", podTemplate: podTemplate, perUnit: "8Gi", shape: &types.InstanceShape{Vcpus: 1, MemoryGb: 2}, want: "64Gi"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			backend := &KubernetesBackend{
				config: KubernetesBackendConfig{
					PodTemplate: tt.podTemplate,
					TaskVolume: &KubernetesTaskVolumeConfig{
						BaseSize:           resource.MustParse("32Gi"),
						SizePerComputeUnit: resource.MustParse(tt.perUnit),
					},
				},
			}
			claim := backend.taskWorkspaceVolume(tt.shape, nil).Ephemeral.VolumeClaimTemplate
			if claim.Spec.StorageClassName != nil {
				t.Fatalf("storage class = %q, want unset so the cluster default applies", *claim.Spec.StorageClassName)
			}
			if got := claim.Spec.Resources.Requests[corev1.ResourceStorage]; got.Cmp(resource.MustParse(tt.want)) != 0 {
				t.Fatalf("storage request = %s, want %s", got.String(), tt.want)
			}
		})
	}
}

func TestComputeUnits(t *testing.T) {
	resources := func(requests, limits corev1.ResourceList) corev1.ResourceRequirements {
		return corev1.ResourceRequirements{Requests: requests, Limits: limits}
	}
	for _, tt := range []struct {
		name      string
		resources corev1.ResourceRequirements
		want      int64
	}{
		{name: "no resources", want: 0},
		{name: "cpu dominates", resources: resources(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("8"), corev1.ResourceMemory: resource.MustParse("8Gi")}, nil), want: 8},
		{name: "memory dominates", resources: resources(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("8"), corev1.ResourceMemory: resource.MustParse("32Gi")}, nil), want: 16},
		{name: "fractions round up", resources: resources(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("500m"), corev1.ResourceMemory: resource.MustParse("3Gi")}, nil), want: 2},
		{name: "limits count when there is no request", resources: resources(nil, corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4")}), want: 4},
		{name: "requests win over limits", resources: resources(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2")}, corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4")}), want: 2},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := computeUnits(tt.resources); got != tt.want {
				t.Fatalf("computeUnits = %d, want %d", got, tt.want)
			}
		})
	}
}

// End-to-end on the worker: params.InstanceShape must flow through ExecuteTask onto the
// created Job's task container as requests and limits (else-branch, no pod_template).
func TestExecuteTaskAppliesInstanceShape(t *testing.T) {
	createdJob := executeTaskAndCaptureJob(t, &TaskParams{
		TaskID:        "task-1",
		DockerImage:   "ubuntu:22.04",
		BaseArgs:      []string{"run"},
		InstanceShape: &types.InstanceShape{Vcpus: 4, MemoryGb: 16},
		Platform:      &types.Platform{OS: "linux", Architecture: "arm64"},
	})

	taskContainer := createdJob.Spec.Template.Spec.Containers[0]
	if got := taskContainer.Resources.Requests[corev1.ResourceCPU]; got.Value() != 4 {
		t.Fatalf("cpu request = %d, want 4", got.Value())
	}
	if got := taskContainer.Resources.Limits[corev1.ResourceCPU]; got.Value() != 4 {
		t.Fatalf("cpu limit = %d, want 4", got.Value())
	}
	if got := taskContainer.Resources.Requests[corev1.ResourceMemory]; got.Value() != int64(16)<<30 {
		t.Fatalf("memory request = %d, want %d", got.Value(), int64(16)<<30)
	}
	if got := taskContainer.Resources.Limits[corev1.ResourceMemory]; got.Value() != int64(16)<<30 {
		t.Fatalf("memory limit = %d, want %d", got.Value(), int64(16)<<30)
	}

	affinity := createdJob.Spec.Template.Spec.Affinity
	if affinity == nil || affinity.NodeAffinity == nil || len(affinity.NodeAffinity.PreferredDuringSchedulingIgnoredDuringExecution) != 1 {
		t.Fatalf("expected one preferred node-affinity term from the platform, got %+v", affinity)
	}
	var archValues []string
	for _, expr := range affinity.NodeAffinity.PreferredDuringSchedulingIgnoredDuringExecution[0].Preference.MatchExpressions {
		if expr.Key == corev1.LabelArchStable {
			archValues = expr.Values
		}
	}
	if len(archValues) != 1 || archValues[0] != "arm64" {
		t.Fatalf("arch preference = %v, want [arm64]", archValues)
	}
}

func TestExecuteTaskAppliesStrictPlatform(t *testing.T) {
	createdJob := executeTaskAndCaptureJob(t, &TaskParams{
		TaskID:      "task-1",
		DockerImage: "ubuntu:22.04",
		BaseArgs:    []string{"run"},
		Platform:    &types.Platform{OS: "linux", Architecture: "arm64", Strict: true},
	})

	affinity := createdJob.Spec.Template.Spec.Affinity
	if affinity == nil || affinity.NodeAffinity == nil {
		t.Fatalf("expected node affinity from the strict platform, got %+v", affinity)
	}
	required := affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution
	if required == nil || len(required.NodeSelectorTerms) != 1 || len(required.NodeSelectorTerms[0].MatchExpressions) != 2 {
		t.Fatalf("expected one required term with os and arch expressions, got %+v", required)
	}
	if len(affinity.NodeAffinity.PreferredDuringSchedulingIgnoredDuringExecution) != 0 {
		t.Fatalf("strict platform must not add a preferred term, got %+v", affinity.NodeAffinity.PreferredDuringSchedulingIgnoredDuringExecution)
	}
}

func TestExecuteTaskPreservesJobOnContextCancellation(t *testing.T) {
	fakeClient := fake.NewSimpleClientset()
	jobWatch := watch.NewFake()
	podWatch := watch.NewFake()
	defer jobWatch.Stop()
	defer podWatch.Stop()

	created := make(chan string, 1)
	fakeClient.PrependReactor("create", "jobs", func(action k8stesting.Action) (bool, runtime.Object, error) {
		createAction, ok := action.(k8stesting.CreateActionImpl)
		if !ok {
			t.Fatalf("expected create action, got %T", action)
		}
		job, ok := createAction.GetObject().(*batchv1.Job)
		if !ok {
			t.Fatalf("expected Job object, got %T", createAction.GetObject())
		}
		created <- job.Name
		return false, nil, nil
	})
	fakeClient.PrependWatchReactor("jobs", func(action k8stesting.Action) (bool, watch.Interface, error) {
		return true, jobWatch, nil
	})
	fakeClient.PrependWatchReactor("pods", func(action k8stesting.Action) (bool, watch.Interface, error) {
		return true, podWatch, nil
	})

	backend := &KubernetesBackend{
		config: KubernetesBackendConfig{
			WorkerID:  "worker-123",
			Namespace: "agents",
		},
		clientset: fakeClient,
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan ExecuteResult, 1)
	go func() {
		result := backend.ExecuteTask(ctx, &TaskParams{
			TaskID:      "task-1",
			DockerImage: "ubuntu:22.04",
			BaseArgs:    []string{"run"},
		})
		done <- result
	}()

	var jobName string
	select {
	case jobName = <-created:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for task Job creation")
	}
	cancel()

	select {
	case result := <-done:
		if result.Outcome != ExecuteOutcomeError || result.Error == nil || !strings.Contains(result.Error.Error(), "context canceled") {
			t.Fatalf("expected context cancellation error, got %+v", result)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for ExecuteTask to return")
	}

	if _, err := fakeClient.BatchV1().Jobs("agents").Get(context.Background(), jobName, metav1.GetOptions{}); err != nil {
		t.Fatalf("expected Job %s to be preserved after context cancellation, got %v", jobName, err)
	}
}

func TestCancelTaskDeletesJob(t *testing.T) {
	newBackendWithJob := func(taskID, executionID string) (*KubernetesBackend, string) {
		backend := &KubernetesBackend{
			config: KubernetesBackendConfig{
				WorkerID:  "worker-123",
				Namespace: "agents",
			},
		}
		jobName := kubernetesTaskJobName(taskID, executionID)
		backend.clientset = fake.NewSimpleClientset(&batchv1.Job{
			ObjectMeta: metav1.ObjectMeta{
				Name:      jobName,
				Namespace: "agents",
				Labels:    backend.baseLabels(taskID, executionID),
			},
		})
		return backend, jobName
	}
	assertJobDeleted := func(t *testing.T, backend *KubernetesBackend, jobName string) {
		t.Helper()
		_, err := backend.clientset.BatchV1().Jobs("agents").Get(context.Background(), jobName, metav1.GetOptions{})
		if !apierrors.IsNotFound(err) {
			t.Fatalf("expected Job %s to be deleted, got err=%v", jobName, err)
		}
	}

	t.Run("deletes the Job named for the execution", func(t *testing.T) {
		backend, jobName := newBackendWithJob("task-1", "execution-1")
		if err := backend.CancelTask(context.Background(), &CancelParams{TaskID: "task-1", ExecutionID: "execution-1"}); err != nil {
			t.Fatalf("CancelTask returned error: %v", err)
		}
		assertJobDeleted(t, backend, jobName)
	})

	t.Run("falls back to the task ID when the execution ID is empty", func(t *testing.T) {
		backend, jobName := newBackendWithJob("task-1", "task-1")
		if err := backend.CancelTask(context.Background(), &CancelParams{TaskID: "task-1"}); err != nil {
			t.Fatalf("CancelTask returned error: %v", err)
		}
		assertJobDeleted(t, backend, jobName)
	})

	t.Run("leaves other executions of the same run alone", func(t *testing.T) {
		backend, retainedJobName := newBackendWithJob("task-1", "execution-2")
		if err := backend.CancelTask(context.Background(), &CancelParams{TaskID: "task-1", ExecutionID: "execution-1"}); err != nil {
			t.Fatalf("CancelTask returned error: %v", err)
		}
		if _, err := backend.clientset.BatchV1().Jobs("agents").Get(context.Background(), retainedJobName, metav1.GetOptions{}); err != nil {
			t.Fatalf("expected Job %s for another execution to be retained, got %v", retainedJobName, err)
		}
	})

	t.Run("tolerates a Job that no longer exists", func(t *testing.T) {
		backend := &KubernetesBackend{
			config:    KubernetesBackendConfig{Namespace: "agents"},
			clientset: fake.NewSimpleClientset(),
		}
		if err := backend.CancelTask(context.Background(), &CancelParams{TaskID: "task-1", ExecutionID: "execution-1"}); err != nil {
			t.Fatalf("expected missing Job to be tolerated, got %v", err)
		}
	})

	t.Run("rejects nil params", func(t *testing.T) {
		backend := &KubernetesBackend{
			config:    KubernetesBackendConfig{Namespace: "agents"},
			clientset: fake.NewSimpleClientset(),
		}
		if err := backend.CancelTask(context.Background(), nil); err == nil {
			t.Fatal("expected error for nil params")
		}
	})
}

// The worker cancels a task by calling CancelTask and then cancelling the ExecuteTask
// context. Together those must remove the Job, even though context cancellation alone
// preserves it (see TestExecuteTaskPreservesJobOnContextCancellation).
func TestCancelTaskDeletesJobWhileExecuteTaskIsWatching(t *testing.T) {
	fakeClient := fake.NewSimpleClientset()
	jobWatch := watch.NewFake()
	podWatch := watch.NewFake()
	defer jobWatch.Stop()
	defer podWatch.Stop()

	created := make(chan string, 1)
	fakeClient.PrependReactor("create", "jobs", func(action k8stesting.Action) (bool, runtime.Object, error) {
		createAction, ok := action.(k8stesting.CreateActionImpl)
		if !ok {
			t.Fatalf("expected create action, got %T", action)
		}
		job, ok := createAction.GetObject().(*batchv1.Job)
		if !ok {
			t.Fatalf("expected Job object, got %T", createAction.GetObject())
		}
		created <- job.Name
		return false, nil, nil
	})
	fakeClient.PrependWatchReactor("jobs", func(action k8stesting.Action) (bool, watch.Interface, error) {
		return true, jobWatch, nil
	})
	fakeClient.PrependWatchReactor("pods", func(action k8stesting.Action) (bool, watch.Interface, error) {
		return true, podWatch, nil
	})

	backend := &KubernetesBackend{
		config: KubernetesBackendConfig{
			WorkerID:  "worker-123",
			Namespace: "agents",
		},
		clientset: fakeClient,
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan ExecuteResult, 1)
	go func() {
		done <- backend.ExecuteTask(ctx, &TaskParams{
			TaskID:      "task-1",
			ExecutionID: "execution-1",
			DockerImage: "ubuntu:22.04",
			BaseArgs:    []string{"run"},
		})
	}()

	var jobName string
	select {
	case jobName = <-created:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for task Job creation")
	}

	if err := backend.CancelTask(context.Background(), &CancelParams{TaskID: "task-1", ExecutionID: "execution-1"}); err != nil {
		t.Fatalf("CancelTask returned error: %v", err)
	}
	cancel()

	select {
	case result := <-done:
		if result.Outcome != ExecuteOutcomeError || result.Error == nil || !strings.Contains(result.Error.Error(), "context canceled") {
			t.Fatalf("expected context cancellation error, got %+v", result)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for ExecuteTask to return")
	}

	if _, err := fakeClient.BatchV1().Jobs("agents").Get(context.Background(), jobName, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("expected Job %s to be deleted after cancellation, got err=%v", jobName, err)
	}
}

func TestKubernetesBackendShutdownPreservesWorkerJobs(t *testing.T) {
	backend := &KubernetesBackend{
		config: KubernetesBackendConfig{
			WorkerID:  "worker-123",
			Namespace: "agents",
		},
	}
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "task-job",
			Namespace: "agents",
			Labels:    backend.baseLabels("task-1", "execution-1"),
		},
	}
	fakeClient := fake.NewSimpleClientset(job)
	backend.clientset = fakeClient

	backend.Shutdown(context.Background())

	jobs, err := fakeClient.BatchV1().Jobs("agents").List(context.Background(), metav1.ListOptions{})
	if err != nil {
		t.Fatalf("failed to list jobs: %v", err)
	}
	if len(jobs.Items) != 1 {
		t.Fatalf("expected worker Job to be preserved, got %d jobs", len(jobs.Items))
	}
}

func TestTaskJobTTLDisabledWhenCleanupDisabled(t *testing.T) {
	backend := &KubernetesBackend{
		config: KubernetesBackendConfig{
			NoCleanup: true,
		},
	}
	if ttl := backend.taskJobTTLSecondsAfterFinished(); ttl != nil {
		t.Fatalf("expected nil ttlSecondsAfterFinished when cleanup is disabled, got %v", *ttl)
	}
}

func TestTaskJobTTLDefaultsToTwentyFourHours(t *testing.T) {
	backend := &KubernetesBackend{}
	ttl := backend.taskJobTTLSecondsAfterFinished()
	if ttl == nil {
		t.Fatal("expected non-nil ttlSecondsAfterFinished by default")
	}
	if *ttl != int32(24*60*60) {
		t.Fatalf("expected default ttlSecondsAfterFinished of 24h (86400), got %d", *ttl)
	}
}

// On success the worker actively deletes the task Job (and its pod) so the
// namespace stays clean.
func TestExecuteTaskDeletesJobOnSuccess(t *testing.T) {
	fakeClient := fake.NewSimpleClientset()
	jobWatch := watch.NewFake()
	podWatch := watch.NewFake()
	defer jobWatch.Stop()
	defer podWatch.Stop()

	var createdJob *batchv1.Job
	fakeClient.PrependReactor("create", "jobs", func(action k8stesting.Action) (bool, runtime.Object, error) {
		createAction, ok := action.(k8stesting.CreateActionImpl)
		if !ok {
			t.Fatalf("expected create action, got %T", action)
		}
		job, ok := createAction.GetObject().(*batchv1.Job)
		if !ok {
			t.Fatalf("expected Job object, got %T", createAction.GetObject())
		}
		createdJob = job.DeepCopy()
		return false, nil, nil
	})
	fakeClient.PrependWatchReactor("jobs", func(action k8stesting.Action) (bool, watch.Interface, error) {
		go func() {
			time.Sleep(10 * time.Millisecond)
			if createdJob == nil {
				return
			}
			completed := createdJob.DeepCopy()
			completed.Status.Conditions = []batchv1.JobCondition{
				{Type: batchv1.JobComplete, Status: corev1.ConditionTrue},
			}
			jobWatch.Modify(completed)
		}()
		return true, jobWatch, nil
	})
	fakeClient.PrependWatchReactor("pods", func(action k8stesting.Action) (bool, watch.Interface, error) {
		return true, podWatch, nil
	})

	backend := &KubernetesBackend{
		config: KubernetesBackendConfig{
			WorkerID:  "worker-123",
			Namespace: "agents",
		},
		clientset: fakeClient,
	}

	if result := backend.ExecuteTask(context.Background(), &TaskParams{
		TaskID:      "task-1",
		DockerImage: "ubuntu:22.04",
		BaseArgs:    []string{"run"},
	}); result.Error != nil {
		t.Fatalf("unexpected ExecuteTask error: %v", result.Error)
	}

	jobs, err := fakeClient.BatchV1().Jobs("agents").List(context.Background(), metav1.ListOptions{})
	if err != nil {
		t.Fatalf("failed to list jobs: %v", err)
	}
	if len(jobs.Items) != 0 {
		t.Fatalf("expected successful task Job to be deleted, got %d", len(jobs.Items))
	}
}

// On failure the worker leaves the task Job (and its pod) in place so it can be
// inspected; the Job's TTLSecondsAfterFinished handles eventual cleanup.
func TestExecuteTaskPreservesJobOnFailure(t *testing.T) {
	fakeClient := fake.NewSimpleClientset()
	jobWatch := watch.NewFake()
	podWatch := watch.NewFake()
	defer jobWatch.Stop()
	defer podWatch.Stop()

	var createdJob *batchv1.Job
	fakeClient.PrependReactor("create", "jobs", func(action k8stesting.Action) (bool, runtime.Object, error) {
		createAction, ok := action.(k8stesting.CreateActionImpl)
		if !ok {
			t.Fatalf("expected create action, got %T", action)
		}
		job, ok := createAction.GetObject().(*batchv1.Job)
		if !ok {
			t.Fatalf("expected Job object, got %T", createAction.GetObject())
		}
		createdJob = job.DeepCopy()
		return false, nil, nil
	})
	fakeClient.PrependWatchReactor("jobs", func(action k8stesting.Action) (bool, watch.Interface, error) {
		go func() {
			time.Sleep(10 * time.Millisecond)
			if createdJob == nil {
				return
			}
			failed := createdJob.DeepCopy()
			failed.Status.Conditions = []batchv1.JobCondition{
				{Type: batchv1.JobFailed, Status: corev1.ConditionTrue, Reason: "BackoffLimitExceeded"},
			}
			jobWatch.Modify(failed)
		}()
		return true, jobWatch, nil
	})
	fakeClient.PrependWatchReactor("pods", func(action k8stesting.Action) (bool, watch.Interface, error) {
		return true, podWatch, nil
	})

	backend := &KubernetesBackend{
		config: KubernetesBackendConfig{
			WorkerID:  "worker-123",
			Namespace: "agents",
		},
		clientset: fakeClient,
	}

	result := backend.ExecuteTask(context.Background(), &TaskParams{
		TaskID:      "task-1",
		DockerImage: "ubuntu:22.04",
		BaseArgs:    []string{"run"},
	})
	if result.Outcome != ExecuteOutcomeError {
		t.Fatal("expected ExecuteTask to return an error for a failed Job")
	}

	jobs, listErr := fakeClient.BatchV1().Jobs("agents").List(context.Background(), metav1.ListOptions{})
	if listErr != nil {
		t.Fatalf("failed to list jobs: %v", listErr)
	}
	if len(jobs.Items) != 1 {
		t.Fatalf("expected failed task Job to be preserved, got %d", len(jobs.Items))
	}
}

func TestRunStartupPreflightCreatesLegacyRootInitJobAndWaitsForPodCreationByDefault(t *testing.T) {
	fakeClient := fake.NewSimpleClientset()
	const preflightImage = "registry.internal/platform/preflight:1.0"
	var createdJob *batchv1.Job
	fakeClient.PrependReactor("create", "jobs", func(action k8stesting.Action) (bool, runtime.Object, error) {
		createAction, ok := action.(k8stesting.CreateActionImpl)
		if !ok {
			t.Fatalf("expected create action, got %T", action)
		}
		job, ok := createAction.GetObject().(*batchv1.Job)
		if !ok {
			t.Fatalf("expected Job object, got %T", createAction.GetObject())
		}
		if len(job.Spec.Template.Spec.InitContainers) != 1 {
			t.Fatalf("expected one legacy init container, got %d", len(job.Spec.Template.Spec.InitContainers))
		}
		if job.Spec.Template.Spec.InitContainers[0].Name != "root-init-preflight" {
			t.Fatalf("init container name = %q, want %q", job.Spec.Template.Spec.InitContainers[0].Name, "root-init-preflight")
		}
		if job.Spec.Template.Spec.InitContainers[0].Image != preflightImage {
			t.Fatalf("init container image = %q, want %q", job.Spec.Template.Spec.InitContainers[0].Image, preflightImage)
		}
		if job.Spec.Template.Spec.InitContainers[0].SecurityContext == nil || job.Spec.Template.Spec.InitContainers[0].SecurityContext.RunAsUser == nil || *job.Spec.Template.Spec.InitContainers[0].SecurityContext.RunAsUser != 0 {
			t.Fatalf("expected root init security context, got %+v", job.Spec.Template.Spec.InitContainers[0].SecurityContext)
		}
		if len(job.Spec.Template.Spec.Volumes) != 0 {
			t.Fatalf("expected no image volumes on legacy path, got %d", len(job.Spec.Template.Spec.Volumes))
		}
		createdJob = job.DeepCopy()
		createdJob.UID = "preflight-job-uid"
		return true, createdJob, nil
	})
	fakeClient.PrependReactor("list", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if createdJob == nil {
			t.Fatal("expected preflight job to be created before listing pods")
		}
		return true, &corev1.PodList{
			Items: []corev1.Pod{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "preflight-pod",
						Namespace: "agents",
						Labels: map[string]string{
							"job-name": createdJob.Name,
						},
					},
				},
			},
		}, nil
	})
	fakeClient.PrependReactor("list", "events", func(action k8stesting.Action) (bool, runtime.Object, error) {
		return true, &corev1.EventList{}, nil
	})

	backend := &KubernetesBackend{
		config: KubernetesBackendConfig{
			WorkerID:       "worker-123",
			Namespace:      "agents",
			PreflightImage: preflightImage,
			PodTemplate: &corev1.PodSpec{
				ServiceAccountName: "oz-agent-worker",
				ImagePullSecrets: []corev1.LocalObjectReference{
					{Name: "registry-creds"},
				},
			},
		},
		clientset: fakeClient,
	}

	if err := backend.runStartupPreflight(context.Background(), false); err != nil {
		t.Fatalf("unexpected preflight error: %v", err)
	}
}

func newImageVolumeModeTestBackend(t *testing.T, preference *bool, imageVolumesSupported bool) (*KubernetesBackend, *[]bool) {
	t.Helper()

	fakeClient := fake.NewSimpleClientset()
	createdModes := make([]bool, 0, 2)
	var currentJob *batchv1.Job
	var currentMode bool

	fakeClient.PrependReactor("create", "jobs", func(action k8stesting.Action) (bool, runtime.Object, error) {
		createAction := action.(k8stesting.CreateActionImpl)
		currentJob = createAction.GetObject().(*batchv1.Job).DeepCopy()
		currentJob.UID = "preflight-job-uid"
		currentMode = false
		for _, volume := range currentJob.Spec.Template.Spec.Volumes {
			if volume.Image != nil {
				currentMode = true
				break
			}
		}
		createdModes = append(createdModes, currentMode)
		return true, currentJob, nil
	})
	fakeClient.PrependReactor("get", "jobs", func(action k8stesting.Action) (bool, runtime.Object, error) {
		job := currentJob.DeepCopy()
		conditionType := batchv1.JobComplete
		if currentMode && !imageVolumesSupported {
			conditionType = batchv1.JobFailed
		}
		job.Status.Conditions = []batchv1.JobCondition{{
			Type:   conditionType,
			Status: corev1.ConditionTrue,
		}}
		return true, job, nil
	})
	fakeClient.PrependReactor("list", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if currentMode {
			return true, &corev1.PodList{}, nil
		}
		return true, &corev1.PodList{Items: []corev1.Pod{{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "preflight-pod",
				Namespace: "agents",
				Labels:    map[string]string{"job-name": currentJob.Name},
			},
		}}}, nil
	})
	fakeClient.PrependReactor("list", "events", func(action k8stesting.Action) (bool, runtime.Object, error) {
		return true, &corev1.EventList{}, nil
	})
	fakeClient.PrependReactor("delete", "jobs", func(action k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, nil
	})

	return &KubernetesBackend{
		config: KubernetesBackendConfig{
			WorkerID:        "worker-123",
			Namespace:       "agents",
			PreflightImage:  "busybox:1.36",
			UseImageVolumes: preference,
		},
		clientset: fakeClient,
	}, &createdModes
}

func TestConfigureImageVolumes(t *testing.T) {
	tests := []struct {
		name                  string
		preference            *bool
		imageVolumesSupported bool
		wantModes             []bool
		wantUseImageVolumes   bool
		wantError             bool
	}{
		{
			name:                  "auto probe success enables image volumes",
			imageVolumesSupported: true,
			wantModes:             []bool{true},
			wantUseImageVolumes:   true,
		},
		{
			name:                  "auto probe failure falls back to legacy preflight",
			imageVolumesSupported: false,
			wantModes:             []bool{true, false},
		},
		{
			name:                  "explicit true fails closed",
			preference:            workerBoolPtr(true),
			imageVolumesSupported: false,
			wantModes:             []bool{true},
			wantError:             true,
		},
		{
			name:                  "explicit false skips image-volume probe",
			preference:            workerBoolPtr(false),
			imageVolumesSupported: true,
			wantModes:             []bool{false},
		},
		{
			name:                  "explicit true preserves strict mode",
			preference:            workerBoolPtr(true),
			imageVolumesSupported: true,
			wantModes:             []bool{true},
			wantUseImageVolumes:   true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			backend, createdModes := newImageVolumeModeTestBackend(t, tt.preference, tt.imageVolumesSupported)
			err := backend.configureImageVolumes(context.Background())
			if (err != nil) != tt.wantError {
				t.Fatalf("configureImageVolumes() error = %v, wantError %t", err, tt.wantError)
			}
			if len(*createdModes) != len(tt.wantModes) {
				t.Fatalf("created preflight modes = %v, want %v", *createdModes, tt.wantModes)
			}
			for i := range tt.wantModes {
				if (*createdModes)[i] != tt.wantModes[i] {
					t.Fatalf("created preflight modes = %v, want %v", *createdModes, tt.wantModes)
				}
			}
			if backend.useImageVolumes != tt.wantUseImageVolumes {
				t.Fatalf("useImageVolumes = %t, want %t", backend.useImageVolumes, tt.wantUseImageVolumes)
			}
		})
	}
}

func TestConfigureImageVolumesFallsBackOnInconclusiveProbe(t *testing.T) {
	backend, createdModes := newImageVolumeModeTestBackend(t, nil, true)
	backend.clientset.(*fake.Clientset).PrependReactor("get", "jobs", func(action k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewTimeoutError("temporary API timeout", 1)
	})

	if err := backend.configureImageVolumes(context.Background()); err != nil {
		t.Fatalf("unexpected startup error after inconclusive image-volume probe: %v", err)
	}
	if backend.useImageVolumes {
		t.Fatal("inconclusive probe should leave image volumes disabled")
	}
	if len(*createdModes) != 2 || !(*createdModes)[0] || (*createdModes)[1] {
		t.Fatalf("expected image-volume probe followed by legacy preflight, got %v", *createdModes)
	}
}

func TestRunStartupPreflightCreatesImageVolumeJobAndWaitsForSuccess(t *testing.T) {
	fakeClient := fake.NewSimpleClientset()
	const preflightImage = "registry.internal/platform/preflight:1.0"
	var createdJob *batchv1.Job
	fakeClient.PrependReactor("create", "jobs", func(action k8stesting.Action) (bool, runtime.Object, error) {
		createAction, ok := action.(k8stesting.CreateActionImpl)
		if !ok {
			t.Fatalf("expected create action, got %T", action)
		}

		job, ok := createAction.GetObject().(*batchv1.Job)
		if !ok {
			t.Fatalf("expected Job object, got %T", createAction.GetObject())
		}
		if got := createAction.GetCreateOptions().DryRun; len(got) != 0 {
			t.Fatalf("expected real create without dry-run options, got %v", got)
		}
		if len(job.Spec.Template.Spec.InitContainers) != 0 {
			t.Fatalf("expected no init containers, got %d", len(job.Spec.Template.Spec.InitContainers))
		}
		if len(job.Spec.Template.Spec.Volumes) != 1 {
			t.Fatalf("expected one preflight image volume, got %d", len(job.Spec.Template.Spec.Volumes))
		}
		if job.Spec.Template.Spec.Volumes[0].Name != startupPreflightImageVolumeName {
			t.Fatalf("volume name = %q, want %q", job.Spec.Template.Spec.Volumes[0].Name, startupPreflightImageVolumeName)
		}
		if job.Spec.Template.Spec.Volumes[0].Image == nil {
			t.Fatalf("expected preflight image volume source, got %+v", job.Spec.Template.Spec.Volumes[0].VolumeSource)
		}
		if job.Spec.Template.Spec.Volumes[0].Image.Reference != preflightImage {
			t.Fatalf("image volume reference = %q, want %q", job.Spec.Template.Spec.Volumes[0].Image.Reference, preflightImage)
		}
		if len(job.Spec.Template.Spec.Containers) != 1 {
			t.Fatalf("expected one main container, got %d", len(job.Spec.Template.Spec.Containers))
		}
		if job.Spec.Template.Spec.Containers[0].Image != preflightImage {
			t.Fatalf("main container image = %q, want %q", job.Spec.Template.Spec.Containers[0].Image, preflightImage)
		}
		if len(job.Spec.Template.Spec.Containers[0].VolumeMounts) != 1 {
			t.Fatalf("expected one main container volume mount, got %d", len(job.Spec.Template.Spec.Containers[0].VolumeMounts))
		}
		if job.Spec.Template.Spec.Containers[0].VolumeMounts[0].Name != startupPreflightImageVolumeName {
			t.Fatalf("volumeMount name = %q, want %q", job.Spec.Template.Spec.Containers[0].VolumeMounts[0].Name, startupPreflightImageVolumeName)
		}
		if job.Spec.Template.Spec.Containers[0].VolumeMounts[0].MountPath != startupPreflightImageMountPath {
			t.Fatalf("volumeMount path = %q, want %q", job.Spec.Template.Spec.Containers[0].VolumeMounts[0].MountPath, startupPreflightImageMountPath)
		}
		if !job.Spec.Template.Spec.Containers[0].VolumeMounts[0].ReadOnly {
			t.Fatal("expected preflight volume mount to be read-only")
		}
		if job.Spec.Template.Spec.ServiceAccountName != "oz-agent-worker" {
			t.Fatalf("serviceAccountName = %q, want %q", job.Spec.Template.Spec.ServiceAccountName, "oz-agent-worker")
		}
		if len(job.Spec.Template.Spec.ImagePullSecrets) != 1 || job.Spec.Template.Spec.ImagePullSecrets[0].Name != "registry-creds" {
			t.Fatalf("imagePullSecrets = %+v, want registry-creds", job.Spec.Template.Spec.ImagePullSecrets)
		}
		createdJob = job.DeepCopy()
		createdJob.UID = "preflight-job-uid"

		return true, createdJob, nil
	})
	fakeClient.PrependReactor("get", "jobs", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if createdJob == nil {
			t.Fatal("expected preflight job to be created before getting job state")
		}
		completedJob := createdJob.DeepCopy()
		completedJob.Status.Conditions = []batchv1.JobCondition{
			{
				Type:   batchv1.JobComplete,
				Status: corev1.ConditionTrue,
			},
		}
		return true, completedJob, nil
	})
	fakeClient.PrependReactor("list", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if createdJob == nil {
			t.Fatal("expected preflight job to be created before listing pods")
		}
		return true, &corev1.PodList{
			Items: []corev1.Pod{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "preflight-pod",
						Namespace: "agents",
						Labels: map[string]string{
							"job-name": createdJob.Name,
						},
					},
					Status: corev1.PodStatus{
						Phase: corev1.PodSucceeded,
					},
				},
			},
		}, nil
	})
	fakeClient.PrependReactor("list", "events", func(action k8stesting.Action) (bool, runtime.Object, error) {
		return true, &corev1.EventList{}, nil
	})

	backend := &KubernetesBackend{
		config: KubernetesBackendConfig{
			WorkerID:       "worker-123",
			Namespace:      "agents",
			PreflightImage: preflightImage,
			PodTemplate: &corev1.PodSpec{
				ServiceAccountName: "oz-agent-worker",
				ImagePullSecrets: []corev1.LocalObjectReference{
					{Name: "registry-creds"},
				},
			},
		},
		clientset: fakeClient,
	}

	if err := backend.runStartupPreflight(context.Background(), true); err != nil {
		t.Fatalf("unexpected preflight error: %v", err)
	}
}

func TestRunStartupPreflightFailsOnFailedMountEvent(t *testing.T) {
	fakeClient := fake.NewSimpleClientset()
	var createdJob *batchv1.Job
	fakeClient.PrependReactor("create", "jobs", func(action k8stesting.Action) (bool, runtime.Object, error) {
		createAction, ok := action.(k8stesting.CreateActionImpl)
		if !ok {
			t.Fatalf("expected create action, got %T", action)
		}
		job, ok := createAction.GetObject().(*batchv1.Job)
		if !ok {
			t.Fatalf("expected Job object, got %T", createAction.GetObject())
		}
		createdJob = job.DeepCopy()
		createdJob.UID = "preflight-job-uid"
		return true, createdJob, nil
	})
	fakeClient.PrependReactor("get", "jobs", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if createdJob == nil {
			t.Fatal("expected preflight job to be created before getting job state")
		}
		return true, createdJob.DeepCopy(), nil
	})
	fakeClient.PrependReactor("list", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if createdJob == nil {
			t.Fatal("expected preflight job to be created before listing pods")
		}
		return true, &corev1.PodList{
			Items: []corev1.Pod{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "preflight-pod",
						Namespace: "agents",
						UID:       "preflight-pod-uid",
						Labels: map[string]string{
							"job-name": createdJob.Name,
						},
					},
					Status: corev1.PodStatus{
						Phase: corev1.PodPending,
					},
				},
			},
		}, nil
	})
	fakeClient.PrependReactor("list", "events", func(action k8stesting.Action) (bool, runtime.Object, error) {
		return true, &corev1.EventList{
			Items: []corev1.Event{
				{
					Reason:  "FailedMount",
					Message: "MountVolume.SetUp failed for volume \"preflight-image\": image volumes are not supported on this node",
				},
			},
		}, nil
	})

	backend := &KubernetesBackend{
		config: KubernetesBackendConfig{
			WorkerID:       "worker-123",
			Namespace:      "agents",
			PreflightImage: "registry.internal/platform/preflight:1.0",
		},
		clientset: fakeClient,
	}

	err := backend.runStartupPreflight(context.Background(), true)
	if err == nil {
		t.Fatal("expected preflight failure")
	}
	if !strings.Contains(err.Error(), "failed to mount a volume") {
		t.Fatalf("expected mount failure detail, got %v", err)
	}
	if !strings.Contains(err.Error(), "startup preflight failed") {
		t.Fatalf("expected wrapped startup preflight error, got %v", err)
	}
}

func TestRunStartupPreflightFailsOnFailedCreateEvent(t *testing.T) {
	fakeClient := fake.NewSimpleClientset()
	fakeClient.PrependReactor("create", "jobs", func(action k8stesting.Action) (bool, runtime.Object, error) {
		createAction, ok := action.(k8stesting.CreateActionImpl)
		if !ok {
			t.Fatalf("expected create action, got %T", action)
		}
		job, ok := createAction.GetObject().(*batchv1.Job)
		if !ok {
			t.Fatalf("expected Job object, got %T", createAction.GetObject())
		}
		job = job.DeepCopy()
		job.UID = "preflight-job-uid"
		return true, job, nil
	})
	fakeClient.PrependReactor("get", "jobs", func(action k8stesting.Action) (bool, runtime.Object, error) {
		job := &batchv1.Job{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "preflight-job",
				Namespace: "agents",
				UID:       "preflight-job-uid",
			},
		}
		return true, job, nil
	})
	fakeClient.PrependReactor("list", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		return true, &corev1.PodList{}, nil
	})
	fakeClient.PrependReactor("list", "events", func(action k8stesting.Action) (bool, runtime.Object, error) {
		return true, &corev1.EventList{
			Items: []corev1.Event{
				{
					Type:    corev1.EventTypeWarning,
					Reason:  "FailedCreate",
					Message: "pods \"oz-preflight-abc\" is forbidden: violates PodSecurity \"restricted:latest\"",
				},
			},
		}, nil
	})

	backend := &KubernetesBackend{
		config: KubernetesBackendConfig{
			WorkerID:       "worker-123",
			Namespace:      "agents",
			PreflightImage: "registry.internal/platform/preflight:1.0",
		},
		clientset: fakeClient,
	}

	err := backend.runStartupPreflight(context.Background(), false)
	if err == nil {
		t.Fatal("expected preflight failure")
	}
	if !strings.Contains(err.Error(), "startup preflight failed") {
		t.Fatalf("expected wrapped startup preflight error, got %v", err)
	}
	if !strings.Contains(err.Error(), "could not create a Pod") {
		t.Fatalf("expected pod creation failure detail, got %v", err)
	}
}
