package driver

import (
	"context"
	"strings"
	"testing"

	"github.com/liqcui/universal-gpu-operator/pkg/discovery"
	"github.com/liqcui/universal-gpu-operator/pkg/vendors"
)

func TestVersionAtLeast(t *testing.T) {
	cases := []struct {
		have, want string
		ok         bool
	}{
		{"2.3.0", "2.3.0", true},
		{"2.3.0-rc1", "2.2.9", true},
		{"2.2.9", "2.3.0", false},
		{"535.104.05", "535.0.0", true},
		{"", "2.3.0", false},
		{"2.10", "2.9", true}, // numeric, not lexicographic: "2.10" < "2.9" as strings
	}
	for _, tc := range cases {
		if got := versionAtLeast(tc.have, tc.want); got != tc.ok {
			t.Errorf("versionAtLeast(%q,%q)=%v want %v", tc.have, tc.want, got, tc.ok)
		}
	}
}

func TestParseRequirement(t *testing.T) {
	if id, v, ok := ParseRequirement("theader=2.3.0"); !ok || id != "theader" || v != "2.3.0" {
		t.Fatalf("got %q/%q/%v", id, v, ok)
	}
	for _, bad := range []string{"", "theader", "=2.3.0", "theader="} {
		if _, _, ok := ParseRequirement(bad); ok {
			t.Errorf("ParseRequirement(%q) should fail", bad)
		}
	}
}

// stubProvider reports a fixed DriverInfo so the wrapper can be tested without a
// filesystem.
type stubProvider struct {
	info  vendors.DriverInfo
	calls int
}

func (s *stubProvider) Validate(context.Context, vendors.ValidateInput) (vendors.DriverInfo, error) {
	s.calls++
	return s.info, nil
}

func (s *stubProvider) Install(context.Context, vendors.ValidateInput, vendors.InstallSpec) error {
	return vendors.ErrUnsupported
}

func TestMinVersionWrapper(t *testing.T) {
	ctx := context.Background()

	// Older than required: not ready, and the message names both versions.
	old := &stubProvider{info: vendors.DriverInfo{Ready: true, Version: "2.2.0"}}
	info, err := MinVersion{Inner: old, Min: "2.3.0"}.Validate(ctx, vendors.ValidateInput{})
	if err != nil || info.Ready {
		t.Fatalf("want not ready for an old driver, got %+v err=%v", info, err)
	}
	if !strings.Contains(info.Message, "2.2.0") || !strings.Contains(info.Message, "2.3.0") {
		t.Errorf("message should name both versions: %q", info.Message)
	}

	// New enough: untouched.
	fresh := &stubProvider{info: vendors.DriverInfo{Ready: true, Version: "2.4.1"}}
	info, _ = MinVersion{Inner: fresh, Min: "2.3.0"}.Validate(ctx, vendors.ValidateInput{})
	if !info.Ready {
		t.Fatalf("want ready, got %+v", info)
	}

	// Unknown version is "cannot prove", not "older", but still not ready.
	unknown := &stubProvider{info: vendors.DriverInfo{Ready: true}}
	info, _ = MinVersion{Inner: unknown, Min: "2.3.0"}.Validate(ctx, vendors.ValidateInput{})
	if info.Ready || !strings.Contains(info.Message, "unreadable") {
		t.Fatalf("want not-ready with an unreadable-version message, got %+v", info)
	}

	// A provider that already failed is not decorated with a version complaint.
	broken := &stubProvider{info: vendors.DriverInfo{Ready: false, Message: "missing kernel modules: alixpu"}}
	info, _ = MinVersion{Inner: broken, Min: "2.3.0"}.Validate(ctx, vendors.ValidateInput{})
	if info.Ready || info.Message != "missing kernel modules: alixpu" {
		t.Fatalf("the underlying reason must survive, got %+v", info)
	}
}

// The generic inspector is what every adapter uses. An empty version attribute
// (module built into the kernel) must not be reported as "older than required".
// An optional module that is absent must not remove a node's capacity. This is the
// amdkfd-on-a-builtin-kernel and alixpu_peermem-on-a-no-peer-memory-node case.
func TestInspectorOptionalModulesDoNotBlockReadiness(t *testing.T) {
	in := vendors.ValidateInput{Discovery: &discovery.Snapshot{Modules: map[string]discovery.Module{
		"amdgpu": {Name: "amdgpu", Loaded: true, Version: "7.2.3.31700000"},
	}}}

	info, err := Inspector{
		Modules:         []string{"amdgpu"},
		OptionalModules: []string{"amdkfd"},
		VersionModule:   "amdgpu",
	}.Validate(context.Background(), in)
	if err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if !info.Ready {
		t.Fatalf("a missing optional module must not fail the check: %+v", info)
	}
	if _, ok := info.Modules["amdkfd"]; !ok {
		t.Error("the optional module should still be reported in the status")
	}
	if len(info.MissingModules) != 0 {
		t.Errorf("optional modules must not appear in MissingModules: %v", info.MissingModules)
	}

	// A required module that is absent still fails: optionality is explicit.
	info, _ = Inspector{Modules: []string{"alipci", "alixpu"}, OptionalModules: []string{"alixpu_peermem"}}.
		Validate(context.Background(), in)
	if info.Ready || len(info.MissingModules) != 2 {
		t.Fatalf("want both required modules reported missing, got %+v", info)
	}
}

func TestInspectorDistinguishesUnknownFromOld(t *testing.T) {
	in := vendors.ValidateInput{Discovery: &discovery.Snapshot{Modules: map[string]discovery.Module{
		"alixpu": {Name: "alixpu", Loaded: true},
	}}}

	info, err := Inspector{Modules: []string{"alixpu"}, VersionModule: "alixpu", MinVersion: "2.3.0"}.Validate(context.Background(), in)
	if err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if info.Ready {
		t.Fatal("cannot prove the version, so it must fail closed")
	}
	if strings.Contains(info.Message, "older than required") {
		t.Errorf("an unreadable version is not an old version: %q", info.Message)
	}
	if !strings.Contains(info.Message, "unreadable") {
		t.Errorf("message should say the version is unreadable: %q", info.Message)
	}
}
