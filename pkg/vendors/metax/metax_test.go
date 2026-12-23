package metax

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/liqcui/universal-gpu-operator/pkg/discovery"
	"github.com/liqcui/universal-gpu-operator/pkg/vendors"
)

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestMatchVerifiedVendorAndDisplayClass(t *testing.T) {
	a := New()

	for _, id := range []string{"10de", "1002", "19e5", "1ded", "8086"} {
		if a.Match(discovery.PCIDevice{VendorID: id, Class: "038000"}) {
			t.Errorf("metax claimed vendor %q", id)
		}
	}
	// Verified on cluster-c: lspci reports 9999:4000 as a 0380 display controller.
	if !a.Match(discovery.PCIDevice{VendorID: "9999", Class: "038000"}) {
		t.Error("the verified 9999/0380 function must match")
	}
	if !a.Match(discovery.PCIDevice{VendorID: "9999", Class: "030000"}) {
		t.Error("the display class family must still match")
	}
	if a.Match(discovery.PCIDevice{VendorID: "9999", Class: "020000"}) {
		t.Error("a network controller from the same vendor must not match")
	}
}

func TestPCIMatchIsVerifiedAndNFDCompatible(t *testing.T) {
	m := New().PCIMatch()
	if len(m.VendorIDs) != 1 || m.VendorIDs[0] != "9999" {
		t.Fatalf("want verified vendor ID 9999, got %+v", m)
	}
	if len(m.Classes) != 3 {
		t.Fatalf("want the display class family, got %v", m.Classes)
	}
	for _, c := range m.Classes {
		if len(c) != 4 {
			t.Errorf("class %q is not NFD's 4-digit form", c)
		}
	}
	if got := New().NativeResources(); len(got) != 1 || got[0] != "metax-tech.com/gpu" {
		t.Errorf("native resources changed: %v", got)
	}
}

type fixture struct {
	sysRoot string
	devRoot string
	smiPath string
}

func writeGPU(t *testing.T, sysRoot, devRoot, bdf, card, render, numa, usedKB, hotspot string, extraPCI string) {
	t.Helper()
	pciDir := filepath.Join(sysRoot, "bus", "pci", "devices", bdf)
	writeFile(t, filepath.Join(pciDir, "vendor"), "0x9999\n")
	writeFile(t, filepath.Join(pciDir, "device"), "0x4000\n")
	writeFile(t, filepath.Join(pciDir, "class"), "0x038000\n")
	writeFile(t, filepath.Join(pciDir, "numa_node"), numa+"\n")
	writeFile(t, filepath.Join(pciDir, "drm", card, ".keep"), "")
	writeFile(t, filepath.Join(pciDir, "drm", render, ".keep"), "")
	writeFile(t, filepath.Join(pciDir, "mem_vram_total"), "67108864 kB\n")
	writeFile(t, filepath.Join(pciDir, "mem_vram_used"), usedKB+" kB\n")
	writeFile(t, filepath.Join(pciDir, "smi", "showcardname"), "MXC550\n")
	writeFile(t, filepath.Join(pciDir, "smi", "showtemp"), "sensor[0]:\t4300\nhotspot:\t"+hotspot+"\n")
	writeFile(t, filepath.Join(pciDir, "smi", "showclocks"), "xcore clock: \t1371\nmc0 clock: \t1800\t642\n")
	writeFile(t, filepath.Join(pciDir, "smi", "pcicurrentlinkwidth"), "16\n")
	writeFile(t, filepath.Join(pciDir, "smi", "pcicurrentlinkspeed"), "32 GT/s\n")
	writeFile(t, filepath.Join(devRoot, "dri", card), "")
	writeFile(t, filepath.Join(devRoot, "dri", render), "")
	_ = extraPCI
}

