package theader

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/liqcui/universal-gpu-operator/pkg/discovery"
	"github.com/liqcui/universal-gpu-operator/pkg/vendors"
)

// The /proc layout is the only place where the driver's own numbering appears, so
// these two properties matter more than anything else in this adapter:
//
//   - a card whose "Device Minor" cannot be parsed must be dropped, not defaulted
//     to zero (card zero is a real card, handing it out twice is a real bug);
//   - keys we do not know must be ignored, because the driver adds fields between
//     versions and a strict parser would stop enumerating on an upgrade.

const infoOne = `UUID:            1ded-0000-0000-0001
Device Minor:    0
Device Major:    239
Model:           ZW-M890P
PCI Bus ID:      0000:3b:00.0
Firmware:        1.2.3
`

const infoTwo = `uuid:            1ded-0000-0000-0002
device minor:    1 (shared)
device major:    239
product:         810E
pci bdf:         3c:00.0
Some Future Key: ignored
`

// infoBroken has no "Device Minor" line at all: the entry must not become card 0.
const infoBroken = `UUID:            1ded-0000-0000-0003
Model:           broken
`

func writeInfo(t *testing.T, root, name, body string) {
	t.Helper()
	dir := filepath.Join(root, "driver", "alixpu", "ppus", name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
	if err := os.WriteFile(filepath.Join(dir, "information"), []byte(body), 0o644); err != nil {
		t.Fatalf("write information: %v", err)
	}
}

// infoReal is the exact layout of cluster-c's ppu-smi 1.31 / KMD 2.3.1 node:
// "PPU UUID" and "Bus Location" are the field names (the old parser looked for
// "uuid" and "PCI Bus ID"), and there is no "Device Major" line at all.
const infoReal = `Model: 		 ZW-M890P
IRQ:   		 293
PPU UUID: 	 GPU-TEST-0001
Video BIOS: 	 N/A
Bus Type: 	 PCIe
DMA Size: 	 48 bits
DMA Mask: 	 0xffffffffffff
Bus Location: 	 0000:4d:00.0
Device Minor: 	 1
PPU Firmware: 	 1.2.0-re0614070317
PPU Excluded:	 No
`

func TestReadProcRealDriverLayout(t *testing.T) {
	root := t.TempDir()
	writeInfo(t, root, "0000:4d:00.0", infoReal)

	entries := readProc(root)
	if len(entries) != 1 {
		t.Fatalf("want 1 entry, got %+v", entries)
	}
	e := entries[0]
	if e.uuid != "GPU-TEST-0001" {
		t.Errorf("want PPU UUID parsed, got %q", e.uuid)
	}
	if e.bdf != "0000:4d:00.0" {
		t.Errorf("want Bus Location parsed as BDF, got %q", e.bdf)
	}
	if e.model != "ZW-M890P" {
		t.Errorf("want model ZW-M890P, got %q", e.model)
	}
	if e.minor != 1 || e.major != -1 {
		t.Errorf("want minor 1 and no major, got %d/%d", e.minor, e.major)
	}
}

// The directory name is the BDF on every observed build, so a missing field must
// not cost the card its NUMA node.
func TestReadProcFallsBackToDirectoryNameForBDF(t *testing.T) {
	root := t.TempDir()
	writeInfo(t, root, "0000:81:00.0", "PPU UUID: GPU-x\nDevice Minor: 6\n")

	entries := readProc(root)
	if len(entries) != 1 || entries[0].bdf != "0000:81:00.0" {
		t.Fatalf("want the directory name as BDF, got %+v", entries)
	}
}

func TestReadProc(t *testing.T) {
	root := t.TempDir()
	writeInfo(t, root, "ppu0", infoOne)
	writeInfo(t, root, "ppu1", infoTwo)
	writeInfo(t, root, "ppu2", infoBroken)

	entries := readProc(root)

	if len(entries) != 2 {
		t.Fatalf("want 2 usable entries (broken one dropped), got %d: %+v", len(entries), entries)
	}
	// Sorted by minor regardless of directory read order.
	if entries[0].minor != 0 || entries[1].minor != 1 {
		t.Fatalf("want minors [0 1], got [%d %d]", entries[0].minor, entries[1].minor)
	}
	if entries[0].model != "ZW-M890P" || entries[0].major != 239 {
		t.Errorf("entry 0 parsed wrong: %+v", entries[0])
	}
	if entries[0].bdf != "0000:3b:00.0" {
		t.Errorf("want bdf 0000:3b:00.0, got %q", entries[0].bdf)
	}
	// "device minor: 1 (shared)" must yield 1, not fail on the parenthetical.
	if entries[1].minor != 1 {
		t.Errorf("want minor 1 from %q, got %d", "1 (shared)", entries[1].minor)
	}
	// "3c:00.0" has one colon; it must be expanded to a full BDF, otherwise the
	// sysfs join silently misses and the device loses its NUMA locality.
	if entries[1].bdf != "0000:3c:00.0" {
		t.Errorf("want bdf 0000:3c:00.0, got %q", entries[1].bdf)
	}
	if entries[1].model != "810E" {
		t.Errorf("want product fallback 810E, got %q", entries[1].model)
	}
}

func TestReadProcMissingRoot(t *testing.T) {
	if got := readProc(filepath.Join(t.TempDir(), "nope")); len(got) != 0 {
		t.Fatalf("want no entries for a missing proc root, got %d", len(got))
	}
}

// resolveDevNode is the check that decides whether a container gets its own card
// or somebody else's. It is a pure function so the three conventions can be
// pinned without a real /dev.
func TestResolveDevNode(t *testing.T) {
	dev := func(path string, major, minor uint32) discovery.DevNode {
		return discovery.DevNode{Path: path, Major: major, Minor: minor, Rdev: discovery.MakeRdev(major, minor)}
	}
	byMinor := map[uint32]discovery.DevNode{}
	bySuffix := map[uint32]discovery.DevNode{}
	index := func(nodes []discovery.DevNode) {
		for k := range byMinor {
			delete(byMinor, k)
		}
		for k := range bySuffix {
			delete(bySuffix, k)
		}
		for _, d := range nodes {
			byMinor[d.Minor] = d
			var suffix uint32
			_, _ = fmt.Sscanf(filepath.Base(d.Path), "alixpu_ppu%d", &suffix)
			bySuffix[suffix] = d
		}
	}

	cases := []struct {
		name       string
		entry      procEntry
		nodes      []discovery.DevNode
		wantPath   string
		wantReason string
	}{
		{
			name:     "rdev verified",
			entry:    procEntry{minor: 3, major: 239},
			nodes:    []discovery.DevNode{dev("/dev/alixpu_ppu3", 239, 3)},
			wantPath: "/dev/alixpu_ppu3",
			// The reason string is part of the contract: it is what the Profile
			// shows, and "verified" vs "unverified" is the difference between
			// "trust this" and "look at this".
			wantReason: "rdev-verified",
		},
		{
			name:       "rdev mismatch is refused, not guessed",
			entry:      procEntry{minor: 3, major: 240},
			nodes:      []discovery.DevNode{dev("/dev/alixpu_ppu3", 239, 3)},
			wantPath:   "",
			wantReason: "no /dev node with dev_t 240:3 (vfio renumbering?)",
		},
		{
			// cluster-c: driver minor 1 is /dev/alixpu_ppu0 whose rdev minor is
			// also 1. The minor match is exact; only the major is unknowable.
			name:       "minor equals device minor without major",
			entry:      procEntry{minor: 1, major: -1},
			nodes:      []discovery.DevNode{dev("/dev/alixpu_ppu0", 236, 1)},
			wantPath:   "/dev/alixpu_ppu0",
			wantReason: "minor-verified (device major unreadable)",
		},
		{
			name:       "suffix equals minor without major",
			entry:      procEntry{minor: 2, major: -1},
			nodes:      []discovery.DevNode{dev("/dev/alixpu_ppu2", 239, 42)},
			wantPath:   "/dev/alixpu_ppu2",
			wantReason: "suffix-verified",
		},
		{
			name:       "suffix equals minor minus one",
			entry:      procEntry{minor: 2, major: -1},
			nodes:      []discovery.DevNode{dev("/dev/alixpu_ppu1", 239, 42)},
			wantPath:   "/dev/alixpu_ppu1",
			wantReason: "suffix-offset-verified",
		},
		{
			name:       "nothing matches",
			entry:      procEntry{minor: 7, major: -1},
			nodes:      []discovery.DevNode{dev("/dev/alixpu_ppu0", 239, 0)},
			wantPath:   "",
			wantReason: "driver did not report device major and no minor/suffix matched",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			index(tc.nodes)
			dn, reason := resolveDevNode(tc.entry, byMinor, bySuffix)
			if tc.wantPath == "" {
				if dn != nil {
					t.Fatalf("want refusal, got node %q", dn.Path)
				}
			} else if dn == nil || dn.Path != tc.wantPath {
				t.Fatalf("want node %q, got %+v", tc.wantPath, dn)
			}
			if reason != tc.wantReason {
				t.Errorf("want reason %q, got %q", tc.wantReason, reason)
			}
		})
	}
}

