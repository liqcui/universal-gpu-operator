// Package discovery exposes raw hardware facts: PCI functions, device nodes and
// loaded kernel modules. It contains no vendor semantics at all — deciding which
// PCI ID belongs to which vendor is the job of pkg/vendor.
//
// Keeping it vendor-free is what lets the same scanner feed the adapters, the
// validator, and a future offline `accelerator-doctor` CLI.
package discovery

import (
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Options points the scanner at (possibly fake) filesystem roots.
type Options struct {
	ProcRoot string
	SysRoot  string
	DevRoot  string
}

// DefaultOptions returns the production roots.
func DefaultOptions() Options {
	return Options{ProcRoot: "/proc", SysRoot: "/sys", DevRoot: "/dev"}
}

// PCIDevice is one PCI function as reported by sysfs. VendorID is normalised to
// lowercase hex without the "0x" prefix so that "0x10DE", "10de" and "10DE"
// compare equal.
type PCIDevice struct {
	BDF      string
	VendorID string
	DeviceID string
	Class    string
	Driver   string
	NUMANode int
}

// DevNode is one character device with its verified device numbers.
type DevNode struct {
	Path  string
	Major uint32
	Minor uint32
	Rdev  uint64
}

// Module is one kernel module and its version attribute (may be empty).
type Module struct {
	Name    string
	Version string
	Loaded  bool
}

// Snapshot is an immutable view of the node's raw hardware state.
//
// One snapshot per reconciliation cycle, shared by every consumer. Five
// independent scans drift apart the moment a card is hot-plugged.
type Snapshot struct {
	PCI       []PCIDevice
	DevNodes  []DevNode
	Modules   map[string]Module
	ScannedAt time.Time
	Warnings  []string
}

// HasModule reports whether a module is loaded.
func (s *Snapshot) HasModule(name string) bool {
	m, ok := s.Modules[name]
	return ok && m.Loaded
}

// ModuleVersion returns the version of a module, "" when absent.
func (s *Snapshot) ModuleVersion(name string) string {
	if m, ok := s.Modules[name]; ok {
		return m.Version
	}
	return ""
}

// DevNodeByPath looks up a device node by absolute path.
func (s *Snapshot) DevNodeByPath(p string) (DevNode, bool) {
	for _, d := range s.DevNodes {
		if d.Path == p {
			return d, true
		}
	}
	return DevNode{}, false
}

// Discover scans all three roots once.
//
// Partial failure is normal and must not abort: a node without /proc/driver/x
// still has PCI devices worth reporting. Problems land in Warnings.
func Discover(opts Options) *Snapshot {
	s := &Snapshot{
		ScannedAt: time.Now(),
		Modules:   map[string]Module{},
	}

	if pci, err := ScanPCI(opts.SysRoot); err != nil {
		s.Warnings = append(s.Warnings, "pci scan: "+err.Error())
	} else {
		s.PCI = pci
	}

	if nodes, err := ScanDevNodes(opts.DevRoot); err != nil {
		s.Warnings = append(s.Warnings, "dev scan: "+err.Error())
	} else {
		s.DevNodes = nodes
	}

	s.Modules = ScanModules(opts.SysRoot, KnownModules)
	return s
}

// KnownModules is the union of modules the adapters care about. Scanning a fixed
// list keeps /sys reads bounded and the snapshot small.
var KnownModules = []string{
	"nvidia", "nvidia_uvm", "nvidia_drm",
	"amdgpu", "amdkfd",
	"alipci", "alixpu", "alixpu_peermem",
	"metax", "metax_drm",
	"drv_davinci", "drv_pcie_host",
}

// ScanPCI enumerates every PCI function, not only accelerators. Filtering here
// would require vendor knowledge; adapters match on the full list instead.
func ScanPCI(sysRoot string) ([]PCIDevice, error) {
	base := filepath.Join(sysRoot, "bus", "pci", "devices")
	entries, err := os.ReadDir(base)
	if err != nil {
		return nil, err
	}

	out := make([]PCIDevice, 0, len(entries))
	for _, e := range entries {
		dir := filepath.Join(base, e.Name())
		vendor, err := ReadFileTrim(filepath.Join(dir, "vendor"))
		if err != nil {
			continue
		}
		d := PCIDevice{
			BDF:      strings.ToLower(e.Name()),
			VendorID: NormalizeHex(vendor),
			NUMANode: -1,
		}
		d.DeviceID, _ = ReadFileTrim(filepath.Join(dir, "device"))
		d.DeviceID = NormalizeHex(d.DeviceID)
		d.Class, _ = ReadFileTrim(filepath.Join(dir, "class"))
		d.Class = NormalizeHex(d.Class)

		if numa, err := ReadFileTrim(filepath.Join(dir, "numa_node")); err == nil {
			if n, err := strconv.Atoi(numa); err == nil {
				d.NUMANode = n
			}
		}
		if target, err := os.Readlink(filepath.Join(dir, "driver")); err == nil {
			d.Driver = filepath.Base(target)
		}
		out = append(out, d)
	}

	sort.Slice(out, func(i, j int) bool { return out[i].BDF < out[j].BDF })
	return out, nil
}

// ScanModules reads /sys/module/<name>/version for the given modules.
func ScanModules(sysRoot string, names []string) map[string]Module {
	out := make(map[string]Module, len(names))
	for _, n := range names {
		dir := filepath.Join(sysRoot, "module", n)
		m := Module{Name: n}
		if _, err := os.Stat(dir); err != nil {
			out[n] = m
			continue
		}
		m.Loaded = true
		if v, err := ReadFileTrim(filepath.Join(dir, "version")); err == nil {
			m.Version = v
		}
		out[n] = m
	}
	return out
}

// ReadFileTrim reads an attribute and trims whitespace.
func ReadFileTrim(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(b)), nil
}

