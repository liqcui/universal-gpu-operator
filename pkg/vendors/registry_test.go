package vendors

import (
	"context"
	"testing"

	"github.com/liqcui/universal-gpu-operator/pkg/discovery"
)

// stubVendor is the smallest thing that satisfies the contract. It exists to test
// the registry and detection rules, not the adapter logic — but writing it out
// here has a second purpose: if the Vendor interface grows a method, this file
// stops compiling and whoever added the method is forced to think about whether
// it is really mandatory.
type stubVendor struct {
	id    ID
	pciID string
}

func (s *stubVendor) ID() ID { return s.id }

func (s *stubVendor) DisplayName() string { return string(s.id) }

func (s *stubVendor) Match(d discovery.PCIDevice) bool { return d.VendorID == s.pciID }

func (s *stubVendor) Capabilities() Capabilities { return Capabilities{} }

func (s *stubVendor) Driver() DriverProvider { return stubDriver{} }

func (s *stubVendor) Runtime() RuntimeProvider { return stubRuntime{} }

func (s *stubVendor) Enumerate(context.Context, EnumerateInput) ([]Device, error) {
	return nil, ErrNotReady
}

func (s *stubVendor) Labels([]Device) map[string]string { return nil }

func (s *stubVendor) Collect(context.Context, []Device) ([]Metric, error) {
	return nil, ErrUnsupported
}

type stubDriver struct{}

func (stubDriver) Validate(context.Context, ValidateInput) (DriverInfo, error) {
	return DriverInfo{Ready: true}, nil
}
func (stubDriver) Install(context.Context, ValidateInput, InstallSpec) error { return ErrUnsupported }

type stubRuntime struct{}

func (stubRuntime) Required() bool { return false }
func (stubRuntime) Detect(context.Context, RuntimeInput) (RuntimeInfo, error) {
	return RuntimeInfo{}, nil
}
func (stubRuntime) Ensure(context.Context, RuntimeInput) (RuntimeInfo, error) {
	return RuntimeInfo{Ready: true}, nil
}

// withCleanRegistry snapshots the global registry so a test can install stubs
// without affecting the adapter registrations that init() performs in the real
// binary (and without depending on import order).
func withCleanRegistry(t *testing.T) {
	t.Helper()
	mu.Lock()
	saved := registry
	registry = map[ID]Vendor{}
	mu.Unlock()

	t.Cleanup(func() {
		mu.Lock()
		registry = saved
		mu.Unlock()
	})
}

func TestRegisterRejectsDuplicates(t *testing.T) {
	withCleanRegistry(t)

	Register(&stubVendor{id: "one", pciID: "aaaa"})

	defer func() {
		if recover() == nil {
			t.Fatal("duplicate registration must panic at start-up, not fail at allocation time")
		}
	}()
	Register(&stubVendor{id: "one", pciID: "bbbb"})
}

func TestAllIsSortedByID(t *testing.T) {
	withCleanRegistry(t)

	for _, id := range []ID{"zeta", "alpha", "mu"} {
		Register(&stubVendor{id: id, pciID: "0000"})
	}

	got := IDs()
	want := []ID{"alpha", "mu", "zeta"}
	if len(got) != len(want) {
		t.Fatalf("want %d vendors, got %d", len(want), len(got))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("want order %v, got %v", want, got)
		}
	}
}

// Detect is PCI-driven on purpose: it must identify a vendor even when the driver
// is not loaded, so that "hardware present, driver missing" is reportable instead
// of looking like an empty node.
func TestDetectMatchesWithoutAnyDriver(t *testing.T) {
	withCleanRegistry(t)

	Register(&stubVendor{id: "aaa", pciID: "1ded"})
	Register(&stubVendor{id: "bbb", pciID: "10de"})

	snap := &discovery.Snapshot{PCI: []discovery.PCIDevice{
		{BDF: "0000:3b:00.0", VendorID: "10de", Class: "030200"},
		{BDF: "0000:3c:00.0", VendorID: "1ded", Class: "030200"},
		{BDF: "0000:3d:00.0", VendorID: "1ded", Class: "030200"},
		{BDF: "0000:af:00.0", VendorID: "8086", Class: "020000"}, // onboard NIC
	}}

	got := Detect(snap)
	if len(got) != 2 {
		t.Fatalf("want 2 vendors, got %d", len(got))
	}
	// A vendor with two cards is reported once: detection answers "which stacks do
	// I need", not "how many cards".
	if got[0].ID() != "aaa" || got[1].ID() != "bbb" {
		t.Fatalf("want [aaa bbb] sorted, got [%s %s]", got[0].ID(), got[1].ID())
	}

	if len(Detect(nil)) != 0 {
		t.Error("nil snapshot must yield no vendors")
	}
	if len(Detect(&discovery.Snapshot{})) != 0 {
		t.Error("empty snapshot must yield no vendors")
	}
}

func TestAllocatableExcludesUnknown(t *testing.T) {
	devices := []Device{
		{UUID: "a", Health: HealthHealthy},
		{UUID: "b", Health: HealthDegraded},
		{UUID: "c", Health: HealthUnhealthy},
		{UUID: "d", Health: HealthUnknown},
	}
	got := Allocatable(devices)
	if len(got) != 2 {
		t.Fatalf("want 2 allocatable devices, got %d", len(got))
	}
	// Degraded is allocatable on purpose: a card with correctable ECC errors still
	// computes, and refusing it makes a cluster shrink during a heat wave.
	if got[1].UUID != "b" {
		t.Errorf("want the degraded device included, got %q", got[1].UUID)
	}
}
