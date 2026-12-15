package theader

import (
	"context"
	"errors"
	"os"
	"path/filepath"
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
			name: "suffix equals minor without major",
			// No "Device Major" line: fall back to the observed suffix rule and
			// say so, so the profile does not claim verification it lacks.
			entry:      procEntry{minor: 2, major: -1},
			nodes:      []discovery.DevNode{dev("/dev/alixpu_ppu2", 239, 2)},
			wantPath:   "/dev/alixpu_ppu2",
			wantReason: "suffix-matched-unverified",
		},
		{
			name:       "suffix equals minor minus one",
			entry:      procEntry{minor: 2, major: -1},
			nodes:      []discovery.DevNode{dev("/dev/alixpu_ppu1", 239, 1)},
			wantPath:   "/dev/alixpu_ppu1",
			wantReason: "suffix-matched-unverified",
		},
		{
			name:       "nothing matches",
			entry:      procEntry{minor: 7, major: -1},
			nodes:      []discovery.DevNode{dev("/dev/alixpu_ppu0", 239, 0)},
			wantPath:   "",
			wantReason: "driver did not report device major and no suffix matched",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for k := range byMinor {
				delete(byMinor, k)
			}
			for _, d := range tc.nodes {
				byMinor[d.Minor] = d
			}
			dn, reason := resolveDevNode(tc.entry, byMinor)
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
