package worker

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/warpdotdev/oz-agent-worker/internal/metrics"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
)

func TestFailedJobAfterPodDeletion(t *testing.T) {
	for _, tt := range []struct {
		name              string
		change            func(*corev1.Pod, *corev1.Event)
		staleDeletion     bool
		visibleAtDeletion bool
		want              metrics.TaskFailureReason
	}{
		{name: "confirmed before binding", want: metrics.TaskFailureReasonPreStartPreempted},
		{name: "filter removal before actual deletion", visibleAtDeletion: true, want: metrics.TaskFailureReasonPodPreempted},
		{name: "event for another pod", change: func(_ *corev1.Pod, event *corev1.Event) {
			event.InvolvedObject.UID = "other"
		}, want: metrics.TaskFailureReasonJobFailed},
		{name: "setup ran", change: func(pod *corev1.Pod, _ *corev1.Event) {
			pod.Spec.NodeName = "node-name"
			pod.Status.InitContainerStatuses = []corev1.ContainerStatus{
				{Name: "setup", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{}}},
			}
		}, want: metrics.TaskFailureReasonPodPreempted},
		{name: "relisted deletion has no binding fence", staleDeletion: true, want: metrics.TaskFailureReasonPodPreempted},
	} {
		t.Run(tt.name, func(t *testing.T) {
			job := &batchv1.Job{
				ObjectMeta: metav1.ObjectMeta{Name: "task-job", Namespace: "agents", UID: "job-uid"},
				Spec: batchv1.JobSpec{
					BackoffLimit: new(int32),
					Selector:     &metav1.LabelSelector{MatchLabels: map[string]string{batchv1.ControllerUidLabel: "job-uid"}},
				},
				Status: batchv1.JobStatus{Failed: 1, Conditions: []batchv1.JobCondition{
					{Type: batchv1.JobFailed, Status: corev1.ConditionTrue, Reason: "BackoffLimitExceeded"},
				}},
			}
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "task-pod", Namespace: job.Namespace, UID: "pod-uid", ResourceVersion: "123",
					OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(job, batchv1.SchemeGroupVersion.WithKind("Job"))},
				},
				Status: corev1.PodStatus{Phase: corev1.PodPending, Conditions: []corev1.PodCondition{
					{Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Reason: corev1.PodReasonUnschedulable},
				}},
			}
			event := &corev1.Event{
				ObjectMeta:     metav1.ObjectMeta{Name: "preempted-event", Namespace: job.Namespace},
				InvolvedObject: corev1.ObjectReference{Kind: "Pod", Namespace: pod.Namespace, Name: pod.Name, UID: pod.UID},
				Source:         corev1.EventSource{Component: corev1.DefaultSchedulerName},
				Type:           corev1.EventTypeNormal, Reason: "Preempted", Message: "scheduler private data",
			}
			if tt.change != nil {
				tt.change(pod, event)
			}
			client := fake.NewSimpleClientset(event)
			client.PrependReactor("list", "pods", func(action clienttesting.Action) (bool, runtime.Object, error) {
				opts := action.(clienttesting.ListActionImpl).GetListOptions()
				if opts.ResourceVersion != pod.ResourceVersion || opts.ResourceVersionMatch != metav1.ResourceVersionMatchExact ||
					opts.FieldSelector != "metadata.name="+pod.Name || opts.LabelSelector != "" {
					return false, nil, nil
				}
				snapshot := &corev1.PodList{ListMeta: metav1.ListMeta{ResourceVersion: pod.ResourceVersion}}
				if tt.visibleAtDeletion {
					snapshot.Items = append(snapshot.Items, *pod)
				}
				return true, snapshot, nil
			})
			b := &KubernetesBackend{
				config:    KubernetesBackendConfig{Namespace: job.Namespace},
				clientset: client,
			}
			observation := &kubernetesPodObservation{
				subscribers: make(map[k8stypes.UID]map[chan struct{}]struct{}),
				lastSeen:    make(map[k8stypes.UID]podObservation),
			}
			_, unsubscribe := observation.subscribe(job.UID)
			defer unsubscribe()
			if tt.staleDeletion {
				observation.recordDeletion(cache.DeletedFinalStateUnknown{Obj: pod})
			} else {
				observation.recordDeletion(pod)
			}
			result := b.handleJobStateAt(context.Background(), job, "run-id", "unused", kubernetesFailureSourceJobWatch, observation)
			if result == nil || result.err == nil {
				t.Fatal("terminal Job should fail")
			}
			var failure *TaskFailure
			if !errors.As(result.err, &failure) || failure.metricsReason != tt.want {
				t.Fatalf("got failure %+v, want reason %q", failure, tt.want)
			}
			if tt.want == metrics.TaskFailureReasonJobFailed {
				return
			}
			details := taskFailureDetails(result.err)
			if details == nil || details.Kubernetes.Pod == nil || details.Kubernetes.Pod.UID != string(pod.UID) {
				t.Fatalf("missing exact deleted pod: %+v", details)
			}
			wire, err := json.Marshal(details)
			if err != nil || !strings.Contains(string(wire), "Preempted") || strings.Contains(string(wire), event.Message) {
				t.Fatalf("expected projected reason without raw event data: %s (%v)", wire, err)
			}
		})
	}
}
