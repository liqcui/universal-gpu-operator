// Package labeler writes the vendor-neutral node label family.
//
// One writer, one snapshot, all nodes. The labeler runs on nodes without any
// accelerator too, so that accelerator.com/installed=false always exists; that
// is what makes "select a usable accelerator node" a selector instead of a guess.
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
	"github.com/liqcui/universal-gpu-operator/pkg/vendor"
)

// Input is the merged view produced by the agent pipeline.
type Input struct {
	Devices  []vendor.Device
	PCI      []discovery.PCIDevice
	Vendors  []vendor.ID
	// VendorReady records per-vendor readiness so a partially broken node is not
	// labelled ready.
	VendorReady map[vendor.ID]bool
}

// Compute derives the label set.
//
// Contract (docs/architecture/0001 §3):
//
//	installed  always written, false on nodes without accelerators
//	count      allocatable devices across all vendors
//	vendor     dominant vendor; mixed=true when more than one is present
//	model      dominant model (best effort)
//	memory     dominant per-card memory
//	partition  none|mig|sliced, based on device capabilities
func Compute(in Input) map[string]string {
	out := map[string]string{}

	alloc := vendor.Allocatable(in.Devices)
	out[resource.LabelInstalled] = boolStr(len(alloc) > 0)
	out[resource.LabelCount] = fmt.Sprintf("%d", len(alloc))

	if len(alloc) == 0 {
		return out
	}

	perVendor := map[vendor.ID]int{}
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

	out[resource.LabelVendor] = string(dominantVendor(perVendor))
	if len(perVendor) > 1 {
		out[resource.LabelMixed] = "true"
	}
	if m := dominantString(perModel); m != "" {
		out[resource.LabelModel] = sanitize(m)
		out[resource.LabelProduct] = sanitize(m)
	}
	if m := dominantInt(perMemory); m > 0 {
		out[resource.LabelMemory] = fmt.Sprintf("%dGB", m/1024)
	}
	out[resource.LabelPartition] = partition

	// ready requires every detected vendor that has hardware to be healthy;
	// otherwise the node would advertise capacity it cannot serve.
	ready := true
	for v, ok := range in.VendorReady {
		if !ok && perVendor[v] > 0 {
			ready = false
		}
	}
	if len(perVendor) == 0 {
		ready = false
	}
	out[resource.LabelReady] = boolStr(ready)

	return out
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
func (p *Patcher) Sync(ctx context.Context, in Input) error {
	next := Compute(in)
	if p.last != nil && equal(p.last, next) && time.Since(p.lastAt) < 5*time.Minute {
		return nil
	}

	body, err := json.Marshal(map[string]interface{}{
		"metadata": map[string]interface{}{"labels": next},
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

// PatchCondition publishes the AcceleratorReady node condition.
//
// No hardware is ConditionUnknown, not False: a fleet-wide "how many nodes are
// broken" alert must not count every ordinary CPU node.
func PatchCondition(ctx context.Context, client kubernetes.Interface, nodeName string, status corev1.ConditionStatus, reason, message string) error {
	node, err := client.CoreV1().Nodes().Get(ctx, nodeName, metav1.GetOptions{})
	if err != nil {
		return err
	}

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
		if node.Status.Conditions[i].Type == cond.Type {
			if node.Status.Conditions[i].Status == cond.Status {
				cond.LastTransitionTime = node.Status.Conditions[i].LastTransitionTime
			}
			node.Status.Conditions[i] = cond
			_, err := client.CoreV1().Nodes().UpdateStatus(ctx, node, metav1.UpdateOptions{})
			return err
		}
	}
	node.Status.Conditions = append(node.Status.Conditions, cond)
	_, err = client.CoreV1().Nodes().UpdateStatus(ctx, node, metav1.UpdateOptions{})
	return err
}

func dominantVendor(m map[vendor.ID]int) vendor.ID {
	best, bestN := vendor.ID(""), 0
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, string(k))
	}
	sort.Strings(keys) // deterministic tie-break
	for _, k := range keys {
		if m[vendor.ID(k)] > bestN {
			best, bestN = vendor.ID(k), m[vendor.ID(k)]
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

// sanitize keeps a value legal as a Kubernetes label value.
func sanitize(v string) string {
	v = strings.TrimSpace(v)
	out := make([]rune, 0, len(v))
	for _, r := range v {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
			out = append(out, r)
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
