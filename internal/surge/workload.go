package surge

import (
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const (
	KindDeployment = "Deployment"
	KindRollout    = "Rollout"

	// RolloutHashLabel is what an Argo Rollouts ReplicaSet selects on instead of pod-template-hash.
	RolloutHashLabel = "rollouts-pod-template-hash"

	// LabelKind records the kind LabelFor names; absent means Deployment.
	LabelKind = "ha-surge.lhns.de/kind"
)

// Workload is the part of a Deployment or Argo Rollout the webhook and controller need.
type Workload struct {
	Kind        string
	Name        string
	Annotations map[string]string
	Selector    map[string]string
	Replicas    int32
	HashLabel   string
	Recreate    bool
	// Settled is false while a Rollout is mid-update; a detach then would fight the rollout.
	Settled bool
	// IgnoredServices select on the hash label by design and only carry canary traffic.
	IgnoredServices map[string]bool
}

func FromDeployment(dep *appsv1.Deployment) Workload {
	return Workload{
		Kind:        KindDeployment,
		Name:        dep.Name,
		Annotations: dep.Annotations,
		Selector:    SelectorMatchLabels(dep),
		Replicas:    DesiredReplicas(dep),
		HashLabel:   PodTemplateHashLabel,
		Recreate:    IsRecreate(dep),
		Settled:     true,
	}
}

func FromRollout(rollout *unstructured.Unstructured) Workload {
	replicas, found, _ := unstructured.NestedInt64(rollout.Object, "spec", "replicas")
	if !found {
		replicas = 1
	}
	selector, _, _ := unstructured.NestedStringMap(rollout.Object, "spec", "selector", "matchLabels")
	phase, _, _ := unstructured.NestedString(rollout.Object, "status", "phase")
	canaryService, _, _ := unstructured.NestedString(rollout.Object, "spec", "strategy", "canary", "canaryService")
	ignored := map[string]bool{}
	if canaryService != "" {
		ignored[canaryService] = true
	}
	return Workload{
		Kind:            KindRollout,
		Name:            rollout.GetName(),
		Annotations:     rollout.GetAnnotations(),
		Selector:        selector,
		Replicas:        int32(replicas),
		HashLabel:       RolloutHashLabel,
		Settled:         phase == "Healthy",
		IgnoredServices: ignored,
	}
}

// MarkDetachedFrom is MarkDetached for any workload kind: it removes the workload's own hash label.
func MarkDetachedFrom(pod *corev1.Pod, w Workload, now time.Time) *corev1.Pod {
	out := pod.DeepCopy()
	if out.Labels == nil {
		out.Labels = map[string]string{}
	}
	delete(out.Labels, w.HashLabel)
	out.Labels[LabelDetached] = "true"
	out.Labels[LabelFor] = w.Name
	if w.Kind != KindDeployment {
		out.Labels[LabelKind] = w.Kind
	}
	if out.Annotations == nil {
		out.Annotations = map[string]string{}
	}
	out.Annotations[AnnotationDetachedAt] = now.UTC().Format(time.RFC3339)
	return out
}

// PodReadyFor reports whether the pod has been Ready for at least minReady. The load
// balancer health check passes only after Ready, so a fresh pod is not yet serving.
func PodReadyFor(pod *corev1.Pod, minReady time.Duration, now time.Time) bool {
	for _, c := range pod.Status.Conditions {
		if c.Type == corev1.PodReady {
			return c.Status == corev1.ConditionTrue && !c.LastTransitionTime.After(now.Add(-minReady))
		}
	}
	return false
}
