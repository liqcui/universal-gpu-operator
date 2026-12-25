package controller

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/liqcui/universal-gpu-operator/api/v1alpha1"
	"github.com/liqcui/universal-gpu-operator/pkg/resource"
)

// Phases of the aggregate status.
const (
	PhasePending  = "Pending"
	PhaseNotReady = "NotReady"
	PhaseReady    = "Ready"
	PhaseError    = "Error"
)

// RequeuePeriod drives drift detection without watching child objects.
const RequeuePeriod = 30 * time.Second

// PolicyReconciler reconciles AcceleratorClusterPolicy.
//
// +kubebuilder:rbac:groups=accelerator.ugo.ai,resources=acceleratorclusterpolicies,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=accelerator.ugo.ai,resources=acceleratorclusterpolicies/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=accelerator.ugo.ai,resources=acceleratornodeprofiles,verbs=get;list;watch
// +kubebuilder:rbac:groups=apps,resources=daemonsets,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=batch,resources=jobs,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=services;configmaps,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=nodes,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch
// +kubebuilder:rbac:groups=nfd.k8s-sigs.io,resources=nodefeaturerules,verbs=get;list;watch;create;update;patch;delete
type PolicyReconciler struct {
	client.Client
	Scheme   *runtime.Scheme
	Recorder record.EventRecorder

	Namespace      string
	AgentImage     string
	LabelerImage   string
	ValidatorImage string
	NFDImage       string
}

// Reconcile drives the cluster towards the policy.
func (r *PolicyReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := ctrl.LoggerFrom(ctx)

	policy := &v1alpha1.AcceleratorClusterPolicy{}
	if err := r.Get(ctx, req.NamespacedName, policy); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if policy.Name != "cluster" {
		r.Recorder.Event(policy, corev1.EventTypeWarning, "InvalidPolicyName",
			"the only supported AcceleratorClusterPolicy name is \"cluster\"")
		return ctrl.Result{}, nil
	}

	res := r.resolve(policy)
	statuses := map[string]v1alpha1.ComponentStatus{}
	ordered := make([]v1alpha1.ComponentStatus, 0, 8)

	for _, c := range r.components() {
		st := r.applyComponent(ctx, policy, c, res, statuses)
		statuses[c.name] = st
		ordered = append(ordered, st)
		if st.State == v1alpha1.StateError {
			log.Info("component error", "component", c.name, "reason", st.Reason, "message", st.Message)
		}
	}

	nodes, err := r.summarizeNodes(ctx)
	if err != nil {
		log.Error(err, "summarize nodes")
	}

	prev := policy.Status.Phase
	phase, reason, message := aggregate(ordered)

	policy.Status.ObservedGeneration = policy.Generation
	policy.Status.Phase = phase
	policy.Status.Components = ordered
	policy.Status.Nodes = nodes
	policy.Status.LastReconcileTime = metav1.Now()

	condStatus := metav1.ConditionFalse
	if phase == PhaseReady {
		condStatus = metav1.ConditionTrue
	}
	meta.SetStatusCondition(&policy.Status.Conditions, metav1.Condition{
		Type:               "Ready",
		Status:             condStatus,
		Reason:             reason,
		Message:            message,
		ObservedGeneration: policy.Generation,
	})

	if err := r.Status().Update(ctx, policy); err != nil {
		if apierrors.IsConflict(err) {
			return ctrl.Result{Requeue: true}, nil
		}
		return ctrl.Result{}, err
	}

	if prev != phase {
		eventType := corev1.EventTypeNormal
		if phase == PhaseError || phase == PhaseNotReady {
			eventType = corev1.EventTypeWarning
		}
		r.Recorder.Event(policy, eventType, "PhaseChanged", "phase "+prevOrNone(prev)+" -> "+phase+": "+message)
	}

	return ctrl.Result{RequeueAfter: RequeuePeriod}, nil
}

