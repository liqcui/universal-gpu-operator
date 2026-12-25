package nvidia

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/liqcui/universal-gpu-operator/pkg/discovery"
	"github.com/liqcui/universal-gpu-operator/pkg/vendors"
)

const procInfoRTX5070Ti = `Model: 		 NVIDIA GeForce RTX 5070 Ti
IRQ:   		 16
GPU UUID: 	 GPU-REF-00
Video BIOS: 	 98.03.58.00.dc
Bus Type: 	 PCIe
DMA Size: 	 52 bits
DMA Mask: 	 0xfffffffffffff
Bus Location: 	 0000:01:00.0
Device Minor: 	 0
GPU Firmware: 	 595.91.07
GPU Excluded:	 No
`

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func makeRoots(t *testing.T) (proc, sys, dev string) {
	t.Helper()
	root := t.TempDir()
	proc = filepath.Join(root, "proc")
	sys = filepath.Join(root, "sys")
	dev = filepath.Join(root, "dev")
	for _, d := range []string{proc, sys, dev} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return
}

func addPCI(t *testing.T, sysRoot, bdf, vendor, device, class, numa string) {
	t.Helper()
	base := filepath.Join(sysRoot, "bus", "pci", "devices", bdf)
	writeFile(t, filepath.Join(base, "vendor"), vendor+"\n")
	writeFile(t, filepath.Join(base, "device"), device+"\n")
	writeFile(t, filepath.Join(base, "class"), class+"\n")
	writeFile(t, filepath.Join(base, "numa_node"), numa+"\n")
}

func enumerate(t *testing.T, procRoot, sysRoot, devRoot string, pci []discovery.PCIDevice) []vendors.Device {
	t.Helper()
	devices, err := New().Enumerate(context.Background(), vendors.EnumerateInput{
		Discovery: &discovery.Snapshot{PCI: pci},
		DevRoot:   devRoot,
		SysRoot:   sysRoot,
		ProcRoot:  procRoot,
	})
	if err != nil {
		t.Fatalf("enumerate: %v", err)
	}
	return devices
}

// The driver's "Device Minor" is the node suffix. Enumeration order is not.
// The real node reports minor 0 for the only GPU; this must produce
// /dev/nvidia0, not a node derived from a guessed index.
func TestEnumerateUsesDriverMinorAndRealProcFacts(t *testing.T) {
	proc, sys, dev := makeRoots(t)
	writeFile(t, filepath.Join(proc, "driver", "nvidia", "gpus", "0000:01:00.0", "information"), procInfoRTX5070Ti)
	addPCI(t, sys, "0000:01:00.0", "0x10de", "0x2c05", "0x030000", "-1")
	writeFile(t, filepath.Join(sys, "module", "nvidia", "version"), "595.91.07\n")
	writeFile(t, filepath.Join(sys, "class", "dmi", "id", "product_name"), "Standard-PC-Q35-ICH9-2009\n")
	for _, n := range []string{"nvidia0", "nvidiactl", "nvidia-uvm", "nvidia-uvm-tools"} {
		writeFile(t, filepath.Join(dev, n), "")
	}

	devices := enumerate(t, proc, sys, dev, []discovery.PCIDevice{{
		BDF: "0000:01:00.0", VendorID: "10de", DeviceID: "2c05", Class: "030000", NUMANode: -1,
	}})
	if len(devices) != 1 {
		t.Fatalf("want 1 device, got %d", len(devices))
	}
	d := devices[0]
	if d.UUID != "GPU-REF-00" {
		t.Errorf("UUID = %q", d.UUID)
	}
	if d.Model != "NVIDIA GeForce RTX 5070 Ti" {
		t.Errorf("Model = %q", d.Model)
	}
	if d.Health != vendors.HealthHealthy {
		t.Errorf("Health = %s (%s)", d.Health, d.Reason)
	}
	if d.Envs["NVIDIA_VISIBLE_DEVICES"] != d.UUID {
		t.Errorf("NVIDIA_VISIBLE_DEVICES = %q, want the UUID", d.Envs["NVIDIA_VISIBLE_DEVICES"])
	}
	if got := d.Labels[factDriverVersion]; got != "595.91.07" {
		t.Errorf("driver fact = %q", got)
	}
	if got := d.Labels[factMachine]; got != "Standard-PC-Q35-ICH9-2009" {
		t.Errorf("machine fact = %q", got)
	}
	for _, want := range []string{
		filepath.Join(dev, "nvidia0"),
		filepath.Join(dev, "nvidiactl"),
		filepath.Join(dev, "nvidia-uvm"),
		filepath.Join(dev, "nvidia-uvm-tools"),
	} {
		if !contains(d.DevNodes, want) {
			t.Errorf("DevNodes missing %s: %v", want, d.DevNodes)
		}
	}
}

