package worker

import (
	"context"
	"errors"
	"slices"

	"github.com/warpdotdev/oz-agent-worker/internal/metrics"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
)

const kubernetesPreemptedReason = "Preempted"

func (b *KubernetesBackend) jobPreemptionFailure(ctx context.Context, job *batchv1.Job, source kubernetesFailureObservationSource, observation *kubernetesPodObservation) error {
	if observation == nil || job.UID == "" || job.Status.Failed != 1 || !slices.ContainsFunc(job.Status.Conditions, func(c batchv1.JobCondition) bool {
		return c.Type == batchv1.JobFailed && c.Status == corev1.ConditionTrue && c.Reason == "BackoffLimitExceeded"
	}) {
		return nil
	}
	pods, err := b.listPods(ctx, batchv1.ControllerUidLabel+"="+string(job.UID))
	if err != nil {
		return nil
	}
	lastSeen := observation.lastObservedPod(job.UID)
	if lastSeen.multiple {
		return nil
	}
	pod := lastSeen.pod
	present := false
	for i := range pods {
		candidate := &pods[i]
		owner := metav1.GetControllerOf(candidate)
		if candidate.UID == "" || owner == nil || owner.Kind != "Job" || owner.UID != job.UID {
			continue
		}
		if pod != nil && pod.UID != candidate.UID {
			return nil
		}
		pod = candidate
		present = true
	}
	if pod == nil {
		return nil
	}
	scheduler := pod.Spec.SchedulerName
	if scheduler == "" {
		scheduler = corev1.DefaultSchedulerName
	}
	events := b.collectKubernetesFailureEvents(ctx, job, pod)
	if !slices.ContainsFunc(events, func(e corev1.Event) bool {
		return e.Type == corev1.EventTypeNormal && e.Reason == kubernetesPreemptedReason &&
			e.InvolvedObject.Kind == "Pod" && e.InvolvedObject.UID == pod.UID &&
			e.InvolvedObject.Name == pod.Name && e.InvolvedObject.Namespace == pod.Namespace &&
			(e.ReportingController == scheduler || e.Source.Component == scheduler)
	}) {
		return nil
	}

	reason := metrics.TaskFailureReasonPodPreempted
	if ctx.Err() == nil && jobWasSingleFailedAttempt(job) && podWasNeverBound(pod) {
		switch {
		case pod.DeletionTimestamp != nil && (!present || pod.Status.Phase == corev1.PodFailed):
			reason = metrics.TaskFailureReasonPreStartPreempted
		case !present && lastSeen.watchDeletion && b.podAbsentAtDeletion(ctx, pod):
			reason = metrics.TaskFailureReasonPreStartPreempted
		}
	}
	failure := newBackendFailure(metrics.TaskFailurePhaseBackend, reason, errors.New("task pod was preempted by the Kubernetes scheduler"))
	return withJobDisposition(withFailureDetails(failure, buildKubernetesFailureDetails(source, job, pod, nil, events)), jobExecutionStopped)
}

func (b *KubernetesBackend) podAbsentAtDeletion(ctx context.Context, pod *corev1.Pod) bool {
	if pod.ResourceVersion == "" || pod.ResourceVersion == "0" {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, kubernetesAPIRequestTimeout)
	defer cancel()
	// A filtered watch can report a label change as a deletion. Read at the
	// event revision by name so a later deletion cannot hide an intervening bind.
	pods, err := b.clientset.CoreV1().Pods(pod.Namespace).List(ctx, metav1.ListOptions{
		FieldSelector:        fields.OneTermEqualSelector("metadata.name", pod.Name).String(),
		ResourceVersion:      pod.ResourceVersion,
		ResourceVersionMatch: metav1.ResourceVersionMatchExact,
	})
	return err == nil && pods.ResourceVersion == pod.ResourceVersion && len(pods.Items) == 0 && pods.Continue == ""
}

func jobWasSingleFailedAttempt(job *batchv1.Job) bool {
	status := job.Status
	return job.Spec.BackoffLimit != nil && *job.Spec.BackoffLimit == 0 && job.Spec.PodFailurePolicy == nil &&
		job.Spec.Selector != nil && job.Spec.Selector.MatchLabels[batchv1.ControllerUidLabel] == string(job.UID) &&
		(job.Spec.ManagedBy == nil || *job.Spec.ManagedBy == batchv1.JobControllerName) &&
		(job.Spec.Parallelism == nil || *job.Spec.Parallelism == 1) &&
		status.Succeeded == 0 && status.Active == 0 &&
		(status.Terminating == nil || *status.Terminating == 0) &&
		(status.UncountedTerminatedPods == nil ||
			(len(status.UncountedTerminatedPods.Failed) == 0 && len(status.UncountedTerminatedPods.Succeeded) == 0))
}

func podWasNeverBound(pod *corev1.Pod) bool {
	return (pod.Status.Phase == corev1.PodPending || pod.Status.Phase == corev1.PodFailed) &&
		pod.Spec.NodeName == "" && pod.Status.StartTime == nil &&
		len(pod.Status.InitContainerStatuses) == 0 && len(pod.Status.ContainerStatuses) == 0 &&
		len(pod.Status.EphemeralContainerStatuses) == 0 &&
		slices.ContainsFunc(pod.Status.Conditions, func(c corev1.PodCondition) bool {
			return c.Type == corev1.PodScheduled && c.Status == corev1.ConditionFalse
		})
}
