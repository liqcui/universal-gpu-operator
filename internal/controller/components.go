package controller

import (
	"context"
	"fmt"
	"hash/fnv"
	"sort"
	"strings"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/liqcui/universal-gpu-operator/api/v1alpha1"
	"github.com/liqcui/universal-gpu-operator/pkg/discovery"
	"github.com/liqcui/universal-gpu-operator/pkg/resource"
	"github.com/liqcui/universal-gpu-operator/pkg/topology"
	"github.com/liqcui/universal-gpu-operator/pkg/vendors"
)

// resolved holds the values every component render needs, computed once per
// reconcile so that components do not re-read the policy.
type resolved struct {
	namespace    string
	unified      string
	resourceMode string
	agentImage   string
	labelerImage string
	validatorImg string
	args         []string
	// policy is kept so component renderers can honour per-component overrides
	// (image/args/env) without re-reading the object.
	policy *v1alpha1.AcceleratorClusterPolicy
}

// componentSpec returns the override block for one component, or the zero value.
func (r resolved) componentSpec(name string) v1alpha1.ComponentSpec {
	if r.policy == nil {
		return v1alpha1.ComponentSpec{}
	}
	return r.policy.Spec.Components[name]
}

// withComponentOverrides appends the per-component args and applies the image
// override. Every earlier version of this file accepted these fields in the CRD
// and then ignored them, which is worse than not having them: an operator who sets
// components.validator.image expects that image to run.
func (r resolved) withComponentOverrides(name, defaultImage string, args []string) (string, []string) {
	spec := r.componentSpec(name)
	if spec.Image != "" {
		defaultImage = spec.Image
	}
	// An explicit version pins the tag of the resolved image.
	if spec.Version != "" {
		defaultImage = withTag(defaultImage, spec.Version)
	}
	out := make([]string, 0, len(args)+len(spec.Args))
	out = append(out, args...)
	out = append(out, spec.Args...)
	return defaultImage, out
}

// withTag replaces the tag of an image reference, keeping any registry port.
func withTag(image, tag string) string {
	colon := strings.LastIndex(image, ":")
	slash := strings.LastIndex(image, "/")
	if colon > slash {
		return image[:colon] + ":" + tag
	}
	return image + ":" + tag
}

// componentEnv flattens per-component env into the DaemonSet env map.
func envWithComponent(base map[string]string, spec v1alpha1.ComponentSpec) map[string]string {
	if len(spec.Env) == 0 {
		return base
	}
	out := make(map[string]string, len(base)+len(spec.Env))
	for k, v := range base {
		out[k] = v
	}
	for k, v := range spec.Env {
		out[k] = v
	}
	return out
}

// comp is one component. Closures instead of an interface because each has
// different needs and there are only eight.
type comp struct {
	name   string
	deps   []string
	render func(ctx context.Context, p *v1alpha1.AcceleratorClusterPolicy, r resolved) ([]client.Object, error)
	status func(ctx context.Context, p *v1alpha1.AcceleratorClusterPolicy, r resolved) (v1alpha1.ComponentStatus, error)
	// after runs once the component's objects are applied. Used by nodeFeature to
	// push the PCI requirement into NFD's worker config, which is a write to a
	// component this operator does not own and therefore has to be explicit.
	after func(ctx context.Context, p *v1alpha1.AcceleratorClusterPolicy, r resolved) error
}

