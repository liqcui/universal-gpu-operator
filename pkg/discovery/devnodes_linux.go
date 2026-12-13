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
		fi, err := os.Stat(full)
		if err != nil {
			continue
		}
		if fi.Mode()&os.ModeCharDevice == 0 {
			continue
		}
		st, ok := fi.Sys().(*syscall.Stat_t)
		if !ok {
			continue
		}
		rdev := uint64(st.Rdev)
		out = append(out, DevNode{
			Path:  full,
			Major: DevMajor(rdev),
			Minor: DevMinor(rdev),
			Rdev:  rdev,
		})
	}

	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

// StatDevNode stats one device node and returns its numbers.
func StatDevNode(path string) (DevNode, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return DevNode{}, err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return DevNode{}, os.ErrInvalid
	}
	rdev := uint64(st.Rdev)
	return DevNode{Path: path, Major: DevMajor(rdev), Minor: DevMinor(rdev), Rdev: rdev}, nil
}

// Exists reports whether a device node exists.
func Exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// MakeRdev builds a dev_t the way glibc's gnu_dev_makedev does.
func MakeRdev(major, minor uint32) uint64 {
	return uint64(major&0xfff)<<8 |
		uint64(minor&0xff) |
		uint64(minor)&^uint64(0xff)<<12 |
		uint64(major)&^uint64(0xfff)<<32
}

// DevMajor extracts the major number from a dev_t.
func DevMajor(rdev uint64) uint32 {
	return uint32((rdev>>8)&0xfff) | uint32((rdev>>32)&^uint64(0xfff))
}

// DevMinor extracts the minor number from a dev_t.
func DevMinor(rdev uint64) uint32 {
	return uint32(rdev&0xff) | uint32((rdev>>12)&^uint64(0xff))
}
