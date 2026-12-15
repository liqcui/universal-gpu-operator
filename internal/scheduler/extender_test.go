package scheduler

import (
	"encoding/json"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apiresource "k8s.io/apimachinery/pkg/api/resource"

	"github.com/liqcui/universal-gpu-operator/pkg/resource"
	"github.com/liqcui/universal-gpu-operator/pkg/topology"
)

// topologyFor builds the annotation payload the agent would have written for a
// node whose cards are split across the given NUMA groups.
func topologyFor(t *testing.T, groups map[int]int) string {
	t.Helper()
	report := topology.Report{Version: 1}
	for numa, count := range groups {
		devices := make([]string, 0, count)
		for i := 0; i < count; i++ {
			devices = append(devices, string(rune('a'+i)))
		}
		report.Groups = append(report.Groups, topology.Group{NUMA: numa, Devices: devices})
	}
	raw, err := json.Marshal(report)
	if err != nil {
		t.Fatalf("marshal topology: %v", err)
	}
	return string(raw)
}

// The scoring bands are a contract with the operator's documentation
// (deploy/scheduler/README.md). If a band moves, that table is wrong and someone
// will size a node pool on it.
func TestScoreNode(t *testing.T) {
	allOpts := Options{PreferNUMA: true, PreferSameVendor: true}
	fourPerNUMA := topologyFor(t, map[int]int{0: 4})
	splitTwoTwo := topologyFor(t, map[int]int{0: 2, 1: 2})

	cases := []struct {
		name     string
		labels   map[string]string
		ann      map[string]string
		capacity int64
		request  int64
		podVend  string
		opts     Options
		want     int64
	}{
		{
			name:     "capacity is the baseline and is capped at four",
			capacity: 8,
			request:  1,
			want:     4,
		},
		{
			name:     "small node scores what it has",
			capacity: 2,
			request:  1,
			want:     2,
		},
		{
			name:     "empty node still scores zero, not 'no opinion'",
			capacity: 0,
			request:  1,
			want:     0,
		},
		{
			name:     "numa fit adds three",
			ann:      map[string]string{topology.Key(): fourPerNUMA},
			capacity: 4,
			request:  4,
			opts:     allOpts,
			want:     7,
		},
		{
			name:     "numa fit is refused when the request straddles groups",
			ann:      map[string]string{topology.Key(): splitTwoTwo},
			capacity: 4,
			request:  4,
			opts:     allOpts,
			want:     4,
		},
		{
			// A one-card request fits every NUMA node by definition, so awarding
			// the bonus for it would make the annotation meaningless.
			name:     "single card never earns the numa bonus",
			ann:      map[string]string{topology.Key(): fourPerNUMA},
			capacity: 4,
			request:  1,
			opts:     allOpts,
			want:     4,
		},
		{
			name:     "missing topology annotation is neutral, not a failure",
			capacity: 4,
			request:  4,
			opts:     allOpts,
			want:     4,
		},
		{
			name:     "garbage topology annotation is neutral",
			ann:      map[string]string{topology.Key(): "{not json"},
			capacity: 4,
			request:  4,
			opts:     allOpts,
			want:     4,
		},
		{
			name:     "same vendor adds two",
			labels:   map[string]string{resource.LabelVendor: "theader"},
			capacity: 4,
			request:  1,
			podVend:  "theader",
			opts:     allOpts,
			want:     6,
		},
		{
			name:     "different vendor gets no bonus",
			labels:   map[string]string{resource.LabelVendor: "nvidia"},
			capacity: 4,
			request:  1,
			podVend:  "theader",
			opts:     allOpts,
			want:     4,
		},
		{
			name:     "dedicated node adds one",
			labels:   map[string]string{resource.LabelDedicated: "true"},
			capacity: 2,
			request:  1,
			want:     3,
		},
		{
			name:     "everything at once saturates at ten",
			labels:   map[string]string{resource.LabelVendor: "theader", resource.LabelDedicated: "true"},
			ann:      map[string]string{topology.Key(): fourPerNUMA},
			capacity: 16,
			request:  4,
			podVend:  "theader",
			opts:     allOpts,
			want:     10,
		},
		{
			name:     "bonuses do not apply when disabled in options",
			labels:   map[string]string{resource.LabelVendor: "theader", resource.LabelDedicated: "true"},
			ann:      map[string]string{topology.Key(): fourPerNUMA},
			capacity: 4,
			request:  4,
			podVend:  "theader",
			opts:     Options{},
			want:     5, // 4 baseline + 1 dedicated; NUMA and vendor are off
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			labels := tc.labels
			if labels == nil {
				labels = map[string]string{}
			}
			ann := tc.ann
			if ann == nil {
				ann = map[string]string{}
			}
			got := ScoreNode(labels, ann, tc.capacity, tc.request, tc.podVend, tc.opts)
			if got != tc.want {
				t.Fatalf("want %d, got %d", tc.want, got)
			}
		})
	}
}

// capacityOf falls back to the count label so the extender still works on a node
// whose agent has not published allocatable yet (ListAndWatch lags a reconcile).
func TestCapacityFallback(t *testing.T) {
	n := &corev1.Node{}
	n.Labels = map[string]string{resource.LabelCount: "6"}
	if got := capacityOf(n, resource.Unified); got != 6 {
		t.Fatalf("want capacity 6 from the count label, got %d", got)
	}

	// When kubelet has reported allocatable, that wins: it is the number the
	// scheduler will actually enforce.
	n.Status.Allocatable = corev1.ResourceList{
		corev1.ResourceName(resource.Unified): apiresource.MustParse("3"),
	}
	if got := capacityOf(n, resource.Unified); got != 3 {
		t.Fatalf("want capacity 3 from allocatable, got %d", got)
	}

	// Native mode reads the vendor's own name; reading only the unified name made
	// the extender believe every native-mode node had zero cards.
	n.Status.Allocatable = corev1.ResourceList{
		corev1.ResourceName("alibabacloud.com/ppu"): apiresource.MustParse("8"),
	}
	if got := capacityOf(n, "alibabacloud.com/ppu"); got != 8 {
		t.Fatalf("want capacity 8 from the native resource name, got %d", got)
	}
}
