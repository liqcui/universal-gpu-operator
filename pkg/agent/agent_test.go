package agent

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/liqcui/universal-gpu-operator/pkg/discovery"
	"github.com/liqcui/universal-gpu-operator/pkg/resource"
	"github.com/liqcui/universal-gpu-operator/pkg/vendors"
	_ "github.com/liqcui/universal-gpu-operator/pkg/vendors/all"
)

func newAgent(t *testing.T, mode string) *Agent {
	t.Helper()
	cfg := DefaultConfig()
	cfg.NodeName = "test-node"
	cfg.RunDevicePlugin = false // no sockets in unit tests
	cfg.ResourceMode = mode
	return New(cfg, nil)
}

// The invariant the whole resource model depends on: one card, one resource name.
// Publishing the same card under two names makes kubelet account for two units, and
// two pods — each asking for a different name — can be handed the same card.
func TestMergeNativeModeUsesOneNamePerCard(t *testing.T) {
	a := newAgent(t, ModeNative)
	devices := []vendors.Device{
		{Vendor: vendors.THead, UUID: "ppu-1", NativeResource: "alibabacloud.com/ppu", Health: vendors.HealthHealthy},
		{Vendor: vendors.Intel, UUID: "0000:3b:00.0", NativeResource: "gpu.intel.com/i915", Health: vendors.HealthHealthy},
		{Vendor: vendors.Intel, UUID: "0000:3c:00.0", NativeResource: "gpu.intel.com/xe", Health: vendors.HealthHealthy},
	}
	_, byResource := a.merge([]VendorState{{ID: vendors.THead, Ready: true, Devices: devices[:1]},
		{ID: vendors.Intel, Ready: true, Devices: devices[1:]}})

	if len(byResource) != 3 {
		t.Fatalf("want 3 resource names (ppu, i915, xe), got %v", keys(byResource))
	}
	if len(byResource["gpu.intel.com/i915"]) != 1 || len(byResource["gpu.intel.com/xe"]) != 1 {
		t.Fatalf("the two Intel KMDs must not share devices: %+v", byResource)
	}
	if _, ok := byResource[resource.Unified]; ok {
		t.Fatal("native mode must not publish the unified resource")
	}
}

// A device with no explicit name falls back to the adapter's default, so an adapter
// that does not care about SKU-specific names still works.
func TestMergeNativeModeFallsBackToVendorDefault(t *testing.T) {
	a := newAgent(t, ModeNative)
	_, byResource := a.merge([]VendorState{{
		ID:      vendors.NVIDIA,
		Ready:   true,
		Devices: []vendors.Device{{Vendor: vendors.NVIDIA, UUID: "GPU-1", Health: vendors.HealthHealthy}},
	}})

	if len(byResource["nvidia.com/gpu"]) != 1 {
		t.Fatalf("want the vendor default nvidia.com/gpu, got %v", keys(byResource))
	}
}

// Unified mode publishes exactly one name for every card, and nothing else.
func TestMergeUnifiedModePublishesOnlyTheUnifiedName(t *testing.T) {
	a := newAgent(t, ModeUnified)
	_, byResource := a.merge([]VendorState{
		{ID: vendors.THead, Ready: true, Devices: []vendors.Device{
			{Vendor: vendors.THead, UUID: "p1", NativeResource: "alibabacloud.com/ppu", Health: vendors.HealthHealthy}}},
		{ID: vendors.NVIDIA, Ready: true, Devices: []vendors.Device{
			{Vendor: vendors.NVIDIA, UUID: "n1", Health: vendors.HealthHealthy}}},
	})

	if len(byResource) != 1 {
		t.Fatalf("want only the unified resource, got %v", keys(byResource))
	}
	if len(byResource[resource.Unified]) != 2 {
		t.Fatalf("want both cards under the unified name, got %d", len(byResource[resource.Unified]))
	}
}

// A vendor that failed validation contributes nothing — and must not leave its
// resource name behind in the map (Manager.Sync retires names that disappear).
func TestMergeSkipsUnreadyVendors(t *testing.T) {
	a := newAgent(t, ModeNative)
	_, byResource := a.merge([]VendorState{
		{ID: vendors.THead, Ready: true, Devices: []vendors.Device{
			{Vendor: vendors.THead, UUID: "p1", Health: vendors.HealthHealthy}}},
		{ID: vendors.NVIDIA, Ready: false, Devices: []vendors.Device{
			{Vendor: vendors.NVIDIA, UUID: "n1", Health: vendors.HealthHealthy}}},
	})

	if _, ok := byResource["nvidia.com/gpu"]; ok {
		t.Fatal("an unready vendor must not advertise capacity it cannot serve")
	}
	if len(byResource) != 1 {
		t.Fatalf("want exactly one resource, got %v", keys(byResource))
	}
}

