package eviction

import (
	"context"
	"testing"
	"time"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/lhns/kube-ha-surge/internal/surge"
	"github.com/lhns/kube-ha-surge/internal/workload"
)

func rollout(ns, name string, replicas int64, phase string) *unstructured.Unstructured {
	r := &unstructured.Unstructured{Object: map[string]interface{}{
		"spec": map[string]interface{}{
			"replicas": replicas,
			"selector": map[string]interface{}{"matchLabels": map[string]interface{}{"app": name}},
			"strategy": map[string]interface{}{"canary": map[string]interface{}{"canaryService": name + "-canary"}},
		},
		"status": map[string]interface{}{"phase": phase, "observedGeneration": "2"},
	}}
	r.SetGeneration(2)
	r.SetGroupVersionKind(workload.RolloutGVK)
	r.SetNamespace(ns)
	r.SetName(name)
	r.SetUID(types.UID(name + "-uid"))
	return r
}

// build a Rollout -> ReplicaSet -> Pod owner chain, as Argo Rollouts creates it.
func rolloutChain(ns, name string, replicas int64, phase string) (*unstructured.Unstructured, *appsv1.ReplicaSet, *corev1.Pod) {
	r := rollout(ns, name, replicas, phase)
	rs := &appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{
		Name: name + "-rs", Namespace: ns,
		OwnerReferences: []metav1.OwnerReference{{Kind: "Rollout", Name: name, UID: r.GetUID(), Controller: pbool(true)}},
	}}
	p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name: name + "-rs-pod", Namespace: ns,
		Labels:          map[string]string{"app": name, surge.RolloutHashLabel: hash},
		OwnerReferences: []metav1.OwnerReference{{Kind: "ReplicaSet", Name: rs.Name, Controller: pbool(true)}},
	}}
	return r, rs, p
}

func canaryService(ns, name string) *corev1.Service {
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: name + "-canary", Namespace: ns},
		Spec:       corev1.ServiceSpec{Selector: map[string]string{"app": name, surge.RolloutHashLabel: hash}},
	}
}

func rolloutHandler(minReady time.Duration, objs ...client.Object) *Handler {
	c := fake.NewClientBuilder().WithScheme(clientgoscheme.Scheme).WithObjects(objs...).Build()
	return NewHandler(c, 120*time.Second, minReady, false, logr.Discard())
}

func readySince(p *corev1.Pod, since time.Time) *corev1.Pod {
	p.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue, LastTransitionTime: metav1.NewTime(since)}}
	return p
}

func TestRollout_FirstEviction_DetachesDespiteCanaryService(t *testing.T) {
	r, rs, p := rolloutChain("x", "worker", 1, "Healthy")
	h := rolloutHandler(0, r, rs, p, canaryService("x", "worker"), nsWith("x", "true"))
	denied429(t, h.Handle(context.Background(), req(p)))

	got := &corev1.Pod{}
	if err := h.Client.Get(context.Background(), types.NamespacedName{Namespace: "x", Name: p.Name}, got); err != nil {
		t.Fatal(err)
	}
	if _, ok := got.Labels[surge.RolloutHashLabel]; ok {
		t.Error("rollouts-pod-template-hash must be removed")
	}
	if got.Labels[surge.LabelFor] != "worker" || got.Labels[surge.LabelKind] != surge.KindRollout || got.Labels["app"] != "worker" {
		t.Errorf("unexpected labels after detach: %v", got.Labels)
	}
}

func TestRollout_ServingServiceOnHash_Allows(t *testing.T) {
	r, rs, p := rolloutChain("x", "worker", 1, "Healthy")
	stable := canaryService("x", "worker")
	stable.Name = "worker-stable"
	allowed(t, rolloutHandler(0, r, rs, p, stable, nsWith("x", "true")).Handle(context.Background(), req(p)))
}

func TestRollout_IstioSubsetOnHash_Allows(t *testing.T) {
	r, rs, p := rolloutChain("x", "worker", 1, "Healthy")
	canary := r.Object["spec"].(map[string]interface{})["strategy"].(map[string]interface{})["canary"].(map[string]interface{})
	canary["trafficRouting"] = map[string]interface{}{"istio": map[string]interface{}{"destinationRule": map[string]interface{}{"name": "worker"}}}
	allowed(t, rolloutHandler(0, r, rs, p, nsWith("x", "true")).Handle(context.Background(), req(p)))
}

func TestRollout_InProgress_Allows(t *testing.T) {
	r, rs, p := rolloutChain("x", "worker", 1, "Progressing")
	allowed(t, rolloutHandler(0, r, rs, p, nsWith("x", "true")).Handle(context.Background(), req(p)))
}

func TestRollout_HealthyFromEarlierGeneration_Allows(t *testing.T) {
	r, rs, p := rolloutChain("x", "worker", 1, "Healthy")
	r.SetGeneration(3)
	allowed(t, rolloutHandler(0, r, rs, p, nsWith("x", "true")).Handle(context.Background(), req(p)))
}

func TestRollout_MultiReplica_Allows(t *testing.T) {
	r, rs, p := rolloutChain("x", "worker", 2, "Healthy")
	allowed(t, rolloutHandler(0, r, rs, p, nsWith("x", "true")).Handle(context.Background(), req(p)))
}

func TestRollout_ReplacementReadyTooRecently_Denies429(t *testing.T) {
	r, _, p := rolloutChain("x", "worker", 1, "Healthy")
	det := surge.MarkDetachedFrom(p, surge.FromRollout(r), time.Now())
	repl := readySince(readyPod("x", "worker-new", "worker", false), time.Now().Add(-5*time.Second))
	denied429(t, rolloutHandler(20*time.Second, r, det, repl).Handle(context.Background(), req(det)))
}

func TestRollout_ReplacementReadyLongEnough_Allows(t *testing.T) {
	r, _, p := rolloutChain("x", "worker", 1, "Healthy")
	det := surge.MarkDetachedFrom(p, surge.FromRollout(r), time.Now())
	repl := readySince(readyPod("x", "worker-new", "worker", false), time.Now().Add(-30*time.Second))
	allowed(t, rolloutHandler(20*time.Second, r, det, repl).Handle(context.Background(), req(det)))
}

func TestRollout_Detached_RolloutGone_Allows(t *testing.T) {
	r, _, p := rolloutChain("x", "worker", 1, "Healthy")
	det := surge.MarkDetachedFrom(p, surge.FromRollout(r), time.Now())
	allowed(t, rolloutHandler(0, det).Handle(context.Background(), req(det)))
}

func TestRollout_UnusableSelector_Allows(t *testing.T) {
	for name, selector := range map[string]interface{}{
		"missing": nil,
		"empty":   map[string]interface{}{},
		"invalid": map[string]interface{}{"matchExpressions": []interface{}{map[string]interface{}{"key": "app", "operator": "Bogus"}}},
	} {
		t.Run(name, func(t *testing.T) {
			r, rs, p := rolloutChain("x", "worker", 1, "Healthy")
			spec := r.Object["spec"].(map[string]interface{})
			delete(spec, "selector")
			if selector != nil {
				spec["selector"] = selector
			}
			allowed(t, rolloutHandler(0, r, rs, p, nsWith("x", "true")).Handle(context.Background(), req(p)))
		})
	}
}
