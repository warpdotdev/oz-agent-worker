package worker

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/warpdotdev/oz-agent-worker/internal/metrics"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
)

const (
	kubernetesPreemptedReason       = "Preempted"
	gkeOptimizeUtilizationScheduler = "gke.io/optimize-utilization-scheduler"
)

func (b *KubernetesBackend) detectObservedPodFailure(ctx context.Context, pods []corev1.Pod, job *batchv1.Job, source kubernetesFailureObservationSource, observation *kubernetesPodObservation) error {
	if len(pods) == 1 && pods[0].Status.Phase == corev1.PodFailed && !observation.lastObservedPod(job.UID).multiple {
		if failure := b.podPreemptionFailure(ctx, job, &pods[0], source, true, false, false); failure != nil {
			return failure
		}
	}
	return b.detectPodFailureAt(ctx, pods, job, source)
}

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
	return b.podPreemptionFailure(ctx, job, pod, source, present, lastSeen.watchDeletion, jobWasSingleFailedAttempt(job))
}

func (b *KubernetesBackend) podPreemptionFailure(ctx context.Context, job *batchv1.Job, pod *corev1.Pod, source kubernetesFailureObservationSource, present, watchDeletion, allowRetry bool) error {
	if pod == nil || pod.UID == "" || job.UID == "" || pod.Namespace != job.Namespace || pod.Status.Phase == corev1.PodSucceeded {
		return nil
	}
	owner := metav1.GetControllerOf(pod)
	if owner == nil || owner.Kind != "Job" || owner.UID != job.UID || owner.Name != job.Name {
		return nil
	}
	if pod.Status.Reason != "" && pod.Status.Reason != kubernetesPreemptedReason {
		return nil
	}

	disrupted := false
	for _, condition := range pod.Status.Conditions {
		if condition.Type == corev1.DisruptionTarget && condition.Status == corev1.ConditionTrue {
			if condition.Reason != corev1.PodReasonPreemptionByScheduler {
				return nil
			}
			disrupted = true
		}
	}
	for _, statuses := range [][]corev1.ContainerStatus{pod.Status.InitContainerStatuses, pod.Status.ContainerStatuses} {
		for _, status := range statuses {
			if ended := status.State.Terminated; ended != nil && (ended.Reason == "OOMKilled" ||
				(ended.ExitCode != 0 && ended.ExitCode != 137 && ended.ExitCode != 143)) {
				return nil
			}
		}
	}

	events := b.collectKubernetesFailureEvents(ctx, job, pod)
	matchedEvent := slices.ContainsFunc(events, func(event corev1.Event) bool { return schedulerPreemptedVictim(event, pod) })
	if !disrupted && !matchedEvent {
		return nil
	}

	// The scheduler can also preempt a victim in memory without deleting it.
	// A victim Event alone cannot explain failure while the Pod still exists.
	deleting := pod.DeletionTimestamp != nil
	failedByDisruption := disrupted && pod.Status.Phase == corev1.PodFailed
	if !deleting && !failedByDisruption {
		if present || !podAbsentAtRevision(ctx, b, pod, "") {
			return nil
		}
	}

	reason := metrics.TaskFailureReasonPodPreempted
	if ctx.Err() == nil && allowRetry && podWasNeverBound(pod) {
		switch {
		case deleting && (!present || pod.Status.Phase == corev1.PodFailed):
			reason = metrics.TaskFailureReasonPreStartPreempted
		case !present && watchDeletion && pod.ResourceVersion != "" && pod.ResourceVersion != "0" &&
			podAbsentAtRevision(ctx, b, pod, pod.ResourceVersion):
			reason = metrics.TaskFailureReasonPreStartPreempted
		}
	}
	failure := newBackendFailure(metrics.TaskFailurePhaseBackend, reason, errors.New("task pod was preempted by the Kubernetes scheduler"))
	disposition := jobTerminationRequired
	if jobFailed(job) {
		disposition = jobExecutionStopped
	}
	return withJobDisposition(withFailureDetails(failure, buildKubernetesFailureDetails(source, job, pod, nil, events)), disposition)
}

func schedulerPreemptedVictim(event corev1.Event, pod *corev1.Pod) bool {
	ref := event.InvolvedObject
	if event.Type != corev1.EventTypeNormal || event.Reason != kubernetesPreemptedReason ||
		ref.Kind != "Pod" || ref.UID != pod.UID || ref.Name != pod.Name || ref.Namespace != pod.Namespace ||
		(event.Action != "" && event.Action != "Preempting") ||
		strings.HasSuffix(event.Message, " (in kube-scheduler memory).") {
		return false
	}
	scheduler := pod.Spec.SchedulerName
	if scheduler == "" {
		scheduler = corev1.DefaultSchedulerName
	}
	reporter := event.ReportingController
	if reporter == "" {
		reporter = event.Source.Component
	}
	return reporter == scheduler || (scheduler == gkeOptimizeUtilizationScheduler && reporter == corev1.DefaultSchedulerName)
}

func podAbsentAtRevision(ctx context.Context, b *KubernetesBackend, pod *corev1.Pod, revision string) bool {
	ctx, cancel := context.WithTimeout(ctx, kubernetesAPIRequestTimeout)
	defer cancel()
	opts := metav1.ListOptions{FieldSelector: fields.OneTermEqualSelector("metadata.name", pod.Name).String()}
	if revision != "" {
		// A filtered watch can report a label change as a deletion. A later
		// deletion cannot prove the Pod was absent at the event revision.
		opts.ResourceVersion = revision
		opts.ResourceVersionMatch = metav1.ResourceVersionMatchExact
	}
	pods, err := b.clientset.CoreV1().Pods(pod.Namespace).List(ctx, opts)
	return err == nil && (revision == "" || pods.ResourceVersion == revision) && len(pods.Items) == 0 && pods.Continue == ""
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
