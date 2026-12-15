package theader

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/liqcui/universal-gpu-operator/pkg/discovery"
	"github.com/liqcui/universal-gpu-operator/pkg/vendors"
)

func TestIsPerCardNode(t *testing.T) {
	cases := map[string]bool{
		"alixpu_ppu0":  true,
		"alixpu_ppu12": true,
		"alixpu3":      true, // second observed convention
		"alixpu":       false,
		"alixpu_ctl":   false,
		"alixpu_caps":  false,
		"tty5":         false, // the collision the node filter exists to prevent
		"zero":         false,
		"alixpu_ppuX":  true, // prefix match wins; the dev_t check still guards it
	}
	for name, want := range cases {
		if got := isPerCardNode(name); got != want {
			t.Errorf("isPerCardNode(%q)=%v want %v", name, got, want)
		}
	}
}

// A character device belonging to something else must never be handed to a
// container just because its minor number happens to equal the card's minor.
func TestEnumerateIgnoresForeignDevNodes(t *testing.T) {
	procRoot := t.TempDir()
	devRoot := t.TempDir()
	writeInfo(t, procRoot, "ppu0", infoOne) // minor 0, major 239

	// The shared control nodes exist...
	for _, p := range []string{"alixpu", "alixpu_ctl"} {
		if err := os.WriteFile(filepath.Join(devRoot, p), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// ...and so does an unrelated device with a colliding minor.
	if err := os.WriteFile(filepath.Join(devRoot, "tty0"), nil, 0o644); err != nil {
		t.Fatal(err)
	}

	_, err := New().Enumerate(context.Background(), vendors.EnumerateInput{
		ProcRoot:  procRoot,
		DevRoot:   devRoot,
		SysRoot:   t.TempDir(),
		Discovery: &discovery.Snapshot{},
	})
	// discovery.Exists works on any platform, so the shared-node check passes and
	// enumeration must fail on "no per-card node", not silently bind /dev/tty0.
	if err == nil {
		t.Fatal("want an error: there is no per-card PPU device node")
	}
}

func TestEnumerateRejectsSharedControlNodesAsCards(t *testing.T) {
	if isPerCardNode("alixpu") || isPerCardNode("alixpu_ctl") {
		t.Fatal("shared control nodes must never be treated as per-card nodes")
	}
}
