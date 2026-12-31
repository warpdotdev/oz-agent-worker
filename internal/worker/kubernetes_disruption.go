package worker

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/warpdotdev/oz-agent-worker/internal/metrics"
	"github.com/warpdotdev/oz-agent-worker/internal/types"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
)

const (
	kubernetesPreemptedReason            = "Preempted"
	kubernetesScaleDownReason            = "ScaleDown"
	kubernetesTaintManagerEvictionReason = "TaintManagerEviction"
	kubernetesEvictedReason              = "Evicted"

	gkeOptimizeUtilizationScheduler = "gke.io/optimize-utilization-scheduler"
	clusterAutoscalerComponent      = "cluster-autoscaler"

	// DisruptionTarget condition reasons that k8s.io/api does not export.
	podReasonEvictionByEvictionAPI  = "EvictionByEvictionAPI"
	podReasonDeletionByTaintManager = "DeletionByTaintManager"
	podReasonDeletionByPodGC        = "DeletionByPodGC"
)

// podDisruption is an externally initiated Pod termination.
type podDisruption struct {
	reason  metrics.TaskFailureReason
	message string
	// explainsFailedPod reports whether the evidence accounts for a failed Pod
	// that has no deletion timestamp.
	explainsFailedPod bool
}

func (b *KubernetesBackend) detectObservedPodFailure(ctx context.Context, pods []corev1.Pod, job *batchv1.Job, source kubernetesFailureObservationSource, observation *kubernetesPodObservation) error {
	if len(pods) == 1 && podExecutionFailed(&pods[0]) && !observation.lastObservedPod(job.UID).multiple {
		if failure := b.podDisruptionFailure(ctx, job, &pods[0], source, true, false, false); failure != nil {
			return failure
		}
	}
	return b.detectPodFailureAt(ctx, pods, job, source)
}

// podExecutionFailed reports whether the Pod can no longer succeed. A terminating
// Pod stays in the Running phase after its task exits until every sidecar stops.
func podExecutionFailed(pod *corev1.Pod) bool {
	if pod.Status.Phase == corev1.PodFailed {
		return true
	}
	container, _ := failedPodContainer(pod)
	return pod.DeletionTimestamp != nil && container != nil
}

func (b *KubernetesBackend) jobDisruptionFailure(ctx context.Context, job *batchv1.Job, source kubernetesFailureObservationSource, observation *kubernetesPodObservation) error {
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
	return b.podDisruptionFailure(ctx, job, pod, source, present, lastSeen.watchDeletion, jobWasSingleFailedAttempt(job))
}

func (b *KubernetesBackend) podDisruptionFailure(ctx context.Context, job *batchv1.Job, pod *corev1.Pod, source kubernetesFailureObservationSource, present, watchDeletion, allowRetry bool) error {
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
	if !podExitsAllowDisruption(pod) {
		return nil
	}

	events := b.collectKubernetesFailureEvents(ctx, job, pod)
	disruption, found := classifyPodDisruption(pod, events)
	if !found {
		return nil
	}

	// Events can be recorded for a Pod that is never actually removed. Unless the
	// Pod is terminating or its failure is explained, require that it is gone.
	deleting := pod.DeletionTimestamp != nil
	failedByDisruption := disruption.explainsFailedPod && pod.Status.Phase == corev1.PodFailed
	if !deleting && !failedByDisruption {
		if present || !podAbsentAtRevision(ctx, b, pod, "") {
			return nil
		}
	}

	reason := disruption.reason
	if reason == metrics.TaskFailureReasonPodPreempted && ctx.Err() == nil && allowRetry && podWasNeverBound(pod) {
		switch {
		case deleting && (!present || pod.Status.Phase == corev1.PodFailed):
			reason = metrics.TaskFailureReasonPreStartPreempted
		case !present && watchDeletion && pod.ResourceVersion != "" && pod.ResourceVersion != "0" &&
			podAbsentAtRevision(ctx, b, pod, pod.ResourceVersion):
			reason = metrics.TaskFailureReasonPreStartPreempted
		}
	}
	container, exitCode := failedPodContainer(pod)
	failure := newBackendFailureWithExitCode(metrics.TaskFailurePhaseBackend, reason, errors.New(disruption.message), exitCode)
	disposition := jobTerminationRequired
	if jobFailed(job) {
		disposition = jobExecutionStopped
	}
	return withJobDisposition(withFailureDetails(failure, buildKubernetesFailureDetails(source, job, pod, container, events)), disposition)
}

