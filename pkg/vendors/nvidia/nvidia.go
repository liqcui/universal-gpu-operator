// Package nvidia adapts NVIDIA GPUs.
//
// Identity and device nodes come from the driver's procfs (the same facts the
// official GPU Feature Discovery obtains through NVML); telemetry, memory size,
// compute capability and MIG state come from the host's nvidia-smi. nvidia-smi
// is never baked into the image: it is resolved from the host or from the GPU
// operator's driver root (/run/nvidia/driver), with the driver's library
// directory added to LD_LIBRARY_PATH.
//
// Metrics are emitted in the operator's canonical form and aliased to DCGM
// field names. The aliases are name- and unit-compatible; a node that runs both
// this agent and DCGM Exporter exposes the same series twice, so only one should
// be deployed at a time.
//
// Allocation follows the official split:
//
//   - when the toolkit has written a CDI spec (/var/run/cdi), the device carries
//     its qualified CDI name and the device plugin returns it to kubelet. That is
//     what makes NVIDIA work with containerd's default runc runtime, which is
//     how the official GPU Operator runs on current clusters;
//   - otherwise the adapter falls back to raw device nodes plus
//     NVIDIA_VISIBLE_DEVICES=<uuid>, which requires an nvidia runtime hook.
//
// The fallback is honest about its limit: it cannot inject driver libraries by
// itself. The Runtime check reports a node as ready when a CDI spec or the
// toolkit binaries are present, and not merely because /usr/bin exists.
package nvidia

import (
	"context"
	"encoding/csv"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/liqcui/universal-gpu-operator/pkg/discovery"
	"github.com/liqcui/universal-gpu-operator/pkg/driver"
	"github.com/liqcui/universal-gpu-operator/pkg/runtime"
	"github.com/liqcui/universal-gpu-operator/pkg/vendors"
	"sigs.k8s.io/yaml"
)

const (
	pciVendorID = "10de"

	// nativeResource is the resource name this card is advertised under in native mode.
	nativeResource = "nvidia.com/gpu"

	smiName = "nvidia-smi"
)

// Fact keys stored on each device and aggregated by Labels. They are private to
// this adapter; the node labels are emitted in Labels.
const (
	factProduct       = "product"
	factMemoryMiB     = "memory-mib"
	factFamily        = "family"
	factComputeMajor  = "compute-major"
	factComputeMinor  = "compute-minor"
	factMIGCapable    = "mig-capable"
	factMode          = "mode"
	factDriverVersion = "driver-version"
	factCUDAVersion   = "cuda-version"
	factMachine       = "machine"
)

