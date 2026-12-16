package controller

import (
	"context"
	"testing"
	"time"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/lhns/kube-ha-surge/internal/surge"
	"github.com/lhns/kube-ha-surge/internal/workload"
)

func i32(i int32) *int32 { return &i }

func dep(ns, name string) *appsv1.Deployment {
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Spec: appsv1.DeploymentSpec{
			Replicas: i32(1),
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": name}},
		},
	}
}

func detachedPod(ns, name, app string) *corev1.Pod {
	return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name: name, Namespace: ns,
		Labels: map[string]string{"app": app, surge.LabelDetached: "true", surge.LabelFor: app},
	}}
}

func readyRSPod(ns, name, app string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, Labels: map[string]string{"app": app, "pod-template-hash": "H"}},
		Status:     corev1.PodStatus{Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}},
	}
}

func reconcileOnce(objs ...client.Object) (client.Client, error) {
	return reconcileWithMinReady(0, objs...)
}

func reconcileWithMinReady(minReady time.Duration, objs ...client.Object) (client.Client, error) {
	c := fake.NewClientBuilder().WithScheme(clientgoscheme.Scheme).WithObjects(objs...).Build()
	r := NewDetachReconciler(c, minReady, logr.Discard())
	_, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Namespace: "x", Name: "cover"}})
	return c, err
}

func exists(t *testing.T, c client.Client, name string) bool {
	t.Helper()
	err := c.Get(context.Background(), types.NamespacedName{Namespace: "x", Name: name}, &corev1.Pod{})
	if err != nil && !apierrors.IsNotFound(err) {
		t.Fatal(err)
	}
	return err == nil
}

func TestReconcile_ReplacementReady_DeletesCover(t *testing.T) {
	c, err := reconcileOnce(dep("x", "web"), detachedPod("x", "cover", "web"), readyRSPod("x", "web-new", "web"))
	if err != nil {
		t.Fatal(err)
	}
	if exists(t, c, "cover") {
		t.Error("cover should be deleted once a Ready replacement exists")
	}
}

func TestReconcile_NoReplacement_KeepsCover(t *testing.T) {
	c, err := reconcileOnce(dep("x", "web"), detachedPod("x", "cover", "web"))
	if err != nil {
		t.Fatal(err)
	}
	if !exists(t, c, "cover") {
		t.Error("cover must be kept while no replacement is Ready (it's the only thing serving)")
	}
}

func TestReconcile_DeploymentGone_DeletesCover(t *testing.T) {
	c, err := reconcileOnce(detachedPod("x", "cover", "web")) // no Deployment
	if err != nil {
		t.Fatal(err)
	}
	if exists(t, c, "cover") {
		t.Error("orphan cover (deployment gone) should be deleted")
	}
}

func TestReconcile_NotDetached_Ignored(t *testing.T) {
	// a normal pod named "cover" should be left alone
	plain := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "cover", Namespace: "x", Labels: map[string]string{"app": "web"}}}
	c, err := reconcileOnce(dep("x", "web"), plain)
	if err != nil {
		t.Fatal(err)
	}
	if !exists(t, c, "cover") {
		t.Error("non-detached pod must not be touched")
	}
}

func healthyRollout(ns, name string) *unstructured.Unstructured {
	rollout := &unstructured.Unstructured{Object: map[string]interface{}{
		"spec":   map[string]interface{}{"replicas": int64(1), "selector": map[string]interface{}{"matchLabels": map[string]interface{}{"app": name}}},
		"status": map[string]interface{}{"phase": "Healthy"},
	}}
	rollout.SetGroupVersionKind(workload.RolloutGVK)
	rollout.SetNamespace(ns)
	rollout.SetName(name)
	return rollout
}

func rolloutCover(ns, app string) *corev1.Pod {
	cover := detachedPod(ns, "cover", app)
	cover.Labels[surge.LabelKind] = surge.KindRollout
	return cover
}

func TestReconcile_RolloutReplacementReady_DeletesCover(t *testing.T) {
	c, err := reconcileOnce(healthyRollout("x", "worker"), rolloutCover("x", "worker"), readyRSPod("x", "worker-new", "worker"))
	if err != nil {
		t.Fatal(err)
	}
	if exists(t, c, "cover") {
		t.Error("cover should be deleted once the Rollout's replacement is Ready")
	}
}

func TestReconcile_RolloutNoReplacement_KeepsCover(t *testing.T) {
	c, err := reconcileOnce(healthyRollout("x", "worker"), rolloutCover("x", "worker"))
	if err != nil {
		t.Fatal(err)
	}
	if !exists(t, c, "cover") {
		t.Error("cover must be kept while the Rollout has no Ready replacement")
	}
}

func TestReconcile_ReplacementReadyTooRecently_KeepsCover(t *testing.T) {
	fresh := readyRSPod("x", "web-new", "web")
	fresh.Status.Conditions[0].LastTransitionTime = metav1.NewTime(time.Now().Add(-5 * time.Second))
	c, err := reconcileWithMinReady(20*time.Second, dep("x", "web"), detachedPod("x", "cover", "web"), fresh)
	if err != nil {
		t.Fatal(err)
	}
	if !exists(t, c, "cover") {
		t.Error("cover must be kept until the replacement has been Ready for minReady")
	}
}

func expressionSelector(app string) map[string]interface{} {
	return map[string]interface{}{"matchExpressions": []interface{}{
		map[string]interface{}{"key": "app", "operator": "In", "values": []interface{}{app}},
	}}
}

func TestReconcile_RolloutExpressionSelector_IgnoresUnrelatedPod(t *testing.T) {
	rollout := healthyRollout("x", "worker")
	rollout.Object["spec"].(map[string]interface{})["selector"] = expressionSelector("worker")
	c, err := reconcileOnce(rollout, rolloutCover("x", "worker"), readyRSPod("x", "other", "other"))
	if err != nil {
		t.Fatal(err)
	}
	if !exists(t, c, "cover") {
		t.Error("an unrelated Ready pod must not count as the replacement")
	}
}

func TestReconcile_RolloutExpressionSelector_ReplacementReady_DeletesCover(t *testing.T) {
	rollout := healthyRollout("x", "worker")
	rollout.Object["spec"].(map[string]interface{})["selector"] = expressionSelector("worker")
	c, err := reconcileOnce(rollout, rolloutCover("x", "worker"), readyRSPod("x", "worker-new", "worker"))
	if err != nil {
		t.Fatal(err)
	}
	if exists(t, c, "cover") {
		t.Error("cover should be deleted once a pod matching the expression is Ready")
	}
}

func TestReconcile_DeploymentExpressionSelector_IgnoresUnrelatedPod(t *testing.T) {
	d := dep("x", "web")
	d.Spec.Selector = &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{
		{Key: "app", Operator: metav1.LabelSelectorOpIn, Values: []string{"web"}},
	}}
	c, err := reconcileOnce(d, detachedPod("x", "cover", "web"), readyRSPod("x", "other", "other"))
	if err != nil {
		t.Fatal(err)
	}
	if !exists(t, c, "cover") {
		t.Error("an unrelated Ready pod must not count as the replacement")
	}
}
