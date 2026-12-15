// Package ascend adapts Huawei Ascend NPUs.
//
// Ascend is the one vendor in this repository that genuinely requires a runtime
// hook: the workload image needs libascend* and the CANN driver libraries, which
// are injected by ascend-docker-runtime. Without it a Pod starts and fails at the
// first device open. That is why NeedsRuntimeHook is true here and false for the
// others.
package ascend

import (
	"context"
	"fmt"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/liqcui/universal-gpu-operator/pkg/discovery"
	"github.com/liqcui/universal-gpu-operator/pkg/driver"
	"github.com/liqcui/universal-gpu-operator/pkg/runtime"
	"github.com/liqcui/universal-gpu-operator/pkg/vendors"
)

const pciVendorID = "19e5"

// nativeResource is the resource name this card is advertised under in native mode.
const nativeResource = "huawei.com/Ascend910"

// sharedNodes must all be present; each one serves a distinct purpose and a
// missing one makes the device unusable in a container.
var sharedNodes = []string{"davinci_manager", "devmm_svm", "hisi_hdc"}

// Adapter implements vendors.Vendor.
type Adapter struct{}

// New returns the adapter.
func New() *Adapter { return &Adapter{} }

func init() { vendors.Register(New()) }

// ID implements vendors.Vendor.
func (a *Adapter) ID() vendors.ID { return vendors.Ascend }

// DisplayName implements vendors.Vendor.
func (a *Adapter) DisplayName() string { return "Huawei Ascend NPU" }

// Match implements vendors.Vendor.
func (a *Adapter) Match(d discovery.PCIDevice) bool {
	return d.VendorID == pciVendorID && discovery.MatchClassPrefix(d.Class, "03")
}

// Capabilities implements vendors.Vendor.
func (a *Adapter) Capabilities() vendors.Capabilities {
	return vendors.Capabilities{
		NeedsRuntimeHook: true,
		CDI:              false,
		MIG:              false,
		Slicing:          false,
		Metrics:          false, // npu-smi parsing not implemented in this build
		Topology:         false, // HCCS topology not implemented
		SharedControl:    true,
	}
}

// Driver implements vendors.Vendor.
func (a *Adapter) Driver() vendors.DriverProvider {
	return driver.Inspector{
		Modules:       []string{"drv_davinci", "drv_pcie_host"},
		VersionModule: "drv_davinci",
	}
}

// Runtime implements vendors.Vendor.
func (a *Adapter) Runtime() vendors.RuntimeProvider {
	return runtime.BinaryChecker{
		Name:     "ascend-docker-runtime",
		Binaries: []string{"/usr/local/Ascend/driver/tools/ascend-docker-runtime", "/usr/bin/ascend-docker-runtime"},
	}
}

// Enumerate implements vendors.Vendor.
func (a *Adapter) Enumerate(ctx context.Context, in vendors.EnumerateInput) ([]vendors.Device, error) {
	matched := make([]discovery.PCIDevice, 0, 8)
	for _, p := range in.Discovery.PCI {
		if a.Match(p) {
			matched = append(matched, p)
		}
	}

	// The authoritative count is the /dev/davinciN numbering, not the PCI count:
	// one package can expose several device nodes.
	indices := davinciIndices(in.DevRoot)
	if len(indices) == 0 {
		if len(matched) == 0 {
			return nil, nil
		}
		return nil, fmt.Errorf("%w: PCI devices present but no /dev/davinci* nodes", vendors.ErrNotReady)
	}

	shared := make([]string, 0, len(sharedNodes))
	missing := make([]string, 0, len(sharedNodes))
	for _, name := range sharedNodes {
		p := filepath.Join(in.DevRoot, name)
		if discovery.Exists(p) {
			shared = append(shared, p)
		} else {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("%w: missing shared NPU nodes: %s", vendors.ErrNotReady, strings.Join(missing, ","))
	}

	devices := make([]vendors.Device, 0, len(indices))
	for pos, idx := range indices {
		d := vendors.Device{
			Vendor:         vendors.Ascend,
			NativeResource: nativeResource,
			UUID:           fmt.Sprintf("npu-%d", idx),
			Index:          pos,
			Model:          "Ascend",
			NUMA:           -1,
			Health:         vendors.HealthHealthy,
			// Per-card node first, then the shared ones.
			DevNodes: append([]string{filepath.Join(in.DevRoot, fmt.Sprintf("davinci%d", idx))}, shared...),
		}
		if pos < len(matched) {
			d.BDF = matched[pos].BDF
			d.NUMA = matched[pos].NUMANode
			d.Model = "Ascend-" + matched[pos].DeviceID
		}
		devices = append(devices, d)
	}
	return devices, nil
}

// Labels implements vendors.Vendor.
func (a *Adapter) Labels(devices []vendors.Device) map[string]string {
	return map[string]string{"huawei.com/Ascend": "true"}
}

// NativeResources implements vendors.NativeResourceProvider.
func (a *Adapter) NativeResources() []string { return []string{nativeResource} }

// PCIMatch implements vendors.MatchDescriber.
func (a *Adapter) PCIMatch() vendors.PCIMatch {
	return vendors.PCIMatch{VendorIDs: []string{pciVendorID}, Classes: discovery.DisplayClasses}
}

// Collect implements vendors.Vendor.
func (a *Adapter) Collect(context.Context, []vendors.Device) ([]vendors.Metric, error) {
	return nil, vendors.ErrUnsupported
}

// davinciIndices returns the sorted numeric suffix list of /dev/davinciN.
func davinciIndices(devRoot string) []int {
	matches, err := filepath.Glob(filepath.Join(devRoot, "davinci[0-9]*"))
	if err != nil {
		return nil
	}
	out := make([]int, 0, len(matches))
	for _, m := range matches {
		suffix := strings.TrimPrefix(filepath.Base(m), "davinci")
		n, err := strconv.Atoi(suffix)
		if err != nil {
			continue
		}
		out = append(out, n)
	}
	sort.Ints(out)
	return out
}