// migCapableModels is the fallback when the driver does not expose
// mig.mode.current (consumer drivers return N/A even on MIG-capable hardware).
// A dynamic answer from nvidia-smi always wins.
var migCapableModels = map[string]bool{
	"A100": true, "A30": true, "A800": true,
	"H100": true, "H200": true, "H800": true, "H20": true,
	"B200": true, "B300": true, "GB200": true, "GH200": true,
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
//
// MIG is false at the vendor level because this build has no PartitionProvider:
// it allocates whole GPUs. MIG *capability* and the current MIG mode are still
// reported per device and in the nvidia.com/mig.* labels; a GPU with MIG enabled
// is marked unhealthy rather than silently handed out whole.
func (a *Adapter) Capabilities() vendors.Capabilities {
	return vendors.Capabilities{
		NeedsRuntimeHook: true, // nvidia-container-runtime rewrites the OCI spec
		CDI:              true, // used when a toolkit-generated spec is present
		MIG:              false,
		Slicing:          false,
		Metrics:          true, // nvidia-smi --query-gpu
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
//
// The official GPU Operator keeps the toolkit inside a container and exposes
// only the generated CDI spec on the host. Checking /usr/bin alone marked a
// perfectly working node as RuntimeNotReady and removed all of its capacity.
func (a *Adapter) Runtime() vendors.RuntimeProvider {
	return runtime.BinaryChecker{
		Name: "nvidia-container-toolkit",
		Binaries: []string{
			"/usr/bin/nvidia-container-runtime",
			"/usr/bin/nvidia-container-toolkit",
			"/usr/local/nvidia/toolkit/nvidia-container-runtime",
			"/usr/local/nvidia/toolkit/nvidia-container-toolkit",
		},
		ReadyPaths: []string{
			"/var/run/cdi/k8s.device-plugin.nvidia.com-gpu.json",
			"/etc/cdi/nvidia.yaml",
		},
	}
}

// procInfo is the subset of /proc/driver/nvidia/gpus/<bdf>/information used here.
type procInfo struct {
	bdf   string
	uuid  string
	model string
	minor int // -1 when the driver did not report it
}

// smiRow is one nvidia-smi query row. Optional numeric fields use -1 for "not
// measured" (N/A or a field the driver rejected), never 0.
type smiRow struct {
	index          int
	uuid           string
	name           string
	bdf            string
	memTotal       int
	memUsed        int
	util           int
	memUtil        int
	temp           int
	memTemp        int
	power          float64
	smClock        int
	memClock       int
	eccUncorrected int
	retiredPending int
	pcieGen        int
	pcieWidth      int
	computeMajor   int
	computeMinor   int
	migCapable     bool
	migActive      bool
	driverVersion  string
}

// smiResult is one query, indexed three ways so a device can be matched by UUID
// first, BDF second and index last (MIG and virtualized drivers can renumber).
type smiResult struct {
	byUUID      map[string]*smiRow
	byBDF       map[string]*smiRow
	byIndex     map[int]*smiRow
	cudaVersion string
}

type smiTool struct {
	path    string
	libPath string
}

// Field groups. The full set is attempted first; drivers that reject an unknown
// property (which makes nvidia-smi reject the whole query) degrade to the
// smaller sets instead of silently returning no metrics at all.
var (
	smiFieldsMin = []string{
		"index", "uuid", "name", "pci.bus_id", "memory.total",
	}
	smiFieldsCommon = []string{
		"index", "uuid", "name", "pci.bus_id", "memory.total",
		"memory.used", "utilization.gpu", "temperature.gpu",
		"power.draw", "clocks.sm", "clocks.mem",
	}
	smiFieldsAll = []string{
		"index", "uuid", "name", "pci.bus_id", "memory.total", "memory.used",
		"utilization.gpu", "utilization.memory", "temperature.gpu", "temperature.memory",
		"power.draw", "clocks.sm", "clocks.mem",
		"ecc.errors.uncorrected.volatile.total", "retired_pages.pending",
		"pcie.link.gen.current", "pcie.link.width.current",
		"compute_cap", "mig.mode.current", "driver_version",
	}
)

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

	proc := readProcInfo(in.ProcRoot)
	smi := querySMI(ctx, in.SMIPath)
	cdi := readCDI(in.CDIRoot)

	driverVersion, _ := discovery.ReadFileTrim(filepath.Join(in.SysRoot, "module", "nvidia", "version"))
	machine := readMachine(in.SysRoot)
	cudaVersion := ""
	if smi != nil {
		cudaVersion = smi.cudaVersion
	}

	ctlNode := filepath.Join(in.DevRoot, "nvidiactl")
	uvmNode := filepath.Join(in.DevRoot, "nvidia-uvm")
	sharedNodes := []string{
		ctlNode,
		uvmNode,
		filepath.Join(in.DevRoot, "nvidia-uvm-tools"),
		filepath.Join(in.DevRoot, "nvidia-modeset"),
	}

	devices := make([]vendors.Device, 0, len(matched))
	for i, p := range matched {
		info, hasInfo := proc[normalizeBDF(p.BDF)]

		d := vendors.Device{
			Vendor:         vendors.NVIDIA,
			NativeResource: nativeResource,
			BDF:            p.BDF,
			Index:          i,
			NUMA:           p.NUMANode,
			Health:         vendors.HealthHealthy,
		}
		if hasInfo {
			d.UUID = info.uuid
			d.Model = info.model
		}
		if d.UUID == "" {
			d.UUID = p.BDF
		}

		row := smi.lookup(d.UUID, p.BDF, i)
		if row != nil {
			if row.index >= 0 {
				d.Index = row.index
			}
			if d.Model == "" && row.name != "" {
				d.Model = row.name
			}
			if row.memTotal > 0 {
				d.MemoryMiB = row.memTotal
			}
			d.Usage = row.usage()
		}

		migActive := row != nil && row.migActive
		migCapable := row != nil && row.migCapable
		if !migCapable {
			migCapable = migCapableModels[normalizeSKU(d.Model)]
		}
		caps := a.Capabilities()
		caps.MIG = migActive
		caps.Slicing = false
		d.Capabilities = caps

		// The per-card node is /dev/nvidia<driver minor>. The enumeration order
		// is not the minor: probe order, vfio and renumbering all break that
		// assumption, and a wrong node hands a container somebody else's card.
		minor := i
		if hasInfo && info.minor >= 0 {
			minor = info.minor
		}
		cardNode := filepath.Join(in.DevRoot, fmt.Sprintf("nvidia%d", minor))
		if discovery.Exists(cardNode) {
			d.DevNodes = append(d.DevNodes, cardNode)
		} else {
			d.Health = vendors.HealthUnknown
			d.Reason = "expected device node " + cardNode + " is absent"
		}
		for _, n := range sharedNodes {
			if discovery.Exists(n) {
				d.DevNodes = append(d.DevNodes, n)
			}
		}
		if !discovery.Exists(ctlNode) || !discovery.Exists(uvmNode) {
			if d.Health != vendors.HealthUnknown {
				d.Health = vendors.HealthUnknown
				d.Reason = "shared control/uvm nodes missing (nvidiactl or nvidia-uvm)"
			}
		}

		// UUID is the only stable selector; an index is used only when procfs
		// did not expose a UUID at all. NVIDIA_VISIBLE_DEVICES accepts both.
		visible := d.UUID
		if !hasInfo || info.uuid == "" {
			visible = strconv.Itoa(d.Index)
		}
		d.Envs = map[string]string{
			"NVIDIA_VISIBLE_DEVICES":     visible,
			"NVIDIA_DRIVER_CAPABILITIES": "all",
		}

		if q, ok := cdi[strings.ToLower(d.UUID)]; ok {
			d.CDI = []string{q}
		}

		facts := map[string]string{}
		if d.Model != "" {
			facts[factProduct] = d.Model
		}
		if d.MemoryMiB > 0 {
			facts[factMemoryMiB] = strconv.Itoa(d.MemoryMiB)
		}
		cmaj, cmin := -1, -1
		if row != nil {
			cmaj, cmin = row.computeMajor, row.computeMinor
		}
		if cmaj >= 0 {
			facts[factComputeMajor] = strconv.Itoa(cmaj)
			facts[factComputeMinor] = strconv.Itoa(cmin)
		}
		if fam := familyFor(cmaj, cmin, d.Model); fam != "" {
			facts[factFamily] = fam
		}
		facts[factMIGCapable] = boolStr(migCapable)
		if mode := modeForModel(d.Model); mode != "" {
			facts[factMode] = mode
		}
		if driverVersion != "" {
			facts[factDriverVersion] = driverVersion
		} else if row != nil && row.driverVersion != "" {
			facts[factDriverVersion] = row.driverVersion
		}
		if cudaVersion != "" {
			facts[factCUDAVersion] = cudaVersion
		}
		if machine != "" {
			facts[factMachine] = machine
		}
		d.Labels = facts

		// Severe conditions remove capacity. Volatile uncorrected ECC and pending
		// retired pages are the NVML conditions the official device plugin treats
		// as unhealthy; XIDs are not exposed by nvidia-smi --query-gpu.
		if d.Health == vendors.HealthHealthy || d.Health == vendors.HealthDegraded {
			switch {
			case migActive:
				d.Health = vendors.HealthUnhealthy
				d.Reason = "MIG is enabled on this GPU; this build allocates whole GPUs only"
			case row != nil && row.eccUncorrected > 0:
				d.Health = vendors.HealthUnhealthy
				d.Reason = fmt.Sprintf("uncorrected ECC (volatile)=%d", row.eccUncorrected)
			case row != nil && row.retiredPending > 0:
				d.Health = vendors.HealthUnhealthy
				d.Reason = fmt.Sprintf("retired pages pending=%d", row.retiredPending)
			}
		}

		devices = append(devices, d)
	}
	return devices, nil
}

// Labels implements vendors.Vendor.
//
// Mirrors the official GPU Feature Discovery label family that is derivable
// from hardware and the driver: nvidia.com/gpu.{present,count,product,memory,
// family,compute.major,compute.minor,mode,replicas,sharing-strategy}, the CUDA
// driver/runtime versions and the MIG facts. Component-deployment labels
// (nvidia.com/gpu.deploy.*) and gfd.timestamp describe the official operator's
// own DaemonSets and are deliberately not claimed here.
func (a *Adapter) Labels(devices []vendors.Device) map[string]string {
	out := map[string]string{}
	if len(devices) == 0 {
		return out
	}

	// nvidia.com/gpu.count is the number of GPUs the driver can see, matching
	// GFD. The allocatable count is accelerator.com/count (unified labeler),
	// which is 0 for a device this build refuses to hand out.
	count := len(devices)
	out["nvidia.com/gpu.present"] = boolStr(len(devices) > 0)
	out["nvidia.com/gpu.count"] = strconv.Itoa(count)
	out["nvidia.com/gpu.replicas"] = "1"
	out["nvidia.com/gpu.sharing-strategy"] = "none"
	out["nvidia.com/vgpu.present"] = "false"
	// nvidia.com/mig.strategy is deliberately NOT emitted. It is a
	// MIG-manager/device-plugin configuration value (--mig-strategy single|mixed),
	// not a hardware fact, and this build has no MIG manager. An earlier version
	// hardcoded "single", so a card that reports mig.capable=false still carried a
	// MIG strategy label — a claim nothing in this operator could back.

	if v := vendors.DominantLabel(devices, factProduct); v != "" {
		out["nvidia.com/gpu.product"] = gfdSanitize(v)
	}
	if v := vendors.DominantLabel(devices, factMemoryMiB); v != "" {
		out["nvidia.com/gpu.memory"] = v
	}
	if v := vendors.DominantLabel(devices, factFamily); v != "" {
		out["nvidia.com/gpu.family"] = v
	}
	if v := vendors.DominantLabel(devices, factComputeMajor); v != "" {
		out["nvidia.com/gpu.compute.major"] = v
	}
	if v := vendors.DominantLabel(devices, factComputeMinor); v != "" {
		out["nvidia.com/gpu.compute.minor"] = v
	}
	if v := vendors.DominantLabel(devices, factMode); v != "" {
		out["nvidia.com/gpu.mode"] = v
	}
	if v := vendors.DominantLabel(devices, factMachine); v != "" {
		out["nvidia.com/gpu.machine"] = gfdSanitize(v)
	}
	out["nvidia.com/mig.capable"] = migCapableLabel(devices)

	if v := vendors.DominantLabel(devices, factDriverVersion); v != "" {
		major, minor, rev := splitVersion(v)
		out["nvidia.com/cuda.driver-version.full"] = v
		if major != "" {
			out["nvidia.com/cuda.driver-version.major"] = major
			out["nvidia.com/cuda.driver.major"] = major
		}
		if minor != "" {
			out["nvidia.com/cuda.driver-version.minor"] = minor
			out["nvidia.com/cuda.driver.minor"] = minor
		}
		if rev != "" {
			out["nvidia.com/cuda.driver-version.revision"] = rev
			out["nvidia.com/cuda.driver.rev"] = rev
		}
	}
	if v := vendors.DominantLabel(devices, factCUDAVersion); v != "" {
		major, minor, _ := splitVersion(v)
		out["nvidia.com/cuda.runtime-version.full"] = v
		if major != "" {
			out["nvidia.com/cuda.runtime-version.major"] = major
			out["nvidia.com/cuda.runtime.major"] = major
		}
		if minor != "" {
			out["nvidia.com/cuda.runtime-version.minor"] = minor
			out["nvidia.com/cuda.runtime.minor"] = minor
		}
	}
	return out
}

// NativeResources implements vendors.NativeResourceProvider.
func (a *Adapter) NativeResources() []string { return []string{nativeResource} }

// PCIMatch implements vendors.MatchDescriber.
func (a *Adapter) PCIMatch() vendors.PCIMatch {
	return vendors.PCIMatch{VendorIDs: []string{pciVendorID}, Classes: discovery.DisplayClasses}
}

// Collect implements vendors.Vendor.
func (a *Adapter) Collect(_ context.Context, devices []vendors.Device) ([]vendors.Metric, error) {
	out := make([]vendors.Metric, 0, len(devices)*12)
	for _, d := range devices {
		l := map[string]string{"device": fmt.Sprintf("%d", d.Index), "uuid": d.UUID, "model": d.Model}
		if bdf := smiBusID(d.BDF); bdf != "" {
			l["pci_bus_id"] = bdf
		}
		if v := d.Labels[factDriverVersion]; v != "" {
			l["DCGM_FI_DRIVER_VERSION"] = v
		}
		if d.MemoryMiB > 0 {
			out = append(out, vendors.Metric{Name: "accelerator_memory_total_bytes", Value: float64(d.MemoryMiB) * 1024 * 1024, Labels: l})
		}
		if d.Usage == nil {
			continue
		}
		u := d.Usage
		if u.MemoryUsedMiB >= 0 {
			out = append(out, vendors.Metric{Name: "accelerator_memory_used_bytes", Value: float64(u.MemoryUsedMiB) * 1024 * 1024, Labels: l})
		}
		addInt := func(name string, v int) {
			if v >= 0 {
				out = append(out, vendors.Metric{Name: name, Value: float64(v), Labels: l})
			}
		}
		addInt("accelerator_utilization_percent", u.UtilizationPct)
		addInt("accelerator_temperature_celsius", u.TemperatureC)
		addInt("accelerator_junction_temperature_celsius", u.JunctionTempC)
		addInt("accelerator_memory_temperature_celsius", u.MemoryTempC)
		addInt("accelerator_memory_copy_utilization_percent", u.MemoryCopyUtilPct)
		addInt("accelerator_pcie_link_width", u.PCIeLinkWidth)
		addInt("accelerator_pcie_link_gen", u.PCIeLinkGen)
		addInt("accelerator_retired_pages_pending", u.RetiredPagesPending)
		addInt("accelerator_xid_errors", u.XIDErrors)
		addInt("accelerator_ecc_uncorrected_total", u.ECCErrors)
		if u.SMClockMHz > 0 {
			out = append(out, vendors.Metric{Name: "accelerator_gpu_clock_mhz", Value: float64(u.SMClockMHz), Labels: l})
		}
		if u.MemoryClockMHz > 0 {
			out = append(out, vendors.Metric{Name: "accelerator_memory_clock_mhz", Value: float64(u.MemoryClockMHz), Labels: l})
		}
		if u.PowerWatts >= 0 {
			out = append(out, vendors.Metric{Name: "accelerator_power_watts", Value: u.PowerWatts, Labels: l})
		}
	}
	if len(out) == 0 {
		return nil, vendors.ErrUnsupported
	}
	return out, nil
}

// usage converts a query row to the shared telemetry struct.
func (r *smiRow) usage() *vendors.Usage {
	if r == nil {
		return nil
	}
	u := &vendors.Usage{
		MemoryUsedMiB:       r.memUsed,
		UtilizationPct:      r.util,
		TemperatureC:        r.temp,
		JunctionTempC:       -1,
		MemoryTempC:         r.memTemp,
		ECCErrors:           r.eccUncorrected,
		PowerWatts:          r.power,
		SMClockMHz:          r.smClock,
		MemoryClockMHz:      r.memClock,
		MemoryCopyUtilPct:   r.memUtil,
		PCIeLinkWidth:       r.pcieWidth,
		PCIeLinkGen:         r.pcieGen,
		RetiredPagesPending: r.retiredPending,
		XIDErrors:           -1,
	}
	if !anyUsage(u) {
		return nil
	}
	return u
}

func anyUsage(u *vendors.Usage) bool {
	return u.MemoryUsedMiB >= 0 || u.UtilizationPct >= 0 || u.TemperatureC >= 0 ||
		u.MemoryTempC >= 0 || u.ECCErrors >= 0 || u.PowerWatts >= 0 ||
		u.SMClockMHz >= 0 || u.MemoryClockMHz >= 0 || u.MemoryCopyUtilPct >= 0 ||
		u.PCIeLinkWidth >= 0 || u.PCIeLinkGen >= 0 || u.RetiredPagesPending >= 0
}

func (r *smiResult) lookup(uuid, bdf string, index int) *smiRow {
	if r == nil {
		return nil
	}
	if uuid != "" {
		if row, ok := r.byUUID[strings.ToLower(uuid)]; ok {
			return row
		}
	}
	if bdf != "" {
		if row, ok := r.byBDF[normalizeBDF(bdf)]; ok {
			return row
		}
	}
	if row, ok := r.byIndex[index]; ok {
		return row
	}
	return nil
}

// querySMI resolves and runs nvidia-smi. A missing or unusable binary is not
// fatal: identity and device nodes still come from procfs, so allocation keeps
// working and only telemetry/labels are empty. An empty hint disables telemetry
// probing entirely, which also keeps unit tests from executing a host binary;
// the operator always passes --sdk-path.
func querySMI(ctx context.Context, hint string) *smiResult {
	if strings.TrimSpace(hint) == "" {
		return nil
	}
	for _, tool := range resolveSMITools(hint) {
		rows, err := queryRows(ctx, tool)
		if err != nil || len(rows) == 0 {
			// A stale host nvidia-smi may exist while the driver-root copy is
			// the working one; try the next candidate instead of giving up.
			continue
		}
		res := newSMIResult(rows)
		res.cudaVersion = queryCUDAVersion(ctx, tool)
		return res
	}
	return nil
}

func newSMIResult(rows []smiRow) *smiResult {
	res := &smiResult{
		byUUID:  map[string]*smiRow{},
		byBDF:   map[string]*smiRow{},
		byIndex: map[int]*smiRow{},
	}
	for i := range rows {
		row := &rows[i]
		if row.uuid != "" {
			res.byUUID[strings.ToLower(row.uuid)] = row
		}
		if row.bdf != "" {
			res.byBDF[normalizeBDF(row.bdf)] = row
		}
		if row.index >= 0 {
			res.byIndex[row.index] = row
		}
	}
	return res
}

func queryRows(ctx context.Context, tool smiTool) ([]smiRow, error) {
	var lastErr error
	for _, fields := range [][]string{smiFieldsAll, smiFieldsCommon, smiFieldsMin} {
		out, err := runSMI(ctx, tool,
			"--query-gpu="+strings.Join(fields, ","),
			"--format=csv,noheader,nounits")
		if err != nil && strings.TrimSpace(out) == "" {
			lastErr = err
			continue
		}
		if rows := parseSMIRows(out, fields); len(rows) > 0 {
			return rows, nil
		}
		if lastErr == nil {
			lastErr = fmt.Errorf("nvidia-smi returned no usable rows")
		}
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("nvidia-smi query failed")
	}
	return nil, lastErr
}

func queryCUDAVersion(ctx context.Context, tool smiTool) string {
	out, err := runSMI(ctx, tool)
	if err != nil && strings.TrimSpace(out) == "" {
		return ""
	}
	const marker = "CUDA Version:"
	i := strings.Index(out, marker)
	if i < 0 {
		return ""
	}
	s := strings.TrimSpace(out[i+len(marker):])
	if j := strings.IndexAny(s, " \t\r\n|"); j >= 0 {
		s = s[:j]
	}
	return s
}

func runSMI(ctx context.Context, tool smiTool, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, tool.path, args...)
	cmd.Env = envWithLibPath(tool.libPath)
	out, err := cmd.Output()
	if err != nil {
		return string(out), fmt.Errorf("run %s %v: %w", tool.path, args, err)
	}
	return string(out), nil
}

// envWithLibPath prepends the driver's library directory. The agent image does
// not contain libnvidia-ml.so; the driver root does. Duplicate LD_LIBRARY_PATH
// entries are removed because Go's exec deduplication keeps only the last one,
// which would otherwise clobber the prefix we just added.
func envWithLibPath(libPath string) []string {
	env := os.Environ()
	if libPath == "" {
		return env
	}
	out := make([]string, 0, len(env)+1)
	for _, e := range env {
		if strings.HasPrefix(e, "LD_LIBRARY_PATH=") {
			continue
		}
		out = append(out, e)
	}
	if cur := os.Getenv("LD_LIBRARY_PATH"); cur != "" {
		libPath += ":" + cur
	}
	return append(out, "LD_LIBRARY_PATH="+libPath)
}

func resolveSMITools(hint string) []smiTool {
	seen := map[string]bool{}
	candidates := make([]string, 0, 8)
	add := func(p string) {
		if p != "" && !seen[p] {
			seen[p] = true
			candidates = append(candidates, p)
		}
	}
	if hint != "" {
		if filepath.Base(hint) == smiName {
			add(hint)
		}
		add(filepath.Join(filepath.Dir(hint), smiName))
	}
	// Prefer the GPU Operator driver root over host-installed copies: it is the
	// copy the official operator validates, and it carries its own libraries.
	// A stale /usr/local/bin/nvidia-smi is still tried last.
	add("/run/nvidia/driver/usr/bin/nvidia-smi")
	add("/opt/nvidia/driver/usr/bin/nvidia-smi")
	add("/usr/local/nvidia/bin/nvidia-smi")
	add("/usr/bin/nvidia-smi")
	add("/usr/local/bin/nvidia-smi")

	out := make([]smiTool, 0, len(candidates))
	for _, p := range candidates {
		if discovery.Exists(p) {
			out = append(out, smiTool{path: p, libPath: driverLibPath(p)})
		}
	}
	return out
}

// driverLibPath returns the driver root's library directories for a binary that
// lives under that root. A host-installed driver needs no extra path: its
// libraries are already in the loader's default search path.
func driverLibPath(bin string) string {
	for _, root := range []string{"/run/nvidia/driver", "/opt/nvidia/driver", "/usr/local/nvidia"} {
		if !strings.HasPrefix(bin, root+"/") {
			continue
		}
		dirs := make([]string, 0, 4)
		for _, rel := range []string{
			"usr/lib/x86_64-linux-gnu",
			"usr/lib64",
			"lib64",
			"lib/x86_64-linux-gnu",
		} {
			p := filepath.Join(root, rel)
			if discovery.Exists(p) {
				dirs = append(dirs, p)
			}
		}
		return strings.Join(dirs, ":")
	}
	return ""
}

func parseSMIRows(text string, fields []string) []smiRow {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil
	}
	reader := csv.NewReader(strings.NewReader(text))
	reader.FieldsPerRecord = -1
	records, err := reader.ReadAll()
	if err != nil {
		return nil
	}
	idx := make(map[string]int, len(fields))
	for i, f := range fields {
		idx[f] = i
	}
	cell := func(r []string, name string) string {
		i, ok := idx[name]
		if !ok || i >= len(r) {
			return ""
		}
		return strings.TrimSpace(r[i])
	}

	out := make([]smiRow, 0, len(records))
	for _, r := range records {
		if len(r) == 0 {
			continue
		}
		row := smiRow{
			index:          -1,
			memTotal:       -1,
			memUsed:        -1,
			util:           -1,
			memUtil:        -1,
			temp:           -1,
			memTemp:        -1,
			power:          -1,
			smClock:        -1,
			memClock:       -1,
			eccUncorrected: -1,
			retiredPending: -1,
			pcieGen:        -1,
			pcieWidth:      -1,
			computeMajor:   -1,
			computeMinor:   -1,
		}
		row.uuid = cell(r, "uuid")
		row.name = cell(r, "name")
		row.bdf = cell(r, "pci.bus_id")
		row.driverVersion = cell(r, "driver_version")
		if v, ok := intOpt(cell(r, "index")); ok {
			row.index = v
		}
		if row.uuid == "" && row.index < 0 {
			continue
		}
		if v, ok := intOpt(cell(r, "memory.total")); ok {
			row.memTotal = v
		}
		if v, ok := intOpt(cell(r, "memory.used")); ok {
			row.memUsed = v
		}
		if v, ok := intOpt(cell(r, "utilization.gpu")); ok {
			row.util = v
		}
		if v, ok := intOpt(cell(r, "utilization.memory")); ok {
			row.memUtil = v
		}
		if v, ok := intOpt(cell(r, "temperature.gpu")); ok {
			row.temp = v
		}
		if v, ok := intOpt(cell(r, "temperature.memory")); ok {
			row.memTemp = v
		}
		if v, ok := floatOpt(cell(r, "power.draw")); ok {
			row.power = v
		}
		if v, ok := intOpt(cell(r, "clocks.sm")); ok {
			row.smClock = v
		}
		if v, ok := intOpt(cell(r, "clocks.mem")); ok {
			row.memClock = v
		}
		if v, ok := intOpt(cell(r, "ecc.errors.uncorrected.volatile.total")); ok {
			row.eccUncorrected = v
		}
		// retired_pages.pending is a Yes/No flag on current drivers, not a count.
		rawRetired := cell(r, "retired_pages.pending")
		if v, ok := intOpt(rawRetired); ok {
			row.retiredPending = v
		} else if v, ok := boolFlagOpt(rawRetired); ok {
			row.retiredPending = v
		}
		if v, ok := intOpt(cell(r, "pcie.link.gen.current")); ok {
			row.pcieGen = v
		}
		if v, ok := intOpt(cell(r, "pcie.link.width.current")); ok {
			row.pcieWidth = v
		}
		if maj, min, ok := parseComputeCap(cell(r, "compute_cap")); ok {
			row.computeMajor, row.computeMinor = maj, min
		}
		if mode := cleanCell(cell(r, "mig.mode.current")); mode != "" {
			row.migCapable = true
			row.migActive = strings.HasPrefix(strings.ToLower(mode), "enabled")
		}
		out = append(out, row)
	}
	return out
}

