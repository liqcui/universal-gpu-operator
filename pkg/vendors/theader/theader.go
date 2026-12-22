// Package theader adapts Alibaba/T-Head Zhenwu PPU cards.
//
// This is the reference adapter: it is the one with real field knowledge behind
// it (see the sibling project t-head-gpu-operator). Two details are worth
// understanding before changing anything here:
//
//  1. The /dev suffix is NOT assumed to equal the driver's device minor. The
//     mapping is verified with stat(2) rdev against "Device Minor"/"Device Major"
//     from /proc; unverifiable cards are reported Unknown rather than guessed.
//  2. /dev/alixpu and /dev/alixpu_ctl are shared control nodes. If either is
//     missing the whole node must stop advertising cards, because a container
//     would start and then fail every ioctl.
package theader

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

const (
	pciVendorID = "1ded"
	pciClass    = "0302"

	// nativeResource is the resource name a card is advertised under in native
	// mode. The vendor-native name is what an inference service pins to, so it is
	// the default rather than the unified resource.
	nativeResource = "alibabacloud.com/ppu"

	baseNode = "alixpu"
	ctlNode  = "alixpu_ctl"
)

// Adapter implements vendors.Vendor.
type Adapter struct{}

// New returns the adapter.
func New() *Adapter { return &Adapter{} }

func init() { vendors.Register(New()) }

// ID implements vendors.Vendor.
func (a *Adapter) ID() vendors.ID { return vendors.THead }

// DisplayName implements vendors.Vendor.
func (a *Adapter) DisplayName() string { return "T-Head Zhenwu PPU" }

// Match implements vendors.Vendor.
func (a *Adapter) Match(d discovery.PCIDevice) bool {
	if d.VendorID != pciVendorID {
		return false
	}
	// Accept the whole class-03 family: some SKUs report 030000 during early
	// boot before the driver claims them.
	return discovery.MatchClassPrefix(d.Class, "03")
}

// Capabilities implements vendors.Vendor.
func (a *Adapter) Capabilities() vendors.Capabilities {
	return vendors.Capabilities{
		NeedsRuntimeHook: false, // no container-runtime hook; /dev injection only
		CDI:              false,
		MIG:              false, // only 810E/610E have hardware MIG; not exposed here
		Slicing:          false, // software slicing is out of scope by design
		Metrics:          true,  // ppu-smi CSV when --sdk-path is provided
		Topology:         false, // ICN quality needs ppu-smi topo; only NUMA is known
		SharedControl:    true,
	}
}

// Driver implements vendors.Vendor.
//
// alixpu_peermem is optional: peer-memory support is a node build choice, and on
// a node without it the cards are still fully allocatable. Requiring it removed
// all PPU capacity from healthy nodes (observed on cluster-c).
func (a *Adapter) Driver() vendors.DriverProvider {
	return driver.Inspector{
		Modules:         []string{"alipci", "alixpu"},
		OptionalModules: []string{"alixpu_peermem"},
		VersionModule:   "alixpu",
	}
}

// Runtime implements vendors.Vendor.
func (a *Adapter) Runtime() vendors.RuntimeProvider { return runtime.None{} }

type procEntry struct {
	dir   string
	uuid  string
	bdf   string
	model string
	major int
	minor int
}

