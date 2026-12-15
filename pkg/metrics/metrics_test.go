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
