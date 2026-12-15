package resource

import (
	"strings"
	"testing"
)

func TestLabelHelpers(t *testing.T) {
	for _, key := range []string{LabelInstalled, LabelReady, LabelVendor, LabelDevice} {
		if trimmed := TrimVendorPrefix(key); trimmed == key {
			t.Errorf("%q was not prefixed with %q", key, GroupDomain)
		} else if Label(trimmed) != key {
			t.Errorf("Label(TrimVendorPrefix(%q)) != %q", key, key)
		}
	}

	// Label values must be legal: lowercase alphanumerics, '-', '_', '.'.
	if GroupDomain != "accelerator.com" {
		t.Errorf("group domain changed to %q; every label in the cluster moves with it", GroupDomain)
	}
}

// The unified resource name is the one string every workload, dashboard and runbook
// depends on. Changing it silently is a migration, not a refactor.
func TestUnifiedResourceName(t *testing.T) {
	if Unified != "accelerator.com/gpu" {
		t.Fatalf("unified resource changed to %q; this is a cluster-wide migration", Unified)
	}
	if !strings.HasPrefix(Unified, GroupDomain+"/") {
		t.Fatalf("the extended resource %q is not in the operator's own domain %q", Unified, GroupDomain)
	}
}