// Two cards whose BDF order and driver-minor order disagree. Each card must
// get the node the driver reported, never the node matching its sorted index.
func TestEnumerateMapsNodesByMinorNotEnumerationOrder(t *testing.T) {
	proc, sys, dev := makeRoots(t)
	writeFile(t, filepath.Join(proc, "driver", "nvidia", "gpus", "0000:02:00.0", "information"),
		"Model: NVIDIA A100-SXM4-80GB\nGPU UUID: GPU-aaa\nBus Location: 0000:02:00.0\nDevice Minor: 1\n")
	writeFile(t, filepath.Join(proc, "driver", "nvidia", "gpus", "0000:03:00.0", "information"),
		"Model: NVIDIA A100-SXM4-80GB\nGPU UUID: GPU-bbb\nBus Location: 0000:03:00.0\nDevice Minor: 0\n")
	addPCI(t, sys, "0000:02:00.0", "0x10de", "0x20b0", "0x030200", "0")
	addPCI(t, sys, "0000:03:00.0", "0x10de", "0x20b0", "0x030200", "1")
	writeFile(t, filepath.Join(sys, "module", "nvidia", "version"), "595.91.07\n")
	for _, n := range []string{"nvidia0", "nvidia1", "nvidiactl", "nvidia-uvm"} {
		writeFile(t, filepath.Join(dev, n), "")
	}

	devices := enumerate(t, proc, sys, dev, []discovery.PCIDevice{
		{BDF: "0000:02:00.0", VendorID: "10de", Class: "030200", NUMANode: 0},
		{BDF: "0000:03:00.0", VendorID: "10de", Class: "030200", NUMANode: 1},
	})
	if len(devices) != 2 {
		t.Fatalf("want 2 devices, got %d", len(devices))
	}
	byUUID := map[string]vendors.Device{}
	for _, d := range devices {
		byUUID[d.UUID] = d
	}
	if !contains(byUUID["GPU-aaa"].DevNodes, filepath.Join(dev, "nvidia1")) {
		t.Errorf("GPU-aaa (minor 1) got nodes %v", byUUID["GPU-aaa"].DevNodes)
	}
	if !contains(byUUID["GPU-bbb"].DevNodes, filepath.Join(dev, "nvidia0")) {
		t.Errorf("GPU-bbb (minor 0) got nodes %v", byUUID["GPU-bbb"].DevNodes)
	}
}

// retired_pages.pending is a Yes/No flag, not a count. Decoding it as an
// integer left -1 on datacenter drivers, so the metric and the unhealthy rule
// never fired.
func TestParseSMIRetiredPagesFlag(t *testing.T) {
	const prefix = "0, GPU-x, M, 00000000:01:00.0, 16303, 4, 0, 0, 38, N/A, 9.4, 180, 405, [N/A], "
	const suffix = ", 1, 8, 12.0, [N/A], 595.91.07\n"
	for _, tc := range []struct {
		raw  string
		want int
	}{
		{"Yes", 1},
		{"No", 0},
		{"[N/A]", -1},
		{"1", 1},
		{"0", 0},
	} {
		rows := parseSMIRows(prefix+tc.raw+suffix, smiFieldsAll)
		if len(rows) != 1 {
			t.Fatalf("retired=%q: want one row, got %d", tc.raw, len(rows))
		}
		if rows[0].retiredPending != tc.want {
			t.Errorf("retired=%q parsed as %d, want %d", tc.raw, rows[0].retiredPending, tc.want)
		}
	}
}

