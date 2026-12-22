// Package amd adapts AMD GPUs driven by amdgpu (Instinct and Radeon Pro alike).
//
// Three hard-won hardware facts shape this adapter:
//
//   - The mapping from a PCI function to its DRM nodes is read from sysfs, never
//     guessed from enumeration order. An ASPEED BMC (vendor 1a03) owns card0 on a
//     real node, so "index i -> card i" reads the BMC as card 0 and shifts every
//     GPU by one.
//   - Product names come from libdrm's amdgpu.ids (the same table the official
//     node-labeller uses), falling back to gfx-<device-id>.
//   - amdgpu returns EBUSY on hwmon/gpu_busy_percent while runtime-suspended.
//     Opening the card's render node wakes the device for the duration of the
//     read, which is how temperature, clocks, power and utilisation become
//     readable without calling ROCm SMI.
package amd

import (
	"bufio"
	"context"
	_ "embed"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/liqcui/universal-gpu-operator/pkg/discovery"
	"github.com/liqcui/universal-gpu-operator/pkg/driver"
	"github.com/liqcui/universal-gpu-operator/pkg/runtime"
	"github.com/liqcui/universal-gpu-operator/pkg/vendors"
)

// amdgpu.ids is libdrm's PCI-ID -> marketing-name table (MIT), copied from the
// official ROCm device-plugin image. A node's /usr/share/libdrm copy can be
// older than the GPU (cluster-c's lacked 744B -> W7900D), so the embedded table
// is the baseline and the host file only overrides when it has newer entries.
//
//go:embed amdgpu.ids
var embeddedAMDGPUIds string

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
func (a *Adapter) DisplayName() string { return "AMD GPU (amdgpu)" }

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
		Metrics:          true, // sysfs: vram, busy, hwmon temps/power/clocks
		Topology:         true, // NUMA + PCIe locality from sysfs
		SharedControl:    true, // /dev/kfd and /dev/dri are shared
	}
}

