package worker

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/warpdotdev/oz-agent-worker/internal/metrics"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const exit143JobReadTimeout = 2 * time.Second

func singleJobPod(pods []corev1.Pod, job *batchv1.Job) *corev1.Pod {
	if job == nil || job.UID == "" || job.Name == "" || job.Namespace == "" {
		return nil
	}
	var match *corev1.Pod
	for i := range pods {
		pod := &pods[i]
		owner := metav1.GetControllerOfNoCopy(pod)
		if pod.UID == "" || pod.Namespace != job.Namespace || owner == nil || owner.Kind != "Job" || owner.UID != job.UID || owner.Name != job.Name {
			continue
		}
		if match != nil {
			return nil
		}
		match = pod
	}
	return match
}

func hasTaskExit143(pod *corev1.Pod) bool {
	return slices.ContainsFunc(pod.Status.ContainerStatuses, func(status corev1.ContainerStatus) bool {
		return status.Name == kubernetesTaskContainerName && status.State.Terminated != nil && terminatedExitCode(status.State.Terminated) == sigtermExitCode
	})
}

func jobExceededActiveDeadline(job *batchv1.Job) bool {
	return slices.ContainsFunc(job.Status.Conditions, func(condition batchv1.JobCondition) bool {
		return condition.Type == batchv1.JobFailed && condition.Status == corev1.ConditionTrue && condition.Reason == "DeadlineExceeded"
	})
}

func taskFinishedBeforeJobDeadline(finishedAt metav1.Time, job *batchv1.Job) bool {
	if finishedAt.IsZero() || job.Status.StartTime.IsZero() || job.Spec.ActiveDeadlineSeconds == nil || *job.Spec.ActiveDeadlineSeconds <= 0 {
		return false
	}
	// Another container can keep the Job running after the task has already exited.
	return int64(finishedAt.Sub(job.Status.StartTime.Time)/time.Second) < *job.Spec.ActiveDeadlineSeconds
}

func (b *KubernetesBackend) diagnoseTaskExit143(ctx context.Context, pod *corev1.Pod, job *batchv1.Job, finishedAt metav1.Time) (metrics.TaskFailureReason, *batchv1.Job, error) {
	if ctx.Err() != nil {
		return "", nil, nil
	}
	evicted := pod.Status.Reason == "Evicted"
	if !jobFailed(job) && !jobComplete(job) {
		b.jobObservationMu.Lock()
		observation := b.jobObservation
		b.jobObservationMu.Unlock()
		if observation != nil {
			cached := observation.job(job.Namespace + "/" + job.Name)
			if cached != nil && cached.UID == job.UID && (jobFailed(cached) || jobComplete(cached)) {
				job = cached
			}
		}
	}
	if !evicted && !jobFailed(job) && !jobComplete(job) {
		client := b.clientset.BatchV1().RESTClient()
		if client == nil {
			return "", nil, nil
		}
		readCtx, cancel := context.WithTimeout(ctx, exit143JobReadTimeout)
		defer cancel()
		var latest batchv1.Job
		err := client.Get().Namespace(job.Namespace).Resource("jobs").Name(job.Name).MaxRetries(0).Do(readCtx).Into(&latest)
		if err != nil || latest.UID != job.UID || latest.Name != job.Name || latest.Namespace != job.Namespace {
			return "", nil, nil
		}
		job = &latest
	}
	deadline := jobExceededActiveDeadline(job)
	switch {
	case evicted && !deadline:
		return metrics.TaskFailureReasonEvicted, job, errors.New("the task pod was evicted by Kubernetes")
	case deadline && !evicted && !taskFinishedBeforeJobDeadline(finishedAt, job):
		return metrics.TaskFailureReasonActiveDeadline, job, errors.New("the Kubernetes Job exceeded its active deadline")
	default:
		return "", nil, nil
	}
}
