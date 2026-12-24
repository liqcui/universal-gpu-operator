// Package vendor defines the contract every accelerator vendor implements.
//
// Design rules (see docs/architecture/0004-vendor-abstraction.md):
//
//   - an adapter must not import client-go. It describes hardware; it knows
//     nothing about Kubernetes.
//   - capability differences are expressed as data (Capabilities) or as optional
//     interfaces (PartitionProvider), never as vendor switches in core code.
//   - "unsupported" is an explicit error, not a silent degradation.
package vendors

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/liqcui/universal-gpu-operator/pkg/discovery"
)

// ID is the stable vendor identifier used in device IDs, labels and status.
type ID string

// Known vendor IDs.
const (
	NVIDIA ID = "nvidia"
	AMD    ID = "amd"
	THead  ID = "theader"
	MetaX  ID = "metax"
	Ascend ID = "ascend"
	Intel  ID = "intel"
)

var (
	// ErrUnsupported means the vendor/hardware cannot do what was asked. It is
	// a user-facing condition (bad request), not an infrastructure failure.
	ErrUnsupported = errors.New("vendor: capability not supported by this accelerator")
	// ErrNotReady means the hardware exists but is not usable yet (driver not
	// loaded, runtime not configured). Retrying may succeed.
	ErrNotReady = errors.New("vendor: accelerator not ready")
)

// Health is a graded judgement. Unknown is distinct from Healthy on purpose: an
// unreadable card must not be handed to a Pod.
type Health string

const (
	HealthHealthy   Health = "Healthy"
	HealthDegraded  Health = "Degraded"
	HealthUnhealthy Health = "Unhealthy"
	HealthUnknown   Health = "Unknown"
)

// Allocatable reports whether the device may be reported to kubelet.
func (h Health) Allocatable() bool { return h == HealthHealthy || h == HealthDegraded }

// NativeResourceProvider is implemented by adapters whose ecosystem already ships
// device-plugin resource names (nvidia.com/gpu, gpu.intel.com/xe, ...).
//
// Why this lives in the contract and not in a core table: the admission webhook
// and the alias endpoints need those names, and hardcoding them in core code means
// every new vendor edits the webhook — the exact coupling this design forbids.
// Adapters declare their own names; core code asks the registry.
//
// It is an optional interface so that an adapter can be added before its
// ecosystem name is known, without inventing one.
type NativeResourceProvider interface {
	NativeResources() []string
}

// PCIMatch is an adapter's PCI match expressed as data.
//
// Values are lowercase hex without "0x", matching discovery.PCIDevice after
// normalization. Classes are NFD's four-digit class+subclass form ("0300",
// "0302", "0380") because they are consumed verbatim by NodeFeatureRule; NFD
// strips the programming-interface byte. The 6-digit sysfs form is only used by
// Match(), which compares with a prefix and is unaffected.
type PCIMatch struct {
	// VendorIDs are accepted PCI vendor IDs.
	VendorIDs []string `json:"vendorIDs"`
	// Classes limits the match to these PCI classes. Empty means "the display
	// class family" (0300/0302/0380, NFD's 4-digit form).
	Classes []string `json:"classes,omitempty"`
}

// MatchDescriber is implemented by adapters that can describe their PCI match.
//
// The control plane renders one NodeFeatureRule per adapter from this, instead of
// keeping a vendor-ID table inside internal/controller. An adapter that cannot
// vouch for its IDs (an unverified placeholder) returns an empty VendorIDs list
// and simply gets no auto-generated rule — a wrong ID would label, and then
// allocate, somebody else's card.
type MatchDescriber interface {
	PCIMatch() PCIMatch
}

// Capabilities is the hardware/software feature matrix. Every field must reflect
// what this build can actually do, not what the datasheet says.
type Capabilities struct {
	NeedsRuntimeHook bool `json:"needsRuntimeHook"`
	CDI              bool `json:"cdi"`
	MIG              bool `json:"mig"`
	Slicing          bool `json:"slicing"`
	Metrics          bool `json:"metrics"`
	Topology         bool `json:"topology"`
	SharedControl    bool `json:"sharedControl"`
}

// Mount is a non-device bind mount required at Allocate time (driver libraries
// for vendors without a runtime hook).
type Mount struct {
	HostPath      string `json:"hostPath"`
	ContainerPath string `json:"containerPath"`
	ReadOnly      bool   `json:"readOnly,omitempty"`
}