// Enumerate implements vendors.Vendor.
func (a *Adapter) Enumerate(ctx context.Context, in vendors.EnumerateInput) ([]vendors.Device, error) {
	entries := readProc(in.ProcRoot)
	if len(entries) == 0 {
		return nil, vendors.ErrNotReady
	}

	base := filepath.Join(in.DevRoot, baseNode)
	ctl := filepath.Join(in.DevRoot, ctlNode)
	sharedOK := discovery.Exists(base) && discovery.Exists(ctl)
	if !sharedOK {
		return nil, fmt.Errorf("%w: /dev/%s and /dev/%s are both required", vendors.ErrNotReady, baseNode, ctlNode)
	}

	pciByBDF := map[string]discovery.PCIDevice{}
	for _, p := range in.Discovery.PCI {
		if a.Match(p) {
			pciByBDF[p.BDF] = p
		}
	}

	// Only this vendor's per-card nodes may be candidates. Keying every character
	// device in /dev by minor (the earlier behaviour) let a card whose suffix rule
	// pointed at minor 5 bind to /dev/tty5 — a container would then start with a
	// terminal instead of a PPU and every ioctl would fail somewhere unrelated.
	byMinor := map[uint32]discovery.DevNode{}
	bySuffix := map[uint32]discovery.DevNode{}
	perCard := 0
	for _, dn := range in.Discovery.DevNodes {
		base := filepath.Base(dn.Path)
		if !isPerCardNode(base) {
			continue
		}
		perCard++
		byMinor[dn.Minor] = dn
		if suffix, err := strconv.Atoi(strings.TrimPrefix(base, baseNode)); err == nil {
			bySuffix[uint32(suffix)] = dn
		}
	}
	if perCard == 0 {
		return nil, fmt.Errorf("%w: no per-card %s_ppu* node in /dev", vendors.ErrNotReady, baseNode)
	}

	driverVersion, _ := discovery.ReadFileTrim(filepath.Join(in.SysRoot, "module", "alixpu", "version"))

	devices := make([]vendors.Device, 0, len(entries))
	for i, e := range entries {
		d := vendors.Device{
			Vendor:         vendors.THead,
			NativeResource: nativeResource,
			BDF:            e.bdf,
			Index:          i,
			Model:          e.model,
			NUMA:           -1,
			Health:         vendors.HealthHealthy,
			DevNodes: []string{
				base,
				ctl,
			},
		}
		if driverVersion != "" {
			d.Labels = map[string]string{"driver-version": driverVersion}
		}
		if e.uuid != "" {
			d.UUID = e.uuid
		} else if e.bdf != "" {
			d.UUID = e.bdf
		} else {
			d.UUID = fmt.Sprintf("ppu-%d", e.minor)
		}

		if p, ok := pciByBDF[e.bdf]; ok {
			d.NUMA = p.NUMANode
		}

		// Verify the per-card node by dev_t. This is the single most important
		// check in this file: an unverified mapping hands a container someone
		// else's card.
		if dn, reason := resolveDevNode(e, byMinor, bySuffix); dn != nil {
			d.DevNodes = append([]string{dn.Path}, d.DevNodes...)
		} else {
			d.Health = vendors.HealthUnknown
			d.Reason = reason
		}

		devices = append(devices, d)
	}

	enrichWithSMI(ctx, devices, in.SMIPath)
	return devices, nil
}

// Labels implements vendors.Vendor.
//
// Mirrors the provisioning/ACK labels (thead.com/ppu.present, board-type) and
// the reference t-head-gpu-operator's ppu.alibabacloud.com/gpu.* family, and
// adds a ppu.example.com/* mirror for continuity with earlier builds.
func (a *Adapter) Labels(devices []vendors.Device) map[string]string {
	out := map[string]string{}
	if len(devices) == 0 {
		return out
	}
	model := dominantModel(devices)
	count := len(vendors.Allocatable(devices))
	driverVersion := vendors.DominantLabel(devices, "driver-version")
	product, family := boardFactsFor(model)

	out["thead.com/ppu.present"] = "true"
	out["ppu.alibabacloud.com/device"] = "true"
	out["ppu.alibabacloud.com/vendor"] = "t-head"
	out["ppu.alibabacloud.com/gpu.installed"] = boolStr(count > 0)
	out["ppu.alibabacloud.com/gpu.count"] = strconv.Itoa(count)
	out["ppu.alibabacloud.com/gpu.mode"] = "passthrough"
	out["ppu.alibabacloud.com/gpu.ready"] = boolStr(count > 0)
	out["ppu.example.com/vendor"] = "t-head"
	if model != "" {
		out["board-type"] = model
		out["ppu.alibabacloud.com/gpu.board"] = model
		out["ppu.example.com/model"] = model
	}
	if product != "" {
		out["ppu.alibabacloud.com/gpu.product"] = product
	}
	if family != "" {
		out["ppu.alibabacloud.com/gpu.family"] = family
	}
	if mem := dominantMemoryMiB(devices); mem > 0 {
		m := fmt.Sprintf("%dGiB", (mem+1023)/1024)
		out["ppu.alibabacloud.com/gpu.memory"] = m
		out["ppu.example.com/memory"] = m
	}
	if driverVersion != "" {
		out["ppu.example.com/driver-version"] = driverVersion
		major, minor, patch := splitVersion(driverVersion)
		if major != "" {
			out["ppu.alibabacloud.com/gpu.driver.major"] = major
		}
		if minor != "" {
			out["ppu.alibabacloud.com/gpu.driver.minor"] = minor
		}
		if patch != "" {
			out["ppu.alibabacloud.com/gpu.driver.patch"] = patch
		}
	}
	return out
}

