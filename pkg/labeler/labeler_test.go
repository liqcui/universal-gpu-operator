package labeler

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/liqcui/universal-gpu-operator/pkg/resource"
	"github.com/liqcui/universal-gpu-operator/pkg/vendors"
)

func card(vendorID vendors.ID, uuid string, numa int, health vendors.Health) vendors.Device {
	return vendors.Device{Vendor: vendorID, UUID: uuid, NUMA: numa, Health: health, Model: "M890P", MemoryMiB: 65536}
}

// The label set is a contract with two readers: humans selecting nodes and the
// controller's node summary. Both rely on the same keys existing everywhere, so a
// node with no accelerator must still carry every key with a negative value.
func TestComputeAlwaysReturnsTheSameKeySet(t *testing.T) {
	keys := []string{
		resource.LabelInstalled, resource.LabelReady, resource.LabelCount,
		resource.LabelVendor, resource.LabelModel, resource.LabelProduct,
		resource.LabelMemory, resource.LabelMixed, resource.LabelPartition,
	}

	empty := Compute(Input{})
	for _, k := range keys {
		if _, ok := empty[k]; !ok {
			t.Errorf("empty node is missing label %q: a merge patch cannot clear a key by omission", k)
		}
	}
	if empty[resource.LabelInstalled] != "false" || empty[resource.LabelReady] != "false" {
		t.Errorf("want installed=false ready=false on a CPU node, got %q/%q",
			empty[resource.LabelInstalled], empty[resource.LabelReady])
	}
	if empty[resource.LabelVendor] != noneValue || empty[resource.LabelMixed] != "false" || empty[resource.LabelCount] != "0" {
		t.Errorf("want vendor=none mixed=false count=0, got %q/%q/%q",
			empty[resource.LabelVendor], empty[resource.LabelMixed], empty[resource.LabelCount])
	}
}

// A card whose driver is broken must be visible. Reporting installed=false hides
// the one condition the operator exists to surface.
func TestBrokenDriverIsInstalledButNotReady(t *testing.T) {
	got := Compute(Input{
		Detected:    []vendors.ID{vendors.THead},
		VendorReady: map[vendors.ID]bool{vendors.THead: false},
	})

	if got[resource.LabelInstalled] != "true" {
		t.Errorf("hardware is present; want installed=true, got %q", got[resource.LabelInstalled])
	}
	if got[resource.LabelReady] != "false" {
		t.Errorf("driver is broken; want ready=false, got %q", got[resource.LabelReady])
	}
	if got[resource.LabelCount] != "0" {
		t.Errorf("want count=0 (nothing allocatable), got %q", got[resource.LabelCount])
	}
	if got[resource.LabelVendor] != string(vendors.THead) {
		t.Errorf("want vendor preserved from PCI detection, got %q", got[resource.LabelVendor])
	}
}

func TestMixedNodeIsReportedAsMixed(t *testing.T) {
	devices := []vendors.Device{
		card(vendors.THead, "a", 0, vendors.HealthHealthy),
		card(vendors.THead, "b", 0, vendors.HealthHealthy),
		card(vendors.NVIDIA, "c", 1, vendors.HealthHealthy),
	}
	got := Compute(Input{
		Devices:     devices,
		Detected:    []vendors.ID{vendors.THead, vendors.NVIDIA},
		VendorReady: map[vendors.ID]bool{vendors.THead: true, vendors.NVIDIA: true},
	})

	if got[resource.LabelMixed] != "true" {
		t.Errorf("want mixed=true, got %q", got[resource.LabelMixed])
	}
	// Two T-Head cards vs one NVIDIA card: the dominant vendor is decided by count,
	// not by alphabetical luck.
	if got[resource.LabelVendor] != string(vendors.THead) {
		t.Errorf("want dominant vendor theader, got %q", got[resource.LabelVendor])
	}
	if got[resource.LabelReady] != "true" || got[resource.LabelCount] != "3" {
		t.Errorf("want ready=true count=3, got %q/%q", got[resource.LabelReady], got[resource.LabelCount])
	}
	if got[resource.LabelMemory] != "64GB" {
		t.Errorf("want memory=64GB, got %q", got[resource.LabelMemory])
	}
}

// One unhealthy vendor on a mixed node makes the whole node not-ready: a pod that
// requested capacity from the broken vendor would never start.
func TestOneUnreadyVendorBlocksReady(t *testing.T) {
	got := Compute(Input{
		Devices:     []vendors.Device{card(vendors.THead, "a", 0, vendors.HealthHealthy)},
		Detected:    []vendors.ID{vendors.THead, vendors.AMD},
		VendorReady: map[vendors.ID]bool{vendors.THead: true, vendors.AMD: false},
	})
	if got[resource.LabelReady] != "false" {
		t.Errorf("want ready=false when one vendor is broken, got %q", got[resource.LabelReady])
	}
}

