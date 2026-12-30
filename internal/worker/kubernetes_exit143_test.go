package worker

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/warpdotdev/oz-agent-worker/internal/metrics"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
)

func TestKubernetesExit143Diagnosis(t *testing.T) {
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Namespace: "agents", Name: "task-job", UID: "job-1"},
		Status: batchv1.JobStatus{Conditions: []batchv1.JobCondition{{
			Type: batchv1.JobFailed, Status: corev1.ConditionTrue, Reason: "DeadlineExceeded",
		}}},
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: job.Namespace, Name: "task-pod", UID: "pod-1", Labels: map[string]string{kubernetesExecutionHashLabel: kubernetesLabelHash("execution")},
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(job, batchv1.SchemeGroupVersion.WithKind("Job"))},
		},
		Status: corev1.PodStatus{Phase: corev1.PodFailed, ContainerStatuses: []corev1.ContainerStatus{{
			Name:  kubernetesTaskContainerName,
			State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Signal: 15, Reason: "Error"}},
		}}},
	}
	assertFailure := func(t *testing.T, err error, want metrics.TaskFailureReason) {
		t.Helper()
		if _, reason := taskFailureLabels(err); reason != want || failureExitCode(err) != 143 {
			t.Fatalf("failure reason = %q and exit = %d, want %q and 143 (error: %v)", reason, failureExitCode(err), want, err)
		}
	}
	t.Run("Job first", func(t *testing.T) {
		backend := &KubernetesBackend{config: KubernetesBackendConfig{Namespace: job.Namespace}, clientset: fake.NewSimpleClientset(pod)}
		result := backend.handleJobState(t.Context(), job, "task", "execution")
		if result == nil || result.err == nil {
			t.Fatal("expected a terminal Job failure")
		}
		assertFailure(t, result.err, metrics.TaskFailureReasonActiveDeadline)
	})
	for _, tc := range []struct {
		name, podReason, jobReason, containerReason     string
		ownerMismatch, multiple, finishedBeforeDeadline bool
		want                                            metrics.TaskFailureReason
	}{
		{name: "eviction", podReason: "Evicted", want: metrics.TaskFailureReasonEvicted},
		{name: "eviction text and BackoffLimitExceeded are not evidence", jobReason: "BackoffLimitExceeded", want: metrics.TaskFailureReasonContainerExit},
		{name: "task finished before the Job deadline", jobReason: "DeadlineExceeded", finishedBeforeDeadline: true, want: metrics.TaskFailureReasonContainerExit},
		{name: "conflicting evidence", podReason: "Evicted", jobReason: "DeadlineExceeded", finishedBeforeDeadline: true, want: metrics.TaskFailureReasonContainerExit},
		{name: "another Job owns the Pod", ownerMismatch: true, jobReason: "DeadlineExceeded", want: metrics.TaskFailureReasonContainerExit},
		{name: "multiple matching Pods", multiple: true, jobReason: "DeadlineExceeded", want: metrics.TaskFailureReasonContainerExit},
		{name: "OOM takes precedence over eviction", containerReason: "OOMKilled", podReason: "Evicted", want: metrics.TaskFailureReasonContainerOOM},
	} {
		t.Run(tc.name, func(t *testing.T) {
			observed := job.DeepCopy()
			observed.Status.Conditions = nil
			if tc.jobReason != "" {
				observed.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue, Reason: tc.jobReason}}
			}
			observedPod := pod.DeepCopy()
			if tc.finishedBeforeDeadline {
				start := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
				observed.Status.StartTime = new(metav1.NewTime(start))
				observed.Spec.ActiveDeadlineSeconds = new(int64(600))
				observedPod.Status.ContainerStatuses[0].State.Terminated.FinishedAt = metav1.NewTime(start.Add(time.Minute))
			}
			observedPod.Status.Reason, observedPod.Status.Message = tc.podReason, "raw eviction-looking diagnostics"
			if tc.containerReason != "" {
				observedPod.Status.ContainerStatuses[0].State.Terminated.Reason = tc.containerReason
			}
			if tc.ownerMismatch {
				observedPod.OwnerReferences[0].UID = "another-job"
			}
			list := []corev1.Pod{*observedPod}
			if tc.multiple {
				second := pod.DeepCopy()
				second.Name, second.UID = "second", "pod-2"
				list = append(list, *second)
			}
			backend := &KubernetesBackend{config: KubernetesBackendConfig{Namespace: job.Namespace}, clientset: fake.NewSimpleClientset()}
			err := backend.detectPodFailureAt(t.Context(), list, observed, kubernetesFailureSourceSafetyPoll)
			assertFailure(t, err, tc.want)
			if tc.want == metrics.TaskFailureReasonEvicted && strings.Contains(err.Error(), observedPod.Status.Message) {
				t.Fatal("eviction diagnosis exposed raw Pod text")
			}
		})
	}
	t.Run("native sidecar exit does not diagnose the task", func(t *testing.T) {
		observed := pod.DeepCopy()
		observed.Status.Phase = corev1.PodSucceeded
		observed.Spec.InitContainers = []corev1.Container{{Name: "sidecar", RestartPolicy: new(corev1.ContainerRestartPolicyAlways)}}
		observed.Status.InitContainerStatuses = observed.Status.ContainerStatuses
		observed.Status.InitContainerStatuses[0].Name = "sidecar"
		observed.Status.ContainerStatuses = nil
		backend := &KubernetesBackend{clientset: fake.NewSimpleClientset()}
		if err := backend.detectPodFailureAt(t.Context(), []corev1.Pod{*observed}, job, kubernetesFailureSourcePodWatch); err != nil {
			t.Fatalf("normal native sidecar shutdown: %v", err)
		}
	})
	for _, tc := range []struct {
		name               string
		replaced, throttle bool
		want               metrics.TaskFailureReason
	}{
		{name: "Pod first reads the same Job once", want: metrics.TaskFailureReasonActiveDeadline},
		{name: "same name with another Job UID", replaced: true, want: metrics.TaskFailureReasonContainerExit},
		{name: "Retry-After does not cause another GET", throttle: true, want: metrics.TaskFailureReasonContainerExit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var reads atomic.Int32
			response := job.DeepCopy()
			response.APIVersion, response.Kind = "batch/v1", "Job"
			if tc.replaced {
				response.UID = "replaced"
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.Method + " " + r.URL.Path {
				case "GET /apis/batch/v1/namespaces/agents/jobs/task-job":
					reads.Add(1)
					if tc.throttle {
						w.Header().Set("Retry-After", "1")
						w.WriteHeader(http.StatusTooManyRequests)
						return
					}
					_ = json.NewEncoder(w).Encode(response)
				case "GET /api/v1/namespaces/agents/events":
					_ = json.NewEncoder(w).Encode(corev1.EventList{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "EventList"}})
				default:
					t.Errorf("unexpected Kubernetes request: %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer server.Close()
			client, err := kubernetes.NewForConfig(&rest.Config{Host: server.URL})
			if err != nil {
				t.Fatal(err)
			}
			backend := &KubernetesBackend{clientset: client, config: KubernetesBackendConfig{Namespace: job.Namespace}}
			watch := job.DeepCopy()
			watch.Status.Conditions = nil
			failure := backend.detectPodFailureAt(t.Context(), []corev1.Pod{*pod}, watch, kubernetesFailureSourcePodWatch)
			assertFailure(t, failure, tc.want)
			if got := reads.Load(); got != 1 {
				t.Fatalf("Job GET count = %d, want 1", got)
			}
			if tc.want == metrics.TaskFailureReasonActiveDeadline {
				backend.refreshFailureJobDetails(failure, watch, job.UID)
				details := taskFailureDetails(failure).Kubernetes.Job
				if len(details.Conditions) != 1 || details.Conditions[0].Reason != "DeadlineExceeded" {
					t.Fatalf("failure details lost Job evidence: %+v", details)
				}
			}
		})
	}
}
