package intel

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/liqcui/universal-gpu-operator/pkg/discovery"
	"github.com/liqcui/universal-gpu-operator/pkg/vendors"
)

// writeFile creates parent directories (including "directories" that only exist
// to be listed, e.g. drm/card0) and writes body when non-empty.
// skipOnWindows explains itself: a PCI BDF ("0000:3b:00.0") contains colons, which
// Windows forbids in a filename. The fixture encodes a Linux sysfs layout, so the
// test can only run where that layout is meaningful.
func skipOnWindows(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fixture paths contain ':' (PCI BDF); re-run on Linux")
	}
}

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// fixture builds the sysfs/procfs subset a DGpu exposes, with the card numbering
// deliberately NOT equal to the enumeration index: the whole point of reading
// sysfs is that renderD128+index is a lie as soon as one card is bound elsewhere.
func fixture(t *testing.T, bdf, card, render, deviceID, vramBytes string, withDRM bool) (sysRoot, devRoot string) {
	t.Helper()
	sysRoot, devRoot = t.TempDir(), t.TempDir()

	base := filepath.Join(sysRoot, "bus", "pci", "devices", bdf)
	writeFile(t, filepath.Join(base, "vendor"), "0x8086\n")
	writeFile(t, filepath.Join(base, "class"), "0x030000\n")
	writeFile(t, filepath.Join(base, "device"), "0x"+deviceID+"\n")
	writeFile(t, filepath.Join(base, "numa_node"), "1\n")

	if withDRM {
		// Directory existence is the signal; contents are irrelevant.
		if err := os.MkdirAll(filepath.Join(base, "drm", card), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(base, "drm", render), 0o755); err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(sysRoot, "class", "drm", card, "device", "device"), "0x"+deviceID+"\n")
		if vramBytes != "" {
			writeFile(t, filepath.Join(sysRoot, "class", "drm", card, "device", "mem_info_vram_total"), vramBytes+"\n")
		}
	}

	writeFile(t, filepath.Join(devRoot, "dri", card), "")
	writeFile(t, filepath.Join(devRoot, "dri", render), "")
	if err := os.MkdirAll(filepath.Join(devRoot, "dri", "by-path"), 0o755); err != nil {
		t.Fatal(err)
	}
	return sysRoot, devRoot
}

func snapshot(t *testing.T, sysRoot string, bdfs ...string) *discovery.Snapshot {
	t.Helper()
	snap, err := discovery.ScanPCI(sysRoot)
	if err != nil {
		t.Fatalf("scan pci: %v", err)
	}
	return &discovery.Snapshot{PCI: snap}
}

func TestEnumerateReadsCardMappingFromSysfs(t *testing.T) {
	skipOnWindows(t)
	sysRoot, devRoot := fixture(t, "0000:3b:00.0", "card3", "renderD131", "0bd0", "17179869184", true)
	in := vendors.EnumerateInput{
		DevRoot:   devRoot,
		SysRoot:   sysRoot,
		ProcRoot:  t.TempDir(),
		Discovery: snapshot(t, sysRoot),
	}

	devices, err := New().Enumerate(context.Background(), in)
	if err != nil {
		t.Fatalf("Enumerate: %v", err)
	}
	if len(devices) != 1 {
		t.Fatalf("want 1 device, got %d", len(devices))
	}
	d := devices[0]
	if d.Vendor != vendors.Intel {
		t.Errorf("want vendor intel, got %q", d.Vendor)
	}
	if d.BDF != "0000:3b:00.0" || d.NUMA != 1 {
		t.Errorf("want BDF 0000:3b:00.0 numa 1, got %q/%d", d.BDF, d.NUMA)
	}
	if d.Model != "Intel-0bd0" {
		t.Errorf("want model from the PCI device id, got %q", d.Model)
	}
	// 16 GiB of VRAM.
	if d.MemoryMiB != 16384 {
		t.Errorf("want 16384 MiB, got %d", d.MemoryMiB)
	}
	if d.Health != vendors.HealthHealthy {
		t.Errorf("want Healthy, got %q (%s)", d.Health, d.Reason)
	}
	if len(d.DevNodes) != 2 || d.DevNodes[0] != filepath.Join(devRoot, "dri", "card3") ||
		d.DevNodes[1] != filepath.Join(devRoot, "dri", "renderD131") {
		t.Errorf("want the sysfs-reported card3/renderD131, got %v", d.DevNodes)
	}
	// The Intel UMD needs the by-path symlinks; that is what Mount exists for.
	if len(d.Mounts) != 1 || d.Mounts[0].HostPath != filepath.Join(devRoot, "dri", "by-path") {
		t.Errorf("want a by-path mount, got %+v", d.Mounts)
	}
}