func buildFixture(t *testing.T) fixture {
	t.Helper()
	tmp := t.TempDir()
	sysRoot := filepath.Join(tmp, "sys")
	devRoot := filepath.Join(tmp, "dev")

	// The BMC owns card0 and must never be enumerated as a GPU.
	bdfBMC := "0000:03:00.0"
	writeFile(t, filepath.Join(sysRoot, "bus", "pci", "devices", bdfBMC, "vendor"), "0x1a03\n")
	writeFile(t, filepath.Join(sysRoot, "bus", "pci", "devices", bdfBMC, "class"), "0x030000\n")
	writeFile(t, filepath.Join(sysRoot, "bus", "pci", "devices", bdfBMC, "drm", "card0", ".keep"), "")

	writeGPU(t, sysRoot, devRoot, "0000:23:00.0", "card1", "renderD128", "0", "60880764", "4525", "")
	writeGPU(t, sysRoot, devRoot, "0000:26:00.0", "card2", "renderD129", "0", "100", "3950", "")
	writeFile(t, filepath.Join(devRoot, "mxcd"), "")
	writeFile(t, filepath.Join(sysRoot, "module", "metax", "version"), "3.100.2\n")

	// Fake host binary answering the two queries the adapter uses.
	list := `mx-smi  version: 3.100.2
GPU#0    MXC550      0000:23:00.0   Available (UUID: GPU-11111111-1111-1111-1111-111111111111)
GPU#1    MXC550      0000:26:00.0   Available (UUID: GPU-22222222-2222-2222-2222-222222222222)
`
	js := `mx-smi  version: 3.100.2
{
  "timestamp": "Wed Dec 23 22:46:30 2026",
  "smi_version": "3.100.2",
  "driver_version": "3.100.2",
  "attached_gpus": 2,
  "0000:23:00.0": {
    "device_id": 0,
    "unavailable_reason": "",
    "hotspot": "45.250",
    "utilization": 0,
    "clocks": {"XCORE": 1371, "MC": 1800},
    "board_power": {"voltage": {"Way0": "53.955"}, "current": {"Way0": "2.247"}, "power": {"Way0": "121.276", "Way1": "0.000"}},
    "ras_count": {"uncorrected_error": {}, "corrected_error": {}}
  },
  "0000:26:00.0": {
    "device_id": 1,
    "unavailable_reason": "",
    "hotspot": "39.250",
    "utilization": 7,
    "clocks": {"XCORE": 1360, "MC": 1600},
    "board_power": {"power": {"Way0": 112.5}},
    "ras_count": {"uncorrected_error": {"sram_ue": 0, "dram_ue": 0}}
  }
}
`
	listPath := filepath.Join(tmp, "list.txt")
	jsonPath := filepath.Join(tmp, "gpu.json")
	writeFile(t, listPath, list)
	writeFile(t, jsonPath, js)
	// Real driver 3.100.2 exits 26 for `mx-smi -j` while still printing valid
	// JSON; the fake binary mirrors that so the test fails if the adapter gates
	// on the exit status again.
	script := fmt.Sprintf("#!/bin/sh\ncase \"$1\" in\n-L) cat '%s' ;;\n-j) cat '%s'; exit 26 ;;\n*) exit 2 ;;\nesac\n", listPath, jsonPath)
	smiPath := filepath.Join(tmp, "bin", "mx-smi")
	writeFile(t, smiPath, script)
	if err := os.Chmod(smiPath, 0o755); err != nil {
		t.Fatal(err)
	}
	return fixture{sysRoot: sysRoot, devRoot: devRoot, smiPath: smiPath}
}

func snapshotForFixture() *discovery.Snapshot {
	return &discovery.Snapshot{PCI: []discovery.PCIDevice{
		{BDF: "0000:03:00.0", VendorID: "1a03", DeviceID: "2000", Class: "030000", NUMANode: 0},
		{BDF: "0000:23:00.0", VendorID: "9999", DeviceID: "4000", Class: "038000", NUMANode: 0},
		{BDF: "0000:26:00.0", VendorID: "9999", DeviceID: "4000", Class: "038000", NUMANode: 0},
	}}
}

