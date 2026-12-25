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
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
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
	Client  client.Client
	Decoder admission.Decoder
	// decoderOK records whether a usable decoder was injected.
	//
	// admission.Decoder is an interface, and the framework injects whatever it has
	// as a *pointer to an interface*: when it has none, *d is nil. Assigning that
	// leaves h.Decoder nil, and the first Decode call panics — which the API server
	// reports as "admission webhook denied the request: panic: invalid memory
	// address". A handler that cannot decode must fail open instead.
	decoderOK bool
	Namespace string
}

// decodeScheme exists so the handler can decode a Pod without depending on the
// framework injecting a decoder.
//
// The server only injects one when it was created with a Scheme; a custom
// webhook.NewServer(...) built in main is not, so the injected decoder was nil and
// the admission path either panicked or silently did nothing. Decoding a pod needs
// nothing but the core types, so the handler owns that scheme itself.
var decodeScheme = func() *runtime.Scheme {
	s := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(s)
	return s
}()

// New builds the handler.
func New(c client.Client, namespace string) *Handler {
	h := &Handler{Client: c, Namespace: namespace}
	if d := admission.NewDecoder(decodeScheme); d != nil {
		h.Decoder = d
		h.decoderOK = true
	}
	return h
}

// InjectDecoder implements admission.DecoderInjector.
func (h *Handler) InjectDecoder(d *admission.Decoder) error {
	if d == nil || *d == nil {
		h.decoderOK = false
		return nil
	}
	h.Decoder = *d
	h.decoderOK = true
	return nil
}

// InjectScheme implements admission.SchemeInjector: given the scheme, this handler
// builds its own decoder instead of depending on the wrapper having one.
func (h *Handler) InjectScheme(s *runtime.Scheme) error {
	if s == nil {
		return nil
	}
	d := admission.NewDecoder(s)
	if d == nil {
		return nil
	}
	h.Decoder = d
	h.decoderOK = true
	return nil
}

// Handle implements admission.Handler.
func (h *Handler) Handle(ctx context.Context, req admission.Request) admission.Response {
	if req.Operation != admissionv1.Create {
		return admission.Allowed("only create is mutated")
	}
	if !h.decoderOK {
		// Fail open: an admission outage must never block pod creation.
		return admission.Allowed("no decoder injected: nothing to rewrite")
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
	if h.injectToleration(pod, acceleratorResourceNames(unified)) {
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

// rewriteResources maps native resource names onto the unified one — only when the
// cluster is actually in unified mode.
//
// In native mode (the default) the vendor name *is* the contract: nvidia.com/gpu
// advertises nvidia cards and nothing else. Rewriting it there would silently move
// a workload onto different hardware than the one its manifest named, which is
// exactly the mistake the native-first model exists to prevent.
//
// Semantics when it does run: values are merged by max, not summed. A pod asking
// for one nvidia.com/gpu and one accelerator.com/gpu wants one card, not two.
func (h *Handler) rewriteResources(pod *corev1.Pod, policy *accelv1.AcceleratorClusterPolicy, unified string) bool {
	if !rewriteEnabled(policy) {
		return false
	}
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

// rewriteEnabled is true only when the policy asks for unified resources *and*
// accepts the admission rewrite. Opting into unified mode without the rewrite is
// legal (a cluster may migrate by editing manifests), it just does not translate
// anything automatically.
func rewriteEnabled(policy *accelv1.AcceleratorClusterPolicy) bool {
	if policy == nil {
		return false
	}
	return policy.Spec.Compatibility.Mode == accelv1.ResourceModeUnified &&
		policy.Spec.Compatibility.RewriteAliases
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
//
// The check covers every resource name this build knows — unified plus each
// adapter's native names — because in native mode a GPU pod never mentions the
// unified name at all.
func (h *Handler) injectToleration(pod *corev1.Pod, resources map[string]bool) bool {
	if !requestsAccelerator(pod, resources) {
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

func requestsAccelerator(pod *corev1.Pod, resources map[string]bool) bool {
	containers := append([]corev1.Container{}, pod.Spec.Containers...)
	containers = append(containers, pod.Spec.InitContainers...)
	for _, c := range containers {
		for name := range resources {
			if q, ok := c.Resources.Limits[corev1.ResourceName(name)]; ok && q.Value() > 0 {
				return true
			}
		}
	}
	return false
}

// acceleratorResourceNames is the set of names that mean "this pod wants a card".
func acceleratorResourceNames(unified string) map[string]bool {
	out := map[string]bool{unified: true, resource.Unified: true}
	for _, names := range vendors.NativeResources() {
		for _, n := range names {
			out[n] = true
		}
	}
	return out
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