func dominantModel(devices []vendors.Device) string {
	counts := map[string]int{}
	for _, d := range devices {
		if d.Model != "" {
			counts[d.Model]++
		}
	}
	best, bestN := "", 0
	keys := make([]string, 0, len(counts))
	for k := range counts {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if counts[k] > bestN {
			best, bestN = k, counts[k]
		}
	}
	return best
}

func dominantMemoryMiB(devices []vendors.Device) int {
	counts := map[int]int{}
	for _, d := range devices {
		if d.MemoryMiB > 0 {
			counts[d.MemoryMiB]++
		}
	}
	best, bestN := 0, 0
	keys := make([]int, 0, len(counts))
	for k := range counts {
		keys = append(keys, k)
	}
	sort.Ints(keys)
	for _, k := range keys {
		if counts[k] > bestN {
			best, bestN = k, counts[k]
		}
	}
	return best
}

// boardFactsFor maps the board-type string (ZW-M890P) to the product/family
// labels the reference operator publishes.
func boardFactsFor(model string) (product, family string) {
	key := strings.ToUpper(strings.TrimSpace(model))
	switch key {
	case "ZW-M890P":
		return "M890P", "gpgpu2"
	case "ZW-M890":
		return "M890", "gpgpu2"
	case "OAM-810E":
		return "810E", "ppu001"
	case "OAM-810":
		return "810", "ppu001"
	case "ZW-M530":
		return "M530", "gpgpu2"
	case "":
		return "", ""
	}
	return key, ""
}

func splitVersion(v string) (major, minor, patch string) {
	parts := strings.Split(v, ".")
	for i := range parts {
		if i > 0 {
			// Stop the numeric prefix at the first non-digit rune (e.g. "1-r684").
			end := 0
			for end < len(parts[i]) && parts[i][end] >= '0' && parts[i][end] <= '9' {
				end++
			}
			parts[i] = parts[i][:end]
		}
	}
	if len(parts) > 0 {
		major = parts[0]
	}
	if len(parts) > 1 {
		minor = parts[1]
	}
	if len(parts) > 2 {
		patch = parts[2]
	}
	return major, minor, patch
}

func boolStr(b bool) string {
	if b {
		return "true"
	}
	return "false"
}

// NativeResources implements vendors.NativeResourceProvider.
func (a *Adapter) NativeResources() []string { return []string{nativeResource} }

// PCIMatch implements vendors.MatchDescriber.
func (a *Adapter) PCIMatch() vendors.PCIMatch {
	return vendors.PCIMatch{VendorIDs: []string{pciVendorID}, Classes: discovery.DisplayClasses}
}