// components returns the reconciliation order. The order is the dependency
// contract from docs/architecture/0005.
func (r *PolicyReconciler) components() []comp {
	return []comp{
		{
			name:   "nodeFeature",
			render: r.renderNodeFeature,
			status: r.statusNodeFeature,
			after: func(ctx context.Context, p *v1alpha1.AcceleratorClusterPolicy, res resolved) error {
				if err := r.removeLegacyWorkerConfig(ctx, res.namespace); err != nil {
					return err
				}
				return r.syncNFDWorkerConfig(ctx, p)
			},
		},
		{
			name:   "driver",
			deps:   []string{"nodeFeature"},
			render: r.renderNothing,
			status: r.statusDriver,
		},
		{
			name:   "runtime",
			deps:   []string{"driver"},
			render: r.renderNothing,
			status: r.statusRuntime,
		},
		{
			name: "devicePlugin",
			// Only nodeFeature gates the agent. driver/runtime readiness is
			// REPORTED BY this DaemonSet (the agent validates the host and writes
			// the profile), so depending on their status deadlocks the first
			// install: no agent -> no profile -> driver NotReady -> agent never
			// rendered. Cluster-c hit exactly that. The agent already refuses to
			// advertise when validation fails, so starting it is safe.
			deps:   []string{"nodeFeature"},
			render: r.renderAgent,
			status: func(ctx context.Context, p *v1alpha1.AcceleratorClusterPolicy, res resolved) (v1alpha1.ComponentStatus, error) {
				return ObserveDaemonSet(ctx, r.Client, "accelerator-agent", res.namespace)
			},
		},
		{
			name:   "labeler",
			render: r.renderLabeler,
			status: func(ctx context.Context, p *v1alpha1.AcceleratorClusterPolicy, res resolved) (v1alpha1.ComponentStatus, error) {
				// The labeler runs on every node. A NotReady node is a node failure,
				// not a labeler failure; it must not keep the policy from converging.
				return ObserveEveryNodeDaemonSet(ctx, r.Client, "accelerator-node-labeler", res.namespace)
			},
		},
		{
			name:   "topology",
			deps:   []string{"devicePlugin"},
			render: r.renderNothing,
			status: r.statusTopology,
		},
		{
			name:   "metrics",
			deps:   []string{"devicePlugin"},
			render: r.renderMetrics,
			status: func(ctx context.Context, p *v1alpha1.AcceleratorClusterPolicy, res resolved) (v1alpha1.ComponentStatus, error) {
				return ObserveService(ctx, r.Client, "accelerator-metrics", res.namespace)
			},
		},
		{
			name:   "validator",
			deps:   []string{"devicePlugin", "labeler"},
			render: r.renderValidator,
			status: r.statusValidator,
		},
	}
}

// renderNothing is used by components whose work happens inside the node agent.
func (r *PolicyReconciler) renderNothing(context.Context, *v1alpha1.AcceleratorClusterPolicy, resolved) ([]client.Object, error) {
	return nil, nil
}

