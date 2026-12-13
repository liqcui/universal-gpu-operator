// Package driver provides the generic host-driver inspector shared by every
// adapter.
//
// It is a validator, not an installer. Installing a KMD is vendor-specific,
// kernel-version-specific and risky; this build implements Install for nobody
// and says so (ADR-0005).
package driver

import (
	"context"

	"github.com/liqcui/universal-gpu-operator/pkg/vendor"
)

// Inspector checks a fixed set of kernel modules and one version attribute.
//
// Adapters embed it with their module list:
//
//	driver: driver.Inspector{Modules: []string{"nvidia", "nvidia_uvm"}, VersionModule: "nvidia"}
type Inspector struct {
	// Modules that must all be loaded. Order is preserved in the status output.
	Modules []string
	// VersionModule is the module whose /sys/module/<m>/version is the driver
	// version. Empty means "no version check".
	VersionModule string
	// MinVersion, when set, makes an older driver report Ready=false. Version
	// comparison is loose (numeric prefix only) because vendors do not use
	// semver consistently.
	MinVersion string
}

// Validate implements vendor.DriverProvider.
func (i Inspector) Validate(_ context.Context, in vendor.ValidateInput) (vendor.DriverInfo, error) {
	info := vendor.DriverInfo{Modules: map[string]string{}}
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

	if i.VersionModule != "" {
		info.Version = in.Discovery.ModuleVersion(i.VersionModule)
	}

	switch {
	case len(info.MissingModules) > 0:
		info.Ready = false
		info.Message = "missing kernel modules: " + join(info.MissingModules)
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
func (i Inspector) Install(context.Context, vendor.ValidateInput, vendor.InstallSpec) error {
	return vendor.ErrUnsupported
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
