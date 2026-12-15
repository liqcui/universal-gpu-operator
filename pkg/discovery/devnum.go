package discovery

import "os"

// Helpers in this file are pure: they touch no platform-specific syscall, so they
// live outside the linux/stub split. Duplicating them per platform (as an earlier
// version did) is how the two copies drift, and it made `go test ./...` on a
// developer workstation exercise a different dev_t implementation than production.

// Exists reports whether a path exists.
//
// The previous non-Linux stub returned a hard-coded false, which silently turned
// "device node present" into "absent" for any adapter test run on macOS or
// Windows — the tests passed for the wrong reason.
func Exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// MakeRdev builds a dev_t the way glibc's gnu_dev_makedev does.
//
// Layout: the low 8 bits and 12 bits of the minor/major are packed around the
// 0xff/0xfff boundaries so that a dev_t survives both the old 8-bit-minor
// convention and the modern 20-bit one.
func MakeRdev(major, minor uint32) uint64 {
	return (uint64(major&0xfff) << 8) |
		(uint64(major&^0xfff) << 32) |
		uint64(minor&0xff) |
		(uint64(minor&^0xff) << 12)
}

// DevMajor extracts the major number from a dev_t.
func DevMajor(rdev uint64) uint32 {
	return uint32((rdev>>8)&0xfff) | uint32((rdev>>32)&^uint64(0xfff))
}

// DevMinor extracts the minor number from a dev_t.
func DevMinor(rdev uint64) uint32 {
	return uint32(rdev&0xff) | uint32((rdev>>12)&^uint64(0xff))
}