func (r *PolicyReconciler) renderNodeFeature(ctx context.Context, p *v1alpha1.AcceleratorClusterPolicy, res resolved) ([]client.Object, error) {
	if !r.nfdInstalled() {
		// Rendering a NodeFeatureRule into a cluster without its CRD only produces
		// an ApplyFailed error, which then blocks devicePlugin through the
		// dependency gate. Skip instead; statusNodeFeature explains why.
		return nil, nil
	}
	// No worker ConfigMap is rendered. NFD's worker only reads nfd-worker.conf from
	// its own namespace, so a ConfigMap in ours could never be mounted by it (a
	// cross-namespace ConfigMap volume does not exist) — it was dead weight, and
	// worse, it looked like the requirement was being delivered when it was not.
	// The requirement is now either already met by NFD's default whitelist
	// (["03","0b40","12"]) or delivered by spec.nodeFeature.syncWorkerConfig.
	// One rule per vendor, generated from the adapters' own PCIMatch descriptions
	// (see vendors.MatchDescriber). The controller deliberately holds no PCI vendor
	// ID table: adding a vendor must not edit this file.
	//
	// Two filters apply, and both were missing before:
	//   - a vendor disabled by policy must not get a rule, otherwise
	//     spec.vendors[x].enabled=false still labels nodes for x and the agent's
	//     nodeSelector drags it onto hardware it was told to ignore;
	//   - an adapter that vouches for no ID (an unverified placeholder, as metax
	//     was before its 0x9999 was confirmed on hardware) publishes an empty
	//     match and gets no rule.
	//
	// Values carry no "0x" prefix because that is what NFD reports for
	// pci.device — verified against the NFD source, not assumed.
	matches := vendors.PCIMatches()
	ruleList := make([]interface{}, 0, len(matches))
	for _, id := range sortedMatchIDs(matches) {
		if !vendorEnabled(p, string(id)) {
			continue
		}
		m := matches[id]
		classes := m.Classes
		if len(classes) == 0 {
			classes = discovery.DisplayClasses
		}
		ruleList = append(ruleList, map[string]interface{}{
			"name": string(id) + "-accelerator",
			"labels": map[string]interface{}{
				resource.LabelDevice: "true",
			},
			"matchFeatures": []interface{}{map[string]interface{}{
				"feature": "pci.device",
				"matchExpressions": map[string]interface{}{
					"vendor": map[string]interface{}{"op": "In", "value": toInterface(m.VendorIDs)},
					"class":  map[string]interface{}{"op": "In", "value": toInterface(classes)},
				},
			}},
		})
	}

	rule := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "nfd.k8s-sigs.io/v1alpha1",
		"kind":       "NodeFeatureRule",
		"metadata": map[string]interface{}{
			"name": "accelerator-detection",
			"labels": map[string]interface{}{
				ManagedByLabel: FieldManager,
				PartOfLabel:    PartOfValue,
				ComponentLabel: "nodeFeature",
			},
		},
		"spec": map[string]interface{}{"rules": ruleList},
	}}
	rule.SetGroupVersionKind(schema.GroupVersionKind{Group: "nfd.k8s-sigs.io", Version: "v1alpha1", Kind: "NodeFeatureRule"})
	return []client.Object{rule}, nil
}

func (r *PolicyReconciler) statusNodeFeature(ctx context.Context, p *v1alpha1.AcceleratorClusterPolicy, res resolved) (v1alpha1.ComponentStatus, error) {
	// NFD is a cluster service the operator does not own; it only feeds config.
	if !r.nfdInstalled() {
		// Ignored, not NotReady: nothing this operator does can install NFD, and a
		// NotReady state here blocks every dependent component (devicePlugin), so a
		// cluster without NFD would never get a device plugin or a single label.
		return status("nodeFeature", v1alpha1.StateIgnored, "NFDNotInstalled",
			"NodeFeatureRule CRD (nfd.k8s-sigs.io/v1alpha1) is not installed; labels must come from NFD or be set manually (see deploy/nfd/README.md)"), nil
	}
	rule := &unstructured.Unstructured{}
	rule.SetGroupVersionKind(schema.GroupVersionKind{Group: "nfd.k8s-sigs.io", Version: "v1alpha1", Kind: "NodeFeatureRule"})
	if err := r.Get(ctx, client.ObjectKey{Name: "accelerator-detection"}, rule); err != nil {
		return status("nodeFeature", v1alpha1.StateNotReady, "RuleMissing",
			"NodeFeatureRule accelerator-detection is missing"), nil
	}

	// Presence of at least one labelled node proves the chain works. Zero
	// labelled nodes with NFD present is still NotReady: something upstream broke.
	nodes := &corev1.NodeList{}
	if err := r.List(ctx, nodes); err != nil {
		return v1alpha1.ComponentStatus{}, err
	}
	labelled := 0
	for _, n := range nodes.Items {
		if n.Labels[resource.LabelDevice] == "true" {
			labelled++
		}
	}
	if labelled == 0 {
		return status("nodeFeature", v1alpha1.StateNotReady, "NoLabelledNode",
			"no node carries "+resource.LabelDevice+"=true; the NodeFeatureRule can only match pci features, so NFD's "+
				"sources.pci.deviceClassWhitelist must include \""+requiredPCIClass+"\" (its default is [\"03\",\"0b40\",\"12\"]) — "+
				"if it was narrowed, set spec.nodeFeature.syncWorkerConfig=true, or check that the NFD worker and nfd-master are running"), nil
	}
	st := status("nodeFeature", v1alpha1.StateReady, "None", fmt.Sprintf("%d node(s) labelled", labelled))
	return st, nil
}