func intOpt(s string) (int, bool) {
	s = cleanCell(s)
	if s == "" {
		return 0, false
	}
	if i := strings.IndexAny(s, " \t"); i > 0 {
		s = s[:i]
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return 0, false
	}
	return n, true
}

func floatOpt(s string) (float64, bool) {
	s = cleanCell(s)
	if s == "" {
		return 0, false
	}
	if i := strings.IndexAny(s, " \t"); i > 0 {
		s = s[:i]
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0, false
	}
	return f, true
}

// boolFlagOpt decodes nvidia-smi's Yes/No query fields (for example
// retired_pages.pending) into 0/1. It is not a count: a "Yes" only says that at
// least one page is pending.
func boolFlagOpt(s string) (int, bool) {
	s = cleanCell(s)
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "yes", "true", "enabled":
		return 1, true
	case "no", "false", "disabled":
		return 0, true
	}
	return 0, false
}

// cleanCell normalises nvidia-smi's several spellings of "no value", including
// the bracketed form and the deprecated/unsupported text some drivers emit.
func cleanCell(s string) string {
	s = strings.TrimSpace(strings.Trim(strings.TrimSpace(s), "[]"))
	if s == "" {
		return ""
	}
	low := strings.ToLower(s)
	for _, marker := range []string{"n/a", "not supported", "not available", "deprecated", "unknown"} {
		if strings.Contains(low, marker) {
			return ""
		}
	}
	return s
}

