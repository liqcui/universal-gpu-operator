package topology

import (
	"encoding/json"
	"testing"

	"github.com/liqcui/universal-gpu-operator/pkg/vendor"
)

func dev(uuid string, numa int, health vendor.Health) vendor.Device {
	return vendor.Device{Vendor: vendor.THead, UUID: uuid, NUMA: numa, Health: health}
}

func TestBuildGroupsByNUMA(t *testing.T) {
	devices := []vendor.Device{
		dev("a", 0, vendor.HealthHealthy),
		dev("b", 0, vendor.HealthHealthy),
		dev("c", 1, vendor.HealthHealthy),
		dev("d", 1, vendor.HealthUnhealthy), // excluded: must not appear in a group
	}

	r := Build(devices)
	if r.Version != 1 {
		t.Errorf("want payload version 1, got %d", r.Version)
	}
	if len(r.Groups) != 2 {
		t.Fatalf("want 2 groups, got %d: %+v", len(r.Groups), r.Groups)
	}
	if r.Groups[0].NUMA != 0 || len(r.Groups[0].Devices) != 2 {
		t.Errorf("group 0 wrong: %+v", r.Groups[0])
	}
	if r.Groups[1].NUMA != 1 || len(r.Groups[1].Devices) != 1 {
		t.Errorf("group 1 wrong: %+v", r.Groups[1])
	}
	if r.Unverified {
		t.Error("all devices had known NUMA locality; unverified should be false")
	}

	// Grouping and per-group device lists must be order-independent, so two scans
	// with different read orders produce the same annotation. GeneratedAt is
	// excluded from the fingerprint exactly because it always moves.
	r2 := Build([]vendor.Device{
		dev("c", 1, vendor.HealthHealthy),
		dev("b", 0, vendor.HealthHealthy),
		dev("a", 0, vendor.HealthHealthy),
	})
	if len(r2.Groups) != 2 || r2.Groups[0].NUMA != 0 || r2.Groups[0].Devices[0] != "a" {
		t.Fatalf("grouping is not order-independent: %+v", r2.Groups)
	}
	if Fingerprint(r) != Fingerprint(r2) {
		t.Errorf("fingerprints differ for the same hardware:\n%s\n%s", Fingerprint(r), Fingerprint(r2))
	}
}

// The fingerprint is what stops the agent from patching a node annotation every
// 15 seconds forever. It must ignore GeneratedAt and react to real changes.
func TestFingerprint(t *testing.T) {
	a := Build([]vendor.Device{dev("a", 0, vendor.HealthHealthy)})
	same := a
	same.GeneratedAt = a.GeneratedAt.Add(10_000_000_000) // 10s later
	if Fingerprint(a) != Fingerprint(same) {
		t.Fatal("fingerprint must not depend on GeneratedAt, or every cycle writes")
	}

	grown := Build([]vendor.Device{
		dev("a", 0, vendor.HealthHealthy),
		dev("b", 0, vendor.HealthHealthy),
	})
	if Fingerprint(a) == Fingerprint(grown) {
		t.Fatal("fingerprint must change when a card appears")
	}

	// A card losing its NUMA locality is a real change even at constant count:
	// the scheduler stops awarding the NUMA bonus, so the annotation must move.
	unknown := Build([]vendor.Device{dev("a", -1, vendor.HealthHealthy)})
	if Fingerprint(a) == Fingerprint(unknown) {
		t.Fatal("fingerprint must change when locality becomes unknown")
	}
}

func TestBuildMarksUnverified(t *testing.T) {
	devices := []vendor.Device{
		dev("a", 0, vendor.HealthHealthy),
		dev("b", -1, vendor.HealthHealthy), // adapter could not read NUMA
	}
	r := Build(devices)
	if !r.Unverified {
		t.Fatal("a device with unknown NUMA must set Unverified")
	}
	if len(r.Groups) != 1 {
		t.Fatalf("unknown-NUMA devices must not form a group, got %d groups", len(r.Groups))
	}
}

func TestParseRoundTrip(t *testing.T) {
	r := Build([]vendor.Device{dev("a", 0, vendor.HealthHealthy)})
	raw, err := json.Marshal(r)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	back, err := Parse(string(raw))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if len(back.Groups) != 1 || back.Groups[0].Devices[0] != "a" {
		t.Fatalf("round trip lost data: %+v", back)
	}

	// The extender calls Parse on whatever string a node happens to carry. A
	// garbage value must error (the caller treats it as neutral), never panic.
	if _, err := Parse("{not json"); err == nil {
		t.Error("want an error for malformed input")
	}
}
