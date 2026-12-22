// Package all_test asserts the aggregate behaviour of the compile-time registry.
//
// It lives here, not in pkg/vendors, because importing adapters from the contract
// package's own tests would be an import cycle. `all` is the one package allowed to
// know every adapter, so it is the right place to ask "does the registry describe
// reality?"
package all_test

import (
	"testing"

	"github.com/liqcui/universal-gpu-operator/pkg/resource"
	"github.com/liqcui/universal-gpu-operator/pkg/vendors"
	_ "github.com/liqcui/universal-gpu-operator/pkg/vendors/all"
)

// The six adapters this build ships. If this list grows, the test is the place to
// record that decision — it is not an incidental detail.
func TestRegistryHasEveryAdapter(t *testing.T) {
	ids := vendors.IDs()
	if len(ids) != 6 {
		t.Fatalf("want 6 registered adapters, got %d: %v", len(ids), ids)
	}
	for _, want := range []vendors.ID{vendors.NVIDIA, vendors.AMD, vendors.Ascend, vendors.THead, vendors.MetaX, vendors.Intel} {
		if _, ok := vendors.Get(want); !ok {
			t.Errorf("adapter %q is not registered; did pkg/vendors/all forget the import?", want)
		}
	}
}

// Native resource names are the migration path: a pod written for nvidia.com/gpu
// must be rewritten to the unified resource. Every declared name must be usable and
// unambiguous — duplicated names would make the rewrite table order-dependent.
func TestNativeResourceNamesAreUsableAndUnique(t *testing.T) {
	table := vendors.NativeResources()
	if len(table) == 0 {
		t.Fatal("no adapter declares a native resource name")
	}

	seen := map[string]vendors.ID{}
	for id, names := range table {
		if len(names) == 0 {
			t.Errorf("adapter %q declares an empty native resource list", id)
		}
		for _, name := range names {
			if name == "" {
				t.Errorf("adapter %q declares an empty name", id)
			}
			if name == resource.Unified {
				t.Errorf("adapter %q declares the unified resource as a native alias", id)
			}
			if owner, dup := seen[name]; dup && owner != id {
				t.Errorf("resource %q is declared by both %q and %q", name, owner, id)
			}
			seen[name] = id
		}
	}

	// Owners is the inverse the webhook needs; it must agree with the forward table.
	for name, owner := range vendors.NativeResourceOwners() {
		found := false
		for _, n := range table[owner] {
			if n == name {
				found = true
			}
		}
		if !found {
			t.Errorf("owner table says %q belongs to %q, but the adapter does not declare it", name, owner)
		}
	}
}

// Intel publishes two names because its two KMDs are separate resource names
// upstream. This is the concrete case that made the core alias table untenable.
func TestIntelPublishesBothKMDResourceNames(t *testing.T) {
	names := vendors.NativeResources()[vendors.Intel]
	if len(names) != 2 {
		t.Fatalf("want gpu.intel.com/i915 and gpu.intel.com/xe, got %v", names)
	}
}

// A PCI match with no vendor IDs must never be rendered into a NodeFeatureRule:
// that is how an unverified placeholder (metax 0x9999) stays out of the cluster.
func TestUnverifiedAdaptersPublishNoPCIMatch(t *testing.T) {
	matches := vendors.PCIMatches()
	if _, ok := matches[vendors.MetaX]; ok {
		t.Fatal("metax still publishes a PCI match with its placeholder ID; it would label other vendors' cards")
	}
	if len(matches) != 5 {
		t.Fatalf("want 5 verified adapters with a PCI match, got %d: %v", len(matches), matches)
	}

	for id, m := range matches {
		if len(m.VendorIDs) == 0 {
			t.Errorf("adapter %q publishes an empty vendor ID list", id)
		}
		for _, class := range m.Classes {
			// NFD reports class+subclass (four hex digits) in pci.device and in
			// its pci-<class>_<vendor> labels. A six-digit value never matches.
			if len(class) != 4 {
				t.Errorf("adapter %q publishes class %q; NFD reports 4-digit codes", id, class)
			}
		}
	}
}

// Every adapter must be able to describe itself without the registry: the
// controller renders rules from these and must not fall back to a hardcoded table.
func TestEveryAdapterImplementsTheDeclarationInterfaces(t *testing.T) {
	for _, v := range vendors.All() {
		if _, ok := v.(vendors.NativeResourceProvider); !ok {
			t.Errorf("%q does not implement NativeResourceProvider", v.ID())
		}
		if _, ok := v.(vendors.MatchDescriber); !ok {
			t.Errorf("%q does not implement MatchDescriber", v.ID())
		}
		if v.DisplayName() == "" {
			t.Errorf("%q has no display name", v.ID())
		}
	}
}