func parseComputeCap(s string) (major, minor int, ok bool) {
	s = cleanCell(s)
	if s == "" {
		return 0, 0, false
	}
	parts := strings.SplitN(s, ".", 2)
	maj, err := strconv.Atoi(strings.TrimSpace(parts[0]))
	if err != nil {
		return 0, 0, false
	}
	min := 0
	if len(parts) == 2 {
		if v, err := strconv.Atoi(strings.TrimSpace(parts[1])); err == nil {
			min = v
		}
	}
	return maj, min, true
}

func readProcInfo(procRoot string) map[string]procInfo {
	base := filepath.Join(procRoot, "driver", "nvidia", "gpus")
	entries, err := os.ReadDir(base)
	if err != nil {
		return nil
	}
	out := make(map[string]procInfo, len(entries))
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		raw, err := discovery.ReadFileTrim(filepath.Join(base, e.Name(), "information"))
		if err != nil {
			continue
		}
		info := procInfo{bdf: normalizeBDF(e.Name()), minor: -1}
		for _, line := range strings.Split(raw, "\n") {
			kv := strings.SplitN(line, ":", 2)
			if len(kv) != 2 {
				continue
			}
			key := strings.ToLower(strings.TrimSpace(kv[0]))
			val := strings.TrimSpace(kv[1])
			switch key {
			case "model":
				info.model = val
			case "gpu uuid":
				info.uuid = val
			case "device minor":
				if n, ok := firstInt(val); ok {
					info.minor = n
				}
			case "bus location":
				if looksLikeBDF(val) {
					info.bdf = normalizeBDF(val)
				}
			}
		}
		if info.bdf == "" {
			continue
		}
		out[info.bdf] = info
	}
	return out
}

