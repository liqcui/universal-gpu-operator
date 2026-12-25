// Package labeler writes the vendor-neutral node label family.
//
// One writer, one snapshot, all nodes. The labeler runs on nodes without any
// accelerator too, so that accelerator.com/installed=false always exists; that
// is what makes "select a usable accelerator node" a selector instead of a guess.
//
// Two invariants are load-bearing and were both violated by an earlier version:
//
//  1. Compute returns the *same key set* for every node, every cycle. A key that
//     is omitted keeps its old value on the node (a JSON merge patch only touches
//     the keys it names), so "no longer true" must be written as false/"", never
//     as absence. Otherwise a node that loses its cards stays ready=true forever.
//  2. "installed" means hardware is present, not "hardware works". A node whose
//     driver failed to load must be visible as installed=true,ready=false,count=0;
//     collapsing that into installed=false makes a broken node look like a CPU
//     node and hides exactly the failure an operator exists to surface.
package labeler

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"

	"github.com/liqcui/universal-gpu-operator/pkg/discovery"
	"github.com/liqcui/universal-gpu-operator/pkg/resource"
	"github.com/liqcui/universal-gpu-operator/pkg/vendors"
)

// Input is the merged view produced by the agent pipeline.
type Input struct {
	// Devices are the devices of *ready* vendors: the only ones that count.
	Devices []vendors.Device
	PCI     []discovery.PCIDevice
	// Detected lists vendors with accelerator PCI functions on this node,
	// regardless of whether their driver works. This is what makes
	// installed=true possible on a node with a broken driver.
	Detected []vendors.ID
	// VendorReady records per-vendor readiness so a partially broken node is not
	// labelled ready.
	VendorReady map[vendors.ID]bool
	// VendorLabels carries adapter-provided labels in the vendor's own family
	// (amd.com/gpu.*, thead.com/ppu.present, ppu.alibabacloud.com/gpu.*, ...),
	// so node selectors written for the official operators keep working.
	VendorLabels map[string]string
}

// noneValue is the honest value for a label whose subject does not exist.
const noneValue = "none"

// Compute derives the label set.
//
// Contract (docs/architecture/0001 §3):
//
//	installed  always written, false on nodes without accelerators
//	count      allocatable devices across all vendors
//	vendor     dominant vendor; none when no accelerator is present
//	model      dominant model (best effort)
//	memory     dominant per-card memory
//	partition  none|mig|sliced, based on device capabilities
//	mixed      "true"/"false", never absent
func Compute(in Input) map[string]string {
	out := map[string]string{}

	alloc := vendors.Allocatable(in.Devices)
	present := uniqueIDs(in.Detected)

	out[resource.LabelInstalled] = boolStr(len(present) > 0)
	out[resource.LabelCount] = fmt.Sprintf("%d", len(alloc))
	out[resource.LabelMixed] = boolStr(len(present) > 1)

	perVendor := map[vendors.ID]int{}
	perModel := map[string]int{}
	perMemory := map[int]int{}
	partition := "none"

	for _, d := range alloc {
		perVendor[d.Vendor]++
		if d.Model != "" {
			perModel[d.Model]++
		}
		if d.MemoryMiB > 0 {
			perMemory[d.MemoryMiB]++
		}
		if d.Capabilities.MIG {
			partition = "mig"
		} else if d.Capabilities.Slicing && partition == "none" {
			partition = "sliced"
		}
	}

	out[resource.LabelVendor] = vendorLabel(perVendor, present)
	if m := dominantString(perModel); m != "" {
		out[resource.LabelModel] = sanitize(m)
		out[resource.LabelProduct] = sanitize(m)
	} else {
		out[resource.LabelModel] = ""
		out[resource.LabelProduct] = ""
	}
	if m := dominantInt(perMemory); m > 0 {
		// Round up: sysfs reports usable VRAM after driver/ECC carve-outs, so a
		// 48 GiB card reads as e.g. 49136 MiB and truncating prints "47GB" —
		// a selector written against the datasheet would never match.
		giB := (m + 1023) / 1024
		out[resource.LabelMemory] = fmt.Sprintf("%dGB", giB)
	} else {
		out[resource.LabelMemory] = ""
	}
	out[resource.LabelPartition] = partition

	out[resource.LabelReady] = boolStr(ready(present, perVendor, in.VendorReady))

	// Adapter-provided ecosystem labels. Values are sanitized with the same rule
	// as the unified labels (product names become AMD_Radeon_Pro_W7900D, matching
	// the official AMD labeller).
	for k, v := range in.VendorLabels {
		if k == "" || v == "" {
			continue
		}
		out[k] = sanitize(v)
	}
	return out
}

