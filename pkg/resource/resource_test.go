package resource

import "testing"

// The alias table is the migration path off vendor-native resource names, so both
// directions must agree. A missing inverse entry means a pod asking for
// nvidia.com/gpu is silently not rewritten, which shows up as an unschedulable pod
// with no error anywhere.
func TestAliasTableRoundTrip(t *testing.T) {
	for _, id := range []string{"nvidia", "amd", "ascend", "theader", "metax"} {
		native := NativeResource(id)
		if native == "" {
			t.Fatalf("vendor %q has no native resource name", id)
		}
		if native == Unified {
			t.Fatalf("vendor %q maps to the unified name; then it is not an alias", id)
		}
		back, ok := VendorForNativeResource(native)
		if !ok || back != id {
			t.Fatalf("%q -> %q -> (%q, %v): inverse lookup broken", id, native, back, ok)
		}
		if !IsNativeResource(native) {
			t.Fatalf("IsNativeResource(%q) = false", native)
		}
	}

	if NativeResource("no-such-vendor") != "" {
		t.Error("an unknown vendor must return an empty name, not a guess")
	}
	if IsNativeResource(Unified) {
		t.Error("the unified resource must not be treated as an alias")
	}
}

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

// NativeResourceTable returns a copy: callers mutate it for status reporting, and a
// shared map would let that mutation silently change the alias table.
func TestNativeResourceTableIsACopy(t *testing.T) {
	table := NativeResourceTable()
	table["nvidia"] = "tampered"
	if NativeResource("nvidia") == "tampered" {
		t.Fatal("NativeResourceTable exposed the live map")
	}
}
