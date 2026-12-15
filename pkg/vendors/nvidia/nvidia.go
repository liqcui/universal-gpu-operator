// Package nvidia adapts NVIDIA GPUs.
//
// Scope note: this adapter deliberately does NOT collect metrics. DCGM Exporter
// already does that job well and has a mature field name set; duplicating it in
// the agent would double the scrape load and produce two dashboards that drift.
// Capabilities.Metrics is therefore false, and Collect returns ErrUnsupported.
package nvidia

import (
	"context"
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"github.com/liqcui/universal-gpu-operator/pkg/discovery"
	"github.com/liqcui/universal-gpu-operator/pkg/driver"
	"github.com/liqcui/universal-gpu-operator/pkg/resource"
	"github.com/liqcui/universal-gpu-operator/pkg/runtime"
	"github.com/liqcui/universal-gpu-operator/pkg/vendors"
)

const pciVendorID = "10de"

// nativeResource is the resource name this card is advertised under in native mode.
const nativeResource = "nvidia.com/gpu"

// migCapable lists SKUs with hardware MIG. Anything else reports mig=false so a
// caller asking for a MIG slice gets ErrUnsupported instead of a silent full card.
var migCapable = map[string]bool{
	"A100": true, "A30": true, "H100": true, "H200": true,
	"H800": true, "B200": true, "GH200": true, "A800": false,
}

// Adapter implements vendors.Vendor.
type Adapter struct{}

// New returns the adapter. Registration happens in init so that importing
// pkg/vendor/all is enough.
func New() *Adapter { return &Adapter{} }

func init() { vendors.Register(New()) }

// ID implements vendors.Vendor.
func (a *Adapter) ID() vendors.ID { return vendors.NVIDIA }

// DisplayName implements vendors.Vendor.
func (a *Adapter) DisplayName() string { return "NVIDIA GPU" }

// Match implements vendors.Vendor.
func (a *Adapter) Match(d discovery.PCIDevice) bool {
	return d.VendorID == pciVendorID && discovery.MatchClassPrefix(d.Class, "03")
}

// Capabilities implements vendors.Vendor.
func (a *Adapter) Capabilities() vendors.Capabilities {
	return vendors.Capabilities{
		NeedsRuntimeHook: true, // nvidia-container-toolkit rewrites the OCI spec
		CDI:              true,
		MIG:              true, // per-SKU; refined per device in Enumerate
		Slicing:          false,
		Metrics:          false, // DCGM Exporter owns this
		Topology:         true,
		SharedControl:    true,
	}
}

// Driver implements vendors.Vendor.
func (a *Adapter) Driver() vendors.DriverProvider {
	return driver.Inspector{
		Modules:       []string{"nvidia", "nvidia_uvm"},
		VersionModule: "nvidia",
	}
}

// Runtime implements vendors.Vendor.
func (a *Adapter) Runtime() vendors.RuntimeProvider {
	return runtime.BinaryChecker{
		Name: "nvidia-container-toolkit",
		Binaries: []string{
			"/usr/bin/nvidia-container-runtime",
			"/usr/bin/nvidia-container-toolkit",
		},
	}
}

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

	ctlPresent := discovery.Exists(filepath.Join(in.DevRoot, "nvidiactl"))
	uvmPresent := discovery.Exists(filepath.Join(in.DevRoot, "nvidia-uvm"))

	devices := make([]vendors.Device, 0, len(matched))
	for i, p := range matched {
		d := vendors.Device{
			Vendor:         vendors.NVIDIA,
			NativeResource: nativeResource,
			BDF:            p.BDF,
			Index:          i,
			NUMA:           p.NUMANode,
			Health:         vendors.HealthHealthy,
			Capabilities: vendors.Capabilities{
				NeedsRuntimeHook: true,
				MIG:              false,
			},
		}

		// Identity and model come from the driver's procfs, not from a PCI
		// database: the SKU string users select on is what nvidia-smi shows.
		info, _ := discovery.ReadFileTrim(filepath.Join(in.ProcRoot, "driver", "nvidia", "gpus", p.BDF, "information"))
		for _, line := range strings.Split(info, "\n") {
			kv := strings.SplitN(line, ":", 2)
			if len(kv) != 2 {
				continue
			}
			key := strings.ToLower(strings.TrimSpace(kv[0]))
			val := strings.TrimSpace(kv[1])
			switch key {
			case "model":
				d.Model = val
			case "gpu uuid":
				d.UUID = val
			}
		}
		if d.UUID == "" {
			d.UUID = p.BDF
		}

		cardNode := filepath.Join(in.DevRoot, fmt.Sprintf("nvidia%d", i))
		if discovery.Exists(cardNode) {
			d.DevNodes = append(d.DevNodes, cardNode)
		} else {
			d.Health = vendors.HealthUnknown
			d.Reason = "expected device node " + cardNode + " is absent"
		}
		if ctlPresent {
			d.DevNodes = append(d.DevNodes, filepath.Join(in.DevRoot, "nvidiactl"))
		}
		if uvmPresent {
			d.DevNodes = append(d.DevNodes, filepath.Join(in.DevRoot, "nvidia-uvm"))
		}

		if !ctlPresent || !uvmPresent {
			d.Health = vendors.HealthUnknown
			d.Reason = "shared control/uvm nodes missing (nvidiactl or nvidia-uvm)"
		}

		d.Model = strings.TrimSpace(d.Model)
		d.Capabilities.MIG = migCapable[normalizeSKU(d.Model)]
		if d.Capabilities.MIG {
			d.Capabilities.Slicing = true
		}

		// The toolkit should inject these, but setting them explicitly makes the
		// allocation deterministic when a node runs without the hook.
		d.Envs = map[string]string{"NVIDIA_VISIBLE_DEVICES": fmt.Sprintf("%d", i)}

		d.Labels = map[string]string{}
		if d.Model != "" {
			d.Labels[resource.LabelPrefix+"nvidia.gpu.product"] = sanitize(d.Model)
		}

		devices = append(devices, d)
	}

	return devices, nil
}

// Labels implements vendors.Vendor.
//
// Vendor-native labels are added per device in Enumerate. Anything cluster-wide
// and vendor-neutral (count, model, memory) is the labeler's job, not ours.
func (a *Adapter) Labels(devices []vendors.Device) map[string]string { return map[string]string{} }

// NativeResources implements vendors.NativeResourceProvider.
func (a *Adapter) NativeResources() []string { return []string{nativeResource} }

// PCIMatch implements vendors.MatchDescriber.
func (a *Adapter) PCIMatch() vendors.PCIMatch {
	return vendors.PCIMatch{VendorIDs: []string{pciVendorID}, Classes: discovery.DisplayClasses}
}

// Collect implements vendors.Vendor. See the package comment.
func (a *Adapter) Collect(context.Context, []vendors.Device) ([]vendors.Metric, error) {
	return nil, vendors.ErrUnsupported
}

// normalizeSKU strips trailing MIG/PCI suffixes: "NVIDIA A100-SXM4-80GB" -> "A100".
func normalizeSKU(model string) string {
	m := strings.ToUpper(model)
	m = strings.TrimPrefix(m, "NVIDIA ")
	if i := strings.IndexAny(m, "- "); i > 0 {
		m = m[:i]
	}
	return m
}

func sanitize(v string) string {
	repl := strings.NewReplacer(" ", "-", "/", "-", "_", "-")
	return repl.Replace(strings.TrimSpace(v))
}