// ready requires: at least one vendor present, every present vendor healthy, and
// at least one allocatable card. "Present but zero allocatable" is not ready.
func ready(present []vendors.ID, perVendor map[vendors.ID]int, vendorReady map[vendors.ID]bool) bool {
	if len(present) == 0 {
		return false
	}
	for _, id := range present {
		if !vendorReady[id] {
			return false
		}
	}
	return len(perVendor) > 0
}

// vendorLabel reports the dominant from-device vendor, falling back to the
// dominant detected vendor on a node whose driver is broken, so that
// "vendor=theader ready=false" is expressible.
func vendorLabel(perVendor map[vendors.ID]int, present []vendors.ID) string {
	if len(perVendor) > 0 {
		return string(dominantVendor(perVendor))
	}
	if len(present) == 1 {
		return string(present[0])
	}
	if len(present) > 1 {
		// Mixed but nothing allocatable: no single winner is honest, so say so.
		return noneValue
	}
	return noneValue
}

// Patcher applies labels with a JSON merge patch: per-key merge means it cannot
// clobber labels written by other controllers.
type Patcher struct {
	Client   kubernetes.Interface
	NodeName string
	last     map[string]string
	lastAt   time.Time
}

// Sync patches the node when the computed labels changed.
//
// observed is the node's current label set when the caller already has it (the
// agent fetches the node anyway to maintain its condition). Passing it turns the
// five-minute replay from "the only drift correction" into "a backstop": an
// operator or a human deleting one of our keys is repaired on the next cycle
// (~15s) instead of up to five minutes later, and it costs no extra API call.
// A nil map means "no observation available, trust the cache".
func (p *Patcher) Sync(ctx context.Context, in Input, observed map[string]string) error {
	next := Compute(in)
	if !p.needsWrite(next, observed) {
		return nil
	}

	body, err := json.Marshal(map[string]interface{}{
		"metadata": map[string]interface{}{"labels": patchBody(p.last, next)},
	})
	if err != nil {
		return err
	}
	if _, err := p.Client.CoreV1().Nodes().Patch(ctx, p.NodeName, types.MergePatchType, body, metav1.PatchOptions{}); err != nil {
		return fmt.Errorf("patch node labels: %w", err)
	}
	p.last = next
	p.lastAt = time.Now()
	return nil
}

// needsWrite decides between "nothing moved, stay quiet" and "patch now".
func (p *Patcher) needsWrite(next, observed map[string]string) bool {
	if p.last == nil {
		return true // first run
	}
	if !equal(p.last, next) {
		return true // the node's facts changed
	}
	if observed != nil && !containsAll(observed, next) {
		// Someone deleted or changed one of the labels we own. The cache says we
		// already wrote it; the node says otherwise. The node wins.
		return true
	}
	// Everything matches, but replay periodically: a merge patch that succeeded
	// once is not a guarantee that it is still there.
	return time.Since(p.lastAt) >= 5*time.Minute
}

// containsAll reports whether every key/value in want is present in have.
func containsAll(have, want map[string]string) bool {
	for k, v := range want {
		if got, ok := have[k]; !ok || got != v {
			return false
		}
	}
	return true
}

