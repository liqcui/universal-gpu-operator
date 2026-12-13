// Package v1alpha1 contains the API schema for the Universal GPU Operator.
//
// +groupName=accelerator.example.com
package v1alpha1

import (
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/scheme"
)

// GroupName is the API group. It is deliberately not "accelerator.com": the
// unified *resource* is accelerator.com/gpu, and using the same string for the API
// group would make RBAC rules and grep output ambiguous.
const GroupName = "accelerator.example.com"

// Version is the served version.
const Version = "v1alpha1"

var (
	// GroupVersion is group version used to register these objects.
	GroupVersion = schema.GroupVersion{Group: GroupName, Version: Version}

	// SchemeBuilder collects the types of this group.
	SchemeBuilder = &scheme.Builder{GroupVersion: GroupVersion}

	// AddToScheme adds this group to a scheme.
	AddToScheme = SchemeBuilder.AddToScheme
)

// Resource returns a GroupResource for RBAC and dynamic clients.
func Resource(resource string) schema.GroupResource {
	return GroupVersion.WithResource(resource).GroupResource()
}
