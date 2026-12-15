//go:build linux

package discovery

import (
	"os"
	"path/filepath"
	"sort"
	"syscall"
)

// ScanDevNodes lists character devices in the device root.
//
// Only the top directory is scanned: accelerator device nodes are direct
// children (/dev/nvidia0, /dev/davinci1, /dev/alixpu_ppu3). Recursing would walk
// hundreds of unrelated entries on a normal host.
func ScanDevNodes(devRoot string) ([]DevNode, error) {
	entries, err := os.ReadDir(devRoot)
	if err != nil {
		return nil, err
	}

	out := make([]DevNode, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		full := filepath.Join(devRoot, e.Name())
		dn, err := StatDevNode(full)
		if err != nil {
			continue
		}
		out = append(out, dn)
	}

	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

// StatDevNode stats one device node and returns its numbers.
//
// Only character devices are reported: a card exposed as a block device is not
// something a container can be given, and including it would make
// "node exists" checks lie.
func StatDevNode(path string) (DevNode, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return DevNode{}, err
	}
	if fi.Mode()&os.ModeCharDevice == 0 {
		return DevNode{}, os.ErrInvalid
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return DevNode{}, os.ErrInvalid
	}
	rdev := uint64(st.Rdev)
	return DevNode{Path: path, Major: DevMajor(rdev), Minor: DevMinor(rdev), Rdev: rdev}, nil
}
