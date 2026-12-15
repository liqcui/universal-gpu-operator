// Package intel adapts Intel data-center GPUs (Data Center GPU Max "Ponte
// Vecchio", Flex 140/170, and Arc-class cards exposed through the same drivers).
//
// Two details differ from every other adapter here and are worth understanding:
//
//  1. Intel has TWO kernel mode drivers for the same hardware: the legacy i915
//     KMD and the newer xe KMD (mainline since 6.8). A node has exactly one of
//     them, so driver validation is "any of", not "all of" (driver.AnyOf).
//  2. Card numbering is not index-based. The only reliable mapping from a PCI
//     function to cardN/renderD<M> is sysfs (/sys/bus/pci/devices/<bdf>/drm),
//     which is what discovery.DRMNodeNames reads. Guessing renderD128+index is
//     wrong as soon as one card is bound to vfio or the kernel reuses a minor.
//
// The Intel user-space stack (Level Zero / OpenCL) needs the by-path symlinks
// under /dev/dri/by-path, so that directory is bind-mounted at Allocate time —
// this is what the vendor-neutral Mount field exists for.
//
// Metrics are deliberately NOT collected: Intel's counters come from intel_gpu_top,
// which needs CAP_PERFMON and a privileged host tool. Inventing a sysfs number that
// "looks like" utilization would produce a dashboard that answers a different
// question, so Capabilities.Metrics is false.
package intel

import (
	"context"
	"fmt"
	"path/filepath"
	"sort"

	"github.com/liqcui/universal-gpu-operator/pkg/discovery"
	"github.com/liqcui/universal-gpu-operator/pkg/driver"
	"github.com/liqcui/universal-gpu-operator/pkg/runtime"
	"github.com/liqcui/universal-gpu-operator/pkg/vendors"
)

const pciVendorID = "8086"

// Adapter implements vendors.Vendor.
type Adapter struct{}

// New returns the adapter.
func New() *Adapter { return &Adapter{} }

func init() { vendors.Register(New()) }

// ID implements vendors.Vendor.
func (a *Adapter) ID() vendors.ID { return vendors.Intel }

// DisplayName implements vendors.Vendor.
func (a *Adapter) DisplayName() string { return "Intel GPU" }

// Match implements vendors.Vendor.
//
// Class filtering is essential here: 8086 is also Intel's NIC vendor ID, and a
// node with 25GbE adapters would otherwise look like it has 8 GPUs.
func (a *Adapter) Match(d discovery.PCIDevice) bool {
	return d.VendorID == pciVendorID && discovery.MatchClassPrefix(d.Class, "03")
}

// Capabilities implements vendors.Vendor.
func (a *Adapter) Capabilities() vendors.Capabilities {
	return vendors.Capabilities{
		NeedsRuntimeHook: false, // device nodes + user-space libs in the workload image
		CDI:              false,
		MIG:              false,
		Slicing:          false,
		Metrics:          false, // intel_gpu_top needs CAP_PERFMON; owned by a separate exporter
		Topology:         true,  // NUMA is known from sysfs
		SharedControl:    true,  // /dev/dri is shared by every card
	}
}

// NativeResources implements vendors.NativeResourceProvider.
//
// Both names are real: the upstream Intel GPU plugin registers
// gpu.intel.com/i915 or gpu.intel.com/xe depending on which KMD owns the device.
// They are alternatives for a *given card*, not two names for one card — the per-card
// choice happens in Enumerate, because advertising both would double the capacity.
func (a *Adapter) NativeResources() []string {
	return []string{"gpu.intel.com/i915", "gpu.intel.com/xe"}
}

// resourceFor maps the KMD that bound this card to its upstream resource name.
//
// The KMD is read from the PCI device's driver symlink (discovery.PCIDevice.Driver
// comes from /sys/bus/pci/devices/<bdf>/driver), so this is a fact, not a guess.
// Unknown drivers fall back to the vendor default (i915), which is what the
// pre-xe plugin ecosystem used.
func resourceFor(driver string) string {
	if driver == "" {
		return "gpu.intel.com/i915"
	}
	return "gpu.intel.com/" + driver
}

// PCIMatch implements vendors.MatchDescriber.
func (a *Adapter) PCIMatch() vendors.PCIMatch {
	return vendors.PCIMatch{VendorIDs: []string{pciVendorID}, Classes: discovery.DisplayClasses}
}

