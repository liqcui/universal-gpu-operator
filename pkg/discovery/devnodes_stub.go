//go:build !linux

package discovery

import "errors"

// ErrUnsupported is returned by device-node helpers on non-Linux hosts. The
// operator only runs on Linux; these stubs keep `go test ./...` and IDE tooling
// working on developer workstations.
//
// Only the syscall-bound helpers are stubbed. Exists/MakeRdev/DevMajor/DevMinor
// live in devnum.go and behave identically on every platform.
var ErrUnsupported = errors.New("discovery: device nodes are only readable on linux")

func ScanDevNodes(devRoot string) ([]DevNode, error) { return nil, ErrUnsupported }

func StatDevNode(path string) (DevNode, error) { return DevNode{}, ErrUnsupported }
