package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ComponentState toggles one component. Empty means enabled.
type ComponentState string

const (
	ComponentEnabled  ComponentState = "enabled"
	ComponentDisabled ComponentState = "disabled"
	ComponentIgnored  ComponentState = "ignored"
)

// Component states reported by the controller.
const (
	StateReady    = "Ready"
	StateNotReady = "NotReady"
	StateBlocked  = "Blocked"
	StateDisabled = "Disabled"
	StateIgnored  = "Ignored"
	StateError    = "Error"
)

// ComponentSpec is the common shape of every component toggle.
type ComponentSpec struct {
	// +kubebuilder:validation:Enum=enabled;disabled;ignored
	// +optional
	State ComponentState `json:"state,omitempty"`
	// +optional
	Image string `json:"image,omitempty"`
	// +optional
	Version string `json:"version,omitempty"`
	// +optional
	Args []string `json:"args,omitempty"`
	// +optional
	Env map[string]string `json:"env,omitempty"`
	// Privileged allows this component's container to open device nodes.
	//
	// It is OFF by default and exists for one concrete reason: vendor SMI tools
	// (ppu-smi) open /dev/alixpu from userspace, and a device cgroup denies that
	// even though the hostPath is mounted. Allocation itself never needs it —
	// kubelet handles the injected devices. Enable it only when in-container
	// telemetry for such a vendor is required.
	// +optional
	Privileged bool `json:"privileged,omitempty"`
}

// ImageSpec holds the default images.
type ImageSpec struct {
	// Agent runs on every accelerator node.
	// +optional
	Agent string `json:"agent,omitempty"`
	// NodeLabeler runs on every node, including nodes without accelerators.
	// +optional
	NodeLabeler string `json:"nodeLabeler,omitempty"`
	// Validator is a small image able to list /dev.
	// +optional
	Validator string `json:"validator,omitempty"`
}

// ResourceMode decides which resource names a node advertises.
//
// A card is advertised under exactly one name per node. Publishing two names for
// the same card makes kubelet report twice the capacity, and then two pods — one
// asking for each name — can be handed the same card. That is why this is a mode
// and not two independent booleans.
type ResourceMode string

const (
	// ResourceModeNative (default) advertises each vendor's own names:
	// nvidia.com/gpu, amd.com/gpu, huawei.com/Ascend910, alibabacloud.com/ppu,
	// gpu.intel.com/i915|xe, metax-tech.com/gpu.
	//
	// It is the default because the resource name is what carries vendor and SKU
	// semantics: an inference service pinned to nvidia.com/gpu must not silently
	// land on a PPU. Model-level constraints ride on the labels the labeler
	// writes (accelerator.com/model, ...), see docs/architecture/0007.
	ResourceModeNative ResourceMode = "native"
	// ResourceModeUnified advertises accelerator.com/gpu for every card. Vendor
	// names are not advertised at all in this mode; use RewriteAliases to keep
	// old manifests schedulable.
	ResourceModeUnified ResourceMode = "unified"
)

// CompatibilitySpec controls the resource-name model (ADR-0001).
type CompatibilitySpec struct {
	// Mode is native (default) or unified.
	// +kubebuilder:validation:Enum=native;unified
	// +optional
	Mode ResourceMode `json:"mode,omitempty"`
	// RewriteAliases makes the admission webhook rewrite native resource names
	// into the unified one. Only honoured in unified mode: in native mode the
	// native name is the contract, and rewriting it would make a perfectly
	// schedulable pod unschedulable.
	// +optional
	RewriteAliases bool `json:"rewriteAliases,omitempty"`
	// Aliases overrides the rewrite table (default: every name the adapters
	// declare). A target is always the unified resource.
	// +optional
	Aliases map[string]string `json:"aliases,omitempty"`
}

// DriverPolicy is the cluster-wide default driver behaviour.
type DriverPolicy struct {
	// Mode is validate (default) or managed. managed is not implemented in this
	// build for any vendor (ADR-0005).
	// +kubebuilder:validation:Enum=validate;managed
	// +optional
	Mode string `json:"mode,omitempty"`
	// MinVersions per vendor, e.g. {"theader": "2.3.0"}.
	// +optional
	MinVersions map[string]string `json:"minVersions,omitempty"`
}

// SchedulingSpec controls the optional scheduler extender.
type SchedulingSpec struct {
	// Enabled turns on the extender's scoring bonuses. The HTTP server itself is
	// started by the manager's --extender-addr flag, because wiring an extender
	// into kube-scheduler is a cluster-wide config change that this operator must
	// not perform implicitly. With enabled=false the handler still answers (so a
	// mis-ordered rollout does not fail pods) but scores everything neutral.
	// +optional
	Enabled bool `json:"enabled,omitempty"`
	// PreferSameVendor scores nodes that match the pod's existing vendor
	// annotation, which keeps a multi-pod job on homogeneous hardware.
	// +optional
	PreferSameVendor bool `json:"preferSameVendor,omitempty"`
	// PreferNUMA scores nodes where the requested number of cards fit on one
	// NUMA node.
	// +optional
	PreferNUMA bool `json:"preferNUMA,omitempty"`
}