// nfdInstalled reports whether the NodeFeatureRule CRD is served by the cluster.
//
// Checked through the RESTMapper (a cache lookup, no API call) rather than by
// attempting the apply: an apply failure surfaces as a generic ApplyFailed with the
// API server's wording, which tells an operator nothing about what to install.
func (r *PolicyReconciler) nfdInstalled() bool {
	if r.Client == nil || r.Client.RESTMapper() == nil {
		return false
	}
	gvk := schema.GroupVersionKind{Group: "nfd.k8s-sigs.io", Version: "v1alpha1", Kind: "NodeFeatureRule"}
	_, err := r.Client.RESTMapper().RESTMapping(gvk.GroupKind(), gvk.Version)
	return err == nil
}

func (r *PolicyReconciler) statusDriver(ctx context.Context, p *v1alpha1.AcceleratorClusterPolicy, res resolved) (v1alpha1.ComponentStatus, error) {
	profiles := &v1alpha1.AcceleratorNodeProfileList{}
	if err := r.List(ctx, profiles); err != nil {
		return v1alpha1.ComponentStatus{}, err
	}
	if len(profiles.Items) == 0 {
		return status("driver", v1alpha1.StateNotReady, "NoProfiles",
			"no AcceleratorNodeProfile yet; the agent has not reported"), nil
	}

	var broken []string
	for _, prof := range profiles.Items {
		for _, v := range prof.Status.Vendors {
			if !v.Driver.Ready {
				broken = append(broken, prof.Name+"/"+v.ID+": "+v.Driver.Message)
			}
		}
	}
	if len(broken) > 0 {
		sort.Strings(broken)
		st := status("driver", v1alpha1.StateNotReady, "DriverNotReady", joinLimited(broken))
		return st, nil
	}
	return status("driver", v1alpha1.StateReady, "None", ""), nil
}

func (r *PolicyReconciler) statusRuntime(ctx context.Context, p *v1alpha1.AcceleratorClusterPolicy, res resolved) (v1alpha1.ComponentStatus, error) {
	profiles := &v1alpha1.AcceleratorNodeProfileList{}
	if err := r.List(ctx, profiles); err != nil {
		return v1alpha1.ComponentStatus{}, err
	}
	if len(profiles.Items) == 0 {
		return status("runtime", v1alpha1.StateNotReady, "NoProfiles", "no node profile yet"), nil
	}

	required, broken := 0, make([]string, 0, 4)
	for _, prof := range profiles.Items {
		for _, v := range prof.Status.Vendors {
			if !v.Runtime.Required {
				continue
			}
			required++
			if !v.Runtime.Ready {
				broken = append(broken, prof.Name+"/"+v.ID+": "+v.Runtime.Message)
			}
		}
	}
	if len(broken) > 0 {
		sort.Strings(broken)
		return status("runtime", v1alpha1.StateNotReady, "RuntimeNotConfigured", joinLimited(broken)), nil
	}
	if required == 0 {
		// Vacuous truth, stated as such: no node in this cluster needs a hook.
		return status("runtime", v1alpha1.StateReady, "None", "no node requires a container-runtime hook"), nil
	}
	return status("runtime", v1alpha1.StateReady, "None", fmt.Sprintf("%d vendor-runtime pair(s) ready", required)), nil
}

