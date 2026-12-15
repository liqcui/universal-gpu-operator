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

// BinaryChecker verifies that a vendor runtime binary exists on the host.
//
// Existence is a necessary but not sufficient condition: the runtime also has to
// be registered as a handler in the container runtime config. Checking
// containerd's effective config requires shelling out to `containerd config
// dump`, which is expensive and version-fragile, so it is left to the validator
// Job and to `accelerator-doctor`. BinaryCheck covers the 90% case: the package
// is not installed at all.
type BinaryChecker struct {
	Name     string
	Binaries []string
}

// Required implements vendors.RuntimeProvider.
func (b BinaryChecker) Required() bool { return true }

// Detect implements vendors.RuntimeProvider.
func (b BinaryChecker) Detect(_ context.Context, _ vendors.RuntimeInput) (vendors.RuntimeInfo, error) {
	info := vendors.RuntimeInfo{Name: b.Name, Required: true}
	for _, p := range b.Binaries {
		if _, err := os.Stat(p); err == nil {
			info.Ready = true
			info.Version = "present"
			return info, nil
		}
	}
	info.Ready = false
	info.Message = "none of " + join(b.Binaries) + " exists; the workload image will not see the driver libraries"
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