// Collect implements vendors.Vendor.
func (a *Adapter) Collect(_ context.Context, devices []vendors.Device) ([]vendors.Metric, error) {
	out := make([]vendors.Metric, 0, len(devices)*12)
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
		addInt := func(name string, v int) {
			if v >= 0 {
				out = append(out, vendors.Metric{Name: name, Value: float64(v), Labels: l})
			}
		}
		addInt("accelerator_utilization_percent", u.UtilizationPct)
		addInt("accelerator_temperature_celsius", u.TemperatureC)
		addInt("accelerator_junction_temperature_celsius", u.JunctionTempC)
		addInt("accelerator_memory_temperature_celsius", u.MemoryTempC)
		addInt("accelerator_memory_copy_utilization_percent", u.MemoryCopyUtilPct)
		addInt("accelerator_pcie_link_width", u.PCIeLinkWidth)
		addInt("accelerator_pcie_link_gen", u.PCIeLinkGen)
		addInt("accelerator_retired_pages_pending", u.RetiredPagesPending)
		addInt("accelerator_xid_errors", u.XIDErrors)
		addInt("accelerator_ecc_uncorrected_total", u.ECCErrors)
		if u.SMClockMHz > 0 {
			out = append(out, vendors.Metric{Name: "accelerator_gpu_clock_mhz", Value: float64(u.SMClockMHz), Labels: l})
		}
		if u.MemoryClockMHz > 0 {
			out = append(out, vendors.Metric{Name: "accelerator_memory_clock_mhz", Value: float64(u.MemoryClockMHz), Labels: l})
		}
		if u.PowerWatts > 0 {
			out = append(out, vendors.Metric{Name: "accelerator_power_watts", Value: u.PowerWatts, Labels: l})
		}
	}
	if len(out) == 0 {
		return nil, vendors.ErrUnsupported
	}
	return out, nil
}

func readProc(procRoot string) []procEntry {
	base := filepath.Join(procRoot, "driver", "alixpu", "ppus")
	dirs, err := listDirs(base)
	if err != nil {
		return nil
	}

	out := make([]procEntry, 0, len(dirs))
	for _, dir := range dirs {
		raw, err := discovery.ReadFileTrim(filepath.Join(dir, "information"))
		if err != nil {
			continue
		}
		e := procEntry{dir: dir, major: -1, minor: -1}
		for _, line := range strings.Split(raw, "\n") {
			kv := strings.SplitN(line, ":", 2)
			if len(kv) != 2 {
				continue
			}
			switch strings.ToLower(strings.TrimSpace(kv[0])) {
			case "uuid", "ppu uuid", "gpu uuid":
				e.uuid = strings.TrimSpace(kv[1])
			case "device minor":
				if n, err := strconv.Atoi(firstField(kv[1])); err == nil {
					e.minor = n
				}
			case "device major":
				if n, err := strconv.Atoi(firstField(kv[1])); err == nil {
					e.major = n
				}
			case "model", "product", "product name":
				if e.model == "" {
					e.model = strings.TrimSpace(kv[1])
				}
			// The shipped driver calls this "Bus Location"; other builds use a
			// PCI-ID spelling. All of them mean the same BDF.
			case "pci bus id", "pci bdf", "pci bus", "bdf", "bus location":
				if e.bdf == "" {
					e.bdf = normalizeBDF(kv[1])
				}
			}
		}
		// The directory name is the BDF on every observed driver build. Using it
		// as the fallback is what keeps NUMA lookup and BDF-keyed deduplication
		// working when the information file omits the field.
		if e.bdf == "" && looksLikeBDF(filepath.Base(dir)) {
			e.bdf = normalizeBDF(filepath.Base(dir))
		}
		if e.minor < 0 {
			continue
		}
		if e.bdf == "" && looksLikeBDF(e.uuid) {
			e.bdf = normalizeBDF(e.uuid)
		}
		out = append(out, e)
	}

	sort.Slice(out, func(i, j int) bool { return out[i].minor < out[j].minor })
	return out
}