func (r *PolicyReconciler) statusTopology(ctx context.Context, p *v1alpha1.AcceleratorClusterPolicy, res resolved) (v1alpha1.ComponentStatus, error) {
	nodes := &corev1.NodeList{}
	if err := r.List(ctx, nodes); err != nil {
		return v1alpha1.ComponentStatus{}, err
	}
	installed, annotated := 0, 0
	for _, n := range nodes.Items {
		if n.Labels[resource.LabelInstalled] != "true" {
			continue
		}
		installed++
		if _, ok := n.Annotations[topology.Key()]; ok {
			annotated++
		}
	}
	if installed == 0 {
		return status("topology", v1alpha1.StateNotReady, "NoAcceleratorNode", "no node with installed=true yet"), nil
	}
	if annotated < installed {
		return status("topology", v1alpha1.StateNotReady, "AnnotationMissing",
			fmt.Sprintf("%d/%d nodes annotated", annotated, installed)), nil
	}
	return status("topology", v1alpha1.StateReady, "None", fmt.Sprintf("%d node(s) annotated", annotated)), nil
}

func (r *PolicyReconciler) renderAgent(ctx context.Context, p *v1alpha1.AcceleratorClusterPolicy, res resolved) ([]client.Object, error) {
	args := []string{
		"--role=agent",
		"--period=15s",
		"--metrics-addr=:9403",
		"--unified-resource=" + res.unified,
		"--resource-mode=" + res.resourceMode,
		// NVIDIA allocation follows the toolkit's CDI spec when one exists. The
		// spec is what works with containerd's default runc runtime; without it
		// the agent can only advertise raw device nodes.
		"--cdi-root=/var/run/cdi:/etc/cdi",
		// Per-card telemetry comes from the vendor's own SMI where sysfs has no
		// equivalent (PPU memory/utilisation). The binary is the HOST's, executed
		// through the hostPath below; nothing is baked into the image. Vendors
		// without an SMI (AMD) never execute it.
		"--sdk-path=/usr/local/bin/ppu-smi",
	}
	args = append(args, res.args...)
	image, args := res.withComponentOverrides("devicePlugin", res.agentImage, args)

	ds := BuildDaemonSet(DaemonSetOpts{
		Name:      "accelerator-agent",
		Namespace: res.namespace,
		Image:     image,
		Env: envWithComponent(map[string]string{
			"PPU_SDK":         "/opt/PPU_SDK",
			"LD_LIBRARY_PATH": "/opt/PPU_SDK/lib",
		}, res.componentSpec("devicePlugin")),
		Args: args,
		// Only nodes with accelerator PCI functions. Everything downstream
		// depends on this label; a missing NodeFeatureRule surfaces here as
		// desired=0 rather than as a silent no-op.
		NodeSelector: map[string]string{resource.LabelDevice: "true"},
		Component:    "devicePlugin",
		Privileged:   res.componentSpec("devicePlugin").Privileged,
		HostPaths: []HostPath{
			{Path: "/dev"},
			{Path: "/var/lib/kubelet/device-plugins", Create: true},
			{Path: "/sys", ReadOnly: true},
			{Path: "/proc", ReadOnly: true},
			// Optional drop-in for vendor SDK roots (--sdk-path). Created because
			// a missing hostPath directory would otherwise keep the pod from
			// starting on nodes that have no SDK — and "no SDK" must mean
			// "no live metrics", not "no device plugin".
			{Path: "/etc/accelerator", ReadOnly: true, Create: true},
			// The T-Head ppu-smi binary and SDK live on the host. It is
			// dynamically linked, so the agent image carries glibc; the binary
			// itself is never baked in.
			{Path: "/usr/local/bin", ReadOnly: true},
			{Path: "/opt/PPU_SDK", ReadOnly: true, Create: true},
			// MetaX's mx-smi lives at /opt/mxdriver/bin/mx-smi on the host. Same
			// rule: host binary, never baked into the image.
			{Path: "/opt/mxdriver", ReadOnly: true, Create: true},
			// NVIDIA: the official GPU Operator keeps the driver and toolkit in
			// containers. nvidia-smi and libnvidia-ml therefore live under the
			// driver root, and the toolkit's CDI specs under /var/run/cdi.
			// Without these mounts the adapter falls back to procfs-only identity
			// (no memory, no telemetry) and allocation cannot inject libraries.
			{Path: "/run/nvidia/driver", ReadOnly: true, Create: true},
			{Path: "/usr/local/nvidia", ReadOnly: true, Create: true},
			{Path: "/var/run/cdi", ReadOnly: true, Create: true},
			{Path: "/etc/cdi", ReadOnly: true, Create: true},
			// libdrm's amdgpu.ids maps AMD PCI IDs to marketing names (same
			// table the official node-labeller uses).
			{Path: "/usr/share/libdrm", ReadOnly: true, Create: true},
			// Kubelet's PodResources API: pod-level allocation metrics without
			// cluster-wide pods list RBAC.
			{Path: "/var/lib/kubelet/pod-resources", ReadOnly: true, Create: true},
		},
		Ports: []corev1.ContainerPort{{
			Name:          "metrics",
			ContainerPort: 9403,
			Protocol:      corev1.ProtocolTCP,
		}},
		Annotations: map[string]string{
			"prometheus.io/scrape": "true",
			"prometheus.io/port":   "9403",
		},
	})
	return []client.Object{ds}, nil
}

