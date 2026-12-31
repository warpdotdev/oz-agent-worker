package worker

import (
	"testing"
	"testing/synctest"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestTaskPodAnnotationsSafeToEvictDefault(t *testing.T) {
	spotTerm := corev1.NodeSelectorTerm{MatchExpressions: []corev1.NodeSelectorRequirement{
		{Key: "cloud.google.com/gke-spot", Operator: corev1.NodeSelectorOpIn, Values: []string{"true"}},
	}}
	for _, tt := range []struct {
		name  string
		spec  corev1.PodSpec
		extra map[string]string
		want  string
	}{
		{name: "default", want: "false"},
		{name: "unrelated scheduling", spec: corev1.PodSpec{
			NodeSelector: map[string]string{corev1.LabelOSStable: "linux"},
			Tolerations:  []corev1.Toleration{{Operator: corev1.TolerationOpExists}},
			Affinity:     &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{}},
		}, want: "false"},
		{name: "operator override", extra: map[string]string{safeToEvictAnnotation: "true"}, want: "true"},
		{name: "spot selector", spec: corev1.PodSpec{NodeSelector: map[string]string{"cloud.google.com/gke-spot": "true"}}},
		{name: "preemptible selector", spec: corev1.PodSpec{NodeSelector: map[string]string{"cloud.google.com/gke-preemptible": "true"}}},
		{name: "compute class", spec: corev1.PodSpec{NodeSelector: map[string]string{"cloud.google.com/compute-class": "autopilot-spot"}}},
		{name: "spot toleration", spec: corev1.PodSpec{Tolerations: []corev1.Toleration{{Key: "cloud.google.com/gke-spot", Value: "true"}}}},
		{name: "required spot affinity", spec: corev1.PodSpec{Affinity: &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{
			RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{NodeSelectorTerms: []corev1.NodeSelectorTerm{spotTerm}},
		}}}},
		{name: "preferred spot affinity", spec: corev1.PodSpec{Affinity: &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{
			PreferredDuringSchedulingIgnoredDuringExecution: []corev1.PreferredSchedulingTerm{{Weight: 1, Preference: spotTerm}},
		}}}},
		{name: "pod affinity", spec: corev1.PodSpec{Affinity: &corev1.Affinity{PodAffinity: &corev1.PodAffinity{}}}},
		{name: "operator opts in on spot", spec: corev1.PodSpec{NodeSelector: map[string]string{"cloud.google.com/gke-spot": "true"}},
			extra: map[string]string{safeToEvictAnnotation: "false"}, want: "false"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := taskPodAnnotations(&tt.spec, tt.extra)[safeToEvictAnnotation]; got != tt.want {
				t.Fatalf("safe-to-evict = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestExecuteAnnotatesOnlyThePodTemplate(t *testing.T) {
	for name, params := range map[string]*TaskParams{
		"task":    {TaskID: "annotated", DockerImage: "ubuntu:22.04"},
		"standby": standbyTestParams("annotated"),
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				backend, client := sharedPodTestBackend(t)
				backend.config.ExtraAnnotations = map[string]string{"owner": "platform"}
				result := executeTaskAsync(t.Context(), backend, params)
				time.Sleep(time.Second)
				synctest.Wait()
				jobs, err := client.BatchV1().Jobs(standbyTestNamespace).List(t.Context(), metav1.ListOptions{})
				if err != nil || len(jobs.Items) != 1 {
					t.Fatalf("jobs = %+v, err = %v, want one Job", jobs, err)
				}
				job := jobs.Items[0]
				podAnnotations := job.Spec.Template.Annotations
				if podAnnotations[safeToEvictAnnotation] != "false" || podAnnotations["owner"] != "platform" {
					t.Fatalf("pod annotations = %v", podAnnotations)
				}
				if _, found := job.Annotations[safeToEvictAnnotation]; found || job.Annotations["owner"] != "platform" {
					t.Fatalf("job annotations = %v", job.Annotations)
				}

				pod := executionTestPod(backend, "annotated", name == "standby")
				pod.Status.Phase = corev1.PodFailed
				if _, err := client.CoreV1().Pods(pod.Namespace).Create(t.Context(), pod, metav1.CreateOptions{}); err != nil {
					t.Fatal(err)
				}
				awaitExecuteTaskResult(t, result)
			})
		})
	}
}
