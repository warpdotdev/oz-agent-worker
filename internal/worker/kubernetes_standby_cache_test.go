package worker

import (
	"context"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/watch"
	k8stesting "k8s.io/client-go/testing"
)

func TestKubernetesStandbyWatcherUsesCachedPodsFor100Jobs(t *testing.T) {
	var objects []runtime.Object
	var jobs []*batchv1.Job
	jobsByName := make(map[string]*batchv1.Job)
	for i := range 100 {
		id := fmt.Sprintf("sb-%d", i)
		job := standbyExitTestJob("warp-prewarm-"+id, fmt.Sprintf("job-%d", i), id, standbyFailedCondition("BackoffLimitExceeded"))
		pod := standbyExitTestPod(job.Name, string(job.UID), id, 42)
		pod.Status.ContainerStatuses[0].State.Terminated.Signal = 9
		unowned := pod.DeepCopy()
		unowned.Name += "-unowned"
		unowned.OwnerReferences[0].UID = "another-job"
		unowned.Status.ContainerStatuses[0].State.Terminated.Signal = 15
		objects = append(objects, job, pod, unowned)
		jobs = append(jobs, job)
		jobsByName[job.Name] = job
	}
	taskPod := standbyExitTestPod("task-job", "task-job-uid", "", 7)
	delete(taskPod.Labels, StandbyKubernetesLabel)
	objects = append(objects, taskPod)
	backend, client, _, jobWatch := newKubernetesStandbyTestBackend(t, KubernetesBackendConfig{WorkerID: "worker-a"}, objects...)
	podWatch := watch.NewRaceFreeFake()
	client.PrependWatchReactor("pods", func(action k8stesting.Action) (bool, watch.Interface, error) {
		want := kubernetesWorkerHashLabel + "=" + kubernetesLabelHash("worker-a")
		if action.GetNamespace() != standbyTestNamespace || action.(k8stesting.WatchAction).GetWatchRestrictions().Labels.String() != want {
			t.Errorf("Pod watch not scoped to namespace and worker: %+v", action)
		}
		return true, podWatch, nil
	})
	var reported []string
	var deleted []string
	client.PrependReactor("delete", "jobs", func(action k8stesting.Action) (bool, runtime.Object, error) {
		deletion := action.(k8stesting.DeleteAction)
		index := len(deleted)
		if index >= len(reported) || reported[index] != deletion.GetName() {
			t.Errorf("Job %s deleted before its report", deletion.GetName())
		}
		if index >= len(jobs) {
			t.Errorf("unexpected duplicate Job deletion: %s", deletion.GetName())
		} else if uid := deletion.GetDeleteOptions().Preconditions; uid == nil || uid.UID == nil || *uid.UID != jobsByName[deletion.GetName()].UID {
			t.Errorf("deletion missing expected Job UID: %+v", deletion)
		}
		deleted = append(deleted, deletion.GetName())
		return false, nil, nil
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	received := make(chan standbyExitReport)
	go func() {
		defer close(done)
		backend.WatchStandbyExits(ctx, func(id string, code int, reason string) {
			reported = append(reported, "warp-prewarm-"+id)
			select {
			case received <- standbyExitReport{id, code, reason}:
			case <-ctx.Done():
			}
		})
	}()
	defer func() { cancel(); <-done }()
	seen := make(map[string]bool)
	for range jobs {
		got := awaitStandbyExit(t, received)
		if seen[got.sandboxID] || got.exitCode != 137 || got.reason != "job_failed" || jobsByName["warp-prewarm-"+got.sandboxID] == nil {
			t.Fatalf("unexpected report: %+v", got)
		}
		seen[got.sandboxID] = true
		jobWatch.Modify(jobsByName["warp-prewarm-"+got.sandboxID].DeepCopy())
	}
	waitFor(t, 2*time.Second, func() bool {
		remaining, err := client.BatchV1().Jobs(standbyTestNamespace).List(ctx, metav1.ListOptions{})
		return err == nil && len(remaining.Items) == 0
	})
	cancel()
	<-done
	if len(reported) != 100 || len(deleted) != 100 {
		t.Fatalf("reports=%d deletions=%d, want 100 each", len(reported), len(deleted))
	}
	lists := 0
	for _, action := range client.Actions() {
		if action.Matches("list", "pods") {
			lists++
			selector := action.(k8stesting.ListAction).GetListRestrictions().Labels
			foreign := labels.Set{
				StandbyKubernetesLabel:    "sb-foreign",
				kubernetesWorkerHashLabel: kubernetesLabelHash("worker-b"),
			}
			if action.GetNamespace() != standbyTestNamespace || !selector.Matches(labels.Set(taskPod.Labels)) ||
				selector.Matches(foreign) || !selector.Matches(labels.Set(backend.kubernetesStandbyLabels("sb-0"))) {
				t.Errorf("Pod list not scoped to namespace and worker: %+v", action)
			}
		}
	}
	if lists != 1 {
		t.Fatalf("Pod LISTs = %d, want one informer initialization and zero per-exit reads", lists)
	}
	if !podWatch.IsStopped() {
		t.Fatal("Pod informer watch still running after exit watcher shutdown")
	}
}

func TestKubernetesStandbyWatcherRefreshesStalePodStatus(t *testing.T) {
	job := standbyExitTestJob("warp-prewarm-sb-1", "job-1", "sb-1", standbyFailedCondition("BackoffLimitExceeded"))
	pod := standbyExitTestPod(job.Name, string(job.UID), "sb-1", 42)
	backend, client, _, jobWatch := newKubernetesStandbyTestBackend(t, KubernetesBackendConfig{WorkerID: "worker-a"}, job, pod)
	lists := 0
	client.PrependReactor("list", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
		lists++
		if lists == 1 {
			stale := pod.DeepCopy()
			stale.Status.ContainerStatuses = nil
			return true, &corev1.PodList{Items: []corev1.Pod{*stale}}, nil
		}
		return false, nil, nil
	})
	podWatch := watch.NewRaceFreeFake()
	client.PrependWatchReactor("pods", func(k8stesting.Action) (bool, watch.Interface, error) {
		return true, podWatch, nil
	})
	reports, cancel, done := startStandbyExitWatcher(backend)
	defer cancel()
	jobWatch.Add(job)
	if got := awaitStandbyExit(t, reports); got != (standbyExitReport{"sb-1", 42, "job_failed"}) {
		t.Fatalf("report = %+v, want live task exit 42", got)
	}
	cancel()
	<-done
	if lists != 2 {
		t.Fatalf("Pod LISTs = %d, want initialization plus one live recovery", lists)
	}
}

func TestKubernetesStandbyWatcherReportsTerminalJobDeletedBeforeDrain(t *testing.T) {
	for _, condition := range []batchv1.JobCondition{standbyCompleteCondition(), standbyFailedCondition("BackoffLimitExceeded")} {
		t.Run(string(condition.Type), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				first := standbyExitTestJob("warp-prewarm-first", "first", "first", standbyCompleteCondition())
				second := standbyExitTestJob("warp-prewarm-second", "second", "second")
				active := standbyExitTestJob("warp-prewarm-active", "active", "active")
				backend, _, _, jobWatch := newKubernetesStandbyTestBackend(t, KubernetesBackendConfig{WorkerID: "worker-a"},
					first, second, active,
					standbyExitTestPod(first.Name, string(first.UID), "first", 0),
					standbyExitTestPod(second.Name, string(second.UID), "second", 42),
				)
				ctx, cancel := context.WithCancel(t.Context())
				resume := make(chan struct{})
				reports := make(chan standbyExitReport, 3)
				done := make(chan struct{})
				go func() {
					defer close(done)
					backend.WatchStandbyExits(ctx, func(id string, code int, reason string) {
						reports <- standbyExitReport{id, code, reason}
						if id == "first" {
							select {
							case <-resume:
							case <-ctx.Done():
							}
						}
					})
				}()
				defer func() { cancel(); <-done }()
				if got := awaitStandbyExit(t, reports); got != (standbyExitReport{"first", 0, ""}) {
					t.Fatalf("first report = %+v", got)
				}
				terminal := second.DeepCopy()
				terminal.Status.Conditions = []batchv1.JobCondition{condition}
				jobWatch.Modify(terminal)
				jobWatch.Delete(terminal)
				jobWatch.Delete(first)
				jobWatch.Delete(active)
				synctest.Wait()
				close(resume)
				wantReason := ""
				if condition.Type == batchv1.JobFailed {
					wantReason = "job_failed"
				}
				if got := awaitStandbyExit(t, reports); got != (standbyExitReport{"second", 42, wantReason}) {
					t.Fatalf("deleted terminal Job report = %+v", got)
				}
				synctest.Wait()
				if len(reports) != 0 {
					t.Fatalf("unexpected reports for an already reported or active deleted Job: %v", <-reports)
				}
			})
		})
	}
}

func TestKubernetesStandbyWatcherBoundsUnsyncedCacheAndLiveLookup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		job := standbyExitTestJob("warp-prewarm-sb-1", "job-1", "sb-1", standbyFailedCondition("DeadlineExceeded"))
		backend, client, _, jobWatch := newKubernetesStandbyTestBackend(t, KubernetesBackendConfig{WorkerID: "worker-a"}, job)
		client.PrependReactor("list", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierrors.NewServiceUnavailable("unavailable")
		})
		start := time.Now()
		reports, cancel, done := startStandbyExitWatcher(backend)
		defer cancel()
		jobWatch.Add(job)
		select {
		case got := <-reports:
			if got != (standbyExitReport{"sb-1", 1, "active_deadline"}) {
				t.Fatalf("report = %+v, want deadline fallback", got)
			}
		case <-time.After(2*kubernetesAPIRequestTimeout + time.Second):
			t.Fatal("cache sync or live lookup exceeded bounded wait")
		}
		if elapsed := time.Since(start); elapsed > 2*kubernetesAPIRequestTimeout {
			t.Fatalf("report took %s, want at most two request timeouts", elapsed)
		}
		cancel()
		<-done
	})
}