// Driver implements vendors.Vendor.
//
// amdkfd is optional: kernels that ship KFD built in have /dev/kfd but no
// /sys/module/amdkfd, and requiring the module marked every such node NotReady.
// The presence of /dev/kfd is checked in Enumerate, where it is a hard failure.
func (a *Adapter) Driver() vendors.DriverProvider {
	return driver.Inspector{
		Modules:         []string{"amdgpu"},
		OptionalModules: []string{"amdkfd"},
		VersionModule:   "amdgpu",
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

	ids := loadAMDGPUIds(in.SysRoot)
	kfdNodes := loadKFDNodes(in.SysRoot)
	driverVersion, _ := discovery.ReadFileTrim(filepath.Join(in.SysRoot, "module", "amdgpu", "version"))

	devices := make([]vendors.Device, 0, len(matched))
	for i, p := range matched {
		devices = append(devices, a.enumerateOne(in, p, i, kfd, ids, kfdNodes, driverVersion))
	}
	return devices, nil
}

// kfdNode is the subset of /sys/class/kfd/kfd/topology/nodes/<n>/properties we
// need to publish the same SKU facts as the official node-labeller: CU count,
// SIMD count and compute family. Matching is by DRM render minor, which is
// unique per GPU and already resolved from the PCI function's DRM child.
type kfdNode struct {
	renderMinor int
	simdCount   int
	simdPerCU   int
	gfxTarget   int
	deviceID    int
}

func loadKFDNodes(sysRoot string) map[int]kfdNode {
	paths, _ := filepath.Glob(filepath.Join(sysRoot, "class", "kfd", "kfd", "topology", "nodes", "*", "properties"))
	out := make(map[int]kfdNode, len(paths))
	for _, path := range paths {
		raw, err := discovery.ReadFileTrim(path)
		if err != nil {
			continue
		}
		vals := map[string]int{}
		for _, line := range strings.Split(raw, "\n") {
			f := strings.Fields(line)
			if len(f) != 2 {
				continue
			}
			if n, err := strconv.Atoi(f[1]); err == nil {
				vals[f[0]] = n
			}
		}
		if vals["vendor_id"] != 0x1002 {
			continue
		}
		n := kfdNode{
			renderMinor: vals["drm_render_minor"],
			simdCount:   vals["simd_count"],
			simdPerCU:   vals["simd_per_cu"],
			gfxTarget:   vals["gfx_target_version"],
			deviceID:    vals["device_id"],
		}
		if n.renderMinor > 0 {
			out[n.renderMinor] = n
		}
	}
	return out
}

// gfxFamily renders the official family spelling (GC_11_0_0) from the KFD
// gfx_target_version (110000 -> major 11, minor 0, stepping 0).
func gfxFamily(target int) string {
	if target <= 0 {
		return ""
	}
	return fmt.Sprintf("GC_%d_%d_%d", target/10000, (target/100)%100, target%100)
}

func parseRenderMinor(render string) int {
	if !strings.HasPrefix(render, "renderD") {
		return 0
	}
	n, err := strconv.Atoi(strings.TrimPrefix(render, "renderD"))
	if err != nil {
		return 0
	}
	return n
}

func (a *Adapter) enumerateOne(in vendors.EnumerateInput, p discovery.PCIDevice, index int, kfd string, ids map[string]string, kfdNodes map[int]kfdNode, driverVersion string) vendors.Device {
	pciDir := filepath.Join(in.SysRoot, "bus", "pci", "devices", p.BDF)

	// The only reliable card -> node mapping. renderD128+index breaks as soon as
	// a BMC or another driver owns a lower card number.
	_, render, drmErr := discovery.DRMNodeNames(in.SysRoot, p.BDF)

	d := vendors.Device{
		Vendor:         vendors.AMD,
		NativeResource: nativeResource,
		BDF:            p.BDF,
		UUID:           readUUID(pciDir, p.BDF),
		Index:          index,
		NUMA:           p.NUMANode,
		Health:         vendors.HealthHealthy,
		DevNodes:       []string{kfd},
		Capabilities:   a.Capabilities(),
	}

	if drmErr != nil || render == "" {
		d.Health = vendors.HealthUnknown
		d.Reason = "no DRM render node (is this card bound to amdgpu?)"
	} else {
		renderPath := filepath.Join(in.DevRoot, "dri", render)
		d.DevNodes = append(d.DevNodes, renderPath)
		// Wake the card for the telemetry read. amdgpu runtime-suspends an idle
		// GPU and returns EBUSY for hwmon/gpu_busy_percent until something opens
		// its render node. Failure to open (device cgroup, no permission) is not
		// fatal: the readable subset (VRAM counters) is still reported below.
		if f, err := os.OpenFile(renderPath, os.O_RDWR, 0); err == nil {
			defer f.Close()
		}
	}

	d.Model = readProduct(pciDir, ids)
	d.MemoryMiB = readMemMiB(filepath.Join(pciDir, "mem_info_vram_total"))
	if du, ok := readUsage(pciDir); ok {
		d.Usage = du
	}

	// Facts for official-compatible node labels (amd.com/gpu.*).
	facts := map[string]string{}
	if id := readDeviceID(pciDir, p.DeviceID); id != "" {
		facts["device-id"] = id
	}
	if d.Model != "" {
		facts["product-name"] = d.Model
	}
	if d.MemoryMiB > 0 {
		facts["vram"] = fmt.Sprintf("%dG", (d.MemoryMiB+1023)/1024)
	}
	if driverVersion != "" {
		facts["driver-version"] = driverVersion
	}
	if k, ok := kfdNodes[parseRenderMinor(render)]; ok {
		if k.simdCount > 0 {
			facts["simd-count"] = strconv.Itoa(k.simdCount)
		}
		if k.simdPerCU > 0 && k.simdCount > 0 {
			facts["cu-count"] = strconv.Itoa(k.simdCount / k.simdPerCU)
		}
		if fam := gfxFamily(k.gfxTarget); fam != "" {
			facts["family"] = fam
		}
	}
	d.Labels = facts

	for _, n := range d.DevNodes {
		if !discovery.Exists(n) {
			d.Health = vendors.HealthUnknown
			d.Reason = "device node absent: " + n
			break
		}
	}
	return d
}

// Labels implements vendors.Vendor.
//
// Emits the same node-label family the official ROCm node-labeller writes
// (amd.com/gpu.* plus the beta.amd.com/gpu.* mirror), derived entirely from
// sysfs + KFD topology + libdrm's amdgpu.ids.
func (a *Adapter) Labels(devices []vendors.Device) map[string]string {
	out := map[string]string{}
	if len(devices) == 0 {
		return out
	}
	out["feature.node.kubernetes.io/amd-gpu"] = "true"
	for _, fact := range []string{"product-name", "device-id", "vram", "driver-version", "family", "cu-count", "simd-count"} {
		v := vendors.DominantLabel(devices, fact)
		if v == "" {
			continue
		}
		out["amd.com/gpu."+fact] = v
		out["beta.amd.com/gpu."+fact] = v
	}
	return out
}

func readDeviceID(pciDir, fallback string) string {
	if v, err := discovery.ReadFileTrim(filepath.Join(pciDir, "device")); err == nil && v != "" {
		return strings.ToLower(discovery.NormalizeHex(v))
	}
	return strings.ToLower(discovery.NormalizeHex(fallback))
}

// NativeResources implements vendors.NativeResourceProvider.
func (a *Adapter) NativeResources() []string { return []string{nativeResource} }

// PCIMatch implements vendors.MatchDescriber.
func (a *Adapter) PCIMatch() vendors.PCIMatch {
	return vendors.PCIMatch{VendorIDs: []string{pciVendorID}, Classes: discovery.DisplayClasses}
}

// Collect implements vendors.Vendor.
func (a *Adapter) Collect(_ context.Context, devices []vendors.Device) ([]vendors.Metric, error) {
	out := make([]vendors.Metric, 0, len(devices)*8)
	for _, d := range devices {
		l := map[string]string{"device": fmt.Sprintf("%d", d.Index), "uuid": d.UUID, "model": d.Model}
		if d.MemoryMiB > 0 {
			out = append(out, vendors.Metric{Name: "accelerator_memory_total_bytes", Value: float64(d.MemoryMiB) * 1024 * 1024, Labels: l})
		}
		if d.Usage == nil {
			continue
		}
		u := d.Usage
		out = append(out, vendors.Metric{Name: "accelerator_memory_used_bytes", Value: float64(u.MemoryUsedMiB) * 1024 * 1024, Labels: l})
		// -1 means the file returned EBUSY (runtime-suspended card), not zero.
		if u.UtilizationPct >= 0 {
			out = append(out, vendors.Metric{Name: "accelerator_utilization_percent", Value: float64(u.UtilizationPct), Labels: l})
		}
		if u.TemperatureC >= 0 {
			out = append(out, vendors.Metric{Name: "accelerator_temperature_celsius", Value: float64(u.TemperatureC), Labels: l})
		}
		if u.JunctionTempC >= 0 {
			out = append(out, vendors.Metric{Name: "accelerator_junction_temperature_celsius", Value: float64(u.JunctionTempC), Labels: l})
		}
		if u.MemoryTempC >= 0 {
			out = append(out, vendors.Metric{Name: "accelerator_memory_temperature_celsius", Value: float64(u.MemoryTempC), Labels: l})
		}
		if u.PowerWatts >= 0 {
			out = append(out, vendors.Metric{Name: "accelerator_power_watts", Value: u.PowerWatts, Labels: l})
		}
		if u.SMClockMHz > 0 {
			out = append(out, vendors.Metric{Name: "accelerator_gpu_clock_mhz", Value: float64(u.SMClockMHz), Labels: l})
		}
		if u.MemoryClockMHz > 0 {
			out = append(out, vendors.Metric{Name: "accelerator_memory_clock_mhz", Value: float64(u.MemoryClockMHz), Labels: l})
		}
	}
	if len(out) == 0 {
		return nil, vendors.ErrUnsupported
	}
	return out, nil
}

// readUUID prefers the driver's stable unique_id (present on current amdgpu) and
// falls back to the BDF, which is stable for the life of the node.
func readUUID(pciDir, bdf string) string {
	if v, err := discovery.ReadFileTrim(filepath.Join(pciDir, "unique_id")); err == nil && v != "" {
		return v
	}
	return bdf
}

// loadAMDGPUIds reads libdrm's PCI-ID -> marketing-name table.
//
// The official ROCm node-labeller resolves product-name from the same file
// (/usr/share/libdrm/amdgpu.ids). The agent mounts /usr/share/libdrm read-only;
// with SysRoot=/sys the sibling path is /usr/share/libdrm/amdgpu.ids. Missing
// file is normal and simply falls back to gfx-<device-id>.
func loadAMDGPUIds(sysRoot string) map[string]string {
	ids := map[string]string{}
	parseAMDGPUIds(embeddedAMDGPUIds, ids)

	// Host table (when present) wins: it may be newer than the embedded copy.
	path := filepath.Join(sysRoot, "..", "usr", "share", "libdrm", "amdgpu.ids")
	if f, err := os.Open(path); err == nil {
		defer f.Close()
		var b strings.Builder
		scanner := bufio.NewScanner(f)
		for scanner.Scan() {
			b.WriteString(scanner.Text())
			b.WriteByte('\n')
		}
		parseAMDGPUIds(b.String(), ids)
	}
	return ids
}

func parseAMDGPUIds(text string, ids map[string]string) {
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "//") {
			continue
		}
		parts := strings.Split(line, ",")
		if len(parts) < 3 {
			continue
		}
		id := strings.ToUpper(strings.TrimSpace(parts[0]))
		name := strings.TrimSpace(strings.Join(parts[2:], ","))
		if id != "" && name != "" && id != "DEVICE" {
			ids[id] = name
		}
	}
}

