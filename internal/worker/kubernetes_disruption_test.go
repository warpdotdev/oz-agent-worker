package worker

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/warpdotdev/oz-agent-worker/internal/metrics"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
)

func scaleDownEvent(pod *corev1.Pod) *corev1.Event {
	return &corev1.Event{
		ObjectMeta:          metav1.ObjectMeta{Name: "scale-down", Namespace: pod.Namespace},
		InvolvedObject:      corev1.ObjectReference{Kind: "Pod", Namespace: pod.Namespace, Name: pod.Name, UID: pod.UID},
		Type:                corev1.EventTypeNormal,
		Reason:              "ScaleDown",
		Message:             "deleting pod for node scale down",
		ReportingController: "cluster-autoscaler",
		Source:              corev1.EventSource{Component: "cluster-autoscaler"},
		LastTimestamp:       metav1.Now(),
	}
}

func terminatedTaskStatus(exitCode int32, reason string) []corev1.ContainerStatus {
	return []corev1.ContainerStatus{{
		Name:  kubernetesTaskContainerName,
		State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: exitCode, Reason: reason}},
	}}
}

func disruptionTarget(reason string) corev1.PodCondition {
	return corev1.PodCondition{Type: corev1.DisruptionTarget, Status: corev1.ConditionTrue, Reason: reason}
}

func disruptionTestJobAndPod() (*batchv1.Job, *corev1.Pod) {
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: "task-job", Namespace: "agents", UID: "job-uid"},
		Status: batchv1.JobStatus{Failed: 1, Conditions: []batchv1.JobCondition{
			{Type: batchv1.JobFailed, Status: corev1.ConditionTrue, Reason: "BackoffLimitExceeded"},
		}},
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "task-pod", Namespace: job.Namespace, UID: "pod-uid",
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(job, batchv1.SchemeGroupVersion.WithKind("Job"))},
		},
		Spec:   corev1.PodSpec{NodeName: "node-name"},
		Status: corev1.PodStatus{Phase: corev1.PodFailed, ContainerStatuses: terminatedTaskStatus(143, "Error")},
	}
	return job, pod
}

func newDisruptionTestObservation(t *testing.T, uid k8stypes.UID) *kubernetesPodObservation {
	t.Helper()
	observation := &kubernetesPodObservation{
		subscribers: make(map[k8stypes.UID]map[chan struct{}]struct{}),
		lastSeen:    make(map[k8stypes.UID]podObservation),
	}
	_, unsubscribe := observation.subscribe(uid)
	t.Cleanup(unsubscribe)
	return observation
}

func requireTaskFailure(t *testing.T, err error) *TaskFailure {
	t.Helper()
	var failure *TaskFailure
	if !errors.As(err, &failure) {
		t.Fatalf("got error %v, want *TaskFailure", err)
	}
	return failure
}

func TestExecuteReportsNodeScaleDown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		backend, client := sharedPodTestBackend(t)
		result := executeTaskAsync(ctx, backend, &TaskParams{TaskID: "scaled-down", DockerImage: "ubuntu:22.04"})
		time.Sleep(time.Second)
		synctest.Wait()
		pod := executionTestPod(backend, "scaled-down", false)
		pods := client.CoreV1().Pods(pod.Namespace)
		if _, err := pods.Create(ctx, pod, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
		if _, err := client.CoreV1().Events(pod.Namespace).Create(ctx, scaleDownEvent(pod), metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		pod.Status.Phase = corev1.PodFailed
		pod.Status.ContainerStatuses = terminatedTaskStatus(143, "Error")
		if _, err := pods.UpdateStatus(ctx, pod, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}

		outcome := awaitExecuteTaskResult(t, result)
		failure := requireTaskFailure(t, outcome.Error)
		if failure.metricsReason != metrics.TaskFailureReasonNodeScaleDown || failure.exitCode != 143 {
			t.Fatalf("got reason %q exit %d, want node_scale_down exit 143", failure.metricsReason, failure.exitCode)
		}
		want := "Failed to execute task: task pod was terminated because the cluster autoscaler removed its node"
		if got := userFacingTaskError(outcome.Error); got != want {
			t.Fatalf("message = %q, want %q", got, want)
		}
	})
}