// A node without the shared control nodes must refuse to enumerate at all. The
// failure mode this prevents is the nastiest one in this adapter: containers start
// successfully (they got a device node) and then every ioctl fails, which looks
// like a broken workload rather than a broken node.
func TestEnumerateRequiresSharedControlNodes(t *testing.T) {
	procRoot := t.TempDir()
	writeInfo(t, procRoot, "ppu0", infoOne)

	_, err := New().Enumerate(context.Background(), vendors.EnumerateInput{
		ProcRoot:  procRoot,
		DevRoot:   t.TempDir(), // empty on purpose
		SysRoot:   t.TempDir(),
		Discovery: &discovery.Snapshot{},
	})
	if err == nil {
		t.Fatal("want an error when /dev/alixpu* is absent")
	}
	if !errors.Is(err, vendors.ErrNotReady) {
		t.Fatalf("want ErrNotReady (retryable), got %v", err)
	}
}

// No procfs entries means the driver is not loaded: ErrNotReady, not "zero cards".
// Reporting zero cards would be indistinguishable from a healthy empty node and
// the policy would go Ready on a node with 8 dead GPUs.
func TestEnumerateWithoutProcfsIsNotReady(t *testing.T) {
	_, err := New().Enumerate(context.Background(), vendors.EnumerateInput{
		ProcRoot:  t.TempDir(),
		DevRoot:   t.TempDir(),
		SysRoot:   t.TempDir(),
		Discovery: &discovery.Snapshot{},
	})
	if !errors.Is(err, vendors.ErrNotReady) {
		t.Fatalf("want ErrNotReady, got %v", err)
	}
}

