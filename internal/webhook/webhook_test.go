package webhook

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	apiresource "k8s.io/apimachinery/pkg/api/resource"

	accelv1 "github.com/liqcui/universal-gpu-operator/api/v1alpha1"
	"github.com/liqcui/universal-gpu-operator/pkg/resource"
	// The default alias table is built from the compile-time registry, so the test
	// binary must link the adapters exactly as cmd/manager does.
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

func policy(aliases map[string]string) *accelv1.AcceleratorClusterPolicy {
	p := &accelv1.AcceleratorClusterPolicy{}
	p.Spec.Compatibility.Aliases = aliases
	return p
}

// The single most dangerous thing this webhook can do is double-count. A pod that
// asks for one native card and one unified card wants one card; summing them to
// two is how a cluster silently runs out of capacity while the scheduler insists
// it is fine.
func TestRewriteMergesByMaxNotSum(t *testing.T) {
	h := &Handler{}
	pod := podWith(map[corev1.ResourceName]string{
		"nvidia.com/gpu":      "1",
		resource.Unified:      "4",
		corev1.ResourceCPU:    "2",
		corev1.ResourceMemory: "1Gi",
	})

	if !h.rewriteResources(pod, policy(nil), resource.Unified) {
		t.Fatal("want a rewrite")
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

func TestRewriteNativeOnly(t *testing.T) {
	h := &Handler{}
	pod := podWith(map[corev1.ResourceName]string{"alibabacloud.com/ppu": "2"})

	if !h.rewriteResources(pod, policy(nil), resource.Unified) {
		t.Fatal("want a rewrite")
	}
	got := pod.Spec.Containers[0].Resources.Limits
	if q := got[corev1.ResourceName(resource.Unified)]; q.Value() != 2 {
		t.Errorf("want unified=2, got %d", q.Value())
	}
}

// Pods with no accelerator request must come back byte-identical: the webhook sees
// every pod in the cluster, and touching all of them would be a cluster-wide diff.
func TestNoRewriteWhenNothingRequested(t *testing.T) {
	h := &Handler{}
	pod := podWith(map[corev1.ResourceName]string{corev1.ResourceCPU: "1"})

	if h.rewriteResources(pod, policy(nil), resource.Unified) {
		t.Fatal("want no rewrite")
	}
	if len(pod.Annotations) != 0 {
		t.Errorf("want no annotations, got %v", pod.Annotations)
	}
}

// A policy that defines its own alias table overrides the built-in one, so a
// vendor with a non-standard resource name (or a renamed CRD-era name) works
// without a code change.
func TestCustomAliasesOverrideDefaults(t *testing.T) {
	h := &Handler{}
	pod := podWith(map[corev1.ResourceName]string{"acme.com/npu": "8"})

	custom := policy(map[string]string{"acme.com/npu": resource.Unified})
	if !h.rewriteResources(pod, custom, resource.Unified) {
		t.Fatal("want a rewrite with the custom alias table")
	}

	// With the default table the same pod is left alone, proving the override is
	// what did the work.
	other := podWith(map[corev1.ResourceName]string{"acme.com/npu": "8"})
	if h.rewriteResources(other, policy(nil), resource.Unified) {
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

	if !h.rewriteResources(pod, policy(nil), resource.Unified) {
		t.Fatal("want a rewrite for an init container request")
	}
	if _, still := pod.Spec.InitContainers[0].Resources.Limits["amd.com/gpu"]; still {
		t.Error("init container still requests the native name")
	}
}

// Tolerance injection is the other half of the webhook, and it is intentionally
// one-way: it adds the toleration, never a nodeSelector, because pinning a pod to
// a pool is the cluster's decision.
func TestInjectToleration(t *testing.T) {
	h := &Handler{}
	pod := podWith(map[corev1.ResourceName]string{resource.Unified: "1"})

	if !h.injectToleration(pod, resource.Unified) {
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
	if h.injectToleration(pod, resource.Unified) {
		t.Error("want no second injection")
	}
	if len(pod.Spec.Tolerations) != 1 {
		t.Errorf("want 1 toleration, got %d", len(pod.Spec.Tolerations))
	}
}

func TestNoTolerationForNonAcceleratorPod(t *testing.T) {
	h := &Handler{}
	pod := podWith(map[corev1.ResourceName]string{corev1.ResourceCPU: "1"})
	if h.injectToleration(pod, resource.Unified) {
		t.Error("a CPU-only pod must not get an accelerator toleration")
	}
}