// No devices at all means no endpoints: the stale capacity is removed by
// Manager.Sync retiring the endpoints, not by publishing a zero-capacity resource.
func TestMergeWithNothingIsEmpty(t *testing.T) {
	a := newAgent(t, ModeNative)
	devices, byResource := a.merge(nil)
	if len(devices) != 0 || len(byResource) != 0 {
		t.Fatalf("want empty, got %d devices / %v", len(devices), keys(byResource))
	}
}

// The node condition reason must be a short token, and a node whose hardware exists
// but is unusable must not be reported as "driver not ready".
// The labeler must be able to tell "a detected vendor failed" from "there is no
// accelerator": the first preserves its previous vendor labels, the second
// retracts them.
func TestAnyVendorFailed(t *testing.T) {
	if anyVendorFailed(nil) {
		t.Error("an empty state list is a CPU node, not a vendor failure")
	}
	if anyVendorFailed([]VendorState{{ID: vendors.NVIDIA, Ready: true}}) {
		t.Error("all vendors ready must not be a failure")
	}
	if !anyVendorFailed([]VendorState{
		{ID: vendors.NVIDIA, Ready: true},
		{ID: vendors.AMD, Ready: false},
	}) {
		t.Error("one failed detected vendor makes the cycle incomplete")
	}
}

func TestFirstReasonToken(t *testing.T) {
	got := firstReasonToken("DriverNotReady: missing kernel modules: alixpu")
	if got != "DriverNotReady" {
		t.Fatalf("want DriverNotReady, got %q", got)
	}
	if firstReasonToken("") != "NotReady" {
		t.Fatalf("empty reason must not produce an empty condition reason")
	}
}

func keys(m map[string][]vendors.Device) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// The profile schema types warnings/vendors as arrays. A nil []string marshals
// to JSON null, and the API server rejects the WHOLE status apply with
// `status.warnings: Invalid value: "null"` — silently discarding every profile
// on cluster-c even though the cards were enumerated.
func TestProfileStatusNeverMarshalsNilArrays(t *testing.T) {
	a := newAgent(t, ModeNative)
	status := a.profileStatus(&discovery.Snapshot{}, nil)

	raw, err := json.Marshal(status)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if strings.Contains(string(raw), `"warnings":null`) {
		t.Fatalf("warnings must be [] not null: %s", raw)
	}
	if strings.Contains(string(raw), `"vendors":null`) {
		t.Fatalf("vendors must be [] not null: %s", raw)
	}
}

// The runtime gate is the difference between "capacity that works" and "capacity
// that fails inside the container". It defaults to blocking, and
// components.runtime.state=ignored is the only way to waive it — an explicit flag,
// because a policy knob that silently does nothing is worse than no knob.
func TestRuntimeGateBlocksByDefault(t *testing.T) {
	a := newAgent(t, ModeNative)

	notReady := vendors.RuntimeInfo{Required: true, Ready: false, Message: "no toolkit"}
	if !a.runtimeBlocksVendor(notReady, nil) {
		t.Fatal("a vendor whose runtime is missing must not be enumerated by default")
	}

	ready := vendors.RuntimeInfo{Required: true, Ready: true}
	if a.runtimeBlocksVendor(ready, nil) {
		t.Fatal("a ready runtime must not block enumeration")
	}

	if !a.runtimeBlocksVendor(ready, errors.New("boom")) {
		t.Fatal("an error from Ensure must block unless waived")
	}
}

func TestRuntimeGateCanBeWaived(t *testing.T) {
	a := newAgent(t, ModeNative)
	a.cfg.SkipRuntimeGate = true

	notReady := vendors.RuntimeInfo{Required: true, Ready: false, Message: "no toolkit"}
	if a.runtimeBlocksVendor(notReady, nil) {
		t.Fatal("SkipRuntimeGate must let the vendor through even when the runtime is missing")
	}
	if a.runtimeBlocksVendor(notReady, errors.New("boom")) {
		t.Fatal("SkipRuntimeGate must also ignore an Ensure error")
	}
}