// applyComponent is one step of the state machine.
func (r *PolicyReconciler) applyComponent(ctx context.Context, policy *v1alpha1.AcceleratorClusterPolicy,
	c comp, res resolved, statuses map[string]v1alpha1.ComponentStatus) v1alpha1.ComponentStatus {

	spec, ok := policy.Spec.Components[c.name]
	if ok && spec.State == v1alpha1.ComponentIgnored {
		return status(c.name, v1alpha1.StateIgnored, "Ignored", "not managed by this operator")
	}

	objs, renderErr := c.render(ctx, policy, res)

	if ok && spec.State == v1alpha1.ComponentDisabled {
		if renderErr != nil {
			return status(c.name, v1alpha1.StateError, "RenderFailed", renderErr.Error())
		}
		if err := Cleanup(ctx, r.Client, objs); err != nil {
			return status(c.name, v1alpha1.StateError, "CleanupFailed", err.Error())
		}
		return status(c.name, v1alpha1.StateDisabled, "Disabled", "objects removed")
	}

	if renderErr != nil {
		return status(c.name, v1alpha1.StateError, "RenderFailed", renderErr.Error())
	}

	for _, dep := range c.deps {
		depStatus, ok := statuses[dep]
		if !ok {
			continue
		}
		switch depStatus.State {
		case v1alpha1.StateReady, v1alpha1.StateDisabled, v1alpha1.StateIgnored:
			// fine
		default:
			return status(c.name, v1alpha1.StateBlocked, "DependencyNotReady",
				dep+" is "+depStatus.State+"; "+depStatus.Reason)
		}
	}

	if err := r.attachOwner(policy, objs); err != nil {
		return status(c.name, v1alpha1.StateError, "OwnerRefFailed", err.Error())
	}

	if err := Apply(ctx, r.Client, objs); err != nil {
		return status(c.name, v1alpha1.StateError, "ApplyFailed", err.Error())
	}

	if c.after != nil {
		if err := c.after(ctx, policy, res); err != nil {
			return status(c.name, v1alpha1.StateError, "AfterApplyFailed", err.Error())
		}
	}

	st, err := c.status(ctx, policy, res)
	if err != nil {
		return status(c.name, v1alpha1.StateError, "StatusFailed", err.Error())
	}
	st.Name = c.name
	return st
}

// attachOwner gives every rendered object a controller reference to the policy.
//
// Two things depend on this and both were silently broken without it:
//   - `Owns(&appsv1.DaemonSet{})` in SetupWithManager only fires for objects that
//     actually carry an ownerReference, so drift detection would never trigger a
//     reconcile and only the 30s requeue would run;
//   - deleting the policy would leave DaemonSets/Jobs/Services behind, because
//     there is no finalizer to clean them up.
//
// A cluster-scoped owner may own namespaced dependents (Garbage Collector allows
// exactly that direction, not the reverse).
//
// Unstructured objects (NodeFeatureRule) are skipped: they belong to NFD's CRD, and
// choosing whether this operator may garbage-collect a third-party CRD is a
// decision for the policy, not for a helper.
func (r *PolicyReconciler) attachOwner(policy *v1alpha1.AcceleratorClusterPolicy, objs []client.Object) error {
	if r.Scheme == nil {
		return nil
	}
	for _, obj := range objs {
		gvks, _, err := r.Scheme.ObjectKinds(obj)
		if err != nil || len(gvks) == 0 {
			continue // unstructured: GVK is already set, ownership is not ours
		}
		obj.GetObjectKind().SetGroupVersionKind(gvks[0])
		if err := controllerutil.SetControllerReference(policy, obj, r.Scheme); err != nil {
			return fmt.Errorf("owner reference on %s/%s: %w", obj.GetObjectKind().GroupVersionKind().Kind, obj.GetName(), err)
		}
	}
	return nil
}

// resolve computes per-reconcile values.
//
// Vendor overrides are folded into agent args rather than a new CRD field: the
// node agent reads flags, not the API, which keeps it runnable without RBAC.
func (r *PolicyReconciler) resolve(p *v1alpha1.AcceleratorClusterPolicy) resolved {
	ns := p.Spec.Namespace
	if ns == "" {
		ns = r.Namespace
	}
	unified := p.Spec.UnifiedResource
	if unified == "" {
		unified = resource.Unified
	}

	args := make([]string, 0, 4)
	if disabled := disabledVendors(p); len(disabled) > 0 {
		args = append(args, "--disabled-vendors="+join(disabled))
	}
	if p.Spec.Driver.Mode == "managed" {
		// The agent will refuse to install; the flag makes the refusal explicit
		// in the logs instead of silently validating.
		args = append(args, "--driver-mode=managed")
	}
	// minVersions and per-vendor driverMode are the two policy knobs that the node
	// agent can only receive as flags, because it intentionally has no API access.
	for _, pair := range sortedPairs(p.Spec.Driver.MinVersions) {
		args = append(args, "--driver-min-version="+pair[0]+"="+pair[1])
	}
	for _, id := range sortedVendorIDs(p.Spec.Vendors) {
		if mode := p.Spec.Vendors[id].DriverMode; mode != "" {
			args = append(args, "--vendor-driver-mode="+id+"="+mode)
		}
	}

	// The labeler role is the only writer of accelerator.com/* labels (v0.4 split
	// agent -> profile/condition, labeler -> labels). If a policy disables the
	// labeler, the agent has to take over, otherwise labels silently stop updating
	// and every selector on accelerator.com/model quietly rots.
	if !componentEnabled(p, "labeler") {
		args = append(args, "--write-labels=true")
	}

	// components.runtime.state=ignored/disabled means "I know the container-runtime
	// integration is missing, do not block on it". The gate lives in the agent
	// (it decides whether to enumerate a vendor), so the decision has to travel as
	// a flag — otherwise the policy knob and the behaviour disagree.
	if !componentEnabled(p, "runtime") {
		args = append(args, "--skip-runtime-gate=true")
	}

	return resolved{
		namespace:    ns,
		unified:      unified,
		resourceMode: string(resourceMode(p)),
		agentImage:   imageOr(p.Spec.Images.Agent, r.AgentImage),
		labelerImage: imageOr(p.Spec.Images.NodeLabeler, r.LabelerImage),
		validatorImg: imageOr(p.Spec.Images.Validator, r.ValidatorImage),
		policy:       p,
		args:         args,
	}
}

