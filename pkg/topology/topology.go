// Package topology groups devices by locality and publishes the result as a node
// annotation.
//
// Scope honesty: this is affinity data (NUMA + PCIe grouping), not interconnect
// quality. NVLink / ICN / XGMI / HCCS link scoring needs vendor tools that a
// scratch image cannot run; the scheduler extender treats a missing score as
// neutral rather than guessing.
package topology

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"

	"github.com/liqcui/universal-gpu-operator/pkg/resource"
	"github.com/liqcui/universal-gpu-operator/pkg/vendors"
)

// Report is the annotation payload, versioned for forward compatibility.
type Report struct {
	Version     int       `json:"version"`
	GeneratedAt time.Time `json:"generatedAt"`
	Groups      []Group   `json:"groups"`
	// Unverified is true when at least one device had unknown NUMA locality.
	Unverified bool   `json:"unverified,omitempty"`
	Note       string `json:"note,omitempty"`
}

// Group is one NUMA node's devices.
type Group struct {
	NUMA    int      `json:"numa"`
	Devices []string `json:"devices"`
	Vendors []string `json:"vendors,omitempty"`
}

// Key is the annotation key.
func Key() string { return resource.AnnotationTopology }

// Build groups allocatable devices by NUMA node.
func Build(devices []vendors.Device) Report {
	groups := map[int]*Group{}
	unverified := false

	for _, d := range vendors.Allocatable(devices) {
		if d.NUMA < 0 {
			unverified = true
			continue
		}
		g, ok := groups[d.NUMA]
		if !ok {
			g = &Group{NUMA: d.NUMA}
			groups[d.NUMA] = g
		}
		g.Devices = append(g.Devices, d.ID())
		g.Vendors = appendUnique(g.Vendors, string(d.Vendor))
	}

	r := Report{
		Version:     1,
		GeneratedAt: time.Now().UTC(),
		Groups:      make([]Group, 0, len(groups)),
		Unverified:  unverified,
		Note:        "NUMA grouping from sysfs; interconnect link quality requires vendor tools and is not probed",
	}
	for _, g := range groups {
		sort.Strings(g.Devices)
		sort.Strings(g.Vendors)
		r.Groups = append(r.Groups, *g)
	}
	sort.Slice(r.Groups, func(i, j int) bool { return r.Groups[i].NUMA < r.Groups[j].NUMA })
	return r
}

// Annotate writes the report using a merge patch so other annotations survive.
func Annotate(ctx context.Context, client kubernetes.Interface, nodeName string, r Report) error {
	body, err := json.Marshal(r)
	if err != nil {
		return fmt.Errorf("marshal topology: %w", err)
	}
	patch, err := json.Marshal(map[string]interface{}{
		"metadata": map[string]interface{}{
			"annotations": map[string]string{Key(): string(body)},
		},
	})
	if err != nil {
		return err
	}
	if _, err := client.CoreV1().Nodes().Patch(ctx, nodeName, types.MergePatchType, patch, metav1.PatchOptions{}); err != nil {
		return fmt.Errorf("patch topology annotation: %w", err)
	}
	return nil
}

// Parse is used by the scheduler extender and by tests.
func Parse(s string) (Report, error) {
	var r Report
	err := json.Unmarshal([]byte(s), &r)
	return r, err
}

// Fingerprint hashes the parts of a report that actually carry information.
//
// GeneratedAt is excluded on purpose. Including it would make every report
// unique, so the node agent would patch the annotation on every cycle (15s by
// default) forever — visible as a constant write stream on the API server and as
// a kubelet-level annotation churn that defeats etcd compaction. The agent keeps
// the last fingerprint in memory and skips the write when nothing moved.
func Fingerprint(r Report) string {
	payload := struct {
		Groups     []Group `json:"groups"`
		Unverified bool    `json:"unverified"`
	}{Groups: r.Groups, Unverified: r.Unverified}
	raw, err := json.Marshal(payload)
	if err != nil {
		// Marshalling this struct cannot fail; returning "" would cause a write,
		// which is the safe direction.
		return ""
	}
	return string(raw)
}

func appendUnique(xs []string, x string) []string {
	for _, v := range xs {
		if v == x {
			return xs
		}
	}
	return append(xs, x)
}