func TestMatch(t *testing.T) {
	cases := []struct {
		dev  discovery.PCIDevice
		want bool
	}{
		{discovery.PCIDevice{VendorID: "1ded", Class: "030200"}, true},
		{discovery.PCIDevice{VendorID: "1ded", Class: "030000"}, true}, // early boot
		{discovery.PCIDevice{VendorID: "1DED", Class: "0302"}, false},  // not normalised by the caller
		{discovery.PCIDevice{VendorID: "10de", Class: "030200"}, false},
		{discovery.PCIDevice{VendorID: "1ded", Class: "020000"}, false}, // NIC on the same vendor
	}
	for _, tc := range cases {
		if got := New().Match(tc.dev); got != tc.want {
			t.Errorf("Match(%+v) = %v, want %v", tc.dev, got, tc.want)
		}
	}
}

// Collect must not invent metrics. A device with no SMI reading has Usage == nil
// and produces only the total-memory metric it can derive from procfs.
func TestCollectOnlyReportsWhatItKnows(t *testing.T) {
	devices := []vendors.Device{
		{UUID: "u0", Index: 0, MemoryMiB: 65536, Health: vendors.HealthHealthy},
		{UUID: "u1", Index: 1, MemoryMiB: 65536, Health: vendors.HealthHealthy,
			Usage: &vendors.Usage{MemoryUsedMiB: 1024, UtilizationPct: 42, TemperatureC: 55, ECCErrors: 2}},
	}

	metrics, err := New().Collect(context.Background(), devices)
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}

	var total, used int
	for _, m := range metrics {
		switch m.Name {
		case "accelerator_memory_total_bytes":
			total++
		case "accelerator_memory_used_bytes":
			used++
		}
	}
	if total != 2 {
		t.Errorf("want 2 total-memory metrics, got %d", total)
	}
	if used != 1 {
		t.Errorf("want 1 used-memory metric (only the device with Usage), got %d", used)
	}

	if _, err := New().Collect(context.Background(), nil); !errors.Is(err, vendors.ErrUnsupported) {
		t.Errorf("want ErrUnsupported for zero devices, got %v", err)
	}
}