func firstInt(s string) (int, bool) {
	f := strings.Fields(strings.TrimSpace(s))
	if len(f) == 0 {
		return 0, false
	}
	n, err := strconv.Atoi(f[0])
	if err != nil {
		return 0, false
	}
	return n, true
}

// readCDI maps a device name (GPU UUID) to its qualified CDI device name. root
// may be a colon-separated search path because containerd's default CDI spec
// directories are /etc/cdi and /var/run/cdi. Both JSON and YAML specs are read:
// the GPU Operator device plugin writes JSON under /var/run/cdi, while
// `nvidia-ctk cdi generate` commonly writes /etc/cdi/nvidia.yaml.
//
// More than one NVIDIA spec can describe the same GPU. The device plugin's
// k8s.device-plugin.nvidia.com/gpu is preferred because it is the spec the
// official allocation path uses; the toolkit's management spec is the fallback.
// Non-NVIDIA CDI specs are ignored so a mixed node cannot bind our UUID to
// another vendor's device.
func readCDI(root string) map[string]string {
	if root == "" {
		return nil
	}
	type hit struct {
		qualified string
		rank      int
	}
	hits := map[string]hit{}
	for _, dir := range strings.Split(root, ":") {
		dir = strings.TrimSpace(dir)
		if dir == "" {
			continue
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			name := strings.ToLower(e.Name())
			if !strings.HasSuffix(name, ".json") && !strings.HasSuffix(name, ".yaml") && !strings.HasSuffix(name, ".yml") {
				continue
			}
			raw, err := os.ReadFile(filepath.Join(dir, e.Name()))
			if err != nil {
				continue
			}
			var spec struct {
				Kind    string `json:"kind"`
				Devices []struct {
					Name string `json:"name"`
				} `json:"devices"`
			}
			// sigs.k8s.io/yaml converts YAML to JSON and honours json tags, so
			// this parses the toolkit's JSON spec as well.
			if err := yaml.Unmarshal(raw, &spec); err != nil || spec.Kind == "" {
				continue
			}
			rank := cdiKindRank(spec.Kind)
			if rank == 0 {
				continue
			}
			for _, dev := range spec.Devices {
				key := strings.ToLower(dev.Name)
				if key == "" {
					continue
				}
				if cur, ok := hits[key]; ok && cur.rank >= rank {
					continue
				}
				hits[key] = hit{qualified: spec.Kind + "=" + dev.Name, rank: rank}
			}
		}
	}
	if len(hits) == 0 {
		return nil
	}
	out := make(map[string]string, len(hits))
	for key, h := range hits {
		out[key] = h.qualified
	}
	return out
}

