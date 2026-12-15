// Package webhook makes vendor-native manifests work with the unified resource
// model.
//
// It does two things, both narrowly scoped:
//
//  1. Resource alias rewrite: `limits: nvidia.com/gpu: 1` becomes
//     `limits: accelerator.com/gpu: 1` so a migration does not require editing
//     every workload at once (ADR-0001).
//  2. Toleration injection: pods that request an accelerator get the taint
//     toleration for dedicated accelerator nodes, if the node pool uses one.
//
// It deliberately does NOT validate hardware availability — that is the
// scheduler's job and duplicating it here produces rejections with no remedy.
package webhook

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"

	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apiresource "k8s.io/apimachinery/pkg/api/resource"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	accelv1 "github.com/liqcui/universal-gpu-operator/api/v1alpha1"
	"github.com/liqcui/universal-gpu-operator/pkg/resource"
	"github.com/liqcui/universal-gpu-operator/pkg/vendors"
)

// markedRequest is the annotation the webhook adds when it changed something, so
// that `kubectl get pod -o yaml` explains the rewrite.
const markedRequest = resource.LabelPrefix + "rewritten"

// Handler is the pod mutating admission handler.
type Handler struct {
	Client    client.Client
	Decoder   admission.Decoder
	Namespace string
}

// New builds the handler.
func New(c client.Client, namespace string) *Handler {
	return &Handler{Client: c, Namespace: namespace}
}

// InjectDecoder implements admission.DecoderInjector.
func (h *Handler) InjectDecoder(d *admission.Decoder) error {
	h.Decoder = *d
	return nil
}

// Handle implements admission.Handler.
func (h *Handler) Handle(ctx context.Context, req admission.Request) admission.Response {
	if req.Operation != admissionv1.Create {
		return admission.Allowed("only create is mutated")
	}

	pod := &corev1.Pod{}
	if err := h.Decoder.Decode(req, pod); err != nil {
		return admission.Errored(http.StatusBadRequest, err)
	}
	if pod.Spec.NodeName != "" {
		// Already assigned (e.g. static pod): rewriting resources now is useless.
		return admission.Allowed("pod already scheduled")
	}

	policy := &accelv1.AcceleratorClusterPolicy{}
	if err := h.Client.Get(ctx, client.ObjectKey{Name: "cluster"}, policy); err != nil {
		if apierrors.IsNotFound(err) {
			return admission.Allowed("no policy: nothing to rewrite")
		}
		// Fail open: an admission outage must not block all pod creation.
		return admission.Allowed("policy read failed: " + err.Error())
	}

	unified := policy.Spec.UnifiedResource
	if unified == "" {
		unified = resource.Unified
	}

	changed := h.rewriteResources(pod, policy, unified)
	if h.injectToleration(pod, unified) {
		changed = true
	}
	if !changed {
		return admission.Allowed("no accelerator resource found")
	}

	marshaled, err := json.Marshal(pod)
	if err != nil {
		return admission.Errored(http.StatusInternalServerError, err)
	}
	return admission.PatchResponseFromRaw(req.Object.Raw, marshaled)
}

// rewriteResources maps native resource names onto the unified one.
//
// Semantics: the values are merged by max, not summed. A pod requesting one
// nvidia.com/gpu and one accelerator.com/gpu wants one card, not two; summing is
// how double-counting bugs start.
func (h *Handler) rewriteResources(pod *corev1.Pod, policy *accelv1.AcceleratorClusterPolicy, unified string) bool {
	aliases := policy.Spec.Compatibility.Aliases
	if len(aliases) == 0 {
		aliases = defaultAliases()
	}
	if !needsRewrite(pod, aliases, unified) {
		return false
	}

	for i := range pod.Spec.Containers {
		rewriteContainer(&pod.Spec.Containers[i], aliases, unified)
	}
	for i := range pod.Spec.InitContainers {
		rewriteContainer(&pod.Spec.InitContainers[i], aliases, unified)
	}
	if pod.Annotations == nil {
		pod.Annotations = map[string]string{}
	}
	pod.Annotations[markedRequest] = "native resource names mapped to " + unified
	return true
}

func rewriteContainer(c *corev1.Container, aliases map[string]string, unified string) {
	for native, target := range aliases {
		if target == "" {
			target = unified
		}
		if c.Resources.Limits != nil {
			if q, ok := c.Resources.Limits[corev1.ResourceName(native)]; ok {
				mergeMax(c.Resources.Limits, target, q)
				delete(c.Resources.Limits, corev1.ResourceName(native))
			}
		}
		if c.Resources.Requests != nil {
			if q, ok := c.Resources.Requests[corev1.ResourceName(native)]; ok {
				// Requests are usually omitted for extended resources; kubelet
				// defaults them to limits. Preserve an explicit request as-is.
				mergeMax(c.Resources.Requests, target, q)
				delete(c.Resources.Requests, corev1.ResourceName(native))
			}
		}
	}
}

// mergeMax keeps the larger of the existing and incoming quantities.
func mergeMax(m corev1.ResourceList, key string, incoming apiresource.Quantity) {
	name := corev1.ResourceName(key)
	if existing, ok := m[name]; ok {
		if incoming.Cmp(existing) > 0 {
			m[name] = incoming
		}
		return
	}
	m[name] = incoming
}

func needsRewrite(pod *corev1.Pod, aliases map[string]string, unified string) bool {
	for _, c := range append(append([]corev1.Container{}, pod.Spec.Containers...), pod.Spec.InitContainers...) {
		for native := range aliases {
			if _, ok := c.Resources.Limits[corev1.ResourceName(native)]; ok {
				return true
			}
			// Requests are checked too. A pod that sets only `requests:
			// nvidia.com/gpu` used to be left alone while rewriteContainer would
			// have rewritten it — the pod then failed to schedule with an
			// "unsupported resource" that the operator claimed it translated.
			if _, ok := c.Resources.Requests[corev1.ResourceName(native)]; ok {
				return true
			}
		}
	}
	return false
}

// injectToleration adds the dedicated-node toleration when the pod asks for an
// accelerator. Only the toleration is injected; no nodeSelector is added because
// that decision belongs to the scheduler (and to the cluster's pool design).
func (h *Handler) injectToleration(pod *corev1.Pod, unified string) bool {
	if !requestsAccelerator(pod, unified) {
		return false
	}
	for _, t := range pod.Spec.Tolerations {
		if t.Key == resource.LabelDedicated {
			return false
		}
	}
	pod.Spec.Tolerations = append(pod.Spec.Tolerations, corev1.Toleration{
		Key:      resource.LabelDedicated,
		Operator: corev1.TolerationOpExists,
		Effect:   corev1.TaintEffectNoSchedule,
	})
	return true
}

func requestsAccelerator(pod *corev1.Pod, unified string) bool {
	for _, c := range pod.Spec.Containers {
		if q, ok := c.Resources.Limits[corev1.ResourceName(unified)]; ok && q.Value() > 0 {
			return true
		}
	}
	return false
}

func defaultAliases() map[string]string {
	out := map[string]string{}
	// Built from the registry, not from a list of vendor names: adding a vendor
	// must not require editing the webhook. An adapter that publishes several
	// ecosystem names (Intel: gpu.intel.com/i915 and .../xe) contributes all of
	// them, which keeps pre-existing manifests schedulable.
	for _, names := range vendors.NativeResources() {
		for _, native := range names {
			out[native] = resource.Unified
		}
	}
	return out
}

// Describe is used in logs to make rewrites attributable.
func (h *Handler) Describe() string {
	return fmt.Sprintf("accelerator admission webhook (namespace hint %s)", h.Namespace)
}