func sortedPairs(m map[string]string) [][2]string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([][2]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, [2]string{k, m[k]})
	}
	return out
}

func sortedVendorIDs(m map[string]v1alpha1.VendorSpec) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func disabledVendors(p *v1alpha1.AcceleratorClusterPolicy) []string {
	out := make([]string, 0, len(p.Spec.Vendors))
	for id, v := range p.Spec.Vendors {
		if v.Enabled != nil && !*v.Enabled {
			out = append(out, id)
		}
	}
	sort.Strings(out)
	return out
}

// resourceMode resolves the resource-name model, defaulting to native.
//
// The default lives here rather than in the CRD schema so that an omitted field and
// an explicit "native" behave identically in code review — and so that a future
// default change is a one-line decision with a visible diff.
func resourceMode(p *v1alpha1.AcceleratorClusterPolicy) v1alpha1.ResourceMode {
	if p.Spec.Compatibility.Mode == v1alpha1.ResourceModeUnified {
		return v1alpha1.ResourceModeUnified
	}
	return v1alpha1.ResourceModeNative
}

// componentEnabled reports whether a component is meant to run.
//
// An absent entry means enabled (the documented default). "disabled" and
// "ignored" both mean this operator is not running it — which is what matters for
// deciding whether something else has to pick up the work.
func componentEnabled(p *v1alpha1.AcceleratorClusterPolicy, name string) bool {
	if p == nil {
		return true
	}
	switch p.Spec.Components[name].State {
	case v1alpha1.ComponentDisabled, v1alpha1.ComponentIgnored:
		return false
	default:
		return true
	}
}

func aggregate(statuses []v1alpha1.ComponentStatus) (phase, reason, message string) {
	if len(statuses) == 0 {
		return PhasePending, "NoComponents", "no components configured"
	}

	allReady := true
	for _, st := range statuses {
		switch st.State {
		case v1alpha1.StateError:
			return PhaseError, st.Name + "Error", st.Name + ": " + st.Message
		case v1alpha1.StateReady, v1alpha1.StateDisabled, v1alpha1.StateIgnored:
			// counted below
		default:
			allReady = false
			reason = "ComponentNotReady"
			message = st.Name + " is " + st.State
			if st.Reason != "" {
				message += " (" + st.Reason + ")"
			}
		}
	}
	if allReady {
		return PhaseReady, "None", "all enabled components ready"
	}
	return PhaseNotReady, reason, message
}

// summarizeNodes counts from node labels written by the agent.
func (r *PolicyReconciler) summarizeNodes(ctx context.Context) (v1alpha1.NodeSummary, error) {
	nodes := &corev1.NodeList{}
	if err := r.List(ctx, nodes); err != nil {
		return v1alpha1.NodeSummary{}, err
	}

	sum := v1alpha1.NodeSummary{Total: int32(len(nodes.Items)), ByVendor: map[string]int32{}}
	for _, n := range nodes.Items {
		if n.Labels[resource.LabelInstalled] == "true" {
			sum.Installed++
			if v := n.Labels[resource.LabelVendor]; v != "" {
				sum.ByVendor[v]++
			}
		}
		if n.Labels[resource.LabelReady] == "true" {
			sum.Ready++
		}
		if raw := n.Labels[resource.LabelCount]; raw != "" {
			if v, err := strconv.Atoi(raw); err == nil {
				sum.Devices += int32(v)
			}
		}
	}
	return sum, nil
}

// SetupWithManager registers the controller.
func (r *PolicyReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&v1alpha1.AcceleratorClusterPolicy{}).
		Owns(&appsv1.DaemonSet{}).
		// Jobs and Services are owned too, otherwise drift on them is only picked
		// up by the 30s requeue and a deleted metrics Service stays missing for up
		// to half a minute while the policy still says Ready.
		Owns(&batchv1.Job{}).
		Owns(&corev1.Service{}).
		Owns(&corev1.ConfigMap{}).
		Named("acceleratorclusterpolicy").
		Complete(r)
}

func imageOr(v, fallback string) string {
	if v != "" {
		return v
	}
	return fallback
}

func join(ss []string) string {
	out := ""
	for i, s := range ss {
		if i > 0 {
			out += ","
		}
		out += s
	}
	return out
}

func prevOrNone(s string) string {
	if s == "" {
		return "none"
	}
	return s
}
