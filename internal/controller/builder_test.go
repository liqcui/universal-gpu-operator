package controller

import "testing"

// Privileged is opt-in and must not be silently dropped: ppu-smi cannot open
// /dev/alixpu from a normal device cgroup, which is the only reason it exists.
func TestBuildDaemonSetPrivileged(t *testing.T) {
	ds := BuildDaemonSet(DaemonSetOpts{Name: "x", Namespace: "n", Image: "i", Privileged: true})
	sc := ds.Spec.Template.Spec.Containers[0].SecurityContext
	if sc == nil || sc.Privileged == nil || !*sc.Privileged {
		t.Fatalf("want privileged container, got %+v", sc)
	}
	if sc.ReadOnlyRootFilesystem == nil || !*sc.ReadOnlyRootFilesystem {
		t.Error("a privileged metrics agent still has no reason to write its rootfs")
	}

	plain := BuildDaemonSet(DaemonSetOpts{Name: "x", Namespace: "n", Image: "i"})
	if sc := plain.Spec.Template.Spec.Containers[0].SecurityContext; sc == nil || sc.Privileged != nil {
		t.Fatalf("default must stay unprivileged, got %+v", sc)
	}
}
