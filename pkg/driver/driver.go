// Package driver provides the generic host-driver inspector shared by every
// adapter.
//
// It is a validator, not an installer. Installing a KMD is vendor-specific,
// kernel-version-specific and risky; this build implements Install for nobody
// and says so (ADR-0005).
package driver

import (
	"context"
	"strings"

	"github.com/liqcui/universal-gpu-operator/pkg/vendors"
)

// Inspector checks a fixed set of kernel modules and one version attribute.
//
// Adapters embed it with their module list:
//
//	driver: driver.Inspector{Modules: []string{"nvidia", "nvidia_uvm"}, VersionModule: "nvidia"}
type Inspector struct {
	// Modules that must all be loaded. Order is preserved in the status output.
	Modules []string
	// OptionalModules are reported but do not block readiness when absent.
	//
	// Two real cases: amdkfd is built into kernels that ship ROCm, and
	// alixpu_peermem is absent on PPU nodes that do not enable peer memory.
	// Requiring either as a module marks a healthy node NotReady and removes all
	// of its capacity — the failure this field exists to prevent.
	OptionalModules []string
	// VersionModule is the module whose /sys/module/<m>/version is the driver
	// version. Empty means "no version check".
	VersionModule string
	// MinVersion, when set, makes an older driver report Ready=false. Version
	// comparison is loose (numeric prefix only) because vendors do not use
	// semver consistently.
	MinVersion string
}

// Validate implements vendors.DriverProvider.
func (i Inspector) Validate(_ context.Context, in vendors.ValidateInput) (vendors.DriverInfo, error) {
	info := vendors.DriverInfo{Modules: map[string]string{}}
	if in.Discovery == nil {
		info.Message = "no discovery snapshot"
		return info, nil
	}

	for _, m := range i.Modules {
		v := in.Discovery.ModuleVersion(m)
		info.Modules[m] = v
		if !in.Discovery.HasModule(m) {
			info.MissingModules = append(info.MissingModules, m)
		}
	}
	for _, m := range i.OptionalModules {
		v := in.Discovery.ModuleVersion(m)
		info.Modules[m] = v
	}

	if i.VersionModule != "" {
		info.Version = in.Discovery.ModuleVersion(i.VersionModule)
	}

	switch {
	case len(info.MissingModules) > 0:
		info.Ready = false
		info.Message = "missing kernel modules: " + join(info.MissingModules)
	case info.Version == "" && i.MinVersion != "" && i.VersionModule != "":
		// An empty version is "unknown", not "older". Modules built into the
		// kernel have no version attribute at all, and the old message
		// ("driver version  is older than required 2.3.0") sent readers looking
		// for a version regression that never happened. Fail closed, but say why.
		info.Ready = false
		info.Message = "driver version is unreadable (no /sys/module/" + i.VersionModule +
			"/version), cannot prove >= " + i.MinVersion
	case !versionAtLeast(info.Version, i.MinVersion):
		info.Ready = false
		info.Message = "driver version " + info.Version + " is older than required " + i.MinVersion
	default:
		info.Ready = true
	}

	return info, nil
}

// Install always returns ErrUnsupported. Kept as a method (not a missing
// interface) so the intent is visible in godoc.
func (i Inspector) Install(context.Context, vendors.ValidateInput, vendors.InstallSpec) error {
	return vendors.ErrUnsupported
}

// AnyOf verifies that *at least one* of several kernel modules is loaded.
//
// Inspector requires every listed module, which is right for NVIDIA (nvidia_uvm
// missing means CUDA will not work) and wrong for Intel: modern kernels ship
// either the legacy i915 KMD or the newer xe KMD for the same hardware, and a node
// has exactly one of them. Requiring both would mark every healthy Intel GPU
// node as driver-missing.
type AnyOf struct {
	Modules []string
	// VersionModule narrows the version read to a specific module; empty means
	// "report the version of whichever module matched first". Intel's i915 has no
	// /sys/module/i915/version at all, so an empty version is expected and must not
	// be read as "too old".
	VersionModule string
	MinVersion    string
}

