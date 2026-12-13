// Package scheduler provides a kube-scheduler extender that scores nodes by
// accelerator locality and vendor homogeneity.
//
// Why an extender and not a full scheduling plugin: an extender is a plain HTTP
// service with no scheduler-framework version coupling. The cost is one extra RPC
// per scheduling cycle; for accelerator pods that is acceptable, and it can be
// switched off entirely (spec.scheduling.enabled).
//
// The scoring function is pure and takes only node facts, so it is unit-testable
// without a cluster.
package scheduler

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/liqcui/universal-gpu-operator/pkg/resource"
	"github.com/liqcui/universal-gpu-operator/pkg/topology"
)

// Options tune the scoring weights.
type Options struct {
	// PreferSameVendor rewards nodes whose accelerator vendor matches the pod's
	// accelerator.com/vendor annotation (or its existing sibling pods' choice).
	PreferSameVendor bool
	// PreferNUMA rewards nodes where the requested card count fits in a single
	// NUMA group, which avoids cross-socket traffic for small multi-card jobs.
	PreferNUMA bool
}

// Extender is the HTTP handler pair.
type Extender struct {
	Client client.Client
	Opts   Options
}

// New builds an extender.
func New(c client.Client, opts Options) *Extender {
	return &Extender{Client: c, Opts: opts}
}

// ListenAndServe starts the extender. It serves the two endpoints a scheduler
// extender config expects: /filter and /prioritize.
func (e *Extender) ListenAndServe(addr string) error {
	mux := http.NewServeMux()
	mux.HandleFunc("/prioritize", e.handlePrioritize)
	mux.HandleFunc("/filter", e.handleFilter)
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	srv := &http.Server{Addr: addr, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	klog.Infof("scheduler extender listening on %s", addr)
	return srv.ListenAndServe()
}

// extenderArgs mirrors k8s.io/kube-scheduler/extender/v1.ExtenderArgs.
//
// Declared locally to avoid pulling the kube-scheduler module (a large dependency
// for two structs). The JSON shape is the contract, and it is stable.
type extenderArgs struct {
	Pod       *corev1.Pod    `json:"pod,omitempty"`
	NodeNames []string       `json:"nodeNames,omitempty"`
	Nodes     []corev1.Node  `json:"nodes,omitempty"`
}

// hostPriority mirrors extender/v1.HostPriority.
type hostPriority struct {
	Host  string `json:"host"`
	Score int64  `json:"score"`
}

func (e *Extender) handlePrioritize(w http.ResponseWriter, r *http.Request) {
	var args extenderArgs
	if err := json.NewDecoder(r.Body).Decode(&args); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	nodes := args.Nodes
	if len(nodes) == 0 {
		var err error
		nodes, err = e.nodesByName(r.Context(), args.NodeNames)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
	}

	out := make([]hostPriority, 0, len(nodes))
	for _, n := range nodes {
		out = append(out, hostPriority{Host: n.Name, Score: e.score(&n, args.Pod)})
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}

func (e *Extender) handleFilter(w http.ResponseWriter, r *http.Request) {
	var args extenderArgs
	if err := json.NewDecoder(r.Body).Decode(&args); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	nodes := args.Nodes
	if len(nodes) == 0 {
		var err error
		nodes, err = e.nodesByName(r.Context(), args.NodeNames)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
	}

	req := requestedCards(args.Pod)
	kept := make([]corev1.Node, 0, len(nodes))
	failed := map[string]string{}
	for _, n := range nodes {
		capacity := capacityOf(&n)
		if capacity < req {
			// The scheduler already filters on allocatable; this is a
			// belt-and-braces check that also catches label drift.
			failed[n.Name] = "insufficient accelerator capacity"
			continue
		}
		kept = append(kept, n)
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"nodes":       kept,
		"failedNodes": failed,
	})
}

// score is the pure scoring function.
//
// Bands, highest wins:
//
//	0-4  baseline: enough capacity (proportional to free cards, capped)
//	+3   NUMA: requested cards fit in one group
//	+2   vendor match
//	+1   dedicated node (labelled accelerator.com/dedicated)
func (e *Extender) score(n *corev1.Node, pod *corev1.Pod) int64 {
	base := int64(capacityOf(n))
	if base > 4 {
		base = 4
	}

	score := base
	req := requestedCards(pod)

	if e.Opts.PreferNUMA && req > 1 {
		if fitsNUMA(n, req) {
			score += 3
		}
	}

	if e.Opts.PreferSameVendor {
		want := ""
		if pod != nil {
			want = pod.Annotations[resource.LabelVendor]
		}
		if want != "" && n.Labels[resource.LabelVendor] == want {
			score += 2
		}
	}

	if n.Labels[resource.LabelDedicated] == "true" {
		score += 1
	}

	if score > 10 {
		score = 10
	}
	return score
}

// ScoreNode is exported for tests and for anyone building a real scheduler plugin
// later: the same logic, without the HTTP layer.
func ScoreNode(labels, annotations map[string]string, capacity, request int64, podVendor string, opts Options) int64 {
	n := &corev1.Node{}
	n.Labels = labels
	n.Annotations = annotations

	base := capacity
	if base > 4 {
		base = 4
	}
	score := base
	if opts.PreferNUMA && request > 1 && fitsNUMA(n, request) {
		score += 3
	}
	if opts.PreferSameVendor && podVendor != "" && labels[resource.LabelVendor] == podVendor {
		score += 2
	}
	if labels[resource.LabelDedicated] == "true" {
		score++
	}
	if score > 10 {
		score = 10
	}
	return score
}

func fitsNUMA(n *corev1.Node, want int64) bool {
	raw, ok := n.Annotations[topology.Key()]
	if !ok {
		return false
	}
	report, err := topology.Parse(raw)
	if err != nil {
		return false
	}
	for _, g := range report.Groups {
		if int64(len(g.Devices)) >= want {
			return true
		}
	}
	return false
}

func capacityOf(n *corev1.Node) int64 {
	raw, ok := n.Status.Allocatable[corev1.ResourceName(resource.Unified)]
	if !ok {
		// Fall back to the label: allocatable can lag a moment behind ListAndWatch.
		v, _ := strconv.ParseInt(n.Labels[resource.LabelCount], 10, 64)
		return v
	}
	return raw.Value()
}

func requestedCards(pod *corev1.Pod) int64 {
	if pod == nil {
		return 0
	}
	for _, c := range pod.Spec.Containers {
		if q, ok := c.Resources.Limits[corev1.ResourceName(resource.Unified)]; ok {
			return q.Value()
		}
	}
	return 0
}

// nodesByName fetches nodes when the scheduler sends only names (the common case
// for large clusters, where shipping full Node objects is wasteful).
func (e *Extender) nodesByName(ctx context.Context, names []string) ([]corev1.Node, error) {
	out := make([]corev1.Node, 0, len(names))
	for _, name := range names {
		n := &corev1.Node{}
		if err := e.Client.Get(ctx, client.ObjectKey{Name: name}, n); err != nil {
			continue
		}
		out = append(out, *n)
	}
	return out, nil
}
