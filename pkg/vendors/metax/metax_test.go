package metax

import (
	"testing"

	"github.com/liqcui/universal-gpu-operator/pkg/discovery"
)

// The adapter ships an unverified placeholder PCI ID. The property that matters is
// that it never claims a card belonging to a vendor whose ID *is* verified: a false
// positive here would install the wrong driver on working hardware.
func TestMatchNeverClaimsAVerifiedVendorsCard(t *testing.T) {
	a := New()
	for _, id := range []string{"10de", "1002", "19e5", "1ded", "8086"} {
		if a.Match(discovery.PCIDevice{VendorID: id, Class: "030200"}) {
			t.Errorf("metax claimed vendor %q", id)
		}
	}
}

// Class filtering still applies to the placeholder ID: a NIC from the same vendor
// is not a GPU.
func TestMatchRequiresDisplayClass(t *testing.T) {
	a := New()
	if a.Match(discovery.PCIDevice{VendorID: a.vendorID, Class: "020000"}) {
		t.Error("a network controller must not match the GPU adapter")
	}
	if !a.Match(discovery.PCIDevice{VendorID: a.vendorID, Class: "030200"}) {
		t.Error("the placeholder ID with a display class should still match")
	}
}