// Unhealthy devices must not be counted: count is what the scheduler will enforce.
func TestCountExcludesUnhealthyDevices(t *testing.T) {
	got := Compute(Input{
		Devices: []vendors.Device{
			card(vendors.THead, "a", 0, vendors.HealthHealthy),
			card(vendors.THead, "b", 0, vendors.HealthUnhealthy),
			card(vendors.THead, "c", 0, vendors.HealthUnknown),
		},
		Detected:    []vendors.ID{vendors.THead},
		VendorReady: map[vendors.ID]bool{vendors.THead: true},
	})
	if got[resource.LabelCount] != "1" {
		t.Errorf("want count=1 (only the healthy card), got %q", got[resource.LabelCount])
	}
}

// Removing a key must produce an explicit null in the patch, otherwise the old
// value stays on the node and nothing ever clears it.
func TestPatchBodyNullsDroppedKeys(t *testing.T) {
	prev := map[string]string{resource.LabelVendor: "theader", "obsolete.example.com/x": "1"}
	next := map[string]string{resource.LabelVendor: "theader"}

	body := patchBody(prev, next)
	if v, ok := body["obsolete.example.com/x"]; !ok || v != nil {
		t.Fatalf("want an explicit null for the dropped key, got %#v", body)
	}
	if body[resource.LabelVendor] != "theader" {
		t.Fatalf("want the surviving key preserved, got %#v", body)
	}
}

// A 48 GiB Radeon Pro reports 49136 MiB in sysfs (usable VRAM after carve-outs).
// Truncating to 47GB would make a datasheet-derived nodeSelector never match.
func TestMemoryLabelRoundsUpToTheDatasheetSize(t *testing.T) {
	devices := []vendors.Device{
		{Vendor: vendors.AMD, UUID: "a", Health: vendors.HealthHealthy, Model: "gfx-744b", MemoryMiB: 49136},
		{Vendor: vendors.AMD, UUID: "b", Health: vendors.HealthHealthy, Model: "gfx-744b", MemoryMiB: 49136},
	}
	got := Compute(Input{
		Devices:     devices,
		Detected:    []vendors.ID{vendors.AMD},
		VendorReady: map[vendors.ID]bool{vendors.AMD: true},
	})
	if got[resource.LabelMemory] != "48GB" {
		t.Errorf("want memory=48GB, got %q", got[resource.LabelMemory])
	}
}

// The official AMD labeller writes AMD_Radeon_Pro_W7900D for the same card.
// Model/product labels must sanitize spaces the same way so nodeSelector written
// against one operator works with the other.
func TestSanitizeEncodesSpacesLikeOfficialAMDLabel(t *testing.T) {
	if got := sanitize("AMD Radeon Pro W7900D"); got != "AMD_Radeon_Pro_W7900D" {
		t.Errorf("want AMD_Radeon_Pro_W7900D, got %q", got)
	}
}

// Adapter-provided ecosystem labels must land on the node with sanitized
// values, so official nodeSelectors (amd.com/gpu.*, thead.com/ppu.present,
// ppu.alibabacloud.com/gpu.*) keep working alongside accelerator.com/*.
func TestVendorLabelsAreMergedAndSanitized(t *testing.T) {
	got := Compute(Input{
		Devices:     []vendors.Device{card(vendors.AMD, "a", 0, vendors.HealthHealthy)},
		Detected:    []vendors.ID{vendors.AMD},
		VendorReady: map[vendors.ID]bool{vendors.AMD: true},
		VendorLabels: map[string]string{
			"amd.com/gpu.product-name":           "AMD Radeon Pro W7900D",
			"amd.com/gpu.cu-count":               "96",
			"feature.node.kubernetes.io/amd-gpu": "true",
			"empty.example/label":                "",
		},
	})
	if got["amd.com/gpu.product-name"] != "AMD_Radeon_Pro_W7900D" {
		t.Errorf("product-name not sanitized: %q", got["amd.com/gpu.product-name"])
	}
	if got["amd.com/gpu.cu-count"] != "96" || got["feature.node.kubernetes.io/amd-gpu"] != "true" {
		t.Errorf("vendor labels missing: %v", got)
	}
	if _, ok := got["empty.example/label"]; ok {
		t.Error("empty vendor label must be skipped")
	}
	if got[resource.LabelVendor] != string(vendors.AMD) {
		t.Errorf("unified labels must still be present: %v", got)
	}
}

