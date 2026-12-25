package webhook

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	apiresource "k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	accelv1 "github.com/liqcui/universal-gpu-operator/api/v1alpha1"
	"github.com/liqcui/universal-gpu-operator/pkg/resource"
	// The alias table and the "does this pod want a card" set are built from the
	// compile-time registry, so the test binary must link the adapters exactly as
	// cmd/manager does.
	_ "github.com/liqcui/universal-gpu-operator/pkg/vendors/all"
)

func podWith(limits map[corev1.ResourceName]string) *corev1.Pod {
	res := corev1.ResourceList{}
	for name, q := range limits {
		res[name] = apiresource.MustParse(q)
	}
	return &corev1.Pod{Spec: corev1.PodSpec{Containers: []corev1.Container{{
		Name:      "main",
		Resources: corev1.ResourceRequirements{Limits: res},
	}}}}
}

// nativePolicy is the default: vendor resource names, no rewriting.
func nativePolicy() *accelv1.AcceleratorClusterPolicy {
	return &accelv1.AcceleratorClusterPolicy{}
}

// unifiedPolicy opts into the unified model, optionally with the admission rewrite.
func unifiedPolicy(rewrite bool, aliases map[string]string) *accelv1.AcceleratorClusterPolicy {
	p := &accelv1.AcceleratorClusterPolicy{}
	p.Spec.Compatibility.Mode = accelv1.ResourceModeUnified
	p.Spec.Compatibility.RewriteAliases = rewrite
	p.Spec.Compatibility.Aliases = aliases
	return p
}

// The native-first model is the default for a reason: rewriting nvidia.com/gpu into
// accelerator.com/gpu would silently move an NVIDIA-pinned workload onto whatever
// hardware the unified resource happens to offer. Native mode must therefore be a
// no-op, even though the alias table is fully known.
func TestNativeModeDoesNotRewrite(t *testing.T) {
	h := &Handler{}
	pod := podWith(map[corev1.ResourceName]string{"nvidia.com/gpu": "1"})

	if h.rewriteResources(pod, nativePolicy(), resource.Unified) {
		t.Fatal("native mode must not rewrite nvidia.com/gpu: the name is the hardware contract")
	}
	if _, ok := pod.Spec.Containers[0].Resources.Limits["nvidia.com/gpu"]; !ok {
		t.Fatal("the native resource name was modified in native mode")
	}
}

// Unified mode without the rewrite is legal (migrate by editing manifests), it just
// does not translate anything automatically.
func TestUnifiedModeWithoutRewriteIsNoOp(t *testing.T) {
	h := &Handler{}
	pod := podWith(map[corev1.ResourceName]string{"nvidia.com/gpu": "1"})

	if h.rewriteResources(pod, unifiedPolicy(false, nil), resource.Unified) {
		t.Fatal("rewriteAliases=false must not rewrite")
	}
}

// The single most dangerous thing the rewrite can do is double-count. A pod that
// asks for one native card and one unified card wants one card.
func TestRewriteMergesByMaxNotSum(t *testing.T) {
	h := &Handler{}
	pod := podWith(map[corev1.ResourceName]string{
		"nvidia.com/gpu":      "1",
		resource.Unified:      "4",
		corev1.ResourceCPU:    "2",
		corev1.ResourceMemory: "1Gi",
	})

	if !h.rewriteResources(pod, unifiedPolicy(true, nil), resource.Unified) {
		t.Fatal("want a rewrite in unified mode with rewriteAliases=true")
	}

	got := pod.Spec.Containers[0].Resources.Limits
	if _, still := got["nvidia.com/gpu"]; still {
		t.Error("native resource name survived the rewrite")
	}
	if q := got[corev1.ResourceName(resource.Unified)]; q.Value() != 4 {
		t.Errorf("want unified=4 (max of 1 and 4), got %d", q.Value())
	}
	// Non-accelerator resources are untouched. Resending them would be harmless
	// but it makes diffs noisy and hides real changes from review.
	if q := got[corev1.ResourceCPU]; q.Value() != 2 {
		t.Errorf("cpu changed: %d", q.Value())
	}
	if pod.Annotations[markedRequest] == "" {
		t.Error("want the rewrite annotation, otherwise `kubectl get pod -o yaml` cannot explain itself")
	}
}

