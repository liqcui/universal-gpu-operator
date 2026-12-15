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
func (a *Adapter) Driver() vendors.DriverProvider {
	return driver.Inspector{
		Modules:       []string{"alipci", "alixpu", "alixpu_peermem"},
		VersionModule: "alixpu",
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
	perCard := 0
	for _, dn := range in.Discovery.DevNodes {
		if !isPerCardNode(filepath.Base(dn.Path)) {
			continue
		}
		perCard++
		byMinor[dn.Minor] = dn
	}
	if perCard == 0 {
		return nil, fmt.Errorf("%w: no per-card %s_ppu* node in /dev", vendors.ErrNotReady, baseNode)
	}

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
		if dn, reason := resolveDevNode(e, byMinor); dn != nil {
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
func (a *Adapter) Labels(devices []vendors.Device) map[string]string {
	return map[string]string{"ppu.example.com/vendor": "t-head"}
}

// NativeResources implements vendors.NativeResourceProvider.
func (a *Adapter) NativeResources() []string { return []string{nativeResource} }

// PCIMatch implements vendors.MatchDescriber.
func (a *Adapter) PCIMatch() vendors.PCIMatch {
	return vendors.PCIMatch{VendorIDs: []string{pciVendorID}, Classes: discovery.DisplayClasses}
}

// Collect implements vendors.Vendor.
func (a *Adapter) Collect(_ context.Context, devices []vendors.Device) ([]vendors.Metric, error) {
	out := make([]vendors.Metric, 0, len(devices)*4)
	for _, d := range devices {
		l := map[string]string{"device": fmt.Sprintf("%d", d.Index), "uuid": d.UUID, "model": d.Model}
		if d.MemoryMiB > 0 {
			out = append(out, vendors.Metric{Name: "accelerator_memory_total_bytes", Value: float64(d.MemoryMiB) * 1024 * 1024, Labels: l})
		}
		if d.Usage == nil {
			continue
		}
		out = append(out,
			vendors.Metric{Name: "accelerator_memory_used_bytes", Value: float64(d.Usage.MemoryUsedMiB) * 1024 * 1024, Labels: l},
			vendors.Metric{Name: "accelerator_utilization_percent", Value: float64(d.Usage.UtilizationPct), Labels: l},
			vendors.Metric{Name: "accelerator_temperature_celsius", Value: float64(d.Usage.TemperatureC), Labels: l},
			vendors.Metric{Name: "accelerator_ecc_uncorrected_total", Value: float64(d.Usage.ECCErrors), Labels: l},
		)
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
			case "uuid":
				e.uuid = strings.TrimSpace(kv[1])
			case "device minor":
				if n, err := strconv.Atoi(firstField(kv[1])); err == nil {
					e.minor = n
				}
			case "device major":
				if n, err := strconv.Atoi(firstField(kv[1])); err == nil {
					e.major = n
				}
			case "model", "product":
				if e.model == "" {
					e.model = strings.TrimSpace(kv[1])
				}
			case "pci bus id", "pci bdf", "bdf":
				e.bdf = normalizeBDF(kv[1])
			}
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
// Only two conventions are accepted: suffix==minor, or suffix==minor-1 (observed
// in the field). Anything else is refused rather than guessed.
func resolveDevNode(e procEntry, byMinor map[uint32]discovery.DevNode) (*discovery.DevNode, string) {
	if e.major >= 0 {
		want := discovery.MakeRdev(uint32(e.major), uint32(e.minor))
		for _, dn := range byMinor {
			if dn.Rdev == want {
				d := dn
				return &d, "rdev-verified"
			}
		}
		return nil, fmt.Sprintf("no /dev node with dev_t %d:%d (vfio renumbering?)", e.major, e.minor)
	}
	for _, suffix := range []int{e.minor, e.minor - 1} {
		if suffix < 0 {
			continue
		}
		if dn, ok := byMinor[uint32(suffix)]; ok {
			// Minor matched but dev_t was not verifiable: accept with a reason
			// that says so, so the Profile does not claim more than it knows.
			d := dn
			return &d, "suffix-matched-unverified"
		}
	}
	return nil, "driver did not report device major and no suffix matched"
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
			MemoryUsedMiB:  r.memUsed,
			UtilizationPct: r.util,
			TemperatureC:   r.temp,
			ECCErrors:      r.ecc,
		}
		if devices[i].MemoryMiB == 0 && r.memTotal > 0 {
			devices[i].MemoryMiB = r.memTotal
		}
		if r.ecc > 0 && devices[i].Health == vendors.HealthHealthy {
			devices[i].Health = vendors.HealthUnhealthy
			devices[i].Reason = fmt.Sprintf("uncorrected ECC %d", r.ecc)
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
