// Package resource is the single place where the operator's own external names are
// defined: the unified resource, the label family and the topology annotation.
//
// What is deliberately NOT here: the vendor-native resource names
// (nvidia.com/gpu, gpu.intel.com/xe, ...). Those belong to the adapters and are
// reached through vendors.NativeResources(); a table in core code would mean every
// new vendor edits the webhook, which is exactly the coupling this design forbids.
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

	// AnnotationModel is the pod-side hardware request: "only place me on this
	// accelerator model". It reuses the label key on purpose — one name for one
	// concept, so a runbook and a pod spec cannot drift apart.
	//
	// This is what makes heterogeneous clusters usable for inference services:
	// the resource name picks the vendor, the model annotation (or a nodeSelector on
	// LabelModel/LabelProduct) picks the SKU. Comma-separated values are an OR, and
	// a trailing "*" is a prefix match ("A100*" matches "A100-SXM4-80GB").
	AnnotationModel = LabelModel
)

// Label joins the operator prefix with a key, so callers never concatenate.
func Label(key string) string { return LabelPrefix + key }

// TrimVendorPrefix removes the "accelerator.com/" prefix from a label key.
func TrimVendorPrefix(key string) string {
	return strings.TrimPrefix(key, LabelPrefix)
}