// classifyPodDisruption returns the most specific disruption supported by the
// Pod's DisruptionTarget condition and Events.
func classifyPodDisruption(pod *corev1.Pod, events []corev1.Event) (podDisruption, bool) {
	conditionReason := ""
	for _, condition := range pod.Status.Conditions {
		if condition.Type == corev1.DisruptionTarget && condition.Status == corev1.ConditionTrue {
			conditionReason = condition.Reason
			if conditionReason == "" {
				return podDisruption{}, false
			}
		}
	}

	preempted := podDisruption{
		reason:            metrics.TaskFailureReasonPodPreempted,
		message:           "task pod was preempted by the Kubernetes scheduler",
		explainsFailedPod: conditionReason == corev1.PodReasonPreemptionByScheduler,
	}
	scaledDown := podDisruption{
		reason:            metrics.TaskFailureReasonNodeScaleDown,
		message:           "task pod was terminated because the cluster autoscaler removed its node",
		explainsFailedPod: true,
	}
	hasEvent := func(matches func(corev1.Event, *corev1.Pod) bool) bool {
		return slices.ContainsFunc(events, func(event corev1.Event) bool { return matches(event, pod) })
	}

	switch conditionReason {
	case corev1.PodReasonPreemptionByScheduler:
		return preempted, true
	case podReasonEvictionByEvictionAPI, podReasonDeletionByTaintManager, podReasonDeletionByPodGC:
		if hasEvent(autoscalerRemovedPod) {
			return scaledDown, true
		}
		return podDisruption{
			reason:            metrics.TaskFailureReasonPodDisrupted,
			message:           "task pod was removed by a Kubernetes disruption (" + conditionReason + ")",
			explainsFailedPod: true,
		}, true
	case "":
		if hasEvent(schedulerPreemptedVictim) {
			return preempted, true
		}
		if hasEvent(autoscalerRemovedPod) {
			return scaledDown, true
		}
	}
	return podDisruption{}, false
}

// podExitsAllowDisruption reports whether every container exit is consistent
// with an external termination rather than a failure of the container itself.
func podExitsAllowDisruption(pod *corev1.Pod) bool {
	sidecars := restartableInitContainerNames(pod)
	for _, statuses := range [][]corev1.ContainerStatus{pod.Status.InitContainerStatuses, pod.Status.ContainerStatuses} {
		for _, status := range statuses {
			ended := status.State.Terminated
			if ended == nil || sidecars[status.Name] {
				continue
			}
			if ended.Reason == "OOMKilled" {
				return false
			}
			switch terminatedExitCode(ended) {
			case 0, sigkillExitCode, sigtermExitCode:
			default:
				return false
			}
		}
	}
	return true
}

// failedPodContainer returns details and the normalized exit code for the
// container whose exit failed the Pod, preferring the task container.
func failedPodContainer(pod *corev1.Pod) (*types.KubernetesContainerFailureDetails, int) {
	var details *types.KubernetesContainerFailureDetails
	exitCode := 0
	for _, status := range pod.Status.ContainerStatuses {
		ended := status.State.Terminated
		if ended == nil || terminatedExitCode(ended) == 0 {
			continue
		}
		if details == nil || status.Name == kubernetesTaskContainerName {
			details = terminatedContainerFailureDetails("regular", status.Name, ended)
			exitCode = terminatedExitCode(ended)
		}
	}
	if details != nil {
		return details, exitCode
	}
	sidecars := restartableInitContainerNames(pod)
	for _, status := range pod.Status.InitContainerStatuses {
		ended := status.State.Terminated
		if ended != nil && terminatedExitCode(ended) != 0 && !sidecars[status.Name] {
			return terminatedContainerFailureDetails("init", status.Name, ended), terminatedExitCode(ended)
		}
	}
	return nil, 0
}

func schedulerPreemptedVictim(event corev1.Event, pod *corev1.Pod) bool {
	if event.Type != corev1.EventTypeNormal || event.Reason != kubernetesPreemptedReason || !eventReferencesPod(event, pod) ||
		(event.Action != "" && event.Action != "Preempting") ||
		strings.HasSuffix(event.Message, " (in kube-scheduler memory).") {
		return false
	}
	scheduler := pod.Spec.SchedulerName
	if scheduler == "" {
		scheduler = corev1.DefaultSchedulerName
	}
	reporter := eventReporter(event)
	return reporter == scheduler || (scheduler == gkeOptimizeUtilizationScheduler && reporter == corev1.DefaultSchedulerName)
}

func autoscalerRemovedPod(event corev1.Event, pod *corev1.Pod) bool {
	return event.Type == corev1.EventTypeNormal && event.Reason == kubernetesScaleDownReason &&
		eventReferencesPod(event, pod) && eventReporter(event) == clusterAutoscalerComponent
}

func eventReferencesPod(event corev1.Event, pod *corev1.Pod) bool {
	ref := event.InvolvedObject
	return ref.Kind == "Pod" && ref.UID == pod.UID && ref.Name == pod.Name && ref.Namespace == pod.Namespace
}

func eventReporter(event corev1.Event) string {
	if event.ReportingController != "" {
		return event.ReportingController
	}
	return event.Source.Component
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
