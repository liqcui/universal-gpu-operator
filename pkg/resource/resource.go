// Package resource is the single place where the operator's external names are
// defined: the unified resource, the label keys, the topology annotation, and
// the mapping from native vendor resource names to the unified one.
//
// Everything else in the codebase imports these constants. That is enforced by
// review, not by the compiler, but the rule is simple: `grep -r '"nvidia.com/gpu"'`
// must only hit the vendor adapter and its tests. A second occurrence means the
// naming contract has leaked.
package resource

import "strings"

const (
	// GroupDomain is the prefix of every label this operator writes.
	GroupDomain = "accelerator.com"

	// Unified is the only scheduling resource. See ADR-0001 for why native
	// names are aliases instead of first-class resources.
	Unified = "accelerator.com/gpu"

	// LabelPrefix is the label family shared by every vendor.
	LabelPrefix = GroupDomain + "/"

	// AnnotationTopology carries the NUMA grouping payload.
	AnnotationTopology = LabelPrefix + "topology"

	// Labels written on every node, including nodes without accelerators.
	LabelInstalled = LabelPrefix + "installed"
	LabelReady     = LabelPrefix + "ready"
	LabelCount     = LabelPrefix + "count"
	LabelVendor    = LabelPrefix + "vendor"
	LabelModel     = LabelPrefix + "model"
	LabelProduct   = LabelPrefix + "product"
	LabelMemory    = LabelPrefix + "memory"
	LabelMixed     = LabelPrefix + "mixed"
	LabelPartition = LabelPrefix + "partition"

	// LabelDevice marks nodes that have accelerator PCI functions. Written by
	// the NodeFeatureRule, consumed by the agent's nodeSelector.
	LabelDevice = LabelPrefix + "device"

	// LabelDedicated is applied to nodes reserved for accelerator workloads,
	// which the webhook uses to inject the matching toleration.
	LabelDedicated = LabelPrefix + "dedicated"
)

// nativeResources maps vendor IDs to their ecosystem-native resource names.
//
// These are used in exactly two places: the optional native alias endpoint, and
// the admission webhook's alias rewrite. Never schedule on them directly.
var nativeResources = map[string]string{
	"nvidia":  "nvidia.com/gpu",
	"amd":     "amd.com/gpu",
	"ascend":  "huawei.com/Ascend910",
	"theader": "alibabacloud.com/ppu",
	"metax":   "metax-tech.com/gpu",
}

// NativeResource returns the native resource name for a vendor, or "".
func NativeResource(vendorID string) string { return nativeResources[vendorID] }

// VendorForNativeResource is the inverse lookup used by the webhook.
func VendorForNativeResource(name string) (string, bool) {
	for v, r := range nativeResources {
		if r == name {
			return v, true
		}
	}
	return "", false
}

// NativeResourceTable returns a copy of the alias table for status reporting.
func NativeResourceTable() map[string]string {
	out := make(map[string]string, len(nativeResources))
	for k, v := range nativeResources {
		out[k] = v
	}
	return out
}

// IsNativeResource reports whether name is one of the known vendor resources.
func IsNativeResource(name string) bool {
	_, ok := VendorForNativeResource(name)
	return ok
}

// Label joins the operator prefix with a key, so callers never concatenate.
func Label(key string) string { return LabelPrefix + key }

// TrimVendorPrefix removes the "accelerator.com/" prefix from a label key.
func TrimVendorPrefix(key string) string {
	return strings.TrimPrefix(key, LabelPrefix)
}