func TestObservedPodDisruption(t *testing.T) {
	for _, tt := range []struct {
		name   string
		change func(*corev1.Pod, *corev1.Event)
		want   metrics.TaskFailureReason
	}{
		{name: "scale down", want: metrics.TaskFailureReasonNodeScaleDown},
		{name: "scale down explains API eviction", change: func(pod *corev1.Pod, _ *corev1.Event) {
			pod.Status.Conditions = []corev1.PodCondition{disruptionTarget("EvictionByEvictionAPI")}
		}, want: metrics.TaskFailureReasonNodeScaleDown},
		{name: "sidecar exit code is ignored", change: func(pod *corev1.Pod, _ *corev1.Event) {
			always := corev1.ContainerRestartPolicyAlways
			pod.Spec.InitContainers = []corev1.Container{{Name: "db", RestartPolicy: &always}}
			pod.Status.InitContainerStatuses = []corev1.ContainerStatus{{
				Name: "db", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1}},
			}}
		}, want: metrics.TaskFailureReasonNodeScaleDown},
		{name: "task exits before sidecar stops", change: func(pod *corev1.Pod, _ *corev1.Event) {
			pod.DeletionTimestamp = new(metav1.Now())
			pod.Status.Phase = corev1.PodRunning
		}, want: metrics.TaskFailureReasonNodeScaleDown},
		{name: "terminating without disruption evidence", change: func(pod *corev1.Pod, event *corev1.Event) {
			event.Reason = "Unrelated"
			pod.DeletionTimestamp = new(metav1.Now())
			pod.Status.Phase = corev1.PodRunning
		}, want: metrics.TaskFailureReasonContainerExit},
		{name: "scale down event on a pod that is not terminating", change: func(pod *corev1.Pod, _ *corev1.Event) {
			pod.Status.Phase = corev1.PodRunning
		}, want: metrics.TaskFailureReasonContainerExit},
		{name: "API eviction", change: func(pod *corev1.Pod, event *corev1.Event) {
			event.Reason = "Unrelated"
			pod.Status.Conditions = []corev1.PodCondition{disruptionTarget("EvictionByEvictionAPI")}
		}, want: metrics.TaskFailureReasonPodDisrupted},
		{name: "taint manager", change: func(pod *corev1.Pod, event *corev1.Event) {
			event.Reason = "Unrelated"
			pod.Status.Conditions = []corev1.PodCondition{disruptionTarget("DeletionByTaintManager")}
		}, want: metrics.TaskFailureReasonPodDisrupted},
		{name: "pod garbage collection", change: func(pod *corev1.Pod, event *corev1.Event) {
			event.Reason = "Unrelated"
			pod.Status.Conditions = []corev1.PodCondition{disruptionTarget("DeletionByPodGC")}
		}, want: metrics.TaskFailureReasonPodDisrupted},
		{name: "scheduler preemption outranks scale down", change: func(pod *corev1.Pod, _ *corev1.Event) {
			pod.Status.Conditions = []corev1.PodCondition{disruptionTarget(corev1.PodReasonPreemptionByScheduler)}
		}, want: metrics.TaskFailureReasonPodPreempted},
		{name: "event for another pod", change: func(_ *corev1.Pod, event *corev1.Event) {
			event.InvolvedObject.UID = "other"
		}, want: metrics.TaskFailureReasonContainerExit},
		{name: "event from another reporter", change: func(_ *corev1.Pod, event *corev1.Event) {
			event.ReportingController = "custom-controller"
		}, want: metrics.TaskFailureReasonContainerExit},
		{name: "kubelet termination", change: func(pod *corev1.Pod, _ *corev1.Event) {
			pod.Status.Conditions = []corev1.PodCondition{disruptionTarget("TerminationByKubelet")}
		}, want: metrics.TaskFailureReasonContainerExit},
		{name: "kubelet eviction", change: func(pod *corev1.Pod, _ *corev1.Event) {
			pod.Status.Reason = "Evicted"
		}, want: metrics.TaskFailureReasonEvicted},
		{name: "OOM kill", change: func(pod *corev1.Pod, _ *corev1.Event) {
			pod.Status.ContainerStatuses = terminatedTaskStatus(137, "OOMKilled")
		}, want: metrics.TaskFailureReasonContainerOOM},
		{name: "ordinary failure", change: func(pod *corev1.Pod, _ *corev1.Event) {
			pod.Status.ContainerStatuses = terminatedTaskStatus(2, "Error")
		}, want: metrics.TaskFailureReasonContainerExit},
	} {
		t.Run(tt.name, func(t *testing.T) {
			job, pod := disruptionTestJobAndPod()
			event := scaleDownEvent(pod)
			if tt.change != nil {
				tt.change(pod, event)
			}
			backend := &KubernetesBackend{
				config:    KubernetesBackendConfig{Namespace: job.Namespace},
				clientset: fake.NewSimpleClientset(pod, event),
			}
			err := backend.detectObservedPodFailure(context.Background(), []corev1.Pod{*pod}, job, kubernetesFailureSourcePodWatch, newDisruptionTestObservation(t, job.UID))
			failure := requireTaskFailure(t, err)
			if failure.metricsReason != tt.want {
				t.Fatalf("reason = %q, want %q", failure.metricsReason, tt.want)
			}
			if tt.want == metrics.TaskFailureReasonEvicted {
				return
			}
			details := taskFailureDetails(err)
			if details == nil || details.Kubernetes.Container == nil || details.Kubernetes.Container.Name != kubernetesTaskContainerName {
				t.Fatalf("missing task container details: %+v", details)
			}
			if failure.exitCode != terminatedExitCode(pod.Status.ContainerStatuses[0].State.Terminated) {
				t.Fatalf("exit code = %d, want the task container's", failure.exitCode)
			}
		})
	}
}