// Usage is device telemetry captured during enumeration. It is a pointer so that
// "not measured" is distinguishable from "measured zero" — a zero utilization
// reading and an unavailable utilization reading are very different claims.
type Usage struct {
	MemoryUsedMiB int `json:"memoryUsedMiB,omitempty"`
	// All optional telemetry below uses -1 for "not measured on this cycle".
	// Zero is a real reading (0 °C, 0 %, 0 errors) and must not be confused with
	// a file that returned EBUSY or a property the vendor SDK rejected.
	UtilizationPct int `json:"utilizationPct,omitempty"`
	// TemperatureC is the primary GPU/edge temperature.
	TemperatureC   int     `json:"temperatureC,omitempty"`
	JunctionTempC  int     `json:"junctionTempC,omitempty"`
	MemoryTempC    int     `json:"memoryTempC,omitempty"`
	ECCErrors      int     `json:"eccErrors,omitempty"`
	PowerWatts     float64 `json:"powerWatts,omitempty"`
	SMClockMHz     int     `json:"smClockMHz,omitempty"`
	MemoryClockMHz int     `json:"memoryClockMHz,omitempty"`
	// MemoryCopyUtilPct is the memory-controller utilisation (DCGM MEM_COPY_UTIL).
	MemoryCopyUtilPct int `json:"memoryCopyUtilPct,omitempty"`
	PCIeLinkWidth     int `json:"pcieLinkWidth,omitempty"`
	PCIeLinkGen       int `json:"pcieLinkGen,omitempty"`
	// RetiredPagesPending / XIDErrors feed health and the DCGM-compatible alerts.
	RetiredPagesPending int `json:"retiredPagesPending,omitempty"`
	XIDErrors           int `json:"xidErrors,omitempty"`
}

// Device is one allocatable accelerator.
type Device struct {
	Vendor ID     `json:"vendor"`
	UUID   string `json:"uuid"`
	BDF    string `json:"bdf"`
	Index  int    `json:"index"`
	Model  string `json:"model,omitempty"`

	MemoryMiB int    `json:"memoryMiB,omitempty"`
	Usage     *Usage `json:"usage,omitempty"`
	NUMA      int    `json:"numa"`

	Health Health `json:"health"`
	Reason string `json:"reason,omitempty"`

	// DevNodes must include the vendor's shared control nodes, not just the
	// per-card node. Only the adapter knows which shared nodes are mandatory.
	DevNodes []string `json:"devNodes,omitempty"`
	Mounts   []Mount  `json:"mounts,omitempty"`

	// NativeResource is the ecosystem resource name THIS CARD is advertised under
	// when the policy is in native mode (the default).
	//
	// Per card, not per vendor, for two concrete reasons:
	//   - Intel's i915 and xe cards are disjoint sets with different resource
	//     names upstream; advertising both names for one card would double its
	//     capacity;
	//   - an ecosystem may expose SKU-specific names (Ascend 910B vs 910B2), and
	//     the SKU is a property of the device, not of the adapter.
	//
	// Empty means "use the adapter's vendor-level default" (NativeResources()).
	NativeResource string `json:"nativeResource,omitempty"`

	// Envs are vendor conventions injected at Allocate (e.g.
	// NVIDIA_VISIBLE_DEVICES). Merged with operator-level settings.
	Envs map[string]string `json:"envs,omitempty"`

	// CDI lists vendor-qualified CDI device names (e.g.
	// "k8s.device-plugin.nvidia.com/gpu=GPU-...") that describe everything the
	// container needs. When set, the device plugin returns them through the
	// device-plugin CDI field and must not also inject raw device nodes or env:
	// the CDI spec owns the mounts, hooks and environment.
	//
	// This is how NVIDIA works on clusters whose containerd runs the default
	// runc runtime with CDI enabled (the toolkit writes specs to /var/run/cdi)
	// rather than an nvidia runtime hook.
	CDI []string `json:"cdi,omitempty"`

	Capabilities Capabilities      `json:"capabilities"`
	Labels       map[string]string `json:"labels,omitempty"`
}

// ID returns the cluster-unique device identifier: "<vendor>:<uuid-or-bdf>".
func (d Device) ID() string {
	key := d.UUID
	if key == "" {
		key = d.BDF
	}
	if key == "" {
		key = fmt.Sprintf("idx%d", d.Index)
	}
	return string(d.Vendor) + ":" + key
}

// ParseDeviceID splits a device ID into vendor and hardware key.
func ParseDeviceID(id string) (ID, string, error) {
	i := strings.Index(id, ":")
	if i <= 0 || i == len(id)-1 {
		return "", "", fmt.Errorf("vendor: malformed device id %q (expected <vendor>:<key>)", id)
	}
	return ID(id[:i]), id[i+1:], nil
}

// NodeContext is the slice of cluster state an adapter is allowed to see. It is
// passed in explicitly so that adapters never touch the API server.
type NodeContext struct {
	NodeName string            `json:"nodeName"`
	Labels   map[string]string `json:"labels,omitempty"`
	Facts    map[string]string `json:"facts,omitempty"`
}

