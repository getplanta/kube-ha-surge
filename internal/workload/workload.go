// Package workload looks up the Deployment or Argo Rollout behind a pod.
package workload

import (
	"context"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/lhns/kube-ha-surge/internal/surge"
)

var RolloutGVK = schema.GroupVersionKind{Group: "argoproj.io", Version: "v1alpha1", Kind: "Rollout"}

// Get returns the named workload, or the client error (NotFound included).
func Get(ctx context.Context, c client.Reader, namespace, kind, name string) (*surge.Workload, error) {
	key := types.NamespacedName{Namespace: namespace, Name: name}
	if kind == surge.KindRollout {
		rollout := &unstructured.Unstructured{}
		rollout.SetGroupVersionKind(RolloutGVK)
		if err := c.Get(ctx, key, rollout); err != nil {
			return nil, err
		}
		w := surge.FromRollout(rollout)
		return &w, nil
	}
	dep := &appsv1.Deployment{}
	if err := c.Get(ctx, key, dep); err != nil {
		return nil, err
	}
	w := surge.FromDeployment(dep)
	return &w, nil
}

// ForDetached returns the workload a detached pod was taken from.
func ForDetached(ctx context.Context, c client.Reader, pod *corev1.Pod) (*surge.Workload, error) {
	return Get(ctx, c, pod.Namespace, pod.Labels[surge.LabelKind], pod.Labels[surge.LabelFor])
}

// Owner walks pod, ReplicaSet, then Deployment or Rollout. Nil for anything else.
func Owner(ctx context.Context, c client.Reader, pod *corev1.Pod) *surge.Workload {
	rsRef := controllerRef(pod.OwnerReferences)
	if rsRef == nil || rsRef.Kind != "ReplicaSet" {
		return nil
	}
	rs := &appsv1.ReplicaSet{}
	if err := c.Get(ctx, types.NamespacedName{Namespace: pod.Namespace, Name: rsRef.Name}, rs); err != nil {
		return nil
	}
	ownerRef := controllerRef(rs.OwnerReferences)
	if ownerRef == nil || (ownerRef.Kind != surge.KindDeployment && ownerRef.Kind != surge.KindRollout) {
		return nil
	}
	w, err := Get(ctx, c, pod.Namespace, ownerRef.Kind, ownerRef.Name)
	if err != nil {
		return nil
	}
	return w
}

// ReplacementReady reports whether enough non-detached pods have been Ready for minReady.
func ReplacementReady(ctx context.Context, c client.Reader, namespace string, w *surge.Workload, minReady time.Duration, now time.Time) (bool, error) {
	var pods corev1.PodList
	if err := c.List(ctx, &pods, client.InNamespace(namespace), client.MatchingLabelsSelector{Selector: w.Selector}); err != nil {
		return false, err
	}
	var ready int32
	for i := range pods.Items {
		p := &pods.Items[i]
		if surge.IsDetached(p) || p.DeletionTimestamp != nil {
			continue
		}
		if surge.PodReadyFor(p, minReady, now) {
			ready++
		}
	}
	return ready >= w.Replicas, nil
}

func controllerRef(refs []metav1.OwnerReference) *metav1.OwnerReference {
	for i := range refs {
		if refs[i].Controller != nil && *refs[i].Controller {
			return &refs[i]
		}
	}
	return nil
}