// The alias table is the registry's, not the webhook's: every name any adapter
// declares must be rewritable, including Intel's two KMD names.
func TestRewriteCoversEveryRegisteredNativeName(t *testing.T) {
	h := &Handler{}
	for _, native := range []string{"nvidia.com/gpu", "amd.com/gpu", "huawei.com/Ascend910", "alibabacloud.com/ppu", "gpu.intel.com/i915", "gpu.intel.com/xe", "metax-tech.com/gpu"} {
		pod := podWith(map[corev1.ResourceName]string{corev1.ResourceName(native): "2"})
		if !h.rewriteResources(pod, unifiedPolicy(true, nil), resource.Unified) {
			t.Errorf("native name %q is not in the rewrite table", native)
			continue
		}
		if q := pod.Spec.Containers[0].Resources.Limits[corev1.ResourceName(resource.Unified)]; q.Value() != 2 {
			t.Errorf("%q was not rewritten to unified=2", native)
		}
	}
}

// Pods with no accelerator request must come back byte-identical: the webhook sees
// every pod in the cluster, and touching all of them would be a cluster-wide diff.
func TestNoRewriteWhenNothingRequested(t *testing.T) {
	h := &Handler{}
	pod := podWith(map[corev1.ResourceName]string{corev1.ResourceCPU: "1"})

	if h.rewriteResources(pod, unifiedPolicy(true, nil), resource.Unified) {
		t.Fatal("want no rewrite")
	}
	if len(pod.Annotations) != 0 {
		t.Errorf("want no annotations, got %v", pod.Annotations)
	}
}

// A policy that defines its own alias table overrides the registry one, so a vendor
// with a non-standard resource name works without a code change.
func TestCustomAliasesOverrideDefaults(t *testing.T) {
	h := &Handler{}
	pod := podWith(map[corev1.ResourceName]string{"acme.com/npu": "8"})

	custom := unifiedPolicy(true, map[string]string{"acme.com/npu": resource.Unified})
	if !h.rewriteResources(pod, custom, resource.Unified) {
		t.Fatal("want a rewrite with the custom alias table")
	}

	// With the default table the same pod is left alone, proving the override is
	// what did the work.
	other := podWith(map[corev1.ResourceName]string{"acme.com/npu": "8"})
	if h.rewriteResources(other, unifiedPolicy(true, nil), resource.Unified) {
		t.Error("default table must not know acme.com/npu")
	}
}

func TestRewriteCoversInitContainers(t *testing.T) {
	h := &Handler{}
	pod := &corev1.Pod{Spec: corev1.PodSpec{
		InitContainers: []corev1.Container{{
			Name: "setup",
			Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
				corev1.ResourceName("amd.com/gpu"): apiresource.MustParse("1"),
			}},
		}},
	}}

	if !h.rewriteResources(pod, unifiedPolicy(true, nil), resource.Unified) {
		t.Fatal("want a rewrite for an init container request")
	}
	if _, still := pod.Spec.InitContainers[0].Resources.Limits["amd.com/gpu"]; still {
		t.Error("init container still requests the native name")
	}
}

// Requests-only pods are rewritten too. Checking only Limits (the earlier
// behaviour) left `requests: nvidia.com/gpu` untranslated, and the pod then failed
// to schedule with an "unsupported resource" the operator claimed to support.
func TestRewriteCoversRequestsOnly(t *testing.T) {
	h := &Handler{}
	pod := &corev1.Pod{Spec: corev1.PodSpec{Containers: []corev1.Container{{
		Name: "main",
		Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{
			corev1.ResourceName("nvidia.com/gpu"): apiresource.MustParse("1"),
		}},
	}}}}

	if !h.rewriteResources(pod, unifiedPolicy(true, nil), resource.Unified) {
		t.Fatal("want a rewrite for a requests-only pod")
	}
	if _, still := pod.Spec.Containers[0].Resources.Requests["nvidia.com/gpu"]; still {
		t.Error("requests still carry the native name")
	}
}