// Driver implements vendors.Vendor.
func (a *Adapter) Driver() vendors.DriverProvider {
	// No MinVersion: i915 has no /sys/module/i915/version, so a version assertion
	// could never be proven and would mark every node not-ready.
	return driver.AnyOf{Modules: []string{"i915", "xe"}}
}

// Runtime implements vendors.Vendor.
func (a *Adapter) Runtime() vendors.RuntimeProvider { return runtime.None{} }

// Enumerate implements vendors.Vendor.
func (a *Adapter) Enumerate(ctx context.Context, in vendors.EnumerateInput) ([]vendors.Device, error) {
	matched := make([]discovery.PCIDevice, 0, 8)
	for _, p := range in.Discovery.PCI {
		if a.Match(p) {
			matched = append(matched, p)
		}
	}
	if len(matched) == 0 {
		return nil, nil
	}
	sort.Slice(matched, func(i, j int) bool { return matched[i].BDF < matched[j].BDF })

	byPath := filepath.Join(in.DevRoot, "dri", "by-path")

	devices := make([]vendors.Device, 0, len(matched))
	for i, p := range matched {
		card, render, err := discovery.DRMNodeNames(in.SysRoot, p.BDF)
		if err != nil {
			// The device is bound to no DRM driver yet (driver loading) or is
			// bound to vfio. Report it instead of hiding it.
			devices = append(devices, vendors.Device{
				Vendor:         vendors.Intel,
				NativeResource: resourceFor(p.Driver),
				BDF:            p.BDF,
				UUID:           p.BDF,
				Index:          i,
				NUMA:           p.NUMANode,
				Model:          modelOf(in.SysRoot, ""),
				Health:         vendors.HealthUnknown,
				Reason:         "no DRM device under sysfs for " + p.BDF + " (driver not bound?)",
			})
			continue
		}

		cardPath := filepath.Join(in.DevRoot, "dri", card)
		renderPath := filepath.Join(in.DevRoot, "dri", render)

		d := vendors.Device{
			Vendor:         vendors.Intel,
			NativeResource: resourceFor(p.Driver),
			BDF:            p.BDF,
			UUID:           p.BDF,
			Index:          i,
			NUMA:           p.NUMANode,
			Model:          modelOf(in.SysRoot, card),
			Health:         vendors.HealthHealthy,
			DevNodes:       []string{cardPath, renderPath},
			// The Intel UMD resolves hardware properties through these symlinks.
			Mounts: []vendors.Mount{{
				HostPath:      byPath,
				ContainerPath: byPath,
			}},
			Envs: map[string]string{"INTEL_GPU_DEVICE": p.BDF},
		}
		if mem := readVRAMMiB(in.SysRoot, card); mem > 0 {
			d.MemoryMiB = mem
		}
		for _, n := range d.DevNodes {
			if !discovery.Exists(n) {
				d.Health = vendors.HealthUnknown
				d.Reason = "device node absent: " + n
				break
			}
		}
		devices = append(devices, d)
	}

	return devices, nil
}

// Labels implements vendors.Vendor.
func (a *Adapter) Labels(devices []vendors.Device) map[string]string {
	return map[string]string{"gpu.intel.com/present": "true"}
}

// Collect implements vendors.Vendor. See the package comment.
func (a *Adapter) Collect(context.Context, []vendors.Device) ([]vendors.Metric, error) {
	return nil, vendors.ErrUnsupported
}

// modelOf reads the PCI device id from sysfs. Intel does not expose a marketing
// name there, so the model is the device id: stable, greppable, and honest about
// being an id rather than a SKU.
func modelOf(sysRoot, card string) string {
	id, err := discovery.ReadFileTrim(filepath.Join(sysRoot, "class", "drm", card, "device", "device"))
	if err != nil || card == "" {
		return "Intel"
	}
	return "Intel-" + discovery.NormalizeHex(id)
}

// readVRAMMiB reads dedicated VRAM when the driver exposes it (dGPU only; iGPUs
// share system memory and have no such attribute).
func readVRAMMiB(sysRoot, card string) int {
	raw, err := discovery.ReadFileTrim(filepath.Join(sysRoot, "class", "drm", card, "device", "mem_info_vram_total"))
	if err != nil {
		return 0
	}
	var bytes int64
	if _, err := fmt.Sscan(raw, &bytes); err != nil {
		return 0
	}
	return int(bytes / (1024 * 1024))
}
