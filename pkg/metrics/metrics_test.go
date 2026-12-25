package metrics

import (
	"strings"
	"testing"
	"time"

	"github.com/liqcui/universal-gpu-operator/pkg/vendors"
)

// Label values come from vendor tooling and can contain quotes, backslashes and
// newlines. They must be escaped exactly once: %q on an already-escaped string
// doubles every backslash and breaks the exposition format silently.
func TestRenderEscapesLabelValuesExactlyOnce(t *testing.T) {
	e := New()
	e.Set(Snapshot{
		Devices: []vendors.Device{{
			Vendor: vendors.THead, UUID: `u"1\2`, Index: 0, Health: vendors.HealthHealthy, Model: "M890P",
		}},
	})

	body := render(e.snap)
	for _, line := range strings.Split(body, "\n") {
		if !strings.HasPrefix(line, "accelerator_device_health{") {
			continue
		}
		if !strings.Contains(line, `uuid="u\"1\\2"`) {
			t.Fatalf("label value is not escaped exactly once: %s", line)
		}
		return
	}
	t.Fatalf("no device_health sample in:\n%s", body)
}

// A ready vendor must still produce a series. Emitting samples only for failing
// vendors made a recovered node look like a node that never had that vendor.
func TestVendorReadySeriesExistsForEveryVendor(t *testing.T) {
	e := New()
	e.Set(Snapshot{
		VendorReady: map[vendors.ID]bool{vendors.THead: true, vendors.AMD: false},
		VendorError: map[vendors.ID]string{vendors.AMD: "DriverNotReady: no amdgpu"},
	})

	body := render(e.snap)
	if !strings.Contains(body, `accelerator_vendor_ready{vendor="theader",reason=""} 1`) {
		t.Errorf("ready vendor has no series:\n%s", body)
	}
	if !strings.Contains(body, `accelerator_vendor_ready{vendor="amd",reason="DriverNotReady: no amdgpu"} 0`) {
		t.Errorf("failing vendor series is wrong:\n%s", body)
	}
}

// An alias is only defensible when name *and* unit match. Bytes-vs-MiB and
// ECC-vs-XID are the two mistakes this test exists to prevent from coming back.
func TestAliasRespectsUnitsAndSemantics(t *testing.T) {
	if _, ok := Alias["accelerator_memory_total_bytes"]; ok {
		t.Error("memory is in bytes and DCGM_FI_DEV_FB_TOTAL is in MiB; aliasing it produces dashboards that are off by 1024^2")
	}
	if got := Alias["accelerator_ecc_uncorrected_total"]; strings.Contains(got, "XID") {
		t.Errorf("ECC errors are not XID events; got alias %q", got)
	}
	if got := Alias["accelerator_utilization_percent"]; got != "DCGM_FI_DEV_GPU_UTIL" {
		t.Errorf("utilization alias changed unexpectedly: %q", got)
	}
}

func TestRenderIsStableForEmptySnapshot(t *testing.T) {
	e := New()
	e.snap.UpdatedAt = time.Now()
	body := render(e.snap)
	if !strings.Contains(body, "accelerator_devices_total 0") {
		t.Fatalf("want devices_total 0 on an empty node:\n%s", body)
	}
	if strings.Contains(body, "accelerator_device_health{") {
		t.Fatalf("no devices means no health series:\n%s", body)
	}
}

// The DCGM alias family carries per-sample pod attribution, which is what makes
// a node-level dashboard usable. The canonical accelerator_* series deliberately
// stays pod-agnostic (allocation is a separate family).
func TestRenderDCGMAliasesCarryPodAttribution(t *testing.T) {
	e := New()
	e.Set(Snapshot{
		NodeName: "node-a",
		Devices: []vendors.Device{{
			Vendor: vendors.NVIDIA, UUID: "GPU-x", Index: 0, Model: "NVIDIA GeForce RTX 5070 Ti",
			MemoryMiB: 16303, Health: vendors.HealthHealthy,
		}},
		Metrics: []vendors.Metric{{
			Name: "accelerator_utilization_percent", Value: 12,
			Labels: map[string]string{"vendor": "nvidia", "device": "0", "uuid": "GPU-x", "model": "NVIDIA GeForce RTX 5070 Ti"},
		}},
		Allocations: map[string]PodRef{
			"nvidia:GPU-x": {Namespace: "default", Pod: "trainer", Container: "app"},
		},
	})
	body := render(e.snap)

	var line string
	for _, l := range strings.Split(body, "\n") {
		if strings.HasPrefix(l, "DCGM_FI_DEV_GPU_UTIL{") {
			line = l
			break
		}
	}
	if line == "" {
		t.Fatalf("no DCGM_FI_DEV_GPU_UTIL alias:\n%s", body)
	}
	for _, want := range []string{`gpu="0"`, `UUID="GPU-x"`, `pod="trainer"`, `namespace="default"`, `container="app"`, `hostname="node-a"`} {
		if !strings.Contains(line, want) {
			t.Errorf("alias line missing %s: %s", want, line)
		}
	}
}

