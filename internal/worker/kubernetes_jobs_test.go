package worker

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/cache"
)

func TestKubernetesJobCacheLagAfterCreate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		backend, client, created, jobWatch := newKubernetesStandbyTestBackend(t, KubernetesBackendConfig{WorkerID: "worker-a"})
		jobs, release := backend.acquireJobObservation(t.Context())
		defer release()
		time.Sleep(time.Second)
		synctest.Wait()
		if !jobs.HasSynced() {
			t.Fatal("Job cache did not sync")
		}
		done := executeTaskAsync(t.Context(), backend, &TaskParams{TaskID: "task", DockerImage: "ubuntu"})
		job := awaitStandbyTestJob(t, created)
		time.Sleep(2 * watchSafetyInterval)
		synctest.Wait()
		select {
		case result := <-done:
			t.Fatalf("cache absence ended task: %+v", result)
		default:
		}
		completed := job.DeepCopy()
		completed.Status.Conditions = []batchv1.JobCondition{standbyCompleteCondition()}
		jobWatch.Add(completed)
		if result := awaitExecuteTaskResult(t, done); result.Outcome != ExecuteOutcomeCompleted {
			t.Fatalf("terminal cache update did not complete task: %+v", result)
		}
		cached := jobs.job(standbyTestNamespace + "/" + job.Name)
		if cached == nil || len(cached.Spec.Template.Spec.Containers) != 0 || cached.Spec.TTLSecondsAfterFinished == nil {
			t.Fatalf("cache transform must strip template and retain Job policy: %+v", cached)
		}
		for _, action := range client.Actions() {
			if action.Matches("get", "jobs") {
				t.Fatalf("observation used a live Job GET: %+v", action)
			}
		}
	})
}

func TestKubernetesJobDeletionNotificationsSurviveCoalescing(t *testing.T) {
	for _, tombstone := range []bool{false, true} {
		t.Run(fmt.Sprint(tombstone), func(t *testing.T) {
			jobs := &kubernetesJobObservation{subscribers: make(map[string]map[*kubernetesJobSubscription]struct{})}
			subscription, unsubscribe := jobs.subscribe("task")
			defer unsubscribe()
			other, unsubscribeOther := jobs.subscribe("other")
			defer unsubscribeOther()
			<-subscription.updates
			<-other.updates
			job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "task", UID: "original"}}
			var obj interface{} = job
			if tombstone {
				obj = cache.DeletedFinalStateUnknown{Key: "agents/task", Obj: job}
			}
			jobs.notify(job, false)
			jobs.notify(obj, true)
			jobs.notify(&batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "task", UID: "replacement"}}, false)
			<-subscription.updates
			if deleted := jobs.deletedJob(subscription, "original"); deleted == nil || deleted.UID != "original" {
				t.Fatal("coalesced replacement lost original deletion")
			}
			if jobs.deletedJob(subscription, "replacement") != nil {
				t.Fatal("addition was interpreted as deletion")
			}
			select {
			case <-other.updates:
				t.Fatal("Job notification reached an unrelated task")
			default:
			}
		})
	}
}

func TestKubernetesClientRateLimits(t *testing.T) {
	for _, tc := range []struct {
		name      string
		qps       float32
		burst     int
		wantQPS   float32
		wantBurst int
		wantError bool
	}{
		{name: "defaults", wantQPS: rest.DefaultQPS, wantBurst: rest.DefaultBurst},
		{name: "configured", qps: 0.1, burst: 17, wantQPS: 0.1, wantBurst: 17},
		{name: "negative QPS", qps: -1, wantError: true},
		{name: "NaN QPS", qps: float32(math.NaN()), wantError: true},
		{name: "infinite QPS", qps: float32(math.Inf(1)), wantError: true},
		{name: "negative burst", burst: -1, wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.URL.Path == "/version":
					_, _ = w.Write([]byte(`{"gitVersion":"v1.35.0"}`))
				case r.Method == http.MethodPost:
					_ = json.NewEncoder(w).Encode(&batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "preflight", UID: "preflight"}})
				case r.Method == http.MethodDelete:
					_, _ = w.Write([]byte(`{"kind":"Status","apiVersion":"v1","status":"Success"}`))
				default:
					_ = json.NewEncoder(w).Encode(&corev1.PodList{Items: []corev1.Pod{{ObjectMeta: metav1.ObjectMeta{Name: "preflight-pod"}}}})
				}
			}))
			defer server.Close()
			kubeconfig := filepath.Join(t.TempDir(), "kubeconfig")
			content := fmt.Sprintf("apiVersion: v1\nkind: Config\nclusters:\n- name: test\n  cluster:\n    server: %s\ncontexts:\n- name: test\n  context:\n    cluster: test\ncurrent-context: test\n", server.URL)
			if err := os.WriteFile(kubeconfig, []byte(content), 0600); err != nil {
				t.Fatal(err)
			}
			backend, err := NewKubernetesBackend(t.Context(), KubernetesBackendConfig{Kubeconfig: kubeconfig, UseImageVolumes: workerBoolPtr(false), ClientConfig: KubernetesClientConfig{QPS: tc.qps, Burst: tc.burst}})
			if tc.wantError {
				if err == nil || requests.Load() != 0 {
					t.Fatalf("invalid limits must fail before contacting API: err=%v requests=%d", err, requests.Load())
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			limiter := backend.clientset.(*kubernetes.Clientset).BatchV1().RESTClient().GetRateLimiter()
			if limiter.QPS() != tc.wantQPS || backend.config.ClientConfig.Burst != tc.wantBurst {
				t.Fatalf("QPS=%v burst=%v, want %v/%v", limiter.QPS(), backend.config.ClientConfig.Burst, tc.wantQPS, tc.wantBurst)
			}
			if tc.qps != 0 {
				remaining := 0
				for limiter.TryAccept() {
					remaining++
				}
				if remaining+int(requests.Load()) != tc.wantBurst {
					t.Fatalf("actual burst=%d, want %d", remaining+int(requests.Load()), tc.wantBurst)
				}
			}
		})
	}
}
