package controller

import (
	"context"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/liqcui/universal-gpu-operator/api/v1alpha1"
)

// The device-plugin DaemonSet is the process that validates the host driver and
// writes AcceleratorNodeProfile. Its driver/runtime component status is therefore
// derived from its own output: gating the DaemonSet on those statuses deadlocks
// the first install (cluster-c 2026-12-21: no agent -> NoProfiles -> driver
// NotReady -> agent Blocked forever).
func TestAgentDaemonSetIsNotGatedOnItsOwnReport(t *testing.T) {
	r := &PolicyReconciler{}
	var found bool
	for _, c := range r.components() {
		if c.name != "devicePlugin" {
			continue
		}
		found = true
		for _, dep := range c.deps {
			if dep == "driver" || dep == "runtime" {
				t.Errorf("devicePlugin must not depend on %q: that status is produced by the agent itself", dep)
			}
		}
	}
	if !found {
		t.Fatal("no devicePlugin component")
	}
}

// MetaX mx-smi lives at /opt/mxdriver/bin/mx-smi on the host, not under
// /usr/local/bin (the PPU path). The hostPath is what lets the agent and labeler
// discover UUIDs and read telemetry without baking the vendor binary into the
// image, so an omission would silently degrade UUIDs to BDFs and drop metrics.
func TestAgentAndLabelerMountMetaXDriverHostPath(t *testing.T) {
	r := &PolicyReconciler{}
	res := resolved{
		namespace:    "accelerator-system",
		unified:      "accelerator.com/gpu",
		resourceMode: "native",
		agentImage:   "agent:test",
		labelerImage: "labeler:test",
	}
	policy := &v1alpha1.AcceleratorClusterPolicy{}

	for name, render := range map[string]func(context.Context, *v1alpha1.AcceleratorClusterPolicy, resolved) ([]client.Object, error){
		"agent":   r.renderAgent,
		"labeler": r.renderLabeler,
	} {
		objs, err := render(context.Background(), policy, res)
		if err != nil {
			t.Fatalf("%s render: %v", name, err)
		}
		ds, ok := objs[0].(*appsv1.DaemonSet)
		if !ok {
			t.Fatalf("%s: want DaemonSet, got %T", name, objs[0])
		}
		var found bool
		for _, v := range ds.Spec.Template.Spec.Volumes {
			if v.HostPath != nil && v.HostPath.Path == "/opt/mxdriver" {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("%s DaemonSet does not mount /opt/mxdriver", name)
		}
	}
}

// NVIDIA telemetry and allocation depend on host artifacts that are not in the
// image: nvidia-smi/libnvidia-ml under the driver root, and the toolkit's CDI
// specs. A missing mount degrades a working node to procfs-only identity.
func TestAgentAndLabelerMountNVIDIAHostPaths(t *testing.T) {
	r := &PolicyReconciler{}
	res := resolved{
		namespace:    "accelerator-system",
		unified:      "accelerator.com/gpu",
		resourceMode: "native",
		agentImage:   "agent:test",
		labelerImage: "labeler:test",
	}
	policy := &v1alpha1.AcceleratorClusterPolicy{}

	objs, err := r.renderAgent(context.Background(), policy, res)
	if err != nil {
		t.Fatalf("agent render: %v", err)
	}
	agent := objs[0].(*appsv1.DaemonSet)
	for _, want := range []string{"/run/nvidia/driver", "/usr/local/nvidia", "/var/run/cdi", "/etc/cdi"} {
		if !mounts(agent, want) {
			t.Errorf("agent DaemonSet does not mount %s", want)
		}
	}
	var cdiArg bool
	for _, a := range agent.Spec.Template.Spec.Containers[0].Args {
		if strings.HasPrefix(a, "--cdi-root=") {
			cdiArg = true
		}
	}
	if !cdiArg {
		t.Error("agent must be told where CDI specs live")
	}

	objs, err = r.renderLabeler(context.Background(), policy, res)
	if err != nil {
		t.Fatalf("labeler render: %v", err)
	}
	labeler := objs[0].(*appsv1.DaemonSet)
	for _, want := range []string{"/run/nvidia/driver", "/usr/local/nvidia", "/var/run/cdi", "/etc/cdi"} {
		if !mounts(labeler, want) {
			t.Errorf("labeler DaemonSet does not mount %s", want)
		}
	}
}

func mounts(ds *appsv1.DaemonSet, path string) bool {
	for _, v := range ds.Spec.Template.Spec.Volumes {
		if v.HostPath != nil && v.HostPath.Path == path {
			return true
		}
	}
	return false
}