// The five-minute replay is a backstop, not the drift-correction mechanism: when
// the caller has the node's live labels, a deleted/changed key must trigger a write
// on the next cycle instead of waiting for the timer.
func TestNeedsWriteCorrectsDriftFromObservedLabels(t *testing.T) {
	next := map[string]string{
		resource.LabelVendor: "nvidia",
		resource.LabelCount:  "2",
	}
	p := &Patcher{last: next, lastAt: time.Now()} // just wrote, cache is fresh
	owned := map[string]string{resource.LabelVendor: "", resource.LabelCount: ""}

	if p.needsWrite(next, Observed{Labels: next, Valid: true}, owned) {
		t.Fatal("nothing changed and observed matches: must not write")
	}

	// Observed is missing one of our keys (someone deleted it).
	drifted := map[string]string{resource.LabelVendor: "nvidia"}
	if !p.needsWrite(next, Observed{Labels: drifted, Valid: true}, owned) {
		t.Fatal("a deleted label must be re-written immediately, not after five minutes")
	}

	// Observed has a different value (someone changed it).
	stale := map[string]string{resource.LabelVendor: "theader", resource.LabelCount: "2"}
	if !p.needsWrite(next, Observed{Labels: stale, Valid: true}, owned) {
		t.Fatal("a changed label must be re-written immediately")
	}

	// The ownership record mentions a key we no longer produce: something has to be
	// retracted, even though the computed labels and the node agree.
	retiring := map[string]string{
		resource.LabelVendor: "", resource.LabelCount: "", "nvidia.com/mig.strategy": "",
	}
	if !p.needsWrite(next, Observed{Valid: true}, retiring) {
		t.Fatal("a retired key in the ownership record must trigger a write")
	}

	// No observation available: fall back to the timer.
	fresh := &Patcher{last: next, lastAt: time.Now()}
	if fresh.needsWrite(next, Observed{}, owned) {
		t.Fatal("with no observation, a fresh write must not be repeated")
	}
	old := &Patcher{last: next, lastAt: time.Now().Add(-6 * time.Minute)}
	if !old.needsWrite(next, Observed{}, owned) {
		t.Fatal("the periodic replay must still happen")
	}
}

func TestNeedsWriteOnFirstRun(t *testing.T) {
	p := &Patcher{}
	if !p.needsWrite(Compute(Input{}), Observed{}, nil) {
		t.Fatal("the first run must always write")
	}
}

func TestContainsAll(t *testing.T) {
	have := map[string]string{"a": "1", "b": "2"}
	if !containsAll(have, map[string]string{"a": "1"}) {
		t.Error("subset should match")
	}
	if containsAll(have, map[string]string{"a": "1", "c": "3"}) {
		t.Error("missing key must not match")
	}
	if containsAll(have, map[string]string{"a": "9"}) {
		t.Error("different value must not match")
	}
}

// A label retired by a later release must be retracted from nodes an older release
// touched. p.last is process memory and proves nothing after a restart, so the
// ownership annotation is what makes this work across upgrades.
func TestSyncRetractsKeysRetiredByAPreviousRelease(t *testing.T) {
	retired := "nvidia.com/mig.strategy"
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
		Name: "n1",
		Labels: map[string]string{
			retired:               "single", // written by the older release
			"example.com/foreign": "keep-me",
		},
		Annotations: map[string]string{
			ManagedLabelsAnnotation: retired + "," + resource.LabelDevice,
		},
	}}
	cs := fake.NewSimpleClientset(node)
	var patch []byte
	cs.PrependReactor("patch", "nodes", func(a k8stesting.Action) (bool, runtime.Object, error) {
		patch = a.(k8stesting.PatchAction).GetPatch()
		return true, node, nil
	})

	p := &Patcher{Client: cs, NodeName: "n1"}
	in := Input{
		Devices:     []vendors.Device{card(vendors.NVIDIA, "GPU-1", 0, vendors.HealthHealthy)},
		Detected:    []vendors.ID{vendors.NVIDIA},
		VendorReady: map[vendors.ID]bool{vendors.NVIDIA: true},
	}
	obs := ObservedFrom(node.Labels, node.Annotations[ManagedLabelsAnnotation])
	if err := p.Sync(context.Background(), in, obs); err != nil {
		t.Fatalf("Sync: %v", err)
	}

	var body struct {
		Metadata struct {
			Labels      map[string]*string `json:"labels"`
			Annotations map[string]string  `json:"annotations"`
		} `json:"metadata"`
	}
	if err := json.Unmarshal(patch, &body); err != nil {
		t.Fatalf("patch is not JSON: %v (%s)", err, patch)
	}
	v, ok := body.Metadata.Labels[retired]
	if !ok || v != nil {
		t.Fatalf("retired key %q must be nulled in the patch, got present=%v value=%v", retired, ok, v)
	}
	if _, ok := body.Metadata.Labels["example.com/foreign"]; ok {
		t.Error("a label this operator never wrote must not appear in the patch")
	}
	if got := body.Metadata.Annotations[ManagedLabelsAnnotation]; got == "" || strings.Contains(got, retired) {
		t.Errorf("annotation must list only the current keys, got %q", got)
	}
	if got := body.Metadata.Labels[resource.LabelVendor]; got == nil || *got != "nvidia" {
		t.Errorf("vendor label must still be written, got %v", got)
	}
}