// A field swap in usage() would otherwise be invisible: Collect tests build
// vendors.Usage directly instead of going through the nvidia-smi row.
func TestSMIRowUsageMapsEveryField(t *testing.T) {
	u := (&smiRow{
		memUsed: 4, util: 0, temp: 38, memTemp: -1, eccUncorrected: -1,
		power: 9.4, smClock: 180, memClock: 405, memUtil: 0,
		pcieWidth: 8, pcieGen: 1, retiredPending: 1,
	}).usage()
	if u == nil {
		t.Fatal("usage() returned nil for a row with readings")
	}
	for name, got := range map[string]int{
		"memoryUsed": u.MemoryUsedMiB, "util": u.UtilizationPct, "temp": u.TemperatureC,
		"junction": u.JunctionTempC, "memTemp": u.MemoryTempC, "ecc": u.ECCErrors,
		"smClock": u.SMClockMHz, "memClock": u.MemoryClockMHz, "memUtil": u.MemoryCopyUtilPct,
		"pcieWidth": u.PCIeLinkWidth, "pcieGen": u.PCIeLinkGen, "retired": u.RetiredPagesPending,
		"xid": u.XIDErrors,
	} {
		want := map[string]int{
			"memoryUsed": 4, "util": 0, "temp": 38, "junction": -1, "memTemp": -1,
			"ecc": -1, "smClock": 180, "memClock": 405, "memUtil": 0,
			"pcieWidth": 8, "pcieGen": 1, "retired": 1, "xid": -1,
		}[name]
		if got != want {
			t.Errorf("%s = %d, want %d", name, got, want)
		}
	}
	if u.PowerWatts != 9.4 {
		t.Errorf("power = %v, want 9.4", u.PowerWatts)
	}
}

// An empty hint means "telemetry disabled", never "search the host for whatever
// nvidia-smi happens to exist". This keeps unit tests hermetic on GPU CI hosts.
func TestQuerySMIDisabledWithoutHint(t *testing.T) {
	if got := querySMI(context.Background(), ""); got != nil {
		t.Fatalf("empty hint must disable SMI, got %+v", got)
	}
}

