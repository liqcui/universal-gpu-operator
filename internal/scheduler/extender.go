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
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"
	extenderv1 "k8s.io/kube-scheduler/extender/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	accelv1 "github.com/liqcui/universal-gpu-operator/api/v1alpha1"
	"github.com/liqcui/universal-gpu-operator/pkg/resource"
	"github.com/liqcui/universal-gpu-operator/pkg/topology"
	"github.com/liqcui/universal-gpu-operator/pkg/vendors"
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

	reqName, req := requestedAccelerator(args.Pod)
	vendorsWanted, modelsWanted := constraintsOf(args.Pod)
	kept := make([]corev1.Node, 0, len(nodes))
	failed := extenderv1.FailedNodesMap{}
	for _, n := range nodes {
		if req == 0 {
			kept = append(kept, n)
			continue
		}
		if capacityOf(&n, reqName) < req {
			// The scheduler already filters on allocatable; this is a
			// belt-and-braces check that also catches label drift.
			failed[n.Name] = "insufficient accelerator capacity"
			continue
		}
		// Vendor and model are hard constraints, not preferences: a pod that named
		// one of them must not land on another. Fail closed when the node does not
		// report the fact — "unknown" is not "compatible".
		if len(vendorsWanted) > 0 && !containsFold(vendorsWanted, n.Labels[resource.LabelVendor]) {
			failed[n.Name] = "vendor mismatch: pod wants " + joinList(vendorsWanted) +
				", node reports " + n.Labels[resource.LabelVendor]
			continue
		}
		if len(modelsWanted) > 0 && !matchesAnyModel(modelsWanted, n.Labels[resource.LabelModel], n.Labels[resource.LabelProduct]) {
			failed[n.Name] = "model mismatch: pod wants " + joinList(modelsWanted) +
				", node reports " + n.Labels[resource.LabelModel]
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
	reqName, req := requestedAccelerator(pod)
	base := capacityOf(n, reqName)
	if base > 4 {
		base = 4
	}

	score := base

	if opts.PreferNUMA && req > 1 {
		if fitsNUMA(n, req) {
			score += 3
		}
	}

	if opts.PreferSameVendor {
		if wants, _ := constraintsOf(pod); len(wants) > 0 && containsFold(wants, n.Labels[resource.LabelVendor]) {
			score += 2
		}
	}
	// Model exactness is worth as much as vendor homogeneity: for an inference
	// service the SKU usually decides whether the model fits at all.
	if _, models := constraintsOf(pod); len(models) > 0 && matchesAnyModel(models, n.Labels[resource.LabelModel], n.Labels[resource.LabelProduct]) {
		score += 2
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

// capacityOf reads the free count for one resource name.
//
// In native mode (the default) the capacity lives under the vendor's own name, not
// under accelerator.com/gpu — reading only the unified name made the extender
// believe every node had zero cards and silently do nothing.
func capacityOf(n *corev1.Node, name string) int64 {
	if name == "" {
		name = resource.Unified
	}
	if raw, ok := n.Status.Allocatable[corev1.ResourceName(name)]; ok {
		return raw.Value()
	}
	// Fall back to the label: allocatable can lag a moment behind ListAndWatch.
	v, _ := strconv.ParseInt(n.Labels[resource.LabelCount], 10, 64)
	return v
}

// acceleratorNames is every resource name that means "a card", derived from the
// registry so the extender carries no vendor names of its own.
func acceleratorNames() map[string]bool {
	out := map[string]bool{resource.Unified: true}
	for _, names := range vendors.NativeResources() {
		for _, n := range names {
			out[n] = true
		}
	}
	return out
}

// requestedAccelerator finds the accelerator resource a pod asks for and how many.
//
// A pod uses exactly one name (native mode: the vendor's; unified mode: the unified
// one), but the sum is taken across containers because extended resources are
// per-container limits and the scheduler accounts for the pod total.
func requestedAccelerator(pod *corev1.Pod) (string, int64) {
	if pod == nil {
		return "", 0
	}
	names := acceleratorNames()
	var bestName string
	var best int64
	for _, c := range pod.Spec.Containers {
		for name := range names {
			if q, ok := c.Resources.Limits[corev1.ResourceName(name)]; ok {
				if name == bestName || bestName == "" {
					if name == bestName {
						best += q.Value()
					} else if q.Value() > 0 {
						bestName, best = name, q.Value()
					}
				}
			}
		}
	}
	return bestName, best
}

// constraintsOf reads the pod's hardware constraints.
//
// Two annotations carry them, both optional and both hard constraints:
//
//	accelerator.com/vendor  nvidia | amd | theader | ascend | metax | intel
//	accelerator.com/model   A100 | A100* | A100,H100      (OR, "*" is a prefix)
//
// Vendor is already implied by the resource name in native mode (nvidia.com/gpu
// only exists on NVIDIA nodes), but in unified mode it is the only way to express
// it — and "prefer the matching vendor" is not good enough when a workload's
// user-space stack only works on one vendor.
func constraintsOf(pod *corev1.Pod) (vendors, models []string) {
	if pod == nil {
		return nil, nil
	}
	return splitList(pod.Annotations[resource.LabelVendor]), splitList(pod.Annotations[resource.AnnotationModel])
}

func splitList(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if v := strings.TrimSpace(p); v != "" {
			out = append(out, v)
		}
	}
	return out
}

func containsFold(list []string, value string) bool {
	if value == "" {
		return false
	}
	for _, v := range list {
		if strings.EqualFold(strings.TrimSpace(v), value) {
			return true
		}
	}
	return false
}

// matchesAnyModel compares a requested model against the node's model/product labels.
//
// A trailing "*" is a prefix match so that "A100*" covers "A100-SXM4-80GB" without
// requiring the operator to know every SKU string a vendor might print.
func matchesAnyModel(wanted []string, have ...string) bool {
	for _, group := range wanted {
		// A value may itself be a list ("H100,A100"): splitting here keeps the
		// matcher correct no matter how the caller split the annotation.
		for _, w := range splitList(group) {
			for _, h := range have {
				if h == "" {
					continue
				}
				if strings.HasSuffix(w, "*") {
					if strings.HasPrefix(strings.ToUpper(h), strings.ToUpper(strings.TrimSuffix(w, "*"))) {
						return true
					}
					continue
				}
				if strings.EqualFold(strings.TrimSpace(w), h) {
					return true
				}
			}
		}
	}
	return false
}

func joinList(values []string) string { return strings.Join(values, ",") }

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
