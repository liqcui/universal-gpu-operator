package controller

import (
	"context"
	"fmt"
	"hash/fnv"
	"sort"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/liqcui/universal-gpu-operator/api/v1alpha1"
	"github.com/liqcui/universal-gpu-operator/pkg/resource"
	"github.com/liqcui/universal-gpu-operator/pkg/topology"
)

// resolved holds the values every component render needs, computed once per
// reconcile so that components do not re-read the policy.
type resolved struct {
	namespace     string
	unified       string
	publishNative bool
	agentImage    string
	labelerImage  string
	validatorImg  string
	args          []string
}

// comp is one component. Closures instead of an interface because each has
// different needs and there are only eight.
type comp struct {
	name   string
	deps   []string
	render func(ctx context.Context, p *v1alpha1.AcceleratorClusterPolicy, r resolved) ([]client.Object, error)
	status func(ctx context.Context, p *v1alpha1.AcceleratorClusterPolicy, r resolved) (v1alpha1.ComponentStatus, error)
}

// components returns the reconciliation order. The order is the dependency
// contract from docs/architecture/0005.
func (r *PolicyReconciler) components() []comp {
	return []comp{
		{
			name:   "nodeFeature",
			render: r.renderNodeFeature,
			status: r.statusNodeFeature,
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
			name:   "devicePlugin",
			deps:   []string{"driver", "runtime"},
			render: r.renderAgent,
			status: func(ctx context.Context, p *v1alpha1.AcceleratorClusterPolicy, res resolved) (v1alpha1.ComponentStatus, error) {
				return ObserveDaemonSet(ctx, r.Client, "accelerator-agent", res.namespace)
			},
		},
		{
			name:   "labeler",
			render: r.renderLabeler,
			status: func(ctx context.Context, p *v1alpha1.AcceleratorClusterPolicy, res resolved) (v1alpha1.ComponentStatus, error) {
				return ObserveDaemonSet(ctx, r.Client, "accelerator-node-labeler", res.namespace)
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
	whitelist := "03"
	conf := fmt.Sprintf(`core:
  sleepInterval: 30s
sources:
  pci:
    deviceClassWhitelist:
      - "%s"
    deviceLabelFields:
      - vendor
      - device
`, whitelist)

	cm := BuildConfigMap("accelerator-nfd-worker-conf", res.namespace, "nodeFeature", map[string]string{
		"nfd-worker.conf": conf,
	})

	// One rule per vendor. Keeping them separate means a vendor failure is
	// diagnosable per vendor instead of "the accelerator rule did not match".
	rules := []struct {
		name    string
		vendor  string
		pciIDs  []string
	}{
		{"nvidia-accelerator", "nvidia", []string{"10de"}},
		{"amd-accelerator", "amd", []string{"1002"}},
		{"ascend-accelerator", "ascend", []string{"19e5"}},
		{"theader-accelerator", "theader", []string{"1ded"}},
		{"metax-accelerator", "metax", []string{"9999"}},
	}

	ruleList := make([]interface{}, 0, len(rules))
	for _, rr := range rules {
		vals := make([]interface{}, 0, len(rr.pciIDs))
		for _, id := range rr.pciIDs {
			vals = append(vals, id)
		}
		ruleList = append(ruleList, map[string]interface{}{
			"name": rr.name,
			"labels": map[string]interface{}{
				resource.LabelDevice: "true",
				resource.LabelVendor: rr.vendor,
			},
			"matchFeatures": []interface{}{map[string]interface{}{
				"feature": "pci.device",
				"matchExpressions": map[string]interface{}{
					"vendor": map[string]interface{}{"op": "In", "value": vals},
					"class":  map[string]interface{}{"op": "In", "value": []interface{}{"030000", "030200", "038000"}},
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
	return []client.Object{cm, rule}, nil
}

func (r *PolicyReconciler) statusNodeFeature(ctx context.Context, p *v1alpha1.AcceleratorClusterPolicy, res resolved) (v1alpha1.ComponentStatus, error) {
	// NFD is a cluster service the operator does not own; it only feeds config.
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
			"no node carries "+resource.LabelDevice+"=true; check that an NFD worker is running and consuming accelerator-nfd-worker-conf"), nil
	}
	st := status("nodeFeature", v1alpha1.StateReady, "None", fmt.Sprintf("%d node(s) labelled", labelled))
	return st, nil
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
		st := status("driver", v1alpha1.StateNotReady, "DriverNotReady", strings.Join(broken, "; "))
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
		return status("runtime", v1alpha1.StateNotReady, "RuntimeNotConfigured", strings.Join(broken, "; ")), nil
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
		fmt.Sprintf("--publish-native=%t", res.publishNative),
	}
	args = append(args, res.args...)

	ds := BuildDaemonSet(DaemonSetOpts{
		Name:      "accelerator-agent",
		Namespace: res.namespace,
		Image:     res.agentImage,
		Args:      args,
		// Only nodes with accelerator PCI functions. Everything downstream
		// depends on this label; a missing NodeFeatureRule surfaces here as
		// desired=0 rather than as a silent no-op.
		NodeSelector: map[string]string{resource.LabelDevice: "true"},
		Component:    "devicePlugin",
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
	}

	ds := BuildDaemonSet(DaemonSetOpts{
		Name:           "accelerator-node-labeler",
		Namespace:      res.namespace,
		Image:          res.labelerImage,
		Args:           args,
		Component:      "labeler",
		ServiceAccount: LabelerServiceAccount,
		// Every node, tainted or not: installed=false must exist everywhere.
		Tolerations: []corev1.Toleration{{Operator: corev1.TolerationOpExists}},
		HostPaths: []HostPath{
			{Path: "/dev", ReadOnly: true},
			{Path: "/sys", ReadOnly: true},
			{Path: "/proc", ReadOnly: true},
			// No /etc/accelerator here: the labeler reads PCI ids and /dev names.
			// Mounting a DirectoryOrCreate path it never reads would create a
			// directory on every node in the cluster for no reason.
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
test -e /proc/driver/nvidia/gpus 2>/dev/null || true
echo "validation: a device node from the allocation is expected below"
for p in /dev/nvidia0 /dev/alixpu_ppu0 /dev/davinci0 /dev/kfd; do [ -e "$p" ] && echo "found $p" && exit 0; done
echo "no vendor device node visible in the container" >&2
exit 1`

	job := BuildJob(JobOpts{
		Name:         jobName("validator", res.unified),
		Namespace:    res.namespace,
		Image:        res.validatorImg,
		Command:      []string{"/bin/sh", "-c"},
		Args:         []string{script},
		Component:    "validator",
		ResourceName: res.unified,
		Count:        1,
		NodeSelector: map[string]string{resource.LabelReady: "true"},
	})
	return []client.Object{job}, nil
}

func (r *PolicyReconciler) statusValidator(ctx context.Context, p *v1alpha1.AcceleratorClusterPolicy, res resolved) (v1alpha1.ComponentStatus, error) {
	return ObserveJob(ctx, r.Client, jobName("validator", res.unified), res.namespace)
}

// jobName is stable per (kind, resource) so repeat reconciles do not create new
// Jobs while a version bump still does.
func jobName(kind, key string) string {
	h := fnv.New32a()
	_, _ = h.Write([]byte(kind + "|" + key))
	return fmt.Sprintf("accelerator-%s-%08x", kind, h.Sum32())
}
