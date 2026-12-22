package controller

import "testing"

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
