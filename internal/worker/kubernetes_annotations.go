package worker

import (
	"maps"
	"slices"

	corev1 "k8s.io/api/core/v1"
)

const safeToEvictAnnotation = "cluster-autoscaler.kubernetes.io/safe-to-evict"

// gkeExtendedDurationIncompatibleLabels select GKE capacity that Autopilot does
// not support combining with safe-to-evict=false.
var gkeExtendedDurationIncompatibleLabels = []string{
	"cloud.google.com/gke-spot",
	"cloud.google.com/gke-preemptible",
	"cloud.google.com/compute-class",
}

// taskPodAnnotations returns the annotations for a task or standby Pod.
// Operator-supplied annotations take precedence over the worker's defaults.
func taskPodAnnotations(podSpec *corev1.PodSpec, extra map[string]string) map[string]string {
	annotations := make(map[string]string, len(extra)+1)
	if supportsSafeToEvictDefault(podSpec) {
		annotations[safeToEvictAnnotation] = "false"
	}
	maps.Copy(annotations, extra)
	return annotations
}

// supportsSafeToEvictDefault reports whether safe-to-evict=false can be applied
// without the operator asking for it. GKE Autopilot rejects Spot Pods that carry
// it and does not support it with compute classes or inter-Pod affinity, so
// defaulting it there could stop every task from starting.
func supportsSafeToEvictDefault(podSpec *corev1.PodSpec) bool {
	incompatible := func(key string) bool {
		return slices.Contains(gkeExtendedDurationIncompatibleLabels, key)
	}
	for key := range podSpec.NodeSelector {
		if incompatible(key) {
			return false
		}
	}
	for _, toleration := range podSpec.Tolerations {
		if incompatible(toleration.Key) {
			return false
		}
	}
	if podSpec.Affinity == nil {
		return true
	}
	if podSpec.Affinity.PodAffinity != nil {
		return false
	}
	nodeAffinity := podSpec.Affinity.NodeAffinity
	if nodeAffinity == nil {
		return true
	}
	var terms []corev1.NodeSelectorTerm
	if required := nodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution; required != nil {
		terms = append(terms, required.NodeSelectorTerms...)
	}
	for _, preferred := range nodeAffinity.PreferredDuringSchedulingIgnoredDuringExecution {
		terms = append(terms, preferred.Preference)
	}
	return !slices.ContainsFunc(terms, func(term corev1.NodeSelectorTerm) bool {
		return slices.ContainsFunc(term.MatchExpressions, func(requirement corev1.NodeSelectorRequirement) bool {
			return incompatible(requirement.Key)
		})
	})
}