// A GPU with no DRM device (driver not bound, or bound to vfio) must still be
// reported: hiding it makes a broken node look like an empty one.
func TestEnumerateReportsUnboundCardAsUnknown(t *testing.T) {
	skipOnWindows(t)
	sysRoot, devRoot := fixture(t, "0000:af:00.0", "card0", "renderD128", "0e20", "", false)
	in := vendors.EnumerateInput{
		DevRoot:   devRoot,
		SysRoot:   sysRoot,
		ProcRoot:  t.TempDir(),
		Discovery: snapshot(t, sysRoot),
	}

	devices, err := New().Enumerate(context.Background(), in)
	if err != nil {
		t.Fatalf("Enumerate: %v", err)
	}
	if len(devices) != 1 {
		t.Fatalf("want the card reported even without DRM nodes, got %d", len(devices))
	}
	if devices[0].Health != vendors.HealthUnknown {
		t.Fatalf("want Unknown (not Healthy, not dropped), got %q", devices[0].Health)
	}
	if devices[0].Reason == "" {
		t.Error("a non-allocatable card must say why")
	}
}

// The 8086 vendor ID is shared with Intel NICs. Class filtering is what keeps a
// fleet of 25GbE adapters from looking like a fleet of GPUs.
func TestMatchRejectsNICs(t *testing.T) {
	a := New()
	if a.Match(discovery.PCIDevice{VendorID: "8086", Class: "020000"}) {
		t.Error("a network controller must not match the GPU adapter")
	}
	if !a.Match(discovery.PCIDevice{VendorID: "8086", Class: "030000"}) {
		t.Error("a display controller should match")
	}
	if !a.Match(discovery.PCIDevice{VendorID: "8086", Class: "038000"}) {
		t.Error("class 038000 (other display) should match")
	}
	for _, other := range []string{"10de", "1002", "19e5", "1ded"} {
		if a.Match(discovery.PCIDevice{VendorID: other, Class: "030000"}) {
			t.Errorf("intel claimed vendor %q", other)
		}
	}
}

func TestNativeResourcesCoverBothKMDs(t *testing.T) {
	names := New().NativeResources()
	want := map[string]bool{"gpu.intel.com/i915": true, "gpu.intel.com/xe": true}
	if len(names) != len(want) {
		t.Fatalf("want both KMD resource names, got %v", names)
	}
	for _, n := range names {
		if !want[n] {
			t.Errorf("unexpected native resource %q", n)
		}
	}
}

func TestPCIMatchUsesDisplayClasses(t *testing.T) {
	m := New().PCIMatch()
	if len(m.VendorIDs) != 1 || m.VendorIDs[0] != "8086" {
		t.Fatalf("want vendor id 8086, got %v", m.VendorIDs)
	}
	if len(m.Classes) == 0 {
		t.Fatal("classes must be explicit so the generated rule cannot match a NIC")
	}
	for _, c := range m.Classes {
		if len(c) != 6 {
			t.Errorf("class %q must be a full 6-digit code (NFD reports it that way)", c)
		}
	}
}