// End-to-end over the adapter's own inputs: procfs identity + a fake nvidia-smi
// + a CDI spec. This is the test that fails if factFamily/factComputeMajor stop
// being written, which the labels-only test cannot catch.
func TestEnumerateThenLabelsUsesSMIAndCDI(t *testing.T) {
	proc, sys, dev := makeRoots(t)
	writeFile(t, filepath.Join(proc, "driver", "nvidia", "gpus", "0000:01:00.0", "information"), procInfoRTX5070Ti)
	addPCI(t, sys, "0000:01:00.0", "0x10de", "0x2c05", "0x030000", "-1")
	writeFile(t, filepath.Join(sys, "module", "nvidia", "version"), "595.91.07\n")
	writeFile(t, filepath.Join(sys, "class", "dmi", "id", "product_name"), "Standard-PC-Q35-ICH9-2009\n")
	for _, n := range []string{"nvidia0", "nvidiactl", "nvidia-uvm"} {
		writeFile(t, filepath.Join(dev, n), "")
	}

	smi := filepath.Join(t.TempDir(), "nvidia-smi")
	script := `#!/bin/sh
if [ "$#" -ge 1 ]; then
  echo "0, GPU-REF-00, NVIDIA GeForce RTX 5070 Ti, 00000000:01:00.0, 16303, 4, 0, 0, 38, N/A, 9.40, 180, 405, [N/A], [N/A], 1, 8, 12.0, [N/A], 595.91.07"
else
  echo "| NVIDIA-SMI 595.91.07 Driver Version: 595.91.07 CUDA Version: 13.2 |"
fi
`
	if err := os.WriteFile(smi, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	cdiDir := t.TempDir()
	writeFile(t, filepath.Join(cdiDir, "k8s.device-plugin.nvidia.com-gpu.json"), `{
  "kind": "k8s.device-plugin.nvidia.com/gpu",
  "devices": [{"name": "GPU-REF-00"}]
}`)

	devices, err := New().Enumerate(context.Background(), vendors.EnumerateInput{
		Discovery: &discovery.Snapshot{PCI: []discovery.PCIDevice{{
			BDF: "0000:01:00.0", VendorID: "10de", DeviceID: "2c05", Class: "030000", NUMANode: -1,
		}}},
		DevRoot: dev, SysRoot: sys, ProcRoot: proc, SMIPath: smi, CDIRoot: cdiDir,
	})
	if err != nil {
		t.Fatalf("enumerate: %v", err)
	}
	if len(devices) != 1 {
		t.Fatalf("want one device, got %d", len(devices))
	}
	d := devices[0]
	if d.MemoryMiB != 16303 {
		t.Errorf("MemoryMiB = %d", d.MemoryMiB)
	}
	if d.Usage == nil || d.Usage.UtilizationPct != 0 || d.Usage.TemperatureC != 38 || d.Usage.PowerWatts != 9.4 {
		t.Errorf("usage = %+v", d.Usage)
	}
	if len(d.CDI) != 1 || d.CDI[0] != "k8s.device-plugin.nvidia.com/gpu=GPU-REF-00" {
		t.Errorf("CDI = %v", d.CDI)
	}

	labels := New().Labels(devices)
	for k, want := range map[string]string{
		"nvidia.com/gpu.product":               "NVIDIA-GeForce-RTX-5070-Ti",
		"nvidia.com/gpu.memory":                "16303",
		"nvidia.com/gpu.family":                "blackwell",
		"nvidia.com/gpu.compute.major":         "12",
		"nvidia.com/gpu.compute.minor":         "0",
		"nvidia.com/gpu.mode":                  "graphics",
		"nvidia.com/gpu.count":                 "1",
		"nvidia.com/cuda.runtime-version.full": "13.2",
		"nvidia.com/mig.capable":               "false",
	} {
		if labels[k] != want {
			t.Errorf("%s = %q, want %q", k, labels[k], want)
		}
	}
}

func TestParseSMIRowsRealOutput(t *testing.T) {
	text := "0, GPU-REF-00, NVIDIA GeForce RTX 5070 Ti, 00000000:01:00.0, 16303, 4, 0, 0, 38, N/A, 9.40, 180, 405, [N/A], [N/A], 1, 8, 12.0, [N/A], 595.91.07\n"
	rows := parseSMIRows(text, smiFieldsAll)
	if len(rows) != 1 {
		t.Fatalf("want 1 row, got %d", len(rows))
	}
	r := rows[0]
	if r.index != 0 || r.uuid == "" || r.name != "NVIDIA GeForce RTX 5070 Ti" {
		t.Errorf("identity parsed wrong: %+v", r)
	}
	if normalizeBDF(r.bdf) != "0000:01:00.0" {
		t.Errorf("BDF = %q", r.bdf)
	}
	if r.memTotal != 16303 || r.memUsed != 4 || r.util != 0 || r.memUtil != 0 {
		t.Errorf("memory/util parsed wrong: %+v", r)
	}
	if r.temp != 38 || r.memTemp != -1 {
		t.Errorf("temperatures parsed wrong: temp=%d memTemp=%d", r.temp, r.memTemp)
	}
	if r.power != 9.40 || r.smClock != 180 || r.memClock != 405 {
		t.Errorf("power/clocks parsed wrong: %+v", r)
	}
	if r.eccUncorrected != -1 || r.retiredPending != -1 {
		t.Errorf("N/A health fields must be -1: %+v", r)
	}
	if r.pcieGen != 1 || r.pcieWidth != 8 {
		t.Errorf("PCIe parsed wrong: %+v", r)
	}
	if r.computeMajor != 12 || r.computeMinor != 0 {
		t.Errorf("compute cap parsed wrong: %d.%d", r.computeMajor, r.computeMinor)
	}
	if r.migCapable || r.migActive {
		t.Error("N/A MIG mode must not claim capability")
	}
	if r.driverVersion != "595.91.07" {
		t.Errorf("driver version = %q", r.driverVersion)
	}
}

// The official GFD labels observed on the RTX 5070 Ti node. The values must
// match exactly, including dash-sanitisation and the integer MiB memory.
func TestLabelsMatchOfficialGFDSet(t *testing.T) {
	devices := []vendors.Device{{
		Vendor: vendors.NVIDIA, UUID: "GPU-x", Index: 0, Model: "NVIDIA GeForce RTX 5070 Ti",
		MemoryMiB: 16303, Health: vendors.HealthHealthy,
		Labels: map[string]string{
			factProduct:       "NVIDIA GeForce RTX 5070 Ti",
			factMemoryMiB:     "16303",
			factFamily:        "blackwell",
			factComputeMajor:  "12",
			factComputeMinor:  "0",
			factMIGCapable:    "false",
			factMode:          "graphics",
			factDriverVersion: "595.91.07",
			factCUDAVersion:   "13.2",
			factMachine:       "Standard-PC-Q35-ICH9-2009",
		},
	}}
	got := New().Labels(devices)

	want := map[string]string{
		"nvidia.com/gpu.present":          "true",
		"nvidia.com/gpu.count":            "1",
		"nvidia.com/gpu.product":          "NVIDIA-GeForce-RTX-5070-Ti",
		"nvidia.com/gpu.memory":           "16303",
		"nvidia.com/gpu.family":           "blackwell",
		"nvidia.com/gpu.compute.major":    "12",
		"nvidia.com/gpu.compute.minor":    "0",
		"nvidia.com/gpu.mode":             "graphics",
		"nvidia.com/gpu.machine":          "Standard-PC-Q35-ICH9-2009",
		"nvidia.com/gpu.replicas":         "1",
		"nvidia.com/gpu.sharing-strategy": "none",
		"nvidia.com/mig.capable":          "false",
		// No "nvidia.com/mig.strategy": that is a MIG-manager configuration value,
		// not a hardware fact; claiming it without a MIG manager was fabrication
		// (a card with mig.capable=false carried a MIG strategy label).
		"nvidia.com/vgpu.present":                 "false",
		"nvidia.com/cuda.driver-version.full":     "595.91.07",
		"nvidia.com/cuda.driver-version.major":    "595",
		"nvidia.com/cuda.driver-version.minor":    "91",
		"nvidia.com/cuda.driver-version.revision": "07",
		"nvidia.com/cuda.driver.major":            "595",
		"nvidia.com/cuda.driver.minor":            "91",
		"nvidia.com/cuda.driver.rev":              "07",
		"nvidia.com/cuda.runtime-version.full":    "13.2",
		"nvidia.com/cuda.runtime-version.major":   "13",
		"nvidia.com/cuda.runtime-version.minor":   "2",
		"nvidia.com/cuda.runtime.major":           "13",
		"nvidia.com/cuda.runtime.minor":           "2",
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %q, want %q", k, got[k], v)
		}
	}
	for k := range got {
		if len(k) > len("nvidia.com/") && k[:len("nvidia.com/")] == "nvidia.com/" {
			if _, ok := want[k]; !ok {
				t.Errorf("unexpected official label %s=%q (component-deploy labels must not be claimed)", k, got[k])
			}
		}
	}
}