// Tolerance injection is the other half of the webhook, and it is intentionally
// one-way: it adds the toleration, never a nodeSelector, because pinning a pod to
// a pool is the cluster's decision.
func TestInjectToleration(t *testing.T) {
	h := &Handler{}
	pod := podWith(map[corev1.ResourceName]string{resource.Unified: "1"})

	if !h.injectToleration(pod, acceleratorResourceNames(resource.Unified)) {
		t.Fatal("want a toleration")
	}
	if len(pod.Spec.Tolerations) != 1 || pod.Spec.Tolerations[0].Key != resource.LabelDedicated {
		t.Fatalf("want one %s toleration, got %+v", resource.LabelDedicated, pod.Spec.Tolerations)
	}
	if pod.Spec.NodeSelector != nil {
		t.Error("the webhook must not add a nodeSelector")
	}

	// Idempotent: a re-admission (or a pod that already carries it) must not
	// accumulate tolerations.
	if h.injectToleration(pod, acceleratorResourceNames(resource.Unified)) {
		t.Error("want no second injection")
	}
	if len(pod.Spec.Tolerations) != 1 {
		t.Errorf("want 1 toleration, got %d", len(pod.Spec.Tolerations))
	}
}

// In native mode a GPU pod never mentions the unified resource, so the
// "does this pod want a card" check must know the native names too.
func TestTolerationForNativeResourcePod(t *testing.T) {
	h := &Handler{}
	pod := podWith(map[corev1.ResourceName]string{"alibabacloud.com/ppu": "1"})

	if !h.injectToleration(pod, acceleratorResourceNames(resource.Unified)) {
		t.Fatal("a pod asking for a PPU is an accelerator pod")
	}
	if len(pod.Spec.Tolerations) != 1 {
		t.Fatalf("want 1 toleration, got %d", len(pod.Spec.Tolerations))
	}
}

func TestNoTolerationForNonAcceleratorPod(t *testing.T) {
	h := &Handler{}
	pod := podWith(map[corev1.ResourceName]string{corev1.ResourceCPU: "1"})
	if h.injectToleration(pod, acceleratorResourceNames(resource.Unified)) {
		t.Error("a CPU-only pod must not get an accelerator toleration")
	}
}

// Handle is the only entry point that runs in a real cluster, and nothing exercised
// it: the unit tests all called rewriteResources directly. The admission decoder is
// part of Handle, so its wiring stayed untested until the e2e created a real pod.
func TestHandleRewritesPodThroughTheAdmissionDecoder(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := accelv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	policy := unifiedPolicy(true, nil)
	policy.Name = "cluster"
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(policy).Build()

	decoder := admission.NewDecoder(scheme)
	h := New(c, "accelerator-system")
	if err := h.InjectDecoder(&decoder); err != nil {
		t.Fatalf("inject decoder: %v", err)
	}

	pod := podWith(map[corev1.ResourceName]string{"nvidia.com/gpu": "1"})
	pod.Name = "probe"
	pod.Namespace = "default"
	raw, err := json.Marshal(pod)
	if err != nil {
		t.Fatal(err)
	}
	res := h.Handle(context.Background(), admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{
		Operation: admissionv1.Create,
		Resource:  metav1.GroupVersionResource{Group: "", Version: "v1", Resource: "pods"},
		Object:    runtime.RawExtension{Raw: raw},
	}})
	if !res.Allowed {
		t.Fatalf("pod creation must be admitted: %+v", res.Result)
	}
	if len(res.Patches) == 0 {
		t.Fatal("a pod asking for nvidia.com/gpu in unified mode must be patched")
	}
	paths := make([]string, 0, len(res.Patches))
	for _, p := range res.Patches {
		paths = append(paths, p.Path)
	}
	if !strings.Contains(strings.Join(paths, ","), "/limits/accelerator.com~1gpu") {
		t.Fatalf("patch does not touch the unified resource: %v", paths)
	}
}

// The framework owns the decoder and injects it. A nil injection must not take the
// whole admission path down with a nil dereference, which is what "denied the
// request: panic" looks like from the API server side.
func TestInjectDecoderIsNilSafe(t *testing.T) {
	h := New(nil, "accelerator-system")
	if err := h.InjectDecoder(nil); err != nil {
		t.Fatalf("nil decoder must be tolerated: %v", err)
	}
	// The framework injects a pointer to its own interface field, which is nil when
	// it never built a decoder. That is the shape that used to panic.
	var empty admission.Decoder
	if err := h.InjectDecoder(&empty); err != nil {
		t.Fatalf("pointer to nil interface must be tolerated: %v", err)
	}
	res := h.Handle(context.Background(), admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{
		Operation: admissionv1.Create,
	}})
	if !res.Allowed {
		t.Fatalf("a handler without a decoder must fail open, got %+v", res.Result)
	}
}