func TestTerminatingPodIsNotFailedBeforeItsTaskExits(t *testing.T) {
	job, pod := disruptionTestJobAndPod()
	job.Status = batchv1.JobStatus{Active: 1}
	pod.DeletionTimestamp = new(metav1.Now())
	pod.Status = corev1.PodStatus{Phase: corev1.PodRunning, ContainerStatuses: []corev1.ContainerStatus{{
		Name: kubernetesTaskContainerName, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
	}}}
	backend := &KubernetesBackend{
		config:    KubernetesBackendConfig{Namespace: job.Namespace},
		clientset: fake.NewSimpleClientset(pod, scaleDownEvent(pod)),
	}
	if err := backend.detectObservedPodFailure(context.Background(), []corev1.Pod{*pod}, job, kubernetesFailureSourcePodWatch, newDisruptionTestObservation(t, job.UID)); err != nil {
		t.Fatalf("got failure %v while the task can still finish", err)
	}
}

func TestFailedJobAfterScaledDownPodIsGone(t *testing.T) {
	for _, tt := range []struct {
		name       string
		podPresent bool
		withEvent  bool
		want       metrics.TaskFailureReason
	}{
		{name: "pod removed", withEvent: true, want: metrics.TaskFailureReasonNodeScaleDown},
		{name: "pod still running", podPresent: true, withEvent: true, want: metrics.TaskFailureReasonJobFailed},
		{name: "unknown cause keeps last observed pod", want: metrics.TaskFailureReasonJobFailed},
	} {
		t.Run(tt.name, func(t *testing.T) {
			job, pod := disruptionTestJobAndPod()
			pod.Labels = map[string]string{batchv1.ControllerUidLabel: string(job.UID)}
			pod.Status = corev1.PodStatus{Phase: corev1.PodRunning}
			client := fake.NewSimpleClientset()
			if tt.podPresent {
				if err := client.Tracker().Add(pod); err != nil {
					t.Fatal(err)
				}
			}
			if tt.withEvent {
				if err := client.Tracker().Add(scaleDownEvent(pod)); err != nil {
					t.Fatal(err)
				}
			}
			backend := &KubernetesBackend{config: KubernetesBackendConfig{Namespace: job.Namespace}, clientset: client}
			observation := newDisruptionTestObservation(t, job.UID)
			observation.notify(pod)

			result := backend.handleJobStateAt(context.Background(), job, "run-id", "unused=true", kubernetesFailureSourceJobWatch, observation)
			if result == nil {
				t.Fatal("terminal Job should fail")
			}
			if failure := requireTaskFailure(t, result.err); failure.metricsReason != tt.want {
				t.Fatalf("reason = %q, want %q", failure.metricsReason, tt.want)
			}
			details := taskFailureDetails(result.err)
			if details == nil || details.Kubernetes.Pod == nil || details.Kubernetes.Pod.UID != string(pod.UID) {
				t.Fatalf("missing last observed pod: %+v", details)
			}
		})
	}
}

func TestDisruptionEventsSurviveEventLimit(t *testing.T) {
	_, pod := disruptionTestJobAndPod()
	cause := scaleDownEvent(pod)
	cause.LastTimestamp = metav1.NewTime(time.Now().Add(-time.Hour))
	events := []corev1.Event{*cause}
	for range maxKubernetesFailureEvents + 1 {
		events = append(events, corev1.Event{Type: corev1.EventTypeWarning, Reason: "Unhealthy", LastTimestamp: metav1.Now()})
	}

	details, truncated := projectKubernetesEvents(events)
	if !truncated || len(details) != maxKubernetesFailureEvents || details[0].Reason != "ScaleDown" {
		t.Fatalf("truncated=%t events=%+v, want ScaleDown retained first", truncated, details)
	}
	encoded, err := json.Marshal(details)
	if err != nil {
		t.Fatal(err)
	}
	for _, private := range []string{cause.Message, cause.ReportingController} {
		if strings.Contains(string(encoded), private) {
			t.Fatalf("serialized events contain %q: %s", private, encoded)
		}
	}
}

func TestCausedByWorkerShutdown(t *testing.T) {
	for _, tt := range []struct {
		reason   metrics.TaskFailureReason
		exitCode int
		want     bool
	}{
		{reason: metrics.TaskFailureReasonTaskCancelled, want: true},
		{reason: metrics.TaskFailureReasonContainerExit, exitCode: 143, want: true},
		{reason: metrics.TaskFailureReasonContainerExit, exitCode: 2},
		{reason: metrics.TaskFailureReasonNodeScaleDown, exitCode: 143},
		{reason: metrics.TaskFailureReasonPodDisrupted, exitCode: 143},
		{reason: metrics.TaskFailureReasonPodPreempted, exitCode: 143},
	} {
		if got := causedByWorkerShutdown(tt.reason, tt.exitCode); got != tt.want {
			t.Errorf("causedByWorkerShutdown(%q, %d) = %t, want %t", tt.reason, tt.exitCode, got, tt.want)
		}
	}
}