func TestCollectEmitsCanonicalMetrics(t *testing.T) {
	d := vendors.Device{
		Vendor: vendors.NVIDIA, UUID: "GPU-x", Index: 0, Model: "NVIDIA GeForce RTX 5070 Ti",
		BDF: "0000:01:00.0", MemoryMiB: 16303, Health: vendors.HealthHealthy,
		Labels: map[string]string{factDriverVersion: "595.91.07"},
		Usage: &vendors.Usage{
			MemoryUsedMiB: 4, UtilizationPct: 0, TemperatureC: 38, JunctionTempC: -1,
			MemoryTempC: -1, ECCErrors: -1, PowerWatts: 9.4, SMClockMHz: 180,
			MemoryClockMHz: 405, MemoryCopyUtilPct: 0, PCIeLinkWidth: 8, PCIeLinkGen: 1,
			RetiredPagesPending: -1, XIDErrors: -1,
		},
	}
	metrics, err := New().Collect(context.Background(), []vendors.Device{d})
	if err != nil {
		t.Fatalf("collect: %v", err)
	}
	byName := map[string]float64{}
	for _, m := range metrics {
		byName[m.Name] = m.Value
	}
	const mib = 1024 * 1024
	for name, want := range map[string]float64{
		"accelerator_memory_total_bytes":              16303 * mib,
		"accelerator_memory_used_bytes":               4 * mib,
		"accelerator_utilization_percent":             0,
		"accelerator_temperature_celsius":             38,
		"accelerator_power_watts":                     9.4,
		"accelerator_gpu_clock_mhz":                   180,
		"accelerator_memory_clock_mhz":                405,
		"accelerator_memory_copy_utilization_percent": 0,
		"accelerator_pcie_link_width":                 8,
		"accelerator_pcie_link_gen":                   1,
	} {
		if got, ok := byName[name]; !ok || got != want {
			t.Errorf("%s = %v (present=%v), want %v", name, got, ok, want)
		}
	}
	for _, absent := range []string{
		"accelerator_memory_temperature_celsius",
		"accelerator_ecc_uncorrected_total",
		"accelerator_retired_pages_pending",
		"accelerator_xid_errors",
	} {
		if _, ok := byName[absent]; ok {
			t.Errorf("%s must be omitted when the driver reports N/A", absent)
		}
	}
	// The DCGM dashboards group by the eight-digit pci_bus_id and carry the
	// driver version as DCGM_FI_DRIVER_VERSION; emit both on every sample.
	for _, m := range metrics {
		if got := m.Labels["pci_bus_id"]; got != "00000000:01:00.0" {
			t.Errorf("%s pci_bus_id = %q", m.Name, got)
		}
		if got := m.Labels["DCGM_FI_DRIVER_VERSION"]; got != "595.91.07" {
			t.Errorf("%s driver-version label = %q", m.Name, got)
		}
	}
}

