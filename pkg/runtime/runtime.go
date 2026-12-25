// Package runtime handles container-runtime integration.
//
// The rule that shapes this package: Ensure must not restart containerd. On an
// offline cluster, editing /etc/containerd/config.toml and restarting the runtime
// is among the most dangerous routine operations; an operator must not do it
// silently. Ensure therefore only *observes* by default and returns an explicit
// "not ready, here is what to change" result in managed mode (ADR-0005-adjacent,
// see docs/architecture/0002 §4).
package runtime

import (
	"context"
	"os"

	"github.com/liqcui/universal-gpu-operator/pkg/vendors"
)

// None is the provider for vendors that need no runtime hook (AMD, T-Head,
// MetaX). Device nodes plus a container image carrying the user-space runtime
// are enough.
type None struct{}

// Required implements vendors.RuntimeProvider.
func (None) Required() bool { return false }

// Detect implements vendors.RuntimeProvider.
func (None) Detect(context.Context, vendors.RuntimeInput) (vendors.RuntimeInfo, error) {
	return vendors.RuntimeInfo{Name: "none", Required: false, Ready: true}, nil
}

// Ensure implements vendors.RuntimeProvider.
func (None) Ensure(ctx context.Context, in vendors.RuntimeInput) (vendors.RuntimeInfo, error) {
	return None{}.Detect(ctx, in)
}

// BinaryChecker verifies that a vendor runtime integration exists on the host.
//
// Existence is a necessary but not sufficient condition: a runtime also has to
// be registered in the container runtime config. Checking containerd's effective
// config requires shelling out to `containerd config dump`, which is expensive
// and version-fragile, so it is left to the validator Job and to
// `accelerator-doctor`.
//
// ReadyPaths is the honest exception: a generated CDI spec is direct evidence
// that the runtime integration is configured, because kubelet/containerd consume
// the spec at container creation. NVIDIA's toolkit lives inside the GPU
// operator's container and writes /var/run/cdi/...; on such nodes the toolkit
// binaries are not on the host, but the node is nevertheless ready.
type BinaryChecker struct {
	Name     string
	Binaries []string
	// ReadyPaths are non-executable artifacts whose presence proves the
	// integration is configured (for example a CDI spec).
	ReadyPaths []string
}

// Required implements vendors.RuntimeProvider.
func (b BinaryChecker) Required() bool { return true }

// Detect implements vendors.RuntimeProvider.
func (b BinaryChecker) Detect(_ context.Context, _ vendors.RuntimeInput) (vendors.RuntimeInfo, error) {
	info := vendors.RuntimeInfo{Name: b.Name, Required: true}
	// A generated CDI spec is stronger evidence than a binary: it is the
	// artifact kubelet/containerd actually consume, and on GPU-Operator nodes
	// the toolkit binaries live in a container rather than on the host.
	for _, p := range b.ReadyPaths {
		if _, err := os.Stat(p); err == nil {
			info.Ready = true
			info.Version = "configured"
			info.Message = "runtime integration artifact present: " + p
			return info, nil
		}
	}
	for _, p := range b.Binaries {
		if _, err := os.Stat(p); err == nil {
			info.Ready = true
			info.Version = "present"
			info.Message = "toolkit binary present but no CDI spec was found; ensure the container runtime handler is configured"
			return info, nil
		}
	}
	info.Ready = false
	info.Message = "none of " + join(b.Binaries) + " exists"
	if len(b.ReadyPaths) > 0 {
		info.Message += " and no runtime artifact (" + join(b.ReadyPaths) + ") is present"
	}
	info.Message += "; the workload image will not see the driver libraries"
	return info, nil
}

// Ensure implements vendors.RuntimeProvider.
//
// It does not modify host configuration. It returns the detected state with a
// message describing the required change, so the operator can surface it as a
// node condition instead of performing an unsafe edit.
func (b BinaryChecker) Ensure(ctx context.Context, in vendors.RuntimeInput) (vendors.RuntimeInfo, error) {
	info, err := b.Detect(ctx, in)
	if err != nil || info.Ready {
		return info, err
	}
	info.Message += " (runtime configuration is never modified automatically; install the vendor runtime on the host, or set components.runtime.state=ignored to stop reporting it)"
	return info, nil
}

func join(ss []string) string {
	out := ""
	for i, s := range ss {
		if i > 0 {
			out += ", "
		}
		out += s
	}
	return out
}
