// Package metax adapts MetaX (沐曦) GPUs.
//
// STATUS: skeleton. The PCI vendor ID below is UNVERIFIED and must be confirmed
// with `lspci -nn | grep -i metax` on real hardware before production use.
// Shipping a wrong vendor ID would match another vendor's card and install the
// wrong driver, which is worse than not matching at all. The reference project
// (accelerator-platform-v8, ADR-0006) carries the same warning for the same
// reason.
//
// The value can be overridden at runtime with METAX_PCI_VENDOR_ID so that a
// field engineer can correct it without a rebuild while the adapter is validated.
package metax

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"

	"github.com/liqcui/universal-gpu-operator/pkg/discovery"
	"github.com/liqcui/universal-gpu-operator/pkg/driver"
	"github.com/liqcui/universal-gpu-operator/pkg/runtime"
	"github.com/liqcui/universal-gpu-operator/pkg/vendors"
)

// defaultVendorID is a placeholder, not a sourced fact. See package comment.
const defaultVendorID = "9999"

// nativeResource is the resource name this card is advertised under in native mode.
const nativeResource = "metax-tech.com/gpu"

// Adapter implements vendors.Vendor.
type Adapter struct {
	vendorID string
}

// New returns the adapter.
func New() *Adapter {
	id := discovery.NormalizeHex(os.Getenv("METAX_PCI_VENDOR_ID"))
	if id == "" {
		id = defaultVendorID
	}
	return &Adapter{vendorID: id}
}

func init() {
	a := New()
	if a.vendorID == defaultVendorID {
		log.Printf("[metax] using unverified PCI vendor id 0x%s; confirm with `lspci -nn | grep -i metax` and set METAX_PCI_VENDOR_ID if different", a.vendorID)
	}
	vendors.Register(a)
}

// ID implements vendors.Vendor.
func (a *Adapter) ID() vendors.ID { return vendors.MetaX }

// DisplayName implements vendors.Vendor.
func (a *Adapter) DisplayName() string { return "MetaX GPU" }

// Match implements vendors.Vendor.
func (a *Adapter) Match(d discovery.PCIDevice) bool {
	return d.VendorID == a.vendorID && discovery.MatchClassPrefix(d.Class, "03")
}

// Capabilities implements vendors.Vendor.
//
// Slicing is false: the vendor SDK supports it, this build does not. Claiming
// otherwise would make every slice request appear valid until Allocate.
func (a *Adapter) Capabilities() vendors.Capabilities {
	return vendors.Capabilities{
		NeedsRuntimeHook: false,
		Metrics:          false,
		Topology:         false,
		SharedControl:    true,
	}
}

// Driver implements vendors.Vendor.
func (a *Adapter) Driver() vendors.DriverProvider {
	return driver.Inspector{
		Modules:       []string{"metax"},
		VersionModule: "metax",
	}
}

// Runtime implements vendors.Vendor.
func (a *Adapter) Runtime() vendors.RuntimeProvider { return runtime.None{} }

// Enumerate implements vendors.Vendor.
func (a *Adapter) Enumerate(ctx context.Context, in vendors.EnumerateInput) ([]vendors.Device, error) {
	matched := make([]discovery.PCIDevice, 0, 8)
	for _, p := range in.Discovery.PCI {
		if a.Match(p) {
			matched = append(matched, p)
		}
	}
	if len(matched) == 0 {
		return nil, nil
	}
	sort.Slice(matched, func(i, j int) bool { return matched[i].BDF < matched[j].BDF })

	mxcd := filepath.Join(in.DevRoot, "mxcd")
	if !discovery.Exists(mxcd) {
		return nil, fmt.Errorf("%w: /dev/mxcd is missing", vendors.ErrNotReady)
	}

	devices := make([]vendors.Device, 0, len(matched))
	for i, p := range matched {
		d := vendors.Device{
			Vendor:         vendors.MetaX,
			NativeResource: nativeResource,
			BDF:            p.BDF,
			UUID:           p.BDF,
			Index:          i,
			NUMA:           p.NUMANode,
			Model:          "MetaX-" + p.DeviceID,
			Health:         vendors.HealthHealthy,
			DevNodes:       []string{mxcd, filepath.Join(in.DevRoot, "dri", fmt.Sprintf("renderD%d", 128+i))},
		}
		for _, n := range d.DevNodes {
			if !discovery.Exists(n) {
				d.Health = vendors.HealthUnknown
				d.Reason = "device node absent: " + n
				break
			}
		}
		devices = append(devices, d)
	}
	return devices, nil
}

// Labels implements vendors.Vendor.
func (a *Adapter) Labels(devices []vendors.Device) map[string]string {
	return map[string]string{"metax-tech.com/gpu.present": "true"}
}

// NativeResources implements vendors.NativeResourceProvider.
func (a *Adapter) NativeResources() []string { return []string{nativeResource} }

// PCIMatch implements vendors.MatchDescriber.
//
// The placeholder ID yields no match description on purpose: it would be rendered
// into a NodeFeatureRule that labels (and then allocates) somebody else's card.
// Set METAX_PCI_VENDOR_ID to a verified ID and this becomes a real rule.
func (a *Adapter) PCIMatch() vendors.PCIMatch {
	if a.vendorID == defaultVendorID {
		return vendors.PCIMatch{}
	}
	return vendors.PCIMatch{VendorIDs: []string{a.vendorID}, Classes: discovery.DisplayClasses}
}

// Collect implements vendors.Vendor.
func (a *Adapter) Collect(context.Context, []vendors.Device) ([]vendors.Metric, error) {
	return nil, vendors.ErrUnsupported
}