func TestEnumerateClusterLayoutAndTelemetry(t *testing.T) {
	f := buildFixture(t)

	devices, err := New().Enumerate(context.Background(), vendors.EnumerateInput{
		Discovery: snapshotForFixture(),
		SysRoot:   f.sysRoot,
		DevRoot:   f.devRoot,
		SMIPath:   f.smiPath,
	})
	if err != nil {
		t.Fatalf("Enumerate: %v", err)
	}
	if len(devices) != 2 {
		t.Fatalf("want 2 MetaX cards (BMC excluded), got %d: %+v", len(devices), devices)
	}

	d0 := devices[0]
	if d0.BDF != "0000:23:00.0" || d0.Index != 0 {
		t.Errorf("unexpected first device: %+v", d0)
	}
	if d0.UUID != "GPU-11111111-1111-1111-1111-111111111111" {
		t.Errorf("want UUID from mx-smi -L, got %q", d0.UUID)
	}
	if d0.Model != "MXC550" {
		t.Errorf("want model MXC550, got %q", d0.Model)
	}
	if d0.MemoryMiB != 65536 {
		t.Errorf("want 65536 MiB (64 GiB), got %d", d0.MemoryMiB)
	}
	if d0.NUMA != 0 {
		t.Errorf("want NUMA 0, got %d", d0.NUMA)
	}
	wantNodes := []string{
		filepath.Join(f.devRoot, "mxcd"),
		filepath.Join(f.devRoot, "dri", "card1"),
		filepath.Join(f.devRoot, "dri", "renderD128"),
	}
	if len(d0.DevNodes) != len(wantNodes) {
		t.Fatalf("want dev nodes %v, got %v", wantNodes, d0.DevNodes)
	}
	for i := range wantNodes {
		if d0.DevNodes[i] != wantNodes[i] {
			t.Errorf("dev node %d = %q, want %q", i, d0.DevNodes[i], wantNodes[i])
		}
	}
	if d0.Health != vendors.HealthHealthy {
		t.Errorf("healthy card reported %s: %s", d0.Health, d0.Reason)
	}
	if d0.Envs["MACA_PATH"] != "/opt/maca" || d0.Envs["MACA_CLANG_PATH"] != "/opt/maca/mxgpu_llvm/bin" {
		t.Errorf("MACA env must match the official device plugin, got %v", d0.Envs)
	}
	if d0.Usage == nil {
		t.Fatal("usage should be populated from sysfs + mx-smi JSON")
	}
	u := d0.Usage
	if u.MemoryUsedMiB != 59453 {
		t.Errorf("want 59453 MiB used (60880764 KiB), got %d", u.MemoryUsedMiB)
	}
	if u.UtilizationPct != 0 || u.TemperatureC != 45 {
		t.Errorf("utilization/temperature wrong: %+v", u)
	}
	if u.PowerWatts != 121.276 {
		t.Errorf("want board power 121.276 W, got %v", u.PowerWatts)
	}
	if u.SMClockMHz != 1371 || u.MemoryClockMHz != 1800 {
		t.Errorf("clocks wrong: %+v", u)
	}
	if u.PCIeLinkWidth != 16 || u.PCIeLinkGen != 5 {
		t.Errorf("pcie link wrong: %+v", u)
	}
	if u.ECCErrors != 0 {
		t.Errorf("want 0 uncorrected ECC, got %d", u.ECCErrors)
	}
	if u.JunctionTempC != -1 || u.MemoryTempC != -1 || u.RetiredPagesPending != -1 || u.XIDErrors != -1 {
		t.Errorf("unavailable fields must stay -1, got %+v", u)
	}

	d1 := devices[1]
	if d1.UUID != "GPU-22222222-2222-2222-2222-222222222222" || d1.Index != 1 {
		t.Errorf("second device wrong: %+v", d1)
	}
	if d1.Usage == nil || d1.Usage.UtilizationPct != 7 || d1.Usage.TemperatureC != 39 ||
		d1.Usage.PowerWatts != 112.5 || d1.Usage.SMClockMHz != 1360 || d1.Usage.MemoryClockMHz != 1600 {
		t.Errorf("second device telemetry wrong: %+v", d1.Usage)
	}

	// Official-compatible metax-tech.com/gpu.* label family.
	labels := New().Labels(devices)
	for k, want := range map[string]string{
		"metax-tech.com/gpu.installed":    "true",
		"metax-tech.com/gpu.product":      "MXC550",
		"metax-tech.com/gpu.memory":       "64GB",
		"metax-tech.com/gpu.family":       "MXC",
		"metax-tech.com/gpu.driver.major": "3",
		"metax-tech.com/gpu.driver.minor": "100",
		"metax-tech.com/gpu.driver.patch": "2",
	} {
		if labels[k] != want {
			t.Errorf("label %s = %q, want %q", k, labels[k], want)
		}
	}
}

