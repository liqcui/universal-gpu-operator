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
}

// ImageSpec holds the default images.
type ImageSpec struct {
	// Agent runs on every accelerator node.
	// +optional
	Agent string `json:"agent,omitempty"`
	// NodeLabeler runs on every node, including nodes without accelerators.
	// +optional
	NodeLabeler string `json:"nodeLabeler,omitempty"`
	// NFD is the upstream Node Feature Discovery image.
	// +optional
	NFD string `json:"nfd,omitempty"`
	// Validator is a small image able to list /dev.
	// +optional
	Validator string `json:"validator,omitempty"`
}

// CompatibilitySpec controls native resource aliases (ADR-0001).
type CompatibilitySpec struct {
	// PublishNativeResources makes the plugin advertise e.g. nvidia.com/gpu in
	// addition to the unified resource. Off by default because a second resource
	// name makes the scheduler see twice the capacity.
	// +optional
	PublishNativeResources bool `json:"publishNativeResources,omitempty"`
	// Aliases maps a native resource name to the unified one, used by the
	// admission webhook to rewrite pod specs.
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

// RuntimePolicy is the cluster-wide default runtime behaviour.
type RuntimePolicy struct {
	// Mode is validate (default) or managed. Managed never restarts the
	// container runtime; it only reports what must change.
	// +kubebuilder:validation:Enum=validate;managed
	// +optional
	Mode string `json:"mode,omitempty"`
}

// SchedulingSpec controls the optional scheduler extender.
type SchedulingSpec struct {
	// Enabled turns on the extender HTTP server.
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
	// ListenAddr is the extender bind address.
	// +optional
	ListenAddr string `json:"listenAddr,omitempty"`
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
	Runtime RuntimePolicy `json:"runtime,omitempty"`
	// +optional
	Scheduling SchedulingSpec `json:"scheduling,omitempty"`

	// Components toggles the eight components by name:
	// nodeFeature, driver, runtime, devicePlugin, labeler, topology, metrics,
	// validator.
	// +optional
	Components map[string]ComponentSpec `json:"components,omitempty"`

	// Vendors overrides per vendor, e.g. {"theader": {"enabled": true}}.
	// +optional
	Vendors map[string]VendorSpec `json:"vendors,omitempty"`
}

// VendorSpec is a per-vendor override. New vendors do not change the CRD schema;
// they add keys here, which is why this is a map and not a struct.
type VendorSpec struct {
	// Enabled defaults to true.
	// +optional
	Enabled *bool `json:"enabled,omitempty"`
	// DriverMode overrides the cluster driver mode for this vendor.
	// +kubebuilder:validation:Enum=validate;managed
	// +optional
	DriverMode string `json:"driverMode,omitempty"`
	// Image overrides the agent image for nodes of this vendor.
	// +optional
	Image string `json:"image,omitempty"`
	// +optional
	Version string `json:"version,omitempty"`
	// +optional
	Args []string `json:"args,omitempty"`
	// +optional
	Env map[string]string `json:"env,omitempty"`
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

func init() {
	SchemeBuilder.Register(&AcceleratorClusterPolicy{}, &AcceleratorClusterPolicyList{})
}