func cdiKindRank(kind string) int {
	switch kind {
	case "k8s.device-plugin.nvidia.com/gpu":
		return 3
	case "management.nvidia.com/gpu":
		return 2
	}
	lower := strings.ToLower(kind)
	if strings.Contains(lower, "nvidia") && strings.Contains(lower, "gpu") {
		return 1
	}
	return 0
}

func readMachine(sysRoot string) string {
	v, _ := discovery.ReadFileTrim(filepath.Join(sysRoot, "class", "dmi", "id", "product_name"))
	return v
}

func migCapableLabel(devices []vendors.Device) string {
	for _, d := range devices {
		if d.Labels[factMIGCapable] == "true" {
			return "true"
		}
	}
	return "false"
}

// normalizeBDF reduces nvidia-smi's eight-digit PCI domain ("00000000:01:00.0")
// to the four-digit form sysfs and procfs use ("0000:01:00.0").
func normalizeBDF(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	if s == "" {
		return ""
	}
	if i := strings.IndexByte(s, ':'); i == 8 {
		s = s[4:]
	}
	return s
}

// smiBusID is the reverse: the eight-digit form nvidia-smi and DCGM print in the
// pci_bus_id label.
func smiBusID(bdf string) string {
	b := normalizeBDF(bdf)
	if len(b) > 0 && strings.Count(b, ":") == 2 {
		if i := strings.IndexByte(b, ':'); i == 4 {
			return "0000" + b
		}
	}
	return b
}

