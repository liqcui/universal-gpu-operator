package runtime

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/liqcui/universal-gpu-operator/pkg/vendors"
)

// A generated CDI spec is direct evidence that the runtime integration is
// configured. NVIDIA's toolkit lives in the GPU operator's container, so the
// binaries are often absent from the host while the node works correctly.
func TestBinaryCheckerAcceptsReadyArtifact(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nvidia.json")
	if err := os.WriteFile(path, []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	info, err := (BinaryChecker{
		Name:       "nvidia-container-toolkit",
		Binaries:   []string{"/nonexistent/nvidia-container-runtime"},
		ReadyPaths: []string{path},
	}).Detect(context.Background(), vendors.RuntimeInput{})
	if err != nil {
		t.Fatalf("detect: %v", err)
	}
	if !info.Ready || info.Version != "configured" {
		t.Fatalf("want ready/configured, got %+v", info)
	}
}

func TestBinaryCheckerReportsMissingIntegration(t *testing.T) {
	info, err := (BinaryChecker{
		Name:       "nvidia-container-toolkit",
		Binaries:   []string{"/nonexistent/a", "/nonexistent/b"},
		ReadyPaths: []string{"/nonexistent/c"},
	}).Detect(context.Background(), vendors.RuntimeInput{})
	if err != nil {
		t.Fatalf("detect: %v", err)
	}
	if info.Ready {
		t.Fatalf("missing integration reported ready: %+v", info)
	}
	if info.Message == "" {
		t.Fatal("a not-ready result must explain what is missing")
	}
}

// A toolkit binary alone does not prove containerd is configured (the validated
// GPU-Operator node has toolkit binaries but only CDI wiring). Report ready, but
// say so in the message the profile surfaces.
func TestBinaryCheckerWarnsWhenOnlyBinaryPresent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nvidia-container-runtime")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	info, err := (BinaryChecker{
		Name:     "nvidia-container-toolkit",
		Binaries: []string{path},
	}).Detect(context.Background(), vendors.RuntimeInput{})
	if err != nil {
		t.Fatalf("detect: %v", err)
	}
	if !info.Ready || info.Version != "present" {
		t.Fatalf("want ready/present, got %+v", info)
	}
	if !strings.Contains(info.Message, "CDI") {
		t.Fatalf("binary-only readiness must warn about the missing CDI check: %q", info.Message)
	}
}
