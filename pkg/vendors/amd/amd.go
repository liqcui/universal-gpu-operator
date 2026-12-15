// Package amd adapts AMD Instinct GPUs (ROCm).
//
// AMD is structurally closer to T-Head than to NVIDIA: device nodes plus an image
// that carries ROCm are enough, so no runtime hook is required and the allocation
// path is short. Metrics can be read cheaply from sysfs, so this adapter does
// collect them.
package amd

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

const pciVendorID = "1002"

// nativeResource is the resource name this card is advertised under in native mode.
const nativeResource = "amd.com/gpu"

// Adapter implements vendors.Vendor.
type Adapter struct{}

// New returns the adapter.
func New() *Adapter { return &Adapter{} }

func init() { vendors.Register(New()) }

// ID implements vendors.Vendor.
func (a *Adapter) ID() vendors.ID { return vendors.AMD }

// DisplayName implements vendors.Vendor.
func (a *Adapter) DisplayName() string { return "AMD Instinct GPU" }

// Match implements vendors.Vendor.
func (a *Adapter) Match(d discovery.PCIDevice) bool {
	return d.VendorID == pciVendorID && discovery.MatchClassPrefix(d.Class, "03")
}

// Capabilities implements vendors.Vendor.
func (a *Adapter) Capabilities() vendors.Capabilities {
	return vendors.Capabilities{
		NeedsRuntimeHook: false, // ROCm only needs /dev/kfd + render nodes
		CDI:              false,
		MIG:              false,
		Slicing:          false,
		Metrics:          true, // cheap sysfs read
		Topology:         true,
		SharedControl:    true, // /dev/kfd and /dev/dri are shared
	}
}

// Driver implements vendors.Vendor.
func (a *Adapter) Driver() vendors.DriverProvider {
	return driver.Inspector{
		Modules:       []string{"amdgpu", "amdkfd"},
		VersionModule: "amdgpu",
	}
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

	kfd := filepath.Join(in.DevRoot, "kfd")
	if !discovery.Exists(kfd) {
		// Without /dev/kfd no ROCm process can initialise. Reporting zero devices
		// is correct: the node must not advertise capacity it cannot serve.
		return nil, fmt.Errorf("%w: /dev/kfd is missing", vendors.ErrNotReady)
	}

	devices := make([]vendors.Device, 0, len(matched))
	for i, p := range matched {
		d := vendors.Device{
			Vendor:         vendors.AMD,
			NativeResource: nativeResource,
			BDF:            p.BDF,
			UUID:           p.BDF,
			Index:          i,
			NUMA:           p.NUMANode,
			Health:         vendors.HealthHealthy,
			DevNodes: []string{
				kfd,
				filepath.Join(in.DevRoot, "dri", fmt.Sprintf("renderD%d", 128+i)),
			},
		}

		cardDir := filepath.Join(in.SysRoot, "class", "drm", fmt.Sprintf("card%d", i), "device")
		d.Model = readProduct(cardDir)
		d.MemoryMiB = readMemMiB(filepath.Join(cardDir, "mem_info_vram_total"))
		d.Usage = &vendors.Usage{
			MemoryUsedMiB: readMemMiB(filepath.Join(cardDir, "mem_info_vram_used")),
			TemperatureC:  readTempC(cardDir),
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
	return map[string]string{"amd.com/gpu.family": "instinct"}
}

// NativeResources implements vendors.NativeResourceProvider.
func (a *Adapter) NativeResources() []string { return []string{nativeResource} }

// PCIMatch implements vendors.MatchDescriber.
func (a *Adapter) PCIMatch() vendors.PCIMatch {
	return vendors.PCIMatch{VendorIDs: []string{pciVendorID}, Classes: discovery.DisplayClasses}
}

// Collect implements vendors.Vendor.
func (a *Adapter) Collect(_ context.Context, devices []vendors.Device) ([]vendors.Metric, error) {
	out := make([]vendors.Metric, 0, len(devices)*3)
	for _, d := range devices {
		l := map[string]string{"device": fmt.Sprintf("%d", d.Index), "uuid": d.UUID, "model": d.Model}
		out = append(out, vendors.Metric{Name: "accelerator_memory_total_bytes", Value: float64(d.MemoryMiB) * 1024 * 1024, Labels: l})
		if d.Usage == nil {
			continue
		}
		out = append(out,
			vendors.Metric{Name: "accelerator_memory_used_bytes", Value: float64(d.Usage.MemoryUsedMiB) * 1024 * 1024, Labels: l},
			vendors.Metric{Name: "accelerator_utilization_percent", Value: float64(d.Usage.UtilizationPct), Labels: l},
			vendors.Metric{Name: "accelerator_temperature_celsius", Value: float64(d.Usage.TemperatureC), Labels: l},
		)
	}
	return out, nil
}

func readProduct(cardDir string) string {
	// Not every driver exposes product_name; fall back to the PCI device id so
	// that the model is at least stable and greppable.
	if v, err := discovery.ReadFileTrim(filepath.Join(cardDir, "product_name")); err == nil && v != "" {
		return v
	}
	if v, err := discovery.ReadFileTrim(filepath.Join(cardDir, "device")); err == nil {
		return "gfx-" + discovery.NormalizeHex(v)
	}
	return "unknown"
}

func readMemMiB(path string) int {
	v, err := discovery.ReadFileTrim(path)
	if err != nil {
		return 0
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return 0
	}
	return int(n / (1024 * 1024))
}

func readTempC(cardDir string) int {
	matches, _ := filepath.Glob(filepath.Join(cardDir, "hwmon", "hwmon*", "temp1_input"))
	for _, m := range matches {
		if v, err := discovery.ReadFileTrim(m); err == nil {
			if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
				return n / 1000
			}
		}
	}
	return 0
}