func TestReadCDIMapsUUIDToQualifiedName(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "k8s.device-plugin.nvidia.com-gpu.json"), `{
  "cdiVersion": "0.5.0",
  "kind": "k8s.device-plugin.nvidia.com/gpu",
  "devices": [{"name": "GPU-REF-00"}]
}`)
	m := readCDI(dir)
	got := m["gpu-ref-00"]
	want := "k8s.device-plugin.nvidia.com/gpu=GPU-REF-00"
	if got != want {
		t.Fatalf("CDI name = %q, want %q", got, want)
	}
}

// containerd searches /etc/cdi and /var/run/cdi. Both must be consulted.
func TestReadCDISearchesEveryRoot(t *testing.T) {
	first := t.TempDir()
	second := t.TempDir()
	writeFile(t, filepath.Join(second, "nvidia.json"), `{
  "kind": "k8s.device-plugin.nvidia.com/gpu",
  "devices": [{"name": "GPU-second"}]
}`)
	m := readCDI(first + ":" + second)
	if m["gpu-second"] == "" {
		t.Fatalf("second root was not searched: %v", m)
	}
}

// nvidia-ctk commonly writes YAML; the GPU Operator toolkit writes JSON. Both
// must resolve to the same qualified name.
func TestReadCDIParsesYAML(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "nvidia.yaml"), `kind: k8s.device-plugin.nvidia.com/gpu
devices:
  - name: GPU-yaml
`)
	m := readCDI(dir)
	if got, want := m["gpu-yaml"], "k8s.device-plugin.nvidia.com/gpu=GPU-yaml"; got != want {
		t.Fatalf("YAML CDI name = %q, want %q", got, want)
	}
}

// Two NVIDIA specs can describe the same GPU. The device-plugin kind is the
// one the official allocation path uses, so it must win over the management
// spec; a non-NVIDIA spec must be ignored entirely.
func TestReadCDIPrefersDevicePluginKind(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "management.nvidia.com-gpu.yaml"), `kind: management.nvidia.com/gpu
devices:
  - name: GPU-x
`)
	writeFile(t, filepath.Join(dir, "k8s.device-plugin.nvidia.com-gpu.json"), `{
  "kind": "k8s.device-plugin.nvidia.com/gpu",
  "devices": [{"name": "GPU-x"}]
}`)
	writeFile(t, filepath.Join(dir, "other.json"), `{
  "kind": "vendor.example/gpu",
  "devices": [{"name": "GPU-x"}]
}`)
	m := readCDI(dir)
	if got, want := m["gpu-x"], "k8s.device-plugin.nvidia.com/gpu=GPU-x"; got != want {
		t.Fatalf("CDI name = %q, want %q", got, want)
	}
}

