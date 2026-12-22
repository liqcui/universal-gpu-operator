package amd

import (
	"context"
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

// The real cluster-c layout: an ASPEED BMC owns card0 and the eight Radeon Pro
// W7900D cards are card1..card8. The adapter must key off the PCI function's DRM
// child, not the enumeration index — the old "card{i}" guess read the BMC as card
// 0 and every GPU one slot off.
func TestEnumerateMapsPCIToDRMNotEnumerationIndex(t *testing.T) {
	tmp := t.TempDir()
	sysRoot := filepath.Join(tmp, "sys")
	devRoot := filepath.Join(tmp, "dev")

	// Official labeller resolves the marketing name from libdrm's amdgpu.ids;
	// the agent mounts /usr/share/libdrm, which with SysRoot=<tmp>/sys is the
	// sibling <tmp>/usr/share/libdrm.
	writeFile(t, filepath.Join(tmp, "usr", "share", "libdrm", "amdgpu.ids"),
		"# device id, revision, name\n744B,\t00,\tAMD Radeon Pro W7900D\n")

	bdf := "0000:03:00.0"
	pciDir := filepath.Join(sysRoot, "bus", "pci", "devices", bdf)
	writeFile(t, filepath.Join(pciDir, "drm", "card1", ".keep"), "")
	writeFile(t, filepath.Join(pciDir, "drm", "renderD128", ".keep"), "")
	writeFile(t, filepath.Join(pciDir, "device"), "0x744b\n")
	writeFile(t, filepath.Join(pciDir, "unique_id"), "0123456789abcdef\n")
	writeFile(t, filepath.Join(pciDir, "mem_info_vram_total"), "51522830336\n")
	writeFile(t, filepath.Join(pciDir, "mem_info_vram_used"), "26734592\n")
	writeFile(t, filepath.Join(pciDir, "gpu_busy_percent"), "7\n")
	hw := filepath.Join(pciDir, "hwmon", "hwmon4")
	writeFile(t, filepath.Join(hw, "temp1_label"), "edge\n")
	writeFile(t, filepath.Join(hw, "temp1_input"), "45000\n")
	writeFile(t, filepath.Join(hw, "temp2_label"), "junction\n")
	writeFile(t, filepath.Join(hw, "temp2_input"), "50000\n")
	writeFile(t, filepath.Join(hw, "temp3_label"), "mem\n")
	writeFile(t, filepath.Join(hw, "temp3_input"), "48000\n")
	writeFile(t, filepath.Join(hw, "power1_average"), "52000000\n")
	writeFile(t, filepath.Join(hw, "freq1_label"), "sclk\n")
	writeFile(t, filepath.Join(hw, "freq1_input"), "1361000000\n")
	writeFile(t, filepath.Join(hw, "freq2_label"), "mclk\n")
	writeFile(t, filepath.Join(hw, "freq2_input"), "96000000\n")

	// The BMC's DRM card exists but its PCI vendor is 1a03, so it never reaches
	// the adapter. Its presence is what makes the index-based guess wrong.
	writeFile(t, filepath.Join(sysRoot, "bus", "pci", "devices", "0000:65:00.0", "drm", "card0", ".keep"), "")

	// KFD topology carries the SKU facts the official node-labeller publishes.
	writeFile(t, filepath.Join(sysRoot, "class", "kfd", "kfd", "topology", "nodes", "2", "properties"),
		"simd_count 192\nsimd_per_cu 2\ngfx_target_version 110000\nvendor_id 4098\ndevice_id 29771\ndrm_render_minor 128\n")
	writeFile(t, filepath.Join(sysRoot, "module", "amdgpu", "version"), "7.2.3.31700000\n")

	writeFile(t, filepath.Join(devRoot, "kfd"), "")
	writeFile(t, filepath.Join(devRoot, "dri", "renderD128"), "")

	snap := &discovery.Snapshot{PCI: []discovery.PCIDevice{
		{BDF: bdf, VendorID: "1002", DeviceID: "744b", Class: "030000", NUMANode: 0},
		{BDF: "0000:65:00.0", VendorID: "1a03", DeviceID: "2000", Class: "030000", NUMANode: 0},
	}}

	devices, err := New().Enumerate(context.Background(), vendors.EnumerateInput{
		Discovery: snap, SysRoot: sysRoot, DevRoot: devRoot,
	})
	if err != nil {
		t.Fatalf("Enumerate: %v", err)
	}
	if len(devices) != 1 {
		t.Fatalf("want 1 AMD card (BMC excluded), got %d", len(devices))
	}
	d := devices[0]
	if d.Index != 0 || d.BDF != bdf {
		t.Errorf("want index 0 at %s, got %+v", bdf, d)
	}
	if d.UUID != "0123456789abcdef" {
		t.Errorf("want the driver unique_id as UUID, got %q", d.UUID)
	}
	if d.Model != "AMD Radeon Pro W7900D" {
		t.Errorf("want marketing name from amdgpu.ids, got %q", d.Model)
	}
	if d.MemoryMiB != 49136 {
		t.Errorf("want 49136 MiB (51522830336 bytes), got %d", d.MemoryMiB)
	}
	if d.NUMA != 0 {
		t.Errorf("want NUMA 0 from PCI sysfs, got %d", d.NUMA)
	}
	if d.Usage == nil {
		t.Fatal("usage should be read from sysfs")
	}
	u := d.Usage
	if u.MemoryUsedMiB != 25 || u.UtilizationPct != 7 || u.TemperatureC != 45 {
		t.Errorf("base usage read wrong: %+v", u)
	}
	if u.JunctionTempC != 50 || u.MemoryTempC != 48 || u.PowerWatts != 52 ||
		u.SMClockMHz != 1361 || u.MemoryClockMHz != 96 {
		t.Errorf("extended telemetry read wrong: %+v", u)
	}
	want := []string{filepath.Join(devRoot, "kfd"), filepath.Join(devRoot, "dri", "renderD128")}
	if len(d.DevNodes) != 2 || d.DevNodes[0] != want[0] || d.DevNodes[1] != want[1] {
		t.Errorf("want dev nodes %v, got %v", want, d.DevNodes)
	}
	if len(vendors.Allocatable(devices)) != 1 {
		t.Error("a card with kfd and a render node must be allocatable")
	}

	// Official-compatible node-label facts and their amd.com/beta mirror.
	if d.Labels["device-id"] != "744b" || d.Labels["product-name"] != "AMD Radeon Pro W7900D" ||
		d.Labels["vram"] != "48G" || d.Labels["family"] != "GC_11_0_0" ||
		d.Labels["cu-count"] != "96" || d.Labels["simd-count"] != "192" ||
		d.Labels["driver-version"] != "7.2.3.31700000" {
		t.Errorf("device facts wrong: %v", d.Labels)
	}
	labels := New().Labels(devices)
	for k, want := range map[string]string{
		"amd.com/gpu.product-name":           "AMD Radeon Pro W7900D",
		"beta.amd.com/gpu.product-name":      "AMD Radeon Pro W7900D",
		"amd.com/gpu.device-id":              "744b",
		"amd.com/gpu.vram":                   "48G",
		"amd.com/gpu.family":                 "GC_11_0_0",
		"amd.com/gpu.cu-count":               "96",
		"amd.com/gpu.simd-count":             "192",
		"amd.com/gpu.driver-version":         "7.2.3.31700000",
		"feature.node.kubernetes.io/amd-gpu": "true",
	} {
		if labels[k] != want {
			t.Errorf("label %s = %q, want %q", k, labels[k], want)
		}
	}
}

// The official table is embedded, so a node whose libdrm is older than its GPU
// still gets the marketing name (cluster-c's host table lacked 744B).
func TestEmbeddedAMDGPUIdsCoversW7900D(t *testing.T) {
	ids := loadAMDGPUIds(t.TempDir())
	if ids["744B"] != "AMD Radeon Pro W7900D" {
		t.Fatalf("embedded table missing 744B: %q", ids["744B"])
	}
	pciDir := t.TempDir()
	writeFile(t, filepath.Join(pciDir, "device"), "0x744b\n")
	if got := readProduct(pciDir, ids); got != "AMD Radeon Pro W7900D" {
		t.Errorf("want marketing name, got %q", got)
	}
	// With no table at all the fallback is still stable and greppable.
	if got := readProduct(pciDir, nil); got != "gfx-744b" {
		t.Errorf("want gfx-744b fallback, got %q", got)
	}
}

func TestCollectExtendedTelemetry(t *testing.T) {
	u := &vendors.Usage{
		MemoryUsedMiB: 25, UtilizationPct: 14, TemperatureC: 30, JunctionTempC: 38, MemoryTempC: 32,
		PowerWatts: 52.5, SMClockMHz: 1361, MemoryClockMHz: 96,
		ECCErrors: -1, MemoryCopyUtilPct: -1, PCIeLinkWidth: -1, PCIeLinkGen: -1,
		RetiredPagesPending: -1, XIDErrors: -1,
	}
	devices := []vendors.Device{{Vendor: vendors.AMD, UUID: "u", Index: 0, Model: "AMD Radeon Pro W7900D", MemoryMiB: 49136, Usage: u, Health: vendors.HealthHealthy}}
	metrics, err := New().Collect(context.Background(), devices)
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	got := map[string]float64{}
	for _, m := range metrics {
		got[m.Name] = m.Value
	}
	checks := map[string]float64{
		"accelerator_utilization_percent":          14,
		"accelerator_temperature_celsius":          30,
		"accelerator_junction_temperature_celsius": 38,
		"accelerator_memory_temperature_celsius":   32,
		"accelerator_power_watts":                  52.5,
		"accelerator_gpu_clock_mhz":                1361,
		"accelerator_memory_clock_mhz":             96,
		"accelerator_memory_total_bytes":           51522830336,
	}
	for name, want := range checks {
		if got[name] != want {
			t.Errorf("%s = %v, want %v", name, got[name], want)
		}
	}
}

// A card bound to amdgpu but with no DRM render node cannot run ROCm. Reporting it
// allocatable hands a container /dev/kfd and no way to use the card.
func TestEnumerateWithoutRenderNodeIsNotAllocatable(t *testing.T) {
	sysRoot, devRoot := t.TempDir(), t.TempDir()
	bdf := "0000:03:00.0"
	writeFile(t, filepath.Join(sysRoot, "bus", "pci", "devices", bdf, "device"), "0x744b\n")
	writeFile(t, filepath.Join(devRoot, "kfd"), "")

	devices, err := New().Enumerate(context.Background(), vendors.EnumerateInput{
		Discovery: &discovery.Snapshot{PCI: []discovery.PCIDevice{{BDF: bdf, VendorID: "1002", Class: "030000"}}},
		SysRoot:   sysRoot, DevRoot: devRoot,
	})
	if err != nil {
		t.Fatalf("Enumerate: %v", err)
	}
	if len(devices) != 1 || devices[0].Health != vendors.HealthUnknown {
		t.Fatalf("want one Unknown device, got %+v", devices)
	}
	if len(vendors.Allocatable(devices)) != 0 {
		t.Fatal("an unknown device must not be allocatable")
	}
}

func TestEnumerateWithoutKFDIsNotReady(t *testing.T) {
	_, err := New().Enumerate(context.Background(), vendors.EnumerateInput{
		Discovery: &discovery.Snapshot{PCI: []discovery.PCIDevice{{BDF: "0000:03:00.0", VendorID: "1002", Class: "030000"}}},
		SysRoot:   t.TempDir(), DevRoot: t.TempDir(),
	})
	if err == nil {
		t.Fatal("want ErrNotReady when /dev/kfd is missing")
	}
}

// amdkfd is built into the kernel on current hosts: /dev/kfd exists and there is
// no /sys/module/amdkfd. The driver check must still pass.
func TestDriverAcceptsBuiltinKFD(t *testing.T) {
	info, err := New().Driver().Validate(context.Background(), vendors.ValidateInput{
		Discovery: &discovery.Snapshot{Modules: map[string]discovery.Module{
			"amdgpu": {Name: "amdgpu", Loaded: true, Version: "7.2.3.31700000"},
		}},
	})
	if err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if !info.Ready {
		t.Fatalf("amdgpu is loaded and /dev/kfd is checked in Enumerate; want ready, got %+v", info)
	}
	if info.Version != "7.2.3.31700000" {
		t.Errorf("want the amdgpu module version, got %q", info.Version)
	}
}

// amdgpu returns EBUSY on gpu_busy_percent/hwmon while the card is runtime
// suspended. Reporting 0 °C / 0 % would be a measurement claim; the metrics must
// be omitted instead.
func TestCollectOmitsUnmeasuredUtilizationAndTemperature(t *testing.T) {
	pciDir := t.TempDir()
	writeFile(t, filepath.Join(pciDir, "mem_info_vram_used"), "26734592\n")

	u, ok := readUsage(pciDir)
	if !ok {
		t.Fatal("memory used is readable, usage must exist")
	}
	if u.UtilizationPct != -1 || u.TemperatureC != -1 {
		t.Fatalf("unreadable values must be -1, got %+v", u)
	}
	devices := []vendors.Device{{Vendor: vendors.AMD, UUID: "u", MemoryMiB: 49136, Usage: u, Health: vendors.HealthHealthy}}
	metrics, err := New().Collect(context.Background(), devices)
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	for _, m := range metrics {
		if m.Name == "accelerator_utilization_percent" || m.Name == "accelerator_temperature_celsius" {
			t.Errorf("%s must be omitted when unreadable", m.Name)
		}
	}
}

func TestMatch(t *testing.T) {
	cases := []struct {
		dev  discovery.PCIDevice
		want bool
	}{
		{discovery.PCIDevice{VendorID: "1002", Class: "030000"}, true},
		{discovery.PCIDevice{VendorID: "1002", Class: "030200"}, true},
		{discovery.PCIDevice{VendorID: "1002", Class: "020000"}, false}, // NIC
		{discovery.PCIDevice{VendorID: "1a03", Class: "030000"}, false}, // BMC
	}
	for _, tc := range cases {
		if got := New().Match(tc.dev); got != tc.want {
			t.Errorf("Match(%+v)=%v want %v", tc.dev, got, tc.want)
		}
	}
}