// AcceleratorClusterPolicySpec is the desired state of the whole stack.
type AcceleratorClusterPolicySpec struct {
	// UnifiedResource defaults to accelerator.com/gpu.
	// +optional
	UnifiedResource string `json:"unifiedResource,omitempty"`
	// Namespace is where components are installed.
	// +optional
	Namespace string `json:"namespace,omitempty"`

	// +optional
	Images ImageSpec `json:"images,omitempty"`
	// +optional
	Compatibility CompatibilitySpec `json:"compatibility,omitempty"`
	// +optional
	Driver DriverPolicy `json:"driver,omitempty"`
	// +optional
	Scheduling SchedulingSpec `json:"scheduling,omitempty"`

	// Components toggles the eight components by name:
	// nodeFeature, driver, runtime, devicePlugin, labeler, topology, metrics,
	// validator.
	// +optional
	Components map[string]ComponentSpec `json:"components,omitempty"`

	// NodeFeature configures the NFD integration. NFD is an external cluster
	// service: this operator renders a NodeFeatureRule into it, and can
	// optionally teach the worker which PCI classes to publish.
	// +optional
	NodeFeature NodeFeatureSpec `json:"nodeFeature,omitempty"`

	// Vendors overrides per vendor, e.g. {"theader": {"enabled": true}}.
	// +optional
	Vendors map[string]VendorSpec `json:"vendors,omitempty"`
}

// NodeFeatureSpec controls how this operator talks to node-feature-discovery.
type NodeFeatureSpec struct {
	// NFDNamespace is where NFD's worker ConfigMap lives. Defaults to
	// node-feature-discovery, the namespace the upstream manifests use.
	// +optional
	NFDNamespace string `json:"nfdNamespace,omitempty"`

	// SyncWorkerConfig merges this operator's PCI requirements (the "03" display
	// class) into NFD's own nfd-worker-conf ConfigMap.
	//
	// OFF by default, because it edits a component this operator does not own:
	// whoever installs NFD owns that file. It exists for two real cases — an NFD
	// installed with a narrowed deviceClassWhitelist, and clusters where the admin
	// wants the GPU operator to keep the GPU-relevant classes current. When off,
	// the operator still reports the requirement in nodeFeature's status message so
	// the failure is diagnosable instead of silent.
	// +optional
	SyncWorkerConfig bool `json:"syncWorkerConfig,omitempty"`
}

// VendorSpec is a per-vendor override. New vendors do not change the CRD schema;
// they add keys here, which is why this is a map and not a struct.
//
// Deliberately absent: per-vendor image/version/args/env. One DaemonSet runs the
// agent and it carries every compiled-in adapter, so "the image for vendor X" has
// no meaning that could be honoured. Adapter-scoped tuning travels through
// NodeContext.Facts (populated from the agent's own flags) — a real mechanism
// instead of a field that is silently ignored.
type VendorSpec struct {
	// Enabled defaults to true.
	// +optional
	Enabled *bool `json:"enabled,omitempty"`
	// DriverMode overrides the cluster driver mode for this vendor. managed is
	// accepted and then explicitly refused by the agent (ADR-0005), so an operator
	// who asked for managed installation gets a loud node-level reason.
	// +kubebuilder:validation:Enum=validate;managed
	// +optional
	DriverMode string `json:"driverMode,omitempty"`
}

// ComponentStatus is one component's observed state.
type ComponentStatus struct {
	Name    string `json:"name"`
	State   string `json:"state"`
	Reason  string `json:"reason,omitempty"`
	Message string `json:"message,omitempty"`
	Ready   int32  `json:"ready,omitempty"`
	Desired int32  `json:"desired,omitempty"`

	UpdatedAt metav1.Time `json:"updatedAt,omitempty"`
}

// NodeSummary aggregates node facts.
type NodeSummary struct {
	Total     int32            `json:"total,omitempty"`
	Installed int32            `json:"installed,omitempty"`
	Ready     int32            `json:"ready,omitempty"`
	Devices   int32            `json:"devices,omitempty"`
	ByVendor  map[string]int32 `json:"byVendor,omitempty"`
}

// AcceleratorClusterPolicyStatus is the observed state.
type AcceleratorClusterPolicyStatus struct {
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// +optional
	Phase string `json:"phase,omitempty"`
	// +optional
	Components []ComponentStatus `json:"components,omitempty"`
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
	// +optional
	Nodes NodeSummary `json:"nodes,omitempty"`
	// +optional
	LastReconcileTime metav1.Time `json:"lastReconcileTime,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster,shortName=acp
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Nodes",type=integer,JSONPath=`.status.nodes.installed`
// +kubebuilder:printcolumn:name="Devices",type=integer,JSONPath=`.status.nodes.devices`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// AcceleratorClusterPolicy is a cluster-scoped singleton named "cluster".
type AcceleratorClusterPolicy struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   AcceleratorClusterPolicySpec   `json:"spec,omitempty"`
	Status AcceleratorClusterPolicyStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// AcceleratorClusterPolicyList is a list of policies.
type AcceleratorClusterPolicyList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []AcceleratorClusterPolicy `json:"items"`
}