func TestRenderDCGMCompatibilityFamilies(t *testing.T) {
	const mib = 1024 * 1024
	e := New()
	e.Set(Snapshot{
		NodeName: "node-a",
		Devices: []vendors.Device{{
			Vendor: vendors.AMD, UUID: "u0", Index: 0, Model: "AMD Radeon Pro W7900D",
			MemoryMiB: 49136, Health: vendors.HealthHealthy,
		}},
		Metrics: []vendors.Metric{
			{Name: "accelerator_memory_total_bytes", Value: 49136 * mib, Labels: map[string]string{"device": "0", "uuid": "u0", "model": "AMD Radeon Pro W7900D"}},
			{Name: "accelerator_memory_used_bytes", Value: 25 * mib, Labels: map[string]string{"device": "0", "uuid": "u0", "model": "AMD Radeon Pro W7900D"}},
			{Name: "accelerator_utilization_percent", Value: 14, Labels: map[string]string{"device": "0", "uuid": "u0", "model": "AMD Radeon Pro W7900D"}},
			{Name: "accelerator_power_watts", Value: 52.5, Labels: map[string]string{"device": "0", "uuid": "u0", "model": "AMD Radeon Pro W7900D"}},
		},
	})
	body := render(e.snap)

	for _, want := range []string{
		`DCGM_FI_DEV_FB_TOTAL{UUID="u0",device="0",gpu="0",hostname="node-a",model="AMD Radeon Pro W7900D",modelName="AMD Radeon Pro W7900D",uuid="u0"} 49136`,
		`DCGM_CUSTOM_DEV_FB_TOTAL{UUID="u0",device="0",gpu="0",hostname="node-a",model="AMD Radeon Pro W7900D",modelName="AMD Radeon Pro W7900D",uuid="u0"} 49136`,
		`DCGM_FI_DEV_FB_USED{UUID="u0",device="0",gpu="0",hostname="node-a",model="AMD Radeon Pro W7900D",modelName="AMD Radeon Pro W7900D",uuid="u0"} 25`,
		`DCGM_FI_DEV_FB_FREE{UUID="u0",device="0",gpu="0",hostname="node-a",model="AMD Radeon Pro W7900D",modelName="AMD Radeon Pro W7900D",uuid="u0"} 49111`,
		`DCGM_FI_DEV_POWER_USAGE{UUID="u0",device="0",gpu="0",hostname="node-a",model="AMD Radeon Pro W7900D",modelName="AMD Radeon Pro W7900D",uuid="u0"} 52.5`,
		`DCGM_FI_DEV_COUNT{hostname="node-a"} 1`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %s\nbody:\n%s", want, body)
		}
	}
}

func TestRenderAllocationMetrics(t *testing.T) {
	e := New()
	e.Set(Snapshot{
		NodeName: "node-a",
		Devices: []vendors.Device{
			{Vendor: vendors.AMD, UUID: "u0", Index: 0, Model: "gfx", Health: vendors.HealthHealthy},
			{Vendor: vendors.AMD, UUID: "u1", Index: 1, Model: "gfx", Health: vendors.HealthHealthy},
		},
		Allocations: map[string]PodRef{
			"amd:u0": {Namespace: "default", Pod: "trainer", Container: "app"},
		},
	})
	body := render(e.snap)
	for _, want := range []string{
		"accelerator_allocated_devices 1",
		"accelerator_free_devices 1",
		`accelerator_device_allocated{container="app",device="0",model="gfx",namespace="default",pod="trainer",uuid="u0",vendor="amd"} 1`,
		`accelerator_device_allocated{container="",device="1",model="gfx",namespace="",pod="",uuid="u1",vendor="amd"} 0`,
		`allocated_num_devices{hostname="node-a"} 1`,
		`num_devices{hostname="node-a"} 2`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %s\nbody:\n%s", want, body)
		}
	}
}
