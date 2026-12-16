// Package eviction implements the ValidatingWebhook on the pods/eviction
// subresource. For an opted-in single-replica Deployment it detaches the doomed
// pod from its ReplicaSet (so the RS makes a real replacement) and holds the
// eviction with a 429 — which drains retry on natively — until that replacement
// is Ready; the detached pod keeps serving in the meantime. Make-before-break,
// no clone, no scaling.
package eviction

import (
	"context"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"github.com/lhns/kube-ha-surge/internal/surge"
	"github.com/lhns/kube-ha-surge/internal/workload"
)

// Handler decides eviction admission for pods/eviction CREATE.
type Handler struct {
	Client   client.Client
	MaxSurge time.Duration
	// MinReady is how long a replacement must have been Ready before the eviction goes through.
	MinReady time.Duration
	// DefaultEnabled is the bottom of the opt-in cascade (chart .Values.defaultEnabled).
	DefaultEnabled bool
	Log            logr.Logger
	// now is overridable in tests.
	now func() time.Time
}

// NewHandler builds a Handler with a real clock.
func NewHandler(c client.Client, maxSurge, minReady time.Duration, defaultEnabled bool, log logr.Logger) *Handler {
	return &Handler{Client: c, MaxSurge: maxSurge, MinReady: minReady, DefaultEnabled: defaultEnabled, Log: log, now: time.Now}
}

// Handle is the admission entrypoint. Every branch that can't or needn't help
// returns Allowed — the webhook is fail-open by construction so it can never
// wedge a drain.
func (h *Handler) Handle(ctx context.Context, req admission.Request) admission.Response {
	// For the eviction subresource the request name/namespace identify the pod.
	pod := &corev1.Pod{}
	if err := h.Client.Get(ctx, types.NamespacedName{Namespace: req.Namespace, Name: req.Name}, pod); err != nil {
		return admission.Allowed("pod not found")
	}
	log := h.Log.WithValues("pod", req.Name, "namespace", req.Namespace)

	// Retry path: we already detached this pod. Allow once its ReplicaSet
	// replacement is Ready, or once we've waited too long (fail-open).
	if surge.IsDetached(pod) {
		w, err := workload.ForDetached(ctx, h.Client, pod)
		if err != nil {
			return admission.Allowed("target workload gone")
		}
		if ready, _ := workload.ReplacementReady(ctx, h.Client, pod.Namespace, w, h.MinReady, h.now()); ready {
			log.Info("replacement ready, allowing eviction", "workload", w.Name)
			return admission.Allowed("replacement replica ready")
		}
		if at, ok := surge.DetachedAt(pod); ok && h.now().Sub(at) > h.MaxSurge {
			log.Info("detach timeout, failing open", "workload", w.Name)
			return admission.Allowed("replacement did not become ready in time")
		}
		return deny429("ha-surge: replacement replica not ready yet")
	}

	// First eviction: decide whether we can and should cover it.
	w := workload.Owner(ctx, h.Client, pod)
	if w == nil {
		return admission.Allowed("not Deployment- or Rollout-owned")
	}

	// Opt-in cascade: workload annotation > Namespace label > chart default.
	if !surge.ResolveEnabled(w.Annotations[surge.AnnotationEnabled], h.namespaceEnabled(ctx, pod.Namespace), h.DefaultEnabled) {
		return admission.Allowed("not enabled")
	}
	if w.Replicas >= 2 {
		return admission.Allowed("already multi-replica")
	}
	if w.Recreate {
		return admission.Allowed("Recreate strategy; must not run two at once")
	}
	if !w.Settled {
		return admission.Allowed("rollout in progress")
	}
	if !w.Selector.Matches(labels.Set(pod.Labels)) {
		return admission.Allowed("workload selector does not match the pod; cannot recognize a replacement")
	}
	if surge.HasReadWriteOnceVolume(pod, h.pvcAccessModes(ctx, pod)) {
		return admission.Allowed("single-writer (RWO) volume; replacement can't co-mount it")
	}
	if w.SubsetOnHash {
		return admission.Allowed("an Istio DestinationRule selects on the pod template hash; cannot detach safely")
	}
	if h.serviceSelectsOnHash(ctx, pod, w) {
		return admission.Allowed("a Service selects on the pod template hash; cannot detach safely")
	}

	// Detach: strip pod-template-hash so the RS makes a replacement, while the
	// pod keeps its app labels and keeps serving. Hold the eviction until ready.
	patch := client.MergeFrom(pod)
	detached := surge.MarkDetachedFrom(pod, *w, h.now())
	if err := h.Client.Patch(ctx, detached, patch); err != nil {
		log.Error(err, "failed to detach pod, failing open", "workload", w.Name)
		return admission.Allowed("detach failed")
	}
	log.Info("detached pod from ReplicaSet, holding eviction", "workload", w.Name)
	return deny429("ha-surge: bringing up a replacement replica")
}

// serviceSelectsOnHash reports whether any Service in the namespace that would
// route to this pod selects on pod-template-hash — in which case removing that
// label would drop the pod from the Service, so we must not detach.
func (h *Handler) serviceSelectsOnHash(ctx context.Context, pod *corev1.Pod, w *surge.Workload) bool {
	var svcs corev1.ServiceList
	if err := h.Client.List(ctx, &svcs, client.InNamespace(pod.Namespace)); err != nil {
		return false
	}
	for i := range svcs.Items {
		sel := svcs.Items[i].Spec.Selector
		if len(sel) == 0 || w.IgnoredServices[svcs.Items[i].Name] {
			continue
		}
		if _, onHash := sel[w.HashLabel]; onHash && surge.MatchesLabels(pod.Labels, sel) {
			return true
		}
	}
	return false
}

// namespaceEnabled returns the ha-surge `enabled` label on the namespace (empty
// on absent or any lookup error, so a failure falls through to the chart default
// rather than wedging).
func (h *Handler) namespaceEnabled(ctx context.Context, ns string) string {
	n := &corev1.Namespace{}
	if err := h.Client.Get(ctx, types.NamespacedName{Name: ns}, n); err != nil {
		return ""
	}
	return n.Labels[surge.AnnotationEnabled]
}

func (h *Handler) pvcAccessModes(ctx context.Context, pod *corev1.Pod) map[string][]corev1.PersistentVolumeAccessMode {
	out := map[string][]corev1.PersistentVolumeAccessMode{}
	for _, v := range pod.Spec.Volumes {
		if v.PersistentVolumeClaim == nil {
			continue
		}
		name := v.PersistentVolumeClaim.ClaimName
		pvc := &corev1.PersistentVolumeClaim{}
		if err := h.Client.Get(ctx, types.NamespacedName{Namespace: pod.Namespace, Name: name}, pvc); err != nil {
			// Unknown -> treat conservatively as single-writer.
			out[name] = []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}
			continue
		}
		out[name] = pvc.Spec.AccessModes
	}
	return out
}

// deny429 denies the eviction with HTTP 429 TooManyRequests so the draining
// client backs off and retries (the same signal a PodDisruptionBudget uses).
func deny429(msg string) admission.Response {
	return admission.Response{AdmissionResponse: admissionResponseDenied(msg)}
}