func (r *PolicyReconciler) renderLabeler(ctx context.Context, p *v1alpha1.AcceleratorClusterPolicy, res resolved) ([]client.Object, error) {
	args := []string{
		"--role=labeler",
		"--period=30s",
		"--metrics-addr=",
		"--unified-resource=" + res.unified,
		// The labeler computes the memory label from the same enumeration as the
		// agent. For PPU, memory is only available from ppu-smi, so the labeler
		// needs the same host binary; without it accelerator.com/memory stays
		// empty on every PPU node.
		"--sdk-path=/usr/local/bin/ppu-smi",
	}
	// The labeler computes installed/ready/vendor from the same adapters, so it
	// needs the same policy-derived filters as the agent. Without them it wrote
	// labels for vendors a policy had disabled and ignored minVersions.
	args = append(args, res.args...)
	image, args := res.withComponentOverrides("labeler", res.labelerImage, args)

	ds := BuildDaemonSet(DaemonSetOpts{
		Name:      "accelerator-node-labeler",
		Namespace: res.namespace,
		Image:     image,
		Env: envWithComponent(map[string]string{
			"PPU_SDK":         "/opt/PPU_SDK",
			"LD_LIBRARY_PATH": "/opt/PPU_SDK/lib",
		}, res.componentSpec("labeler")),
		Args:           args,
		Component:      "labeler",
		ServiceAccount: LabelerServiceAccount,
		Privileged:     res.componentSpec("labeler").Privileged,
		// Every node, tainted or not: installed=false must exist everywhere.
		Tolerations: []corev1.Toleration{{Operator: corev1.TolerationOpExists}},
		HostPaths: []HostPath{
			{Path: "/dev", ReadOnly: true},
			{Path: "/sys", ReadOnly: true},
			{Path: "/proc", ReadOnly: true},
			// Same host SMI as the agent, for the PPU memory label. Creating the
			// SDK directory on nodes without one is harmless: nothing reads it
			// unless the PPU adapter enumerates.
			{Path: "/usr/local/bin", ReadOnly: true},
			{Path: "/opt/PPU_SDK", ReadOnly: true, Create: true},
			// MetaX mx-smi / per-card sysfs for the metax product/memory labels.
			{Path: "/opt/mxdriver", ReadOnly: true, Create: true},
			// NVIDIA nvidia-smi and driver libraries, for the GFD-compatible
			// product/memory/family/compute labels. The labeler enumerates every
			// vendor, so this is harmless on non-NVIDIA nodes.
			{Path: "/run/nvidia/driver", ReadOnly: true, Create: true},
			{Path: "/usr/local/nvidia", ReadOnly: true, Create: true},
			// The labeler runs the same runtime check as the agent. On a cluster
			// whose toolkit exists only as a CDI spec, the labeler must still see
			// it or it reports the vendor not-ready and drops its labels.
			{Path: "/var/run/cdi", ReadOnly: true, Create: true},
			{Path: "/etc/cdi", ReadOnly: true, Create: true},
			// Product names for the model/product labels (AMD amdgpu.ids).
			{Path: "/usr/share/libdrm", ReadOnly: true, Create: true},
		},
	})
	return []client.Object{ds}, nil
}

