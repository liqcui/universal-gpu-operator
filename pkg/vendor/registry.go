package vendor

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
