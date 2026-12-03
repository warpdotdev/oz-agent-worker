package worker

import (
	"context"
	"fmt"
	"sync"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"
	batchinformers "k8s.io/client-go/informers/batch/v1"
	"k8s.io/client-go/tools/cache"
)

type kubernetesJobSubscription struct {
	updates chan struct{}
	deleted map[k8stypes.UID]*batchv1.Job
	pending map[k8stypes.UID]kubernetesJobUpdate
}

type kubernetesJobUpdate struct {
	job     *batchv1.Job
	deleted bool
}

type kubernetesJobObservation struct {
	cache.SharedIndexInformer
	stop        context.CancelFunc
	done        chan struct{}
	users       int
	mu          sync.Mutex
	subscribers map[string]map[*kubernetesJobSubscription]struct{}
}

func (b *KubernetesBackend) acquireJobObservation(ctx context.Context) (*kubernetesJobObservation, func()) {
	b.jobObservationMu.Lock()
	defer b.jobObservationMu.Unlock()
	if b.jobObservation == nil {
		informerCtx, stop := context.WithCancel(context.WithoutCancel(ctx))
		jobs := &kubernetesJobObservation{
			SharedIndexInformer: b.newJobInformer(),
			stop:                stop,
			done:                make(chan struct{}),
			subscribers:         make(map[string]map[*kubernetesJobSubscription]struct{}),
		}
		_, _ = jobs.AddEventHandler(cache.ResourceEventHandlerFuncs{
			AddFunc:    func(obj interface{}) { jobs.notify(obj, false) },
			UpdateFunc: func(_, current interface{}) { jobs.notify(current, false) },
			DeleteFunc: func(obj interface{}) { jobs.notify(obj, true) },
		})
		b.jobObservation = jobs
		go func() {
			defer close(jobs.done)
			jobs.Run(informerCtx.Done())
		}()
	}
	jobs := b.jobObservation
	jobs.users++
	return jobs, func() {
		b.jobObservationMu.Lock()
		defer b.jobObservationMu.Unlock()
		jobs.users--
		if jobs.users == 0 {
			jobs.stop()
			<-jobs.done
			b.jobObservation = nil
		}
	}
}

func (b *KubernetesBackend) newJobInformer() cache.SharedIndexInformer {
	informer := batchinformers.NewFilteredJobInformer(b.clientset, b.config.Namespace, 0, cache.Indexers{}, func(options *metav1.ListOptions) {
		options.LabelSelector = fmt.Sprintf("%s=%s", kubernetesWorkerHashLabel, kubernetesLabelHash(b.config.WorkerID))
	})
	_ = informer.SetTransform(func(obj interface{}) (interface{}, error) {
		job := obj.(*batchv1.Job)
		job.Spec.Template = corev1.PodTemplateSpec{}
		return job, nil
	})
	return informer
}

// An empty name subscribes to all Jobs and retains deletions until drained.
func (j *kubernetesJobObservation) subscribe(name string) (*kubernetesJobSubscription, func()) {
	subscription := &kubernetesJobSubscription{updates: make(chan struct{}, 1), deleted: make(map[k8stypes.UID]*batchv1.Job), pending: make(map[k8stypes.UID]kubernetesJobUpdate)}
	j.mu.Lock()
	if j.subscribers[name] == nil {
		j.subscribers[name] = make(map[*kubernetesJobSubscription]struct{})
	}
	j.subscribers[name][subscription] = struct{}{}
	if name == "" {
		for _, obj := range j.GetStore().List() {
			job := obj.(*batchv1.Job)
			subscription.pending[job.UID] = kubernetesJobUpdate{job: job}
		}
	}
	subscription.updates <- struct{}{}
	j.mu.Unlock()
	return subscription, func() {
		j.mu.Lock()
		defer j.mu.Unlock()
		delete(j.subscribers[name], subscription)
		if len(j.subscribers[name]) == 0 {
			delete(j.subscribers, name)
		}
	}
}

func (j *kubernetesJobObservation) notify(obj interface{}, deleted bool) {
	if tombstone, ok := obj.(cache.DeletedFinalStateUnknown); ok {
		obj = tombstone.Obj
	}
	job, ok := obj.(*batchv1.Job)
	if !ok {
		return
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	for _, name := range []string{job.Name, ""} {
		for subscription := range j.subscribers[name] {
			if deleted && name != "" {
				subscription.deleted[job.UID] = job
			}
			if name == "" {
				subscription.pending[job.UID] = kubernetesJobUpdate{job: job, deleted: deleted}
			}
			select {
			case subscription.updates <- struct{}{}:
			default:
			}
		}
	}
}

func (j *kubernetesJobObservation) job(key string) *batchv1.Job {
	obj, exists, _ := j.GetIndexer().GetByKey(key)
	if !exists {
		return nil
	}
	return obj.(*batchv1.Job).DeepCopy()
}

func (j *kubernetesJobObservation) deletedJob(subscription *kubernetesJobSubscription, uid k8stypes.UID) *batchv1.Job {
	j.mu.Lock()
	defer j.mu.Unlock()
	if job := subscription.deleted[uid]; job != nil {
		return job.DeepCopy()
	}
	return nil
}

func (j *kubernetesJobObservation) takePending(subscription *kubernetesJobSubscription) map[k8stypes.UID]kubernetesJobUpdate {
	j.mu.Lock()
	defer j.mu.Unlock()
	pending := subscription.pending
	subscription.pending = make(map[k8stypes.UID]kubernetesJobUpdate)
	return pending
}