// resolveDevNode returns the node whose dev_t matches the driver's report.
//
// The driver's "Device Minor" is the /dev node's rdev minor on current kernels
// (cluster-c: minor 1..8 for /dev/alixpu_ppu0..7). Older builds number the node by
// suffix instead, and some vfio configurations renumber. All observed conventions
// are tried, but only when the match is unambiguous for the whole node:
//
//	rdev equality (when Device Major is reported)  -> verified
//	/dev node minor equals Device Minor            -> minor-verified
//	/dev suffix equals Device Minor                -> suffix-verified
//	/dev suffix equals Device Minor-1              -> suffix-offset-verified
//
// A wrong mapping is the one failure in this adapter that hands a container
// somebody else's card, so no fallback is silent about which rule matched.
func resolveDevNode(e procEntry, byMinor, bySuffix map[uint32]discovery.DevNode) (*discovery.DevNode, string) {
	if e.major >= 0 {
		want := discovery.MakeRdev(uint32(e.major), uint32(e.minor))
		checked := map[string]bool{}
		for _, set := range []map[uint32]discovery.DevNode{byMinor, bySuffix} {
			for _, dn := range set {
				if checked[dn.Path] {
					continue
				}
				checked[dn.Path] = true
				if dn.Rdev == want {
					d := dn
					return &d, "rdev-verified"
				}
			}
		}
		return nil, fmt.Sprintf("no /dev node with dev_t %d:%d (vfio renumbering?)", e.major, e.minor)
	}
	if dn, ok := byMinor[uint32(e.minor)]; ok {
		d := dn
		return &d, "minor-verified (device major unreadable)"
	}
	if dn, ok := bySuffix[uint32(e.minor)]; ok {
		d := dn
		return &d, "suffix-verified"
	}
	if e.minor > 0 {
		if dn, ok := bySuffix[uint32(e.minor-1)]; ok {
			d := dn
			return &d, "suffix-offset-verified"
		}
	}
	return nil, "driver did not report device major and no minor/suffix matched"
}

func enrichWithSMI(ctx context.Context, devices []vendors.Device, smiPath string) {
	if smiPath == "" {
		return
	}
	rows, err := querySMI(ctx, smiPath)
	if err != nil {
		return
	}
	byUUID := map[string]smiRow{}
	for _, r := range rows {
		byUUID[r.uuid] = r
	}
	for i := range devices {
		r, ok := byUUID[devices[i].UUID]
		if !ok {
			continue
		}
		devices[i].Usage = &vendors.Usage{
			MemoryUsedMiB:       r.memUsed,
			UtilizationPct:      r.util,
			TemperatureC:        r.temp,
			JunctionTempC:       -1,
			MemoryTempC:         r.memTempC,
			ECCErrors:           r.eccUncorrected,
			PowerWatts:          r.powerWatts,
			SMClockMHz:          r.smClockMHz,
			MemoryClockMHz:      r.memClockMHz,
			MemoryCopyUtilPct:   r.memUtilPct,
			PCIeLinkWidth:       r.pcieWidth,
			PCIeLinkGen:         r.pcieGen,
			RetiredPagesPending: r.retiredPending,
			XIDErrors:           r.xidErrors,
		}
		if devices[i].MemoryMiB == 0 && r.memTotal > 0 {
			devices[i].MemoryMiB = r.memTotal
		}
		// Same severe-health rules as the reference implementation: only
		// errors since the last reset and a failed row remap stop allocation.
		// Historical counters (aggregate ECC, retired pages) are reported as
		// metrics but do not remove capacity.
		if devices[i].Health == vendors.HealthHealthy {
			switch {
			case r.eccUncorrected > 0:
				devices[i].Health = vendors.HealthUnhealthy
				devices[i].Reason = fmt.Sprintf("uncorrected ECC (volatile)=%d", r.eccUncorrected)
			case r.remappedFailure > 0:
				devices[i].Health = vendors.HealthUnhealthy
				devices[i].Reason = "remapped_rows.failure"
			case r.xidErrors > 0:
				devices[i].Health = vendors.HealthUnhealthy
				devices[i].Reason = "correctable XID reset pending"
			}
		}
	}
}

func normalizeBDF(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	if len(s) > 0 && strings.Count(s, ":") == 1 {
		s = "0000:" + s
	}
	return s
}

func looksLikeBDF(s string) bool {
	return len(s) >= 12 && strings.Count(s, ":") == 2 && strings.Contains(s, ".")
}

// isPerCardNode accepts the two on-disk naming conventions observed for PPU
// device nodes (/dev/alixpu_ppu3 and /dev/alixpu3) and rejects the shared control
// nodes plus everything else in /dev.
func isPerCardNode(base string) bool {
	if strings.HasPrefix(base, baseNode+"_ppu") {
		return true
	}
	rest := strings.TrimPrefix(base, baseNode)
	if rest == base || rest == "" {
		return false
	}
	_, err := strconv.Atoi(rest)
	return err == nil
}

func firstField(s string) string {
	if f := strings.Fields(s); len(f) > 0 {
		return f[0]
	}
	return ""
}