// Validate implements vendors.DriverProvider.
func (a AnyOf) Validate(_ context.Context, in vendors.ValidateInput) (vendors.DriverInfo, error) {
	info := vendors.DriverInfo{Modules: map[string]string{}}
	if in.Discovery == nil {
		info.Message = "no discovery snapshot"
		return info, nil
	}

	loaded := ""
	for _, m := range a.Modules {
		info.Modules[m] = in.Discovery.ModuleVersion(m)
		if in.Discovery.HasModule(m) && loaded == "" {
			loaded = m
		}
	}
	if loaded == "" {
		info.Ready = false
		info.MissingModules = append(info.MissingModules, a.Modules...)
		info.Message = "none of the kernel modules is loaded: " + join(a.Modules)
		return info, nil
	}

	versionModule := a.VersionModule
	if versionModule == "" {
		versionModule = loaded
	}
	info.Version = in.Discovery.ModuleVersion(versionModule)

	switch {
	case info.Version == "" && a.MinVersion != "":
		info.Ready = false
		info.Message = "driver version is unreadable (no /sys/module/" + versionModule +
			"/version), cannot prove >= " + a.MinVersion
	case !versionAtLeast(info.Version, a.MinVersion):
		info.Ready = false
		info.Message = "driver version " + info.Version + " is older than required " + a.MinVersion
	default:
		info.Ready = true
	}
	return info, nil
}

// Install implements vendors.DriverProvider.
func (a AnyOf) Install(context.Context, vendors.ValidateInput, vendors.InstallSpec) error {
	return vendors.ErrUnsupported
}

// MinVersion wraps any DriverProvider with a minimum-version requirement.
//
// It is a wrapper rather than an Inspector field because the requirement comes
// from the cluster policy while the adapter owns the inspection: the agent must
// be able to impose "theader >= 2.3.0" without every adapter having to know that
// a policy object exists.
type MinVersion struct {
	Inner vendors.DriverProvider
	Min   string
}

// Validate implements vendors.DriverProvider.
func (m MinVersion) Validate(ctx context.Context, in vendors.ValidateInput) (vendors.DriverInfo, error) {
	info, err := m.Inner.Validate(ctx, in)
	if err != nil || m.Min == "" {
		return info, err
	}
	if !info.Ready {
		// A missing driver is already reported; adding a version complaint on top
		// would bury the actual cause.
		return info, nil
	}
	switch {
	case info.Version == "":
		info.Ready = false
		info.Message = "driver version is unreadable, cannot prove >= " + m.Min
	case !versionAtLeast(info.Version, m.Min):
		info.Ready = false
		info.Message = "driver version " + info.Version + " is older than required " + m.Min
	}
	return info, nil
}

// Install implements vendors.DriverProvider by delegating.
func (m MinVersion) Install(ctx context.Context, in vendors.ValidateInput, spec vendors.InstallSpec) error {
	return m.Inner.Install(ctx, in, spec)
}

// ParseRequirement parses "theader=2.3.0" into its parts.
func ParseRequirement(s string) (string, string, bool) {
	k, v, ok := strings.Cut(s, "=")
	if !ok {
		return "", "", false
	}
	k, v = strings.TrimSpace(k), strings.TrimSpace(v)
	if k == "" || v == "" {
		return "", "", false
	}
	return k, v, true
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

// versionAtLeast compares dotted numeric prefixes: "2.3.0-rc1" vs "2.2.9".
func versionAtLeast(have, want string) bool {
	if want == "" {
		return true
	}
	h, w := numericParts(have), numericParts(want)
	for i := 0; i < 3; i++ {
		hi, wi := 0, 0
		if i < len(h) {
			hi = h[i]
		}
		if i < len(w) {
			wi = w[i]
		}
		if hi != wi {
			return hi > wi
		}
	}
	return true
}

func numericParts(v string) []int {
	out := make([]int, 0, 3)
	cur, seen := 0, false
	for _, r := range v {
		if r >= '0' && r <= '9' {
			cur = cur*10 + int(r-'0')
			seen = true
			continue
		}
		if seen {
			out = append(out, cur)
			cur, seen = 0, false
			if len(out) == 3 {
				return out
			}
		}
	}
	if seen {
		out = append(out, cur)
	}
	return out
}