// patchBody builds the label map for a JSON merge patch.
//
// Keys this operator used to own but no longer sets are removed explicitly: a
// merge patch cannot express "delete" by omission, so a dropped key would keep its
// old value on the node forever.
func patchBody(prev, next map[string]string) map[string]interface{} {
	out := make(map[string]interface{}, len(next)+len(prev))
	for k, v := range next {
		out[k] = v
	}
	for k := range prev {
		if _, ok := next[k]; !ok {
			out[k] = nil
		}
	}
	return out
}

// PatchCondition publishes the AcceleratorReady node condition and returns the
// node's labels as they were read in the same call.
//
// No hardware is ConditionUnknown, not False: a fleet-wide "how many nodes are
// broken" alert must not count every ordinary CPU node.
//
// Returning the labels is what lets the caller do drift detection for free: this
// function already fetches the node, so nobody has to fetch it a second time.
func PatchCondition(ctx context.Context, client kubernetes.Interface, nodeName string, status corev1.ConditionStatus, reason, message string) (map[string]string, error) {
	node, err := client.CoreV1().Nodes().Get(ctx, nodeName, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	labels := node.Labels

	now := metav1.Now()
	cond := corev1.NodeCondition{
		Type:               "AcceleratorReady",
		Status:             status,
		Reason:             reason,
		Message:            message,
		LastHeartbeatTime:  now,
		LastTransitionTime: now,
	}
	for i := range node.Status.Conditions {
		existing := node.Status.Conditions[i]
		if existing.Type != cond.Type {
			continue
		}
		if existing.Status == cond.Status && existing.Reason == cond.Reason && existing.Message == cond.Message {
			// Nothing changed but the heartbeat. Rewriting the whole node status
			// every cycle is the cheapest way to get 409 conflicts with kubelet,
			// which owns this object.
			return labels, nil
		}
		if existing.Status == cond.Status {
			cond.LastTransitionTime = existing.LastTransitionTime
		}
		node.Status.Conditions[i] = cond
		_, err := client.CoreV1().Nodes().UpdateStatus(ctx, node, metav1.UpdateOptions{})
		return labels, err
	}
	node.Status.Conditions = append(node.Status.Conditions, cond)
	_, err = client.CoreV1().Nodes().UpdateStatus(ctx, node, metav1.UpdateOptions{})
	return labels, err
}

func dominantVendor(m map[vendors.ID]int) vendors.ID {
	best, bestN := vendors.ID(""), 0
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, string(k))
	}
	sort.Strings(keys) // deterministic tie-break
	for _, k := range keys {
		if m[vendors.ID(k)] > bestN {
			best, bestN = vendors.ID(k), m[vendors.ID(k)]
		}
	}
	return best
}

func dominantString(m map[string]int) string {
	best, bestN := "", 0
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if m[k] > bestN {
			best, bestN = k, m[k]
		}
	}
	return best
}

func dominantInt(m map[int]int) int {
	best, bestN := 0, 0
	keys := make([]int, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Ints(keys)
	for _, k := range keys {
		if m[k] > bestN {
			best, bestN = k, m[k]
		}
	}
	return best
}

func uniqueIDs(ids []vendors.ID) []vendors.ID {
	seen := map[vendors.ID]bool{}
	out := make([]vendors.ID, 0, len(ids))
	for _, id := range ids {
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// sanitize keeps a value legal as a Kubernetes label value.
func sanitize(v string) string {
	v = strings.TrimSpace(v)
	out := make([]rune, 0, len(v))
	for _, r := range v {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
			out = append(out, r)
		case r == ' ' || r == '\t':
			// Product names ("AMD Radeon Pro W7900D") become vendor-neutral
			// label values; the official AMD labeller encodes spaces as '_'
			// (AMD_Radeon_Pro_W7900D), so match that instead of '-'.
			out = append(out, '_')
		default:
			out = append(out, '-')
		}
	}
	s := strings.Trim(string(out), "-._")
	if len(s) > 63 {
		s = strings.TrimRight(s[:63], "-._")
	}
	return s
}

func boolStr(b bool) string {
	if b {
		return "true"
	}
	return "false"
}

func equal(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}