func TestCollectEmitsUnifiedMetrics(t *testing.T) {
	f := buildFixture(t)
	devices, err := New().Enumerate(context.Background(), vendors.EnumerateInput{
		Discovery: snapshotForFixture(),
		SysRoot:   f.sysRoot,
		DevRoot:   f.devRoot,
		SMIPath:   f.smiPath,
	})
	if err != nil {
		t.Fatalf("Enumerate: %v", err)
	}
	ms, err := New().Collect(context.Background(), devices)
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}

	// device 0 metrics; device 1 has different values so key by device label.
	got := map[string]float64{}
	for _, m := range ms {
		if m.Labels["device"] == "0" {
			got[m.Name] = m.Value
		}
	}
	const mib = 1024 * 1024
	checks := map[string]float64{
		"accelerator_memory_total_bytes":    float64(65536 * mib),
		"accelerator_memory_used_bytes":     float64(59453 * mib),
		"accelerator_utilization_percent":   0,
		"accelerator_temperature_celsius":   45,
		"accelerator_power_watts":           121.276,
		"accelerator_gpu_clock_mhz":         1371,
		"accelerator_memory_clock_mhz":      1800,
		"accelerator_pcie_link_width":       16,
		"accelerator_pcie_link_gen":         5,
		"accelerator_ecc_uncorrected_total": 0,
	}
	for name, want := range checks {
		v, ok := got[name]
		if !ok {
			t.Errorf("missing metric %s", name)
			continue
		}
		if v != want {
			t.Errorf("%s = %v, want %v", name, v, want)
		}
	}
	// Telemetry the hardware does not expose must be omitted, not fabricated.
	for _, absent := range []string{"accelerator_junction_temperature_celsius", "accelerator_memory_temperature_celsius", "accelerator_retired_pages_pending", "accelerator_xid_errors"} {
		if _, ok := got[absent]; ok {
			t.Errorf("%s must not be emitted when the card does not report it", absent)
		}
	}
}

func TestEnumerateWithoutMxcdIsNotReady(t *testing.T) {
	tmp := t.TempDir()
	sysRoot := filepath.Join(tmp, "sys")
	writeFile(t, filepath.Join(sysRoot, "bus", "pci", "devices", "0000:23:00.0", "vendor"), "0x9999\n")
	writeFile(t, filepath.Join(sysRoot, "bus", "pci", "devices", "0000:23:00.0", "class"), "0x038000\n")

	_, err := New().Enumerate(context.Background(), vendors.EnumerateInput{
		Discovery: snapshotForFixture(),
		SysRoot:   sysRoot,
		DevRoot:   filepath.Join(tmp, "dev"),
	})
	if !errors.Is(err, vendors.ErrNotReady) {
		t.Fatalf("want ErrNotReady without /dev/mxcd, got %v", err)
	}
}