func looksLikeBDF(s string) bool {
	s = strings.TrimSpace(s)
	return len(s) >= 12 && strings.Count(s, ":") == 2 && strings.Contains(s, ".")
}

// familyFor maps the compute capability to GFD's architecture name, falling
// back to the model when a driver does not report compute_cap.
func familyFor(major, minor int, model string) string {
	switch {
	case major >= 10:
		return "blackwell"
	case major == 9:
		return "hopper"
	case major == 8:
		if minor == 9 {
			return "ada"
		}
		return "ampere"
	case major == 7:
		if minor == 5 {
			return "turing"
		}
		return "volta"
	case major == 6:
		return "pascal"
	case major == 5:
		return "maxwell"
	}

	m := strings.ToUpper(model)
	switch {
	case strings.Contains(m, "B200"), strings.Contains(m, "B300"),
		strings.Contains(m, "GB200"), strings.Contains(m, "RTX 50"):
		return "blackwell"
	case strings.Contains(m, "H100"), strings.Contains(m, "H200"),
		strings.Contains(m, "H800"), strings.Contains(m, "H20"),
		strings.Contains(m, "GH200"):
		return "hopper"
	case strings.Contains(m, "L4"), strings.Contains(m, "L40"),
		strings.Contains(m, "RTX 40"), strings.Contains(m, "RTX 6000 ADA"):
		return "ada"
	case strings.Contains(m, "A100"), strings.Contains(m, "A30"), strings.Contains(m, "A800"),
		strings.Contains(m, "A10"), strings.Contains(m, "RTX 30"):
		return "ampere"
	case strings.Contains(m, "T4"), strings.Contains(m, "RTX 20"),
		strings.Contains(m, "GTX 16"), strings.Contains(m, "QUADRO RTX"):
		return "turing"
	case strings.Contains(m, "V100"):
		return "volta"
	case strings.Contains(m, "P100"), strings.Contains(m, "P40"),
		strings.Contains(m, "GTX 10"):
		return "pascal"
	}
	return ""
}