// DriverInfo is the observed driver state.
type DriverInfo struct {
	Version        string            `json:"version,omitempty"`
	Modules        map[string]string `json:"modules,omitempty"`
	MissingModules []string          `json:"missingModules,omitempty"`
	Ready          bool              `json:"ready"`
	Message        string            `json:"message,omitempty"`
}

// RuntimeInfo is the observed container-runtime integration state.
type RuntimeInfo struct {
	Name     string `json:"name,omitempty"`
	Version  string `json:"version,omitempty"`
	Required bool   `json:"required"`
	Ready    bool   `json:"ready"`
	Message  string `json:"message,omitempty"`
}

// ValidateInput is everything a driver check needs.
type ValidateInput struct {
	Node      NodeContext
	Discovery *discovery.Snapshot
	SysRoot   string
	ProcRoot  string
	DevRoot   string
}

// RuntimeInput is everything a runtime check needs.
type RuntimeInput struct {
	Node      NodeContext
	Discovery *discovery.Snapshot
	SysRoot   string
}

// InstallSpec is reserved for managed driver installation. This build returns
// ErrUnsupported from every Install (ADR-0005).
type InstallSpec struct {
	Image   string            `json:"image,omitempty"`
	Version string            `json:"version,omitempty"`
	Args    []string          `json:"args,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
}

// EnumerateInput is everything device enumeration needs.
type EnumerateInput struct {
	Node      NodeContext
	Discovery *discovery.Snapshot
	DevRoot   string
	SysRoot   string
	ProcRoot  string
	// SMIPath is empty unless the agent was told where the vendor SDK lives.
	SMIPath string
	// CDIRoot is where the container runtime looks for CDI specs
	// (/var/run/cdi in the kubelet/containerd default configuration). Adapters
	// that can describe allocation through CDI read it here; empty disables the
	// CDI path and leaves raw device-node injection as the only option.
	CDIRoot string
}

// DriverProvider validates (and optionally installs) the host driver.
type DriverProvider interface {
	Validate(ctx context.Context, in ValidateInput) (DriverInfo, error)
	Install(ctx context.Context, in ValidateInput, spec InstallSpec) error
}

// RuntimeProvider handles container-runtime integration.
//
// Ensure must be idempotent and must NOT restart the container runtime. If a
// restart is required it returns RuntimeInfo{Ready:false} with a message; the
// decision stays with the operator.
type RuntimeProvider interface {
	Required() bool
	Detect(ctx context.Context, in RuntimeInput) (RuntimeInfo, error)
	Ensure(ctx context.Context, in RuntimeInput) (RuntimeInfo, error)
}

// PartitionProfile describes one partitioning scheme (MIG slice, vGPU size, ...).
type PartitionProfile struct {
	Name      string `json:"name"`
	MemoryMiB int    `json:"memoryMiB,omitempty"`
	Compute   int    `json:"compute,omitempty"`
}

// PartitionProvider is optional. Callers must type-assert and handle absence;
// absence means "this vendor cannot partition in this build".
type PartitionProvider interface {
	Profiles(ctx context.Context) ([]PartitionProfile, error)
	Apply(ctx context.Context, d Device, p PartitionProfile) ([]Device, error)
}

// Metric is one sample. Names are already unified by the adapter; the metrics
// layer adds DCGM-compatible aliases.
type Metric struct {
	Name   string            `json:"name"`
	Help   string            `json:"help,omitempty"`
	Value  float64           `json:"value"`
	Labels map[string]string `json:"labels,omitempty"`
}

// Vendor is the mandatory contract.
type Vendor interface {
	ID() ID
	DisplayName() string
	// Match decides whether this vendor owns a PCI function.
	Match(d discovery.PCIDevice) bool
	Capabilities() Capabilities
	Enumerate(ctx context.Context, in EnumerateInput) ([]Device, error)
	Driver() DriverProvider
	Runtime() RuntimeProvider
	// Labels returns vendor-specific labels (e.g. nvidia.com/mig.config).
	Labels(devices []Device) map[string]string
	// Collect returns device metrics, or ErrUnsupported.
	Collect(ctx context.Context, devices []Device) ([]Metric, error)
}

// Allocatable filters a device list down to what may be advertised.
func Allocatable(devices []Device) []Device {
	out := make([]Device, 0, len(devices))
	for _, d := range devices {
		if d.Health.Allocatable() {
			out = append(out, d)
		}
	}
	return out
}

// DominantLabel returns the most frequent non-empty value of key across each
// device's Labels map. Ties break lexicographically so node patches are stable.
// It is the shared aggregation rule for vendor-specific node labels.
func DominantLabel(devices []Device, key string) string {
	counts := map[string]int{}
	for _, d := range devices {
		if v := d.Labels[key]; v != "" {
			counts[v]++
		}
	}
	best, bestN := "", 0
	keys := make([]string, 0, len(counts))
	for k := range counts {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if counts[k] > bestN {
			best, bestN = k, counts[k]
		}
	}
	return best
}
