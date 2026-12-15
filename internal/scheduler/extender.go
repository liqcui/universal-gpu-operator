// Package scheduler provides a kube-scheduler extender that scores nodes by
// accelerator locality and vendor homogeneity.
//
// Why an extender and not a full scheduling plugin: an extender is a plain HTTP
// service with no scheduler-framework version coupling. The cost is one extra RPC
// per scheduling cycle; for accelerator pods that is acceptable, and it can be
// switched off entirely (spec.scheduling.enabled).
//
// The wire types come from k8s.io/kube-scheduler/extender/v1 rather than being
// re-declared here. They were re-declared once, with the wrong shape
// (`[]v1.Node` instead of `*v1.NodeList`), and the result was an extender that
// answered every real scheduling call with HTTP 400 — a failure the scheduler
// swallows by design, so it looks exactly like "the extender has no opinion".
// Importing the real package makes that class of bug a compile error.
//
// The scoring function is pure and takes only node facts, so it is unit-testable
// without a cluster.
package scheduler

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"
	extenderv1 "k8s.io/kube-scheduler/extender/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	accelv1 "github.com/liqcui/universal-gpu-operator/api/v1alpha1"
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
	// ReadPolicy makes the handler take the scoring switches from
	// AcceleratorClusterPolicy.spec.scheduling on every request instead of from
	// Opts. It exists because the extender server is started by a manager flag
	// (an ops action that requires editing the kube-scheduler config) while the
	// weights are policy fields: without this the two would disagree silently.
	ReadPolicy bool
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

func (e *Extender) handlePrioritize(w http.ResponseWriter, r *http.Request) {
	args, nodes, err := e.decode(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	_ = args

	out := make(extenderv1.HostPriorityList, 0, len(nodes))
	opts := e.options(r.Context())
	for i := range nodes {
		n := &nodes[i]
		out = append(out, extenderv1.HostPriority{Host: n.Name, Score: e.score(n, args.Pod, opts)})
	}

	writeJSON(w, out)
}

func (e *Extender) handleFilter(w http.ResponseWriter, r *http.Request) {
	args, nodes, err := e.decode(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	req := requestedCards(args.Pod)
	kept := make([]corev1.Node, 0, len(nodes))
	failed := extenderv1.FailedNodesMap{}
	for _, n := range nodes {
		if req == 0 {
			kept = append(kept, n)
			continue
		}
		if capacityOf(&n) < req {
			// The scheduler already filters on allocatable; this is a
			// belt-and-braces check that also catches label drift.
			failed[n.Name] = "insufficient accelerator capacity"
			continue
		}
		kept = append(kept, n)
	}

	// Answer in the same shape the scheduler asked in: a node-cache-capable
	// scheduler sends and expects node names, and rejects a full NodeList.
	res := extenderv1.ExtenderFilterResult{FailedNodes: failed}
	if args.NodeNames != nil {
		names := make([]string, 0, len(kept))
		for _, n := range kept {
			names = append(names, n.Name)
		}
		res.NodeNames = &names
	} else {
		res.Nodes = &corev1.NodeList{Items: kept}
	}
	writeJSON(w, res)
}

// decode turns an extender request into a node list, whichever shape it uses.
func (e *Extender) decode(r *http.Request) (*extenderv1.ExtenderArgs, []corev1.Node, error) {
	args := &extenderv1.ExtenderArgs{}
	if err := json.NewDecoder(r.Body).Decode(args); err != nil {
		return nil, nil, err
	}

	switch {
	case args.Nodes != nil:
		return args, args.Nodes.Items, nil
	case args.NodeNames != nil:
		nodes, err := e.nodesByName(r.Context(), *args.NodeNames)
		if err != nil {
			return nil, nil, err
		}
		return args, nodes, nil
	default:
		return args, nil, nil
	}
}

func writeJSON(w http.ResponseWriter, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// options resolves the scoring switches for this request.
//
// Reading the policy per request is cheap: the manager client serves Get from the
// informer cache. It is also the only way to keep the documented contract
// ("spec.scheduling.preferNUMA") true when the server was started before the
// policy existed.
func (e *Extender) options(ctx context.Context) Options {
	if !e.ReadPolicy || e.Client == nil {
		return e.Opts
	}
	p := &accelv1.AcceleratorClusterPolicy{}
	if err := e.Client.Get(ctx, client.ObjectKey{Name: "cluster"}, p); err != nil {
		// No policy yet: neutral scoring. A missing policy must not turn into
		// "score every node zero and call it a preference".
		return Options{}
	}
	if !p.Spec.Scheduling.Enabled {
		return Options{}
	}
	return Options{
		PreferSameVendor: p.Spec.Scheduling.PreferSameVendor,
		PreferNUMA:       p.Spec.Scheduling.PreferNUMA,
	}
}

// score is the pure scoring function.
//
// Bands, highest wins:
//
//	0-4  baseline: enough capacity (proportional to free cards, capped)
//	+3   NUMA: requested cards fit in one group
//	+2   vendor match
//	+1   dedicated node (labelled accelerator.com/dedicated)
func (e *Extender) score(n *corev1.Node, pod *corev1.Pod, opts Options) int64 {
	base := capacityOf(n)
	if base > 4 {
		base = 4
	}

	score := base
	req := requestedCards(pod)

	if opts.PreferNUMA && req > 1 {
		if fitsNUMA(n, req) {
			score += 3
		}
	}

	if opts.PreferSameVendor {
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
	return scorePure(labels, annotations, capacity, request, podVendor, opts)
}

func scorePure(labels, annotations map[string]string, capacity, request int64, podVendor string, opts Options) int64 {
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
	var total int64
	for _, c := range pod.Spec.Containers {
		if q, ok := c.Resources.Limits[corev1.ResourceName(resource.Unified)]; ok {
			total += q.Value()
		}
	}
	return total
}

// nodesByName fetches nodes when the scheduler sends only names (the common case
// for large clusters, where shipping full Node objects is wasteful).
//
// The manager's client reads from the informer cache, so this is a memory lookup
// per node rather than an API call.
func (e *Extender) nodesByName(ctx context.Context, names []string) ([]corev1.Node, error) {
	if e.Client == nil {
		// A nil client is a wiring bug, but it must surface as an error rather than
		// a panic inside the kube-scheduler's RPC path.
		return nil, fmt.Errorf("scheduler extender has no client; cannot resolve %d node name(s)", len(names))
	}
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