// End-to-end over the real cluster-c layout: proc reports minor 1 with no major,
// /dev/alixpu_ppu0 carries rdev minor 1, and the BDF from "Bus Location" gives the
// card its NUMA node. The old parser lost both the UUID/BDF and the card node.
func TestEnumerateRealNodeLayout(t *testing.T) {
	procRoot, devRoot := t.TempDir(), t.TempDir()
	writeInfo(t, procRoot, "0000:4d:00.0", infoReal)
	for _, p := range []string{"alixpu", "alixpu_ctl", "alixpu_ppu0"} {
		if err := os.WriteFile(filepath.Join(devRoot, p), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	snap := &discovery.Snapshot{
		PCI: []discovery.PCIDevice{
			{BDF: "0000:4d:00.0", VendorID: "1ded", Class: "030200", NUMANode: 0},
		},
		DevNodes: []discovery.DevNode{
			{Path: filepath.Join(devRoot, "alixpu"), Minor: 0},
			{Path: filepath.Join(devRoot, "alixpu_ctl"), Minor: 0},
			{Path: filepath.Join(devRoot, "alixpu_ppu0"), Major: 236, Minor: 1},
		},
	}

	devices, err := New().Enumerate(context.Background(), vendors.EnumerateInput{
		ProcRoot: procRoot, DevRoot: devRoot, SysRoot: t.TempDir(), Discovery: snap,
	})
	if err != nil {
		t.Fatalf("Enumerate: %v", err)
	}
	if len(devices) != 1 {
		t.Fatalf("want 1 device, got %+v", devices)
	}
	d := devices[0]
	if d.UUID != "GPU-TEST-0001" {
		t.Errorf("want PPU UUID, got %q", d.UUID)
	}
	if d.BDF != "0000:4d:00.0" {
		t.Errorf("want BDF from Bus Location, got %q", d.BDF)
	}
	if d.NUMA != 0 {
		t.Errorf("want NUMA 0 from the PCI snapshot, got %d", d.NUMA)
	}
	if d.Model != "ZW-M890P" || d.MemoryMiB != 0 {
		t.Errorf("model/memory parsed wrong: %+v", d)
	}
	foundCard := false
	for _, n := range d.DevNodes {
		if n == filepath.Join(devRoot, "alixpu_ppu0") {
			foundCard = true
		}
	}
	if !foundCard {
		t.Errorf("per-card node missing from %v", d.DevNodes)
	}
	if len(vendors.Allocatable(devices)) != 1 {
		t.Errorf("want the card allocatable, got %+v", devices)
	}
}

// alixpu_peermem is absent on cluster-c's node (the kernel build does not ship
// it). Requiring it as a module made the agent report all eight PPUs as
// DriverNotReady and advertise zero capacity.
func TestDriverTreatsPeerMemAsOptional(t *testing.T) {
	info, err := New().Driver().Validate(context.Background(), vendors.ValidateInput{
		Discovery: &discovery.Snapshot{Modules: map[string]discovery.Module{
			"alipci": {Name: "alipci", Loaded: true, Version: "2.3.1-r684ce111119"},
			"alixpu": {Name: "alixpu", Loaded: true, Version: "2.3.1-r684ce111119"},
		}},
	})
	if err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if !info.Ready {
		t.Fatalf("alipci+alixpu are enough; want ready, got %+v", info)
	}
	if info.Version != "2.3.1-r684ce111119" {
		t.Errorf("want alixpu version, got %q", info.Version)
	}
}

// The exact CSV shape ppu-smi 1.31 returns for the seven-field query, including
// the corrected ECC property name the fake script asserts on.
func TestQuerySMIParsesRealCSV(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "ppu-smi")
	body := `#!/bin/sh
case "$*" in
  *ecc.errors.uncorrected.volatile.total*) ;;
  *) echo "unexpected fields: $*" >&2; exit 2;;
esac
echo "GPU-TEST-1001, 1, 147456, 1, 0, 38, 0"
echo "GPU-TEST-1002, 2, 147456, 3, 7, 42, 2"
`
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}

	rows, err := querySMI(context.Background(), script)
	if err != nil {
		t.Fatalf("querySMI: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("want 2 rows, got %d", len(rows))
	}
	if rows[0].uuid != "GPU-TEST-1001" || rows[0].memTotal != 147456 {
		t.Errorf("row 0 parsed wrong: %+v", rows[0])
	}
	if rows[1].memUsed != 3 || rows[1].util != 7 || rows[1].temp != 42 || rows[1].eccUncorrected != 2 {
		t.Errorf("row 1 parsed wrong: %+v", rows[1])
	}
}

func smiRowFor(fields []string, vals map[string]string) string {
	cells := make([]string, 0, len(fields))
	for _, f := range fields {
		v, ok := vals[f]
		if !ok {
			v = "[N/A]"
		}
		cells = append(cells, v)
	}
	return strings.Join(cells, ",")
}

func writeSMIValues(t *testing.T, vals map[string]string, fields []string, reject string) string {
	t.Helper()
	script := filepath.Join(t.TempDir(), "ppu-smi")
	var b strings.Builder
	b.WriteString("#!/bin/sh\n")
	if reject != "" {
		fmt.Fprintf(&b, "case \"$*\" in *%s*) echo rejected >&2; exit 1;; esac\n", reject)
	}
	fmt.Fprintf(&b, "printf '%%s\\n' '%s'\n", smiRowFor(fields, vals))
	if err := os.WriteFile(script, []byte(b.String()), 0o755); err != nil {
		t.Fatal(err)
	}
	return script
}

func fullSMIFields() []string {
	all := append([]string{}, smiBaseFields...)
	all = append(all, smiHealthFields...)
	all = append(all, smiExtendedFields...)
	return all
}

// One ppu-smi call returns the whole telemetry set when the SDK supports it.
func TestQuerySMIParsesExtendedAndHealthFields(t *testing.T) {
	vals := map[string]string{
		"uuid":                                  "GPU-1",
		"minor_number":                          "1",
		"memory.total":                          "147456",
		"memory.used":                           "2048",
		"utilization.ppu":                       "37",
		"temperature.ppu":                       "41",
		"ecc.errors.uncorrected.volatile.total": "0",
		"ecc.errors.uncorrected.volatile.dram":  "0",
		"retired_pages.pending":                 "0",
		"remapped_rows.failure":                 "No",
		"xid.correctable.ppu_reset":             "[N/A]",
		"xid.correctable.os_reboot":             "[N/A]",
		"xid.correctable.cold_reboot":           "[N/A]",
		"power.draw":                            "218.50",
		"clocks.current.cu":                     "1300",
		"clocks.current.memory":                 "1600",
		"temperature.memory":                    "43",
		"utilization.memory":                    "12",
		"pcie.link.width.current":               "16",
		"pcie.link.gen.current":                 "5",
	}
	script := writeSMIValues(t, vals, fullSMIFields(), "")
	rows, err := querySMI(context.Background(), script)
	if err != nil {
		t.Fatalf("querySMI: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("want 1 row, got %d", len(rows))
	}
	r := rows[0]
	if r.powerWatts != 218.5 || r.smClockMHz != 1300 || r.memClockMHz != 1600 {
		t.Errorf("power/clocks parsed wrong: %+v", r)
	}
	if r.memTempC != 43 || r.memUtilPct != 12 || r.pcieWidth != 16 || r.pcieGen != 5 {
		t.Errorf("extended fields parsed wrong: %+v", r)
	}
	if r.eccUncorrected != 0 || r.remappedFailure != 0 || r.xidErrors != -1 {
		t.Errorf("health fields parsed wrong (N/A must be -1): %+v", r)
	}
	if r.retiredPending != 0 {
		t.Errorf("retired_pages.pending parsed wrong: %+v", r)
	}
}

// An SDK that rejects one extended property must still yield the base+health
// metrics. This is the exact failure mode that emptied all metrics before.
func TestQuerySMIDegradesWhenExtendedFieldsRejected(t *testing.T) {
	vals := map[string]string{
		"uuid":                                  "GPU-1",
		"minor_number":                          "1",
		"memory.total":                          "147456",
		"memory.used":                           "2048",
		"utilization.ppu":                       "37",
		"temperature.ppu":                       "41",
		"ecc.errors.uncorrected.volatile.total": "7",
		"remapped_rows.failure":                 "No",
	}
	fields := append(append([]string{}, smiBaseFields...), smiHealthFields...)
	script := writeSMIValues(t, vals, fields, "pcie.link.width.current")
	rows, err := querySMI(context.Background(), script)
	if err != nil {
		t.Fatalf("querySMI: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("want 1 row, got %d", len(rows))
	}
	if rows[0].eccUncorrected != 7 || rows[0].util != 37 || rows[0].temp != 41 {
		t.Errorf("fallback lost base/health fields: %+v", rows[0])
	}
	if rows[0].powerWatts != -1 || rows[0].pcieWidth != -1 {
		t.Errorf("absent extended fields must be -1: %+v", rows[0])
	}
}

func TestEnrichWithSMIHealthAndUsage(t *testing.T) {
	base := map[string]string{
		"uuid":                                  "GPU-1",
		"minor_number":                          "1",
		"memory.total":                          "147456",
		"memory.used":                           "2048",
		"utilization.ppu":                       "37",
		"temperature.ppu":                       "41",
		"ecc.errors.uncorrected.volatile.total": "0",
		"ecc.errors.uncorrected.aggregate.dram": "12345",
		"remapped_rows.failure":                 "No",
		"power.draw":                            "218.5",
		"clocks.current.cu":                     "1300",
		"clocks.current.memory":                 "1600",
		"temperature.memory":                    "43",
		"utilization.memory":                    "12",
		"pcie.link.width.current":               "16",
		"pcie.link.gen.current":                 "5",
	}
	devices := []vendors.Device{{UUID: "GPU-1", Health: vendors.HealthHealthy}}
	enrichWithSMI(context.Background(), devices, writeSMIValues(t, base, fullSMIFields(), ""))
	if devices[0].Health != vendors.HealthHealthy {
		t.Fatalf("historical counters must not mark a card unhealthy: %+v", devices[0])
	}
	u := devices[0].Usage
	if u == nil || u.PowerWatts != 218.5 || u.MemoryTempC != 43 || u.MemoryCopyUtilPct != 12 ||
		u.PCIeLinkWidth != 16 || u.PCIeLinkGen != 5 || u.ECCErrors != 0 {
		t.Fatalf("usage not populated: %+v", u)
	}

	bad := map[string]string{}
	for k, v := range base {
		bad[k] = v
	}
	bad["ecc.errors.uncorrected.volatile.total"] = "3"
	devices = []vendors.Device{{UUID: "GPU-1", Health: vendors.HealthHealthy}}
	enrichWithSMI(context.Background(), devices, writeSMIValues(t, bad, fullSMIFields(), ""))
	if devices[0].Health != vendors.HealthUnhealthy || !strings.Contains(devices[0].Reason, "ECC") {
		t.Errorf("volatile ECC must mark unhealthy: %+v", devices[0])
	}

	remap := map[string]string{}
	for k, v := range base {
		remap[k] = v
	}
	remap["remapped_rows.failure"] = "Yes"
	devices = []vendors.Device{{UUID: "GPU-1", Health: vendors.HealthHealthy}}
	enrichWithSMI(context.Background(), devices, writeSMIValues(t, remap, fullSMIFields(), ""))
	if devices[0].Health != vendors.HealthUnhealthy || !strings.Contains(devices[0].Reason, "remapped") {
		t.Errorf("remap failure must mark unhealthy: %+v", devices[0])
	}
}

// Node labels must cover the provisioning/ACK labels (thead.com/ppu.present,
// board-type) and the reference operator's ppu.alibabacloud.com/gpu.* family,
// plus the ppu.example.com mirror.
func TestLabelsMatchOfficialAndReferenceFamilies(t *testing.T) {
	devices := []vendors.Device{{
		Vendor: vendors.THead, UUID: "GPU-1", Model: "ZW-M890P", MemoryMiB: 147456,
		Health: vendors.HealthHealthy,
		Labels: map[string]string{"driver-version": "2.3.1-r684ce111119"},
	}}
	got := New().Labels(devices)
	want := map[string]string{
		"thead.com/ppu.present":                 "true",
		"board-type":                            "ZW-M890P",
		"ppu.alibabacloud.com/device":           "true",
		"ppu.alibabacloud.com/vendor":           "t-head",
		"ppu.alibabacloud.com/gpu.installed":    "true",
		"ppu.alibabacloud.com/gpu.count":        "1",
		"ppu.alibabacloud.com/gpu.product":      "M890P",
		"ppu.alibabacloud.com/gpu.board":        "ZW-M890P",
		"ppu.alibabacloud.com/gpu.family":       "gpgpu2",
		"ppu.alibabacloud.com/gpu.memory":       "144GiB",
		"ppu.alibabacloud.com/gpu.mode":         "passthrough",
		"ppu.alibabacloud.com/gpu.ready":        "true",
		"ppu.alibabacloud.com/gpu.driver.major": "2",
		"ppu.alibabacloud.com/gpu.driver.minor": "3",
		"ppu.alibabacloud.com/gpu.driver.patch": "1",
		"ppu.example.com/vendor":                "t-head",
		"ppu.example.com/model":                 "ZW-M890P",
		"ppu.example.com/memory":                "144GiB",
		"ppu.example.com/driver-version":        "2.3.1-r684ce111119",
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("label %s = %q, want %q (all=%v)", k, got[k], v, got)
		}
	}
}
