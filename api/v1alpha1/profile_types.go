package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// CapabilitiesStatus mirrors the vendor capability matrix in status, so that a
// scheduler or a human can answer "can this node do MIG?" without reading code.
type CapabilitiesStatus struct {
	NeedsRuntimeHook bool `json:"needsRuntimeHook"`
	CDI              bool `json:"cdi"`
	MIG              bool `json:"mig"`
	Slicing          bool `json:"slicing"`
	Metrics          bool `json:"metrics"`
	Topology         bool `json:"topology"`
	SharedControl    bool `json:"sharedControl"`
}

// DriverStatus is the observed driver state per vendor.
type DriverStatus struct {
	Version        string            `json:"version,omitempty"`
	Modules        map[string]string `json:"modules,omitempty"`
	MissingModules []string          `json:"missingModules,omitempty"`
	Ready          bool              `json:"ready"`
	Message        string            `json:"message,omitempty"`
}

// RuntimeStatus is the observed container-runtime integration state.
type RuntimeStatus struct {
	Name     string `json:"name,omitempty"`
	Version  string `json:"version,omitempty"`
	Required bool   `json:"required"`
	Ready    bool   `json:"ready"`
	Message  string `json:"message,omitempty"`
}

// DeviceStatus is one card. DevNodes are deliberately omitted: they are an
// implementation detail of the adapter and exposing them invites workloads to
// depend on host paths.
type DeviceStatus struct {
	UUID         string             `json:"uuid"`
	BDF          string             `json:"bdf,omitempty"`
	Index        int32              `json:"index"`
	Model        string             `json:"model,omitempty"`
	MemoryMiB    int32              `json:"memoryMiB,omitempty"`
	NUMA         int32              `json:"numa"`
	Health       string             `json:"health"`
	Reason       string             `json:"reason,omitempty"`
	Capabilities CapabilitiesStatus `json:"capabilities,omitempty"`
}

// VendorStatus is one vendor's block in the profile.
type VendorStatus struct {
	ID      string         `json:"id"`
	Ready   bool           `json:"ready"`
	Reason  string         `json:"reason,omitempty"`
	Driver  DriverStatus   `json:"driver,omitempty"`
	Runtime RuntimeStatus  `json:"runtime,omitempty"`
	Devices []DeviceStatus `json:"devices,omitempty"`
	// Capabilities is the adapter's static capability matrix. It is published
	// per vendor (not only per device) so that "can this node partition?" is
	// answerable for a vendor that enumerated zero devices, which is exactly the
	// case an operator needs when a driver is missing.
	Capabilities CapabilitiesStatus `json:"capabilities,omitempty"`
}

// AcceleratorNodeProfileSpec is intentionally almost empty: the profile is an
// output object. NodeName exists so the CR can be found from a node without
// relying on the object name convention.
type AcceleratorNodeProfileSpec struct {
	NodeName string `json:"nodeName"`
}

// AcceleratorNodeProfileStatus is the observed hardware state.
type AcceleratorNodeProfileStatus struct {
	ObservedGeneration int64       `json:"observedGeneration,omitempty"`
	LastUpdated        metav1.Time `json:"lastUpdated,omitempty"`
	// Vendors is ordered by vendor ID for stable output.
	Vendors []VendorStatus `json:"vendors,omitempty"`
	// Devices is the total allocatable-or-reported device count across vendors.
	// It exists so `kubectl get anp` has one number to show; summing arrays in a
	// printcolumn is not expressible.
	Devices int32 `json:"devices,omitempty"`
	// Warnings are non-fatal discovery problems (partial procfs reads, etc.).
	Warnings []string `json:"warnings,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster,shortName=anp
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Vendors",type=string,JSONPath=`.status.vendors[*].id`
// +kubebuilder:printcolumn:name="Devices",type=integer,JSONPath=`.status.devices`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// AcceleratorNodeProfile is a per-node hardware report written by the node agent.
type AcceleratorNodeProfile struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   AcceleratorNodeProfileSpec   `json:"spec,omitempty"`
	Status AcceleratorNodeProfileStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// AcceleratorNodeProfileList is a list of profiles.
type AcceleratorNodeProfileList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []AcceleratorNodeProfile `json:"items"`
}

func init() {
	SchemeBuilder.Register(&AcceleratorNodeProfile{}, &AcceleratorNodeProfileList{})
}
