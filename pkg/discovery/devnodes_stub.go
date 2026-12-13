//go:build !linux

package discovery

import "errors"

// ErrUnsupported is returned by device-node helpers on non-Linux hosts. The
// operator only runs on Linux; these stubs keep `go test ./...` and IDE tooling
// working on developer workstations.

var ErrUnsupported = errors.New("discovery: device nodes are only readable on linux")

func ScanDevNodes(devRoot string) ([]DevNode, error) { return nil, ErrUnsupported }

func StatDevNode(path string) (DevNode, error) { return DevNode{}, ErrUnsupported }

func Exists(path string) bool { return false }

func MakeRdev(major, minor uint32) uint64 {
	return uint64(major&0xfff)<<8 |
		uint64(minor&0xff) |
		uint64(minor)&^uint64(0xff)<<12 |
		uint64(major)&^uint64(0xfff)<<32
}

func DevMajor(rdev uint64) uint32 {
	return uint32((rdev>>8)&0xfff) | uint32((rdev>>32)&^uint64(0xfff))
}

func DevMinor(rdev uint64) uint32 {
	return uint32(rdev&0xff) | uint32((rdev>>12)&^uint64(0xff))
}
