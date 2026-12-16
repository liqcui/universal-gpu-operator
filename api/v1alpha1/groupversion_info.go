// Package v1alpha1 contains the API schema for the Universal GPU Operator.
//
// +groupName=accelerator.ugo.ai
package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// GroupName is the API group. It is deliberately not "accelerator.com": the
// unified *resource* is accelerator.com/gpu, and using the same string for the API
// group would make RBAC rules and grep output ambiguous.
const GroupName = "accelerator.ugo.ai"

// Version is the served version.
const Version = "v1alpha1"

var (
	// GroupVersion is group version used to register these objects.
	GroupVersion = schema.GroupVersion{Group: GroupName, Version: Version}

	// SchemeBuilder collects the functions that register this group's types
	// into a runtime.Scheme. It is apimachinery's SchemeBuilder on purpose,
	// not controller-runtime's pkg/scheme.Builder (deprecated in v0.24.0):
	// api packages must stay importable without dragging in controller-runtime.
	SchemeBuilder = runtime.NewSchemeBuilder(addKnownTypes)

	// AddToScheme adds this group to a scheme.
	AddToScheme = SchemeBuilder.AddToScheme
)

// addKnownTypes is the single registration point for this API group. Listing
// the kinds explicitly here (instead of scattering init() functions across
// *_types.go) keeps the registered set in one place and independent of package
// init order. metav1.AddToGroupVersion additionally registers the common
// meta types (ListOptions, DeleteOptions, WatchEvent, ...) for GroupVersion.
func addKnownTypes(s *runtime.Scheme) error {
	s.AddKnownTypes(GroupVersion,
		&AcceleratorClusterPolicy{},
		&AcceleratorClusterPolicyList{},
		&AcceleratorNodeProfile{},
		&AcceleratorNodeProfileList{},
	)
	metav1.AddToGroupVersion(s, GroupVersion)
	return nil
}

// Resource returns a GroupResource for RBAC and dynamic clients.
func Resource(resource string) schema.GroupResource {
	return GroupVersion.WithResource(resource).GroupResource()
}