func readProduct(pciDir string, ids map[string]string) string {
	// Not every driver exposes product_name; use libdrm's table next, then the
	// PCI device id so that the model is at least stable and greppable.
	if v, err := discovery.ReadFileTrim(filepath.Join(pciDir, "product_name")); err == nil && v != "" {
		return v
	}
	if v, err := discovery.ReadFileTrim(filepath.Join(pciDir, "device")); err == nil && v != "" {
		id := strings.ToUpper(discovery.NormalizeHex(v))
		if name, ok := ids[id]; ok {
			return name
		}
		return "gfx-" + strings.ToLower(id)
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

// readUsage returns sysfs telemetry only when the memory counter is readable.
//
// An unreadable counter would otherwise be reported as "0 MiB used", which is a
// claim about an idle card — exactly the reading that hides a leaked allocation.
// Every other field defaults to -1 so Collect omits what this cycle could not
// measure (EBUSY, missing hwmon attribute, no permission to wake the device).
func readUsage(pciDir string) (*vendors.Usage, bool) {
	usedPath := filepath.Join(pciDir, "mem_info_vram_used")
	raw, err := discovery.ReadFileTrim(usedPath)
	if err != nil {
		return nil, false
	}
	used, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return nil, false
	}
	u := &vendors.Usage{
		MemoryUsedMiB:       int(used / (1024 * 1024)),
		UtilizationPct:      -1,
		TemperatureC:        -1,
		JunctionTempC:       -1,
		MemoryTempC:         -1,
		ECCErrors:           -1,
		PowerWatts:          -1,
		SMClockMHz:          -1,
		MemoryClockMHz:      -1,
		MemoryCopyUtilPct:   -1,
		PCIeLinkWidth:       -1,
		PCIeLinkGen:         -1,
		RetiredPagesPending: -1,
		XIDErrors:           -1,
	}
	if v, err := discovery.ReadFileTrim(filepath.Join(pciDir, "gpu_busy_percent")); err == nil {
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
			u.UtilizationPct = n
		}
	}
	readHwmon(pciDir, u)

	// amdgpu exposes clocks through hwmon on current kernels, and through the
	// pp_dpm_* tables on older ones. Use the latter only as a fallback.
	if u.SMClockMHz <= 0 {
		if n, ok := readDPMClock(filepath.Join(pciDir, "pp_dpm_sclk")); ok {
			u.SMClockMHz = n
		}
	}
	if u.MemoryClockMHz <= 0 {
		if n, ok := readDPMClock(filepath.Join(pciDir, "pp_dpm_mclk")); ok {
			u.MemoryClockMHz = n
		}
	}
	return u, true
}

