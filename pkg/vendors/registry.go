package vendors

import (
	"fmt"
	"sort"
	"sync"

	"github.com/liqcui/universal-gpu-operator/pkg/discovery"
)

var (
	mu       sync.RWMutex
	registry = map[ID]Vendor{}
)

// Register adds a vendor adapter. It is called from init() in each adapter
// package, pulled in by pkg/vendor/all.
//
// Registering twice is a programming error (two adapters claiming one ID), so it
// panics at process start rather than failing at the first allocation.
func Register(v Vendor) {
	if v == nil {
		panic("vendor: Register(nil)")
	}
	id := v.ID()
	if id == "" {
		panic("vendor: Register with empty ID")
	}

	mu.Lock()
	defer mu.Unlock()
	if _, exists := registry[id]; exists {
		panic(fmt.Sprintf("vendor: duplicate registration for %q", id))
	}
	registry[id] = v
}

// Get returns a vendor by ID.
func Get(id ID) (Vendor, bool) {
	mu.RLock()
	defer mu.RUnlock()
	v, ok := registry[id]
	return v, ok
}

// CapabilitiesOf returns the capability matrix of a registered vendor.
//
// A zero matrix for an unknown ID is deliberate: callers publish this into a
// status object, and a missing vendor there must not be able to panic a node
// agent that is otherwise healthy.
func CapabilitiesOf(id ID) (Capabilities, bool) {
	v, ok := Get(id)
	if !ok {
		return Capabilities{}, false
	}
	return v.Capabilities(), true
}

// All returns every registered vendor, sorted by ID for deterministic output
// (tests and status dumps compare these slices).
func All() []Vendor {
	mu.RLock()
	defer mu.RUnlock()
	out := make([]Vendor, 0, len(registry))
	for _, v := range registry {
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID() < out[j].ID() })
	return out
}

// IDs returns every registered vendor ID, sorted.
func IDs() []ID {
	vs := All()
	out := make([]ID, 0, len(vs))
	for _, v := range vs {
		out = append(out, v.ID())
	}
	return out
}

// NativeResources returns each adapter's ecosystem resource names, keyed by
// vendor ID.
//
// This is the single source of truth for the native-resource alias table. Core
// code (internal/webhook, pkg/agent) must call it instead of naming vendors.
func NativeResources() map[ID][]string {
	out := map[ID][]string{}
	for _, v := range All() {
		p, ok := v.(NativeResourceProvider)
		if !ok {
			continue
		}
		names := p.NativeResources()
		if len(names) == 0 {
			continue
		}
		out[v.ID()] = append([]string(nil), names...)
	}
	return out
}

// NativeResourceOwners inverts NativeResources: resource name -> vendor ID.
//
// Used by the webhook to explain a rewrite ("this was nvidia.com/gpu") and by
// status reporting; a missing entry is not an error, it means the name is not one
// this operator publishes.
func NativeResourceOwners() map[string]ID {
	out := map[string]ID{}
	for id, names := range NativeResources() {
		for _, n := range names {
			// First registration wins, deterministically, because All() is sorted.
			if _, exists := out[n]; !exists {
				out[n] = id
			}
		}
	}
	return out
}

// DefaultNativeResource returns the first native resource name an adapter
// declares, or "" when it declares none.
//
// This is the fallback for a device that does not name its own resource (see
// Device.NativeResource). The *first* name wins by declaration order, which keeps
// the choice deterministic and reviewable in the adapter.
func DefaultNativeResource(id ID) string {
	if names := NativeResources()[id]; len(names) > 0 {
		return names[0]
	}
	return ""
}

// PCIMatches returns each adapter's PCI match, keyed by vendor ID. Adapters that
// publish no IDs (unverified placeholders) are omitted.
func PCIMatches() map[ID]PCIMatch {
	out := map[ID]PCIMatch{}
	for _, v := range All() {
		d, ok := v.(MatchDescriber)
		if !ok {
			continue
		}
		m := d.PCIMatch()
		if len(m.VendorIDs) == 0 {
			continue
		}
		out[v.ID()] = m
	}
	return out
}

// Detect returns the vendors that own at least one PCI function in the snapshot.
//
// Detection is PCI-driven on purpose: it works before any driver is loaded, so a
// node with an unsupported/unknown SKU still identifies its vendor and can be
// reported as "hardware present, driver missing" instead of simply absent.
func Detect(s *discovery.Snapshot) []Vendor {
	if s == nil {
		return nil
	}
	matched := map[ID]Vendor{}
	for _, pci := range s.PCI {
		for _, v := range All() {
			if _, seen := matched[v.ID()]; seen {
				continue
			}
			if v.Match(pci) {
				matched[v.ID()] = v
			}
		}
	}

	out := make([]Vendor, 0, len(matched))
	for _, v := range matched {
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID() < out[j].ID() })
	return out
}