// modeForModel mirrors GFD's graphics/compute split. nvidia-smi's display_mode
// query is deprecated on current drivers, so the model family is the reliable
// signal.
func modeForModel(model string) string {
	m := strings.ToUpper(model)
	switch {
	case strings.Contains(m, "GEFORCE"), strings.Contains(m, "RTX"),
		strings.Contains(m, "QUADRO"), strings.Contains(m, "TITAN"),
		strings.Contains(m, "GTX"):
		return "graphics"
	case m != "":
		return "compute"
	}
	return ""
}

// normalizeSKU strips trailing MIG/PCI suffixes: "NVIDIA A100-SXM4-80GB" -> "A100".
func normalizeSKU(model string) string {
	m := strings.ToUpper(strings.TrimSpace(model))
	m = strings.TrimPrefix(m, "NVIDIA ")
	if i := strings.IndexAny(m, "- "); i > 0 {
		m = m[:i]
	}
	return m
}

// gfdSanitize follows GPU Feature Discovery's label-value rule: every run of
// characters that is not alphanumeric, '-', '_' or '.' becomes a single '-'.
// That is why the official product label is NVIDIA-GeForce-RTX-5070-Ti and the
// machine label for "Standard PC (Q35 + ICH9, 2009)" is
// Standard-PC-Q35-ICH9-2009, not a string of doubled dashes.
func gfdSanitize(v string) string {
	v = strings.TrimSpace(v)
	out := make([]rune, 0, len(v))
	lastDash := false
	for _, r := range v {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9',
			r == '-', r == '_', r == '.':
			out = append(out, r)
			lastDash = false
		default:
			if lastDash {
				continue
			}
			out = append(out, '-')
			lastDash = true
		}
	}
	s := strings.Trim(string(out), "-._")
	if len(s) > 63 {
		s = strings.TrimRight(s[:63], "-._")
	}
	return s
}

// splitVersion splits "595.91.07" / "13.2" without dropping a leading zero in
// the revision ("07" must stay "07").
func splitVersion(v string) (major, minor, revision string) {
	parts := strings.SplitN(strings.TrimSpace(v), ".", 3)
	if len(parts) > 0 {
		major = parts[0]
	}
	if len(parts) > 1 {
		minor = parts[1]
	}
	if len(parts) > 2 {
		revision = parts[2]
	}
	return major, minor, revision
}

func boolStr(b bool) string {
	if b {
		return "true"
	}
	return "false"
}
