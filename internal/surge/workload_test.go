package surge

import (
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func TestPodReadyFor_NotReadyLongAgo_False(t *testing.T) {
	now := time.Now()
	pod := &corev1.Pod{Status: corev1.PodStatus{Conditions: []corev1.PodCondition{{
		Type: corev1.PodReady, Status: corev1.ConditionFalse, LastTransitionTime: metav1.NewTime(now.Add(-time.Hour)),
	}}}}
	if PodReadyFor(pod, 20*time.Second, now) {
		t.Error("a pod that went NotReady long ago is not ready")
	}
}

func TestFromRollout_NoReplicas_DefaultsToOne(t *testing.T) {
	rollout := &unstructured.Unstructured{Object: map[string]interface{}{"spec": map[string]interface{}{}}}
	if got := FromRollout(rollout).Replicas; got != 1 {
		t.Errorf("Replicas = %d, want 1 (the Rollout API default)", got)
	}
}