func TestReadCDIIgnoresNonNVIDIASpecs(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "other.json"), `{
  "kind": "vendor.example/gpu",
  "devices": [{"name": "GPU-x"}]
}`)
	if m := readCDI(dir); m != nil {
		t.Fatalf("non-NVIDIA spec must be ignored, got %v", m)
	}
}

func TestFamilyAndMode(t *testing.T) {
	for _, tc := range []struct {
		major, minor int
		model        string
		want         string
	}{
		{12, 0, "NVIDIA GeForce RTX 5070 Ti", "blackwell"},
		{9, 0, "NVIDIA H100 80GB HBM3", "hopper"},
		{8, 9, "NVIDIA L40S", "ada"},
		{8, 6, "NVIDIA A10", "ampere"},
		{7, 5, "NVIDIA T4", "turing"},
		{-1, -1, "NVIDIA H100 80GB HBM3", "hopper"},
		{-1, -1, "NVIDIA GeForce RTX 5070 Ti", "blackwell"},
	} {
		if got := familyFor(tc.major, tc.minor, tc.model); got != tc.want {
			t.Errorf("familyFor(%d.%d, %q) = %q, want %q", tc.major, tc.minor, tc.model, got, tc.want)
		}
	}
	if got := modeForModel("NVIDIA GeForce RTX 5070 Ti"); got != "graphics" {
		t.Errorf("RTX mode = %q", got)
	}
	if got := modeForModel("NVIDIA H100 80GB HBM3"); got != "compute" {
		t.Errorf("H100 mode = %q", got)
	}
}

// gpu.count follows GFD's "GPUs the driver can see" semantics, not the
// allocatable count. A card this build refuses to hand out must still be
// visible in nvidia.com/gpu.count; accelerator.com/count is the scheduling
// number and is 0.
func TestLabelsCountVisibleDevices(t *testing.T) {
	devices := []vendors.Device{
		{Vendor: vendors.NVIDIA, UUID: "GPU-a", Health: vendors.HealthHealthy, Labels: map[string]string{factProduct: "NVIDIA B200"}},
		{Vendor: vendors.NVIDIA, UUID: "GPU-b", Health: vendors.HealthUnhealthy, Labels: map[string]string{factProduct: "NVIDIA B200"}},
	}
	got := New().Labels(devices)
	if got["nvidia.com/gpu.present"] != "true" || got["nvidia.com/gpu.count"] != "2" {
		t.Fatalf("present/count = %q/%q, want true/2", got["nvidia.com/gpu.present"], got["nvidia.com/gpu.count"])
	}
}

// The vendor-level capability matrix must not claim MIG allocation: this build
// has no PartitionProvider and marks MIG-enabled GPUs unhealthy.
func TestCapabilitiesDoNotClaimMIGAllocation(t *testing.T) {
	if New().Capabilities().MIG {
		t.Fatal("MIG allocation is not implemented; Capabilities.MIG must be false")
	}
}

func TestSplitVersionKeepsLeadingZero(t *testing.T) {
	major, minor, rev := splitVersion("595.91.07")
	if major != "595" || minor != "91" || rev != "07" {
		t.Fatalf("splitVersion = %q.%q.%q", major, minor, rev)
	}
}

// The DMI product name contains spaces, parentheses, a plus and a comma. GFD
// collapses the whole run into one dash; the value observed on the real node is
// Standard-PC-Q35-ICH9-2009.
func TestGFDSanitizeCollapsesSeparatorRuns(t *testing.T) {
	for in, want := range map[string]string{
		"NVIDIA GeForce RTX 5070 Ti":     "NVIDIA-GeForce-RTX-5070-Ti",
		"Standard PC (Q35 + ICH9, 2009)": "Standard-PC-Q35-ICH9-2009",
		"  weird__name..  ":              "weird__name",
	} {
		if got := gfdSanitize(in); got != want {
			t.Errorf("gfdSanitize(%q) = %q, want %q", in, got, want)
		}
	}
}

func contains(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}