// NormalizeHex lowercases and strips the 0x prefix.
func NormalizeHex(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	return strings.TrimPrefix(s, "0x")
}

// ParseHexUint parses "0x1ded" / "1ded" into a number.
func ParseHexUint(s string) (uint64, error) {
	return strconv.ParseUint(NormalizeHex(s), 16, 64)
}

// MatchClassPrefix tests whether a normalised class starts with the prefix, so
// "030200" matches "03" and "0302".
func MatchClassPrefix(class, prefix string) bool {
	return strings.HasPrefix(NormalizeHex(class), NormalizeHex(prefix))
}

// DisplayClasses is the PCI class family every GPU/accelerator lives in.
//
// NFD reports the class as FOUR hex digits (base class + subclass; programming
// interface dropped): "0300" (VGA/display), "0302" (3D controller) and "0380"
// (other display). This was "030000"/"030200"/"038000" in earlier revisions and
// no NodeFeatureRule ever matched on cluster-c — the node labels show
// `pci-0300_1002.present`, not `pci-030000_1002.present`. NFD matches these
// strings exactly, so the full 6-digit sysfs form is wrong here.
var DisplayClasses = []string{"0300", "0302", "0380"}

// DRMNodeNames returns the DRM device names ("card0", "renderD128") that belong to
// one PCI function, read from /sys/bus/pci/devices/<bdf>/drm.
//
// This is the only reliable card→node mapping for vendors whose numbering is not
// index-based. Guessing "renderD(128+index)" breaks the moment one card is bound to
// vfio, a second driver owns another card, or the kernel reuses a freed minor — and
// the guess is silent, because a wrong render node still opens.
//
// Missing entries are not an error: a GPU with no render node is reported by the
// caller as HealthUnknown, which is the honest state.
func DRMNodeNames(sysRoot, bdf string) (card, render string, err error) {
	dir := filepath.Join(sysRoot, "bus", "pci", "devices", bdf, "drm")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", "", err
	}
	for _, e := range entries {
		name := e.Name()
		switch {
		case card == "" && strings.HasPrefix(name, "card"):
			card = name
		case render == "" && strings.HasPrefix(name, "renderD"):
			render = name
		}
	}
	return card, render, nil
}