// A transient vendor failure must not retract the vendor's labels. On such a
// cycle Compute cannot see the vendor's labels; the previous values stay until
// enumeration succeeds again, while the unified labels still say ready=false.
// Without this a rollout (empty in-memory cache) produced a visible label blip.
func TestSyncPreservesVendorLabelsWhenCycleIncomplete(t *testing.T) {
	const vendorKey = "nvidia.com/gpu.product"
	mkNode := func() *corev1.Node {
		return &corev1.Node{ObjectMeta: metav1.ObjectMeta{
			Name: "n1",
			Labels: map[string]string{
				resource.LabelInstalled: "true",
				resource.LabelVendor:    "nvidia",
				resource.LabelReady:     "false",
				resource.LabelCount:     "0",
				vendorKey:               "NVIDIA-GeForce-RTX-5070-Ti",
			},
			Annotations: map[string]string{
				ManagedLabelsAnnotation: strings.Join([]string{
					resource.LabelInstalled, resource.LabelVendor, resource.LabelReady,
					resource.LabelCount, vendorKey,
				}, ","),
			},
		}}
	}
	patchLabels := func(t *testing.T, in Input) map[string]*string {
		t.Helper()
		node := mkNode()
		cs := fake.NewSimpleClientset(node)
		var patch []byte
		cs.PrependReactor("patch", "nodes", func(a k8stesting.Action) (bool, runtime.Object, error) {
			patch = a.(k8stesting.PatchAction).GetPatch()
			return true, node, nil
		})
		p := &Patcher{Client: cs, NodeName: "n1"}
		obs := ObservedFrom(node.Labels, node.Annotations[ManagedLabelsAnnotation])
		if err := p.Sync(context.Background(), in, obs); err != nil {
			t.Fatalf("Sync: %v", err)
		}
		var body struct {
			Metadata struct {
				Labels map[string]*string `json:"labels"`
			} `json:"metadata"`
		}
		if err := json.Unmarshal(patch, &body); err != nil {
			t.Fatalf("patch is not JSON: %v (%s)", err, patch)
		}
		return body.Metadata.Labels
	}

	broken := map[vendors.ID]bool{vendors.NVIDIA: false}
	in := Input{
		Detected:    []vendors.ID{vendors.NVIDIA},
		VendorReady: broken,
		Incomplete:  true,
	}
	got := patchLabels(t, in)
	if v, ok := got[vendorKey]; !ok || v == nil || *v != "NVIDIA-GeForce-RTX-5070-Ti" {
		t.Fatalf("incomplete cycle must preserve %s, got present=%v value=%v", vendorKey, ok, v)
	}

	// Once a full cycle completes (the vendor was enumerated; it simply has no
	// labels to report), the stale vendor key must be retracted.
	in.Incomplete = false
	got = patchLabels(t, in)
	if v, ok := got[vendorKey]; !ok || v != nil {
		t.Fatalf("complete cycle must retract %s, got present=%v value=%v", vendorKey, ok, v)
	}
}

func TestJoinSplitKeys(t *testing.T) {
	m := map[string]string{"b": "1", "a": "2", resource.LabelVendor: "nvidia"}
	joined := joinKeys(m)
	want := "a,accelerator.com/vendor,b" // sorted, so a stable annotation value
	if joined != want {
		t.Errorf("joinKeys = %q, want %q", joined, want)
	}
	back := splitKeys(joined + ", ,")
	if len(back) != len(m) {
		t.Errorf("round trip lost keys: %v -> %v", m, back)
	}
	if len(splitKeys("")) != 0 {
		t.Error("empty annotation must yield no keys")
	}
}