// readHwmon fills temperatures, power and clocks from the card's hwmon node.
//
// Labels are authoritative (edge/junction/mem, sclk/mclk); the numeric indices
// are only a fallback for drivers that omit *_label files.
func readHwmon(pciDir string, u *vendors.Usage) {
	dirs, _ := filepath.Glob(filepath.Join(pciDir, "hwmon", "hwmon*"))
	for _, dir := range dirs {
		for _, input := range glob(dir, "temp*_input") {
			base := strings.TrimSuffix(filepath.Base(input), "_input")
			milli, err := readIntFile(input)
			if err != nil {
				continue
			}
			c := int(milli / 1000)
			label, _ := discovery.ReadFileTrim(filepath.Join(dir, base+"_label"))
			switch strings.ToLower(strings.TrimSpace(label)) {
			case "edge":
				u.TemperatureC = c
			case "junction", "hotspot":
				u.JunctionTempC = c
			case "mem", "memory":
				u.MemoryTempC = c
			default:
				switch base {
				case "temp1":
					if u.TemperatureC < 0 {
						u.TemperatureC = c
					}
				case "temp2":
					if u.JunctionTempC < 0 {
						u.JunctionTempC = c
					}
				case "temp3":
					if u.MemoryTempC < 0 {
						u.MemoryTempC = c
					}
				}
			}
		}

		for _, pfile := range []string{"power1_average", "power1_input"} {
			if micro, err := readIntFile(filepath.Join(dir, pfile)); err == nil {
				u.PowerWatts = float64(micro) / 1e6
				break
			}
		}

		for _, input := range glob(dir, "freq*_input") {
			base := strings.TrimSuffix(filepath.Base(input), "_input")
			hz, err := readIntFile(input)
			if err != nil {
				continue
			}
			mhz := int(hz / 1e6)
			label, _ := discovery.ReadFileTrim(filepath.Join(dir, base+"_label"))
			switch strings.ToLower(strings.TrimSpace(label)) {
			case "sclk":
				u.SMClockMHz = mhz
			case "mclk":
				u.MemoryClockMHz = mhz
			default:
				switch base {
				case "freq1":
					u.SMClockMHz = mhz
				case "freq2":
					u.MemoryClockMHz = mhz
				}
			}
		}
	}
}

func glob(dir, pattern string) []string {
	m, _ := filepath.Glob(filepath.Join(dir, pattern))
	return m
}

func readIntFile(path string) (int64, error) {
	v, err := discovery.ReadFileTrim(path)
	if err != nil {
		return 0, err
	}
	return strconv.ParseInt(strings.TrimSpace(v), 10, 64)
}

// readDPMClock parses pp_dpm_sclk/mclk. The active level is marked with '*':
//
//	S: 223Mhz *
//	1: 500Mhz
func readDPMClock(path string) (int, bool) {
	raw, err := discovery.ReadFileTrim(path)
	if err != nil {
		return 0, false
	}
	for _, line := range strings.Split(raw, "\n") {
		if !strings.Contains(line, "*") {
			continue
		}
		fields := strings.Fields(line)
		for _, f := range fields {
			lower := strings.ToLower(f)
			if !strings.HasSuffix(lower, "mhz") {
				continue
			}
			n, err := strconv.Atoi(strings.TrimSuffix(lower, "mhz"))
			if err == nil {
				return n, true
			}
		}
	}
	return 0, false
}