func TestEnumerateMissingDRMNodeIsNotAllocatable(t *testing.T) {
	tmp := t.TempDir()
	sysRoot := filepath.Join(tmp, "sys")
	devRoot := filepath.Join(tmp, "dev")
	bdf := "0000:23:00.0"
	writeFile(t, filepath.Join(sysRoot, "bus", "pci", "devices", bdf, "vendor"), "0x9999\n")
	writeFile(t, filepath.Join(sysRoot, "bus", "pci", "devices", bdf, "class"), "0x038000\n")
	writeFile(t, filepath.Join(sysRoot, "bus", "pci", "devices", bdf, "numa_node"), "0\n")
	writeFile(t, filepath.Join(sysRoot, "bus", "pci", "devices", bdf, "smi", "showcardname"), "MXC550\n")
	writeFile(t, filepath.Join(devRoot, "mxcd"), "")

	snap := &discovery.Snapshot{PCI: []discovery.PCIDevice{
		{BDF: bdf, VendorID: "9999", DeviceID: "4000", Class: "038000", NUMANode: 0},
	}}
	devices, err := New().Enumerate(context.Background(), vendors.EnumerateInput{
		Discovery: snap, SysRoot: sysRoot, DevRoot: devRoot,
	})
	if err != nil {
		t.Fatalf("Enumerate: %v", err)
	}
	if len(devices) != 1 {
		t.Fatalf("want 1 device report, got %d", len(devices))
	}
	if devices[0].Health != vendors.HealthUnknown {
		t.Errorf("a card with no DRM nodes must be Unknown, got %s", devices[0].Health)
	}
	if len(vendors.Allocatable(devices)) != 0 {
		t.Error("a card with no DRM nodes must not be allocatable")
	}
}

func TestEnumerateFallsBackWhenSMIIsUnavailable(t *testing.T) {
	f := buildFixture(t)

	// No SMI binary at all: sysfs still supplies model, memory and link info, and
	// the BDF is a stable device key.
	devices, err := New().Enumerate(context.Background(), vendors.EnumerateInput{
		Discovery: snapshotForFixture(),
		SysRoot:   f.sysRoot,
		DevRoot:   f.devRoot,
		SMIPath:   "",
	})
	if err != nil {
		t.Fatalf("Enumerate: %v", err)
	}
	if len(devices) != 2 {
		t.Fatalf("want 2 devices, got %d", len(devices))
	}
	d := devices[0]
	if d.UUID != "0000:23:00.0" {
		t.Errorf("want BDF fallback UUID, got %q", d.UUID)
	}
	if d.Model != "MXC550" {
		t.Errorf("want model from sysfs showcardname, got %q", d.Model)
	}
	if d.MemoryMiB != 65536 {
		t.Errorf("want memory from sysfs, got %d", d.MemoryMiB)
	}
	if d.Usage == nil {
		t.Fatal("sysfs fallback should still read memory/temperature/clocks")
	}
	if d.Usage.MemoryUsedMiB != 59453 || d.Usage.TemperatureC != 45 || d.Usage.SMClockMHz != 1371 {
		t.Errorf("sysfs fallback telemetry wrong: %+v", d.Usage)
	}
	if d.Usage.UtilizationPct != -1 || d.Usage.PowerWatts != -1 || d.Usage.ECCErrors != -1 {
		t.Errorf("JSON-only fields must be -1 without mx-smi: %+v", d.Usage)
	}
}

func TestParseSMIListHandlesUnavailableCards(t *testing.T) {
	entries := parseSMIList("mx-smi  version: 3.100.2\n" +
		"GPU#0    MXC550      0000:23:00.0   Not Available(MetaX Sysfs File Unaccessible)\n" +
		"GPU#1    MXC550      0000:26:00.0   Available (UUID: GPU-abc)\n")
	if len(entries) != 2 {
		t.Fatalf("want 2 entries, got %+v", entries)
	}
	if e := entries["0000:23:00.0"]; e.model != "MXC550" || e.uuid != "" {
		t.Errorf("unavailable card parsed wrong: %+v", e)
	}
	if e := entries["0000:26:00.0"]; e.uuid != "GPU-abc" {
		t.Errorf("available card uuid parsed wrong: %+v", e)
	}
}
