// Package version carries build metadata.
package version

import "fmt"

var (
	// Version is the semantic version.
	Version = "v0.1.0"
	// Commit is the git SHA.
	Commit = "unknown"
	// BuildDate is the build timestamp.
	BuildDate = "unknown"
)

// String renders one line for logs and --version.
func String() string {
	return fmt.Sprintf("universal-gpu-operator %s (commit %s, built %s)", Version, Commit, BuildDate)
}