func (r *PolicyReconciler) renderMetrics(ctx context.Context, p *v1alpha1.AcceleratorClusterPolicy, res resolved) ([]client.Object, error) {
	port := int32(9403)
	svc := BuildService("accelerator-metrics", res.namespace, "metrics", port, map[string]string{
		"app": "accelerator-agent",
	})
	return []client.Object{svc}, nil
}

func (r *PolicyReconciler) renderValidator(ctx context.Context, p *v1alpha1.AcceleratorClusterPolicy, res resolved) ([]client.Object, error) {
	script := `set -e
echo "devices:"; ls -l /dev | head -40 || true
echo "validation: a device node from the allocation is expected below"
for p in /dev/nvidia0 /dev/alixpu_ppu0 /dev/davinci0 /dev/kfd /dev/mxcd; do [ -e "$p" ] && echo "found $p" && exit 0; done
echo "no vendor device node visible in the container" >&2
exit 1`

	image, extraArgs := res.withComponentOverrides("validator", res.validatorImg, nil)
	args := make([]string, 0, len(extraArgs)+1)
	args = append(args, extraArgs...)
	args = append(args, script)

	resourceName, nodeSelector, ok := r.validatorTarget(ctx, res)
	if !ok {
		// Nothing to validate yet: rendering a Job that requests a resource no
		// node advertises leaves it Pending forever, and a Pending Job is
		// indistinguishable from a broken operator. Status explains instead.
		return nil, nil
	}

	job := BuildJob(JobOpts{
		// The image is part of the name: a Job's pod template is immutable, so a
		// validator image bump must create a new Job instead of failing to patch
		// the completed one with "field is immutable".
		Name:         jobName("validator", resourceName+"|"+image),
		Namespace:    res.namespace,
		Image:        image,
		Command:      []string{"/bin/sh", "-c"},
		Args:         args,
		Component:    "validator",
		ResourceName: resourceName,
		Count:        1,
		NodeSelector: nodeSelector,
	})
	return []client.Object{job}, nil
}

func (r *PolicyReconciler) statusValidator(ctx context.Context, p *v1alpha1.AcceleratorClusterPolicy, res resolved) (v1alpha1.ComponentStatus, error) {
	resourceName, _, ok := r.validatorTarget(ctx, res)
	if !ok {
		return status("validator", v1alpha1.StateNotReady, "NoReadyAcceleratorNode",
			"no ready accelerator node yet; the validator Job is rendered once one exists"), nil
	}
	image, _ := res.withComponentOverrides("validator", res.validatorImg, nil)
	want := jobName("validator", resourceName+"|"+image)
	r.pruneValidatorJobs(ctx, res.namespace, want)
	return ObserveJob(ctx, r.Client, want, res.namespace)
}

