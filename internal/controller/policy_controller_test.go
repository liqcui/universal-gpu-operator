package controller

import (
	"context"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	accelv1 "github.com/liqcui/universal-gpu-operator/api/v1alpha1"
	"github.com/liqcui/universal-gpu-operator/pkg/resource"
)

func policyWith(f func(*accelv1.AcceleratorClusterPolicy)) *accelv1.AcceleratorClusterPolicy {
	p := &accelv1.AcceleratorClusterPolicy{}
	p.Spec.Components = map[string]accelv1.ComponentSpec{}
	if f != nil {
		f(p)
	}
	return p
}

func argsContain(args []string, want string) bool {
	for _, a := range args {
		if a == want {
			return true
		}
	}
	return false
}

// The labeler is the only writer of accelerator.com/* labels (the agent writes the
// profile and the node condition). Disabling it therefore has to hand label writing
// back to the agent — otherwise labels freeze at their last value and every
// nodeSelector on accelerator.com/model silently keeps picking stale hardware.
func TestAgentWritesLabelsWhenLabelerIsDisabled(t *testing.T) {
	for _, state := range []accelv1.ComponentState{accelv1.ComponentDisabled, accelv1.ComponentIgnored} {
		p := policyWith(func(p *accelv1.AcceleratorClusterPolicy) {
			p.Spec.Components["labeler"] = accelv1.ComponentSpec{State: state}
		})
		res := (&PolicyReconciler{}).resolve(p)
		if !argsContain(res.args, "--write-labels=true") {
			t.Errorf("labeler=%s must make the agent write labels, args=%v", state, res.args)
		}
	}

	// Enabled (or absent) keeps the split: the labeler owns labels.
	for _, p := range []*accelv1.AcceleratorClusterPolicy{
		policyWith(nil),
		policyWith(func(p *accelv1.AcceleratorClusterPolicy) {
			p.Spec.Components["labeler"] = accelv1.ComponentSpec{State: accelv1.ComponentEnabled}
		}),
	} {
		if res := (&PolicyReconciler{}).resolve(p); argsContain(res.args, "--write-labels=true") {
			t.Errorf("labeler enabled must not duplicate the label writer, args=%v", res.args)
		}
	}
}

// components.runtime.state=ignored/disabled must reach the agent, because the
// runtime gate lives there: without the flag the policy says "waived" while the
// agent keeps refusing to enumerate, and no capacity ever appears.
func TestRuntimeStateReachesTheAgentGate(t *testing.T) {
	for _, state := range []accelv1.ComponentState{accelv1.ComponentDisabled, accelv1.ComponentIgnored} {
		p := policyWith(func(p *accelv1.AcceleratorClusterPolicy) {
			p.Spec.Components["runtime"] = accelv1.ComponentSpec{State: state}
		})
		if res := (&PolicyReconciler{}).resolve(p); !argsContain(res.args, "--skip-runtime-gate=true") {
			t.Errorf("runtime=%s must waive the agent's runtime gate, args=%v", state, res.args)
		}
	}

	p := policyWith(func(p *accelv1.AcceleratorClusterPolicy) {
		p.Spec.Components["runtime"] = accelv1.ComponentSpec{State: accelv1.ComponentEnabled}
	})
	if res := (&PolicyReconciler{}).resolve(p); argsContain(res.args, "--skip-runtime-gate=true") {
		t.Error("an enabled runtime component must keep the gate closed")
	}
}

func TestComponentEnabled(t *testing.T) {
	cases := map[accelv1.ComponentState]bool{
		"":                        true, // absent means enabled
		accelv1.ComponentEnabled:  true,
		accelv1.ComponentDisabled: false,
		accelv1.ComponentIgnored:  false,
	}
	for state, want := range cases {
		p := policyWith(func(p *accelv1.AcceleratorClusterPolicy) {
			p.Spec.Components["labeler"] = accelv1.ComponentSpec{State: state}
		})
		if got := componentEnabled(p, "labeler"); got != want {
			t.Errorf("state %q: componentEnabled=%v want %v", state, got, want)
		}
	}
	if !componentEnabled(nil, "labeler") {
		t.Error("a nil policy must default to enabled")
	}
}

func newTestReconciler(t *testing.T) *PolicyReconciler {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := accelv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	return &PolicyReconciler{
		Client: fake.NewClientBuilder().WithScheme(scheme).Build(),
		Scheme: scheme,
	}
}

// Without the NodeFeatureRule CRD, nodeFeature must report Ignored with a reason an
// operator can act on — and must not render the rule. A NotReady (or an ApplyFailed
// error) here blocks devicePlugin through the dependency gate, which is how a
// cluster without NFD ended up with no device plugin at all.
func TestNodeFeatureDegradesWhenNFDIsMissing(t *testing.T) {
	r := newTestReconciler(t)
	p := policyWith(nil)

	st, err := r.statusNodeFeature(context.Background(), p, resolved{namespace: "accelerator-system"})
	if err != nil {
		t.Fatalf("statusNodeFeature: %v", err)
	}
	if st.State != accelv1.StateIgnored || st.Reason != "NFDNotInstalled" {
		t.Fatalf("want Ignored/NFDNotInstalled, got %s/%s", st.State, st.Reason)
	}
	if !strings.Contains(st.Message, "deploy/nfd") {
		t.Errorf("the reason must tell the operator what to install: %q", st.Message)
	}

	objs, err := r.renderNodeFeature(context.Background(), p, resolved{namespace: "accelerator-system"})
	if err != nil {
		t.Fatalf("renderNodeFeature: %v", err)
	}
	if len(objs) != 0 {
		t.Fatalf("must not render NodeFeatureRule/ConfigMap without NFD, got %d object(s)", len(objs))
	}
}

// The label the agent DaemonSet's nodeSelector depends on.
func TestDeviceLabelConstantIsStable(t *testing.T) {
	if resource.LabelDevice != "accelerator.com/device" {
		t.Fatalf("device label changed to %q; every agent nodeSelector moves with it", resource.LabelDevice)
	}
}