// validatorTarget decides which resource the validator requests and on which node.
//
// Unified mode is trivial (there is one name). Native mode needs the vendor of a
// ready node, because each vendor's cards are advertised under their own name —
// and the operator must not guess which vendor the cluster is running. The vendor
// is read from the node labels the labeler writes, so the answer is data, and the
// validator validates what is actually deployed instead of a hardcoded vendor.
func (r *PolicyReconciler) validatorTarget(ctx context.Context, res resolved) (string, map[string]string, bool) {
	if res.resourceMode == string(v1alpha1.ResourceModeUnified) {
		return res.unified, map[string]string{resource.LabelReady: "true"}, true
	}

	nodes := &corev1.NodeList{}
	if err := r.List(ctx, nodes); err != nil {
		return "", nil, false
	}

	counts := map[string]int{}
	for _, n := range nodes.Items {
		if n.Labels[resource.LabelReady] != "true" {
			continue
		}
		if v := n.Labels[resource.LabelVendor]; v != "" && v != "none" {
			counts[v]++
		}
	}

	best, bestCount := "", 0
	for id, c := range counts {
		// Deterministic tie-break: sorted IDs, first hit wins.
		if c > bestCount || (c == bestCount && id < best) {
			best, bestCount = id, c
		}
	}
	if best == "" {
		return "", nil, false
	}
	name := vendors.DefaultNativeResource(vendors.ID(best))
	if name == "" {
		return "", nil, false
	}
	return name, map[string]string{
		resource.LabelReady:  "true",
		resource.LabelVendor: best,
	}, true
}

// pruneValidatorJobs removes validator Jobs that this operator owns but no longer
// desires (the name changes whenever the image does). Without it every image bump
// leaves a completed Job behind forever, and `kubectl get jobs` becomes a history
// of the cluster's operator upgrades.
func (r *PolicyReconciler) pruneValidatorJobs(ctx context.Context, namespace, keep string) {
	jobs := &batchv1.JobList{}
	if err := r.List(ctx, jobs, client.InNamespace(namespace), client.MatchingLabels{ComponentLabel: "validator"}); err != nil {
		return
	}
	for i := range jobs.Items {
		job := &jobs.Items[i]
		if job.Name == keep || job.Labels[ManagedByLabel] != FieldManager {
			continue
		}
		policy := metav1.DeletePropagationBackground
		if err := r.Delete(ctx, job, &client.DeleteOptions{PropagationPolicy: &policy}); err != nil {
			continue
		}
	}
}

// jobName is stable per (kind, resource) so repeat reconciles do not create new
// Jobs while a version bump still does.
func jobName(kind, key string) string {
	h := fnv.New32a()
	_, _ = h.Write([]byte(kind + "|" + key))
	return fmt.Sprintf("accelerator-%s-%08x", kind, h.Sum32())
}

// vendorEnabled defaults to true: an absent entry is "use the built-in default",
// not "disabled".
func vendorEnabled(p *v1alpha1.AcceleratorClusterPolicy, id string) bool {
	if p == nil {
		return true
	}
	v, ok := p.Spec.Vendors[id]
	if !ok || v.Enabled == nil {
		return true
	}
	return *v.Enabled
}

// sortedMatchIDs keeps the rendered NodeFeatureRule byte-stable across reconciles.
// An unstable order would rewrite the object every 30s and burn etcd writes for
// nothing.
func sortedMatchIDs(m map[vendors.ID]vendors.PCIMatch) []vendors.ID {
	ids := make([]vendors.ID, 0, len(m))
	for id := range m {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	return ids
}

func toInterface(values []string) []interface{} {
	out := make([]interface{}, 0, len(values))
	for _, v := range values {
		out = append(out, v)
	}
	return out
}

// maxStatusMessage bounds a component status message.
//
// A per-node string joined over a 2000-node cluster produces a status object that
// can exceed the ~1.5MB object limit, at which point the *policy status update*
// fails and the whole policy goes stale — a fleet-scale failure caused by wanting
// to be helpful in a message field.
const maxStatusMessage = 1024

func joinLimited(items []string) string {
	const sep = "; "
	var b strings.Builder
	omitted := 0
	for _, s := range items {
		if b.Len()+len(s)+len(sep) > maxStatusMessage {
			omitted++
			continue
		}
		if b.Len() > 0 {
			b.WriteString(sep)
		}
		b.WriteString(s)
	}
	if omitted > 0 {
		fmt.Fprintf(&b, "%s(+%d more)", sep, omitted)
	}
	return b.String()
}
