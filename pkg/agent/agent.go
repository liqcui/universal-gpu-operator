// Package agent is the node-side pipeline: one discovery snapshot feeding every
// publisher.
//
// The ordering is the design: discover -> detect vendors -> validate driver ->
// ensure runtime -> enumerate -> publish. A vendor that fails at any step is
// marked not-ready and skipped; it never stops the other vendors on the node.
package agent

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/klog/v2"

	"github.com/liqcui/universal-gpu-operator/pkg/deviceplugin"
	"github.com/liqcui/universal-gpu-operator/pkg/discovery"
	"github.com/liqcui/universal-gpu-operator/pkg/driver"
	"github.com/liqcui/universal-gpu-operator/pkg/labeler"
	"github.com/liqcui/universal-gpu-operator/pkg/metrics"
	"github.com/liqcui/universal-gpu-operator/pkg/resource"
	"github.com/liqcui/universal-gpu-operator/pkg/topology"
	"github.com/liqcui/universal-gpu-operator/pkg/vendors"
)

// Config is the resolved runtime configuration.
type Config struct {
	NodeName        string
	DevicePluginDir string
	DevRoot         string
	SysRoot         string
	ProcRoot        string
	SDKPath         string
	MetricsAddr     string
	// CDIRoot is where the container runtime looks for CDI specs. Adapters that
	// can express allocation through CDI (NVIDIA) read it here; empty disables
	// the CDI path and leaves raw device nodes as the only option.
	CDIRoot string
	// PodResourcesSocket is kubelet's PodResources API unix socket. Empty or
	// absent disables pod/allocation metrics; it never blocks discovery.
	PodResourcesSocket string
	Period             time.Duration
	AllocateEnv        []string
	UnifiedResource    string
	// ResourceMode is "native" (default) or "unified". It decides which names the
	// node advertises; a card is advertised under exactly one of them.
	ResourceMode string
	// DisabledVendors is the set of vendor IDs to ignore entirely. Derived from
	// policy spec.vendors[*].enabled=false and passed as a flag so the agent
	// needs no API access.
	DisabledVendors []string
	// MinDriverVersions is spec.driver.minVersions, flattened into
	// "--driver-min-version <vendor>=<version>" flags for the same reason.
	MinDriverVersions map[string]string
	// VendorDriverModes is spec.vendors[*].driverMode, flattened into
	// "--vendor-driver-mode <vendor>=<mode>". Same reason again: no API access.
	VendorDriverModes map[string]string
	// DriverMode is "validate" (default) or "managed". managed is accepted by the
	// flag parser only to produce a clear refusal (ADR-0005).
	DriverMode    string
	WriteProfile  bool
	WriteTopology bool
	WriteLabels   bool
	// SkipRuntimeGate lets a vendor be enumerated even when its container-runtime
	// integration is missing. Set from spec.components.runtime.state=disabled/
	// ignored: the operator then advertises capacity for a vendor whose workloads
	// may fail to start, which is the operator's explicit choice, not an accident.
	// The runtime problem is still reported in the profile.
	SkipRuntimeGate bool
	// PatchCondition makes this process the single writer of the
	// AcceleratorReady node condition. It requires nodes/status update and is
	// enabled only on the accelerator-node role; the labeler runs on every node
	// but must not contend for the same status subresource (and has no RBAC for
	// it), which is how the condition silently never updated in the old build.
	PatchCondition  bool
	RunDevicePlugin bool
}

// DefaultConfig returns production defaults.
func DefaultConfig() Config {
	return Config{
		DevicePluginDir:    "/var/lib/kubelet/device-plugins",
		DevRoot:            "/dev",
		SysRoot:            "/sys",
		ProcRoot:           "/proc",
		MetricsAddr:        ":9403",
		CDIRoot:            "/var/run/cdi:/etc/cdi",
		PodResourcesSocket: "/var/lib/kubelet/pod-resources/kubelet.sock",
		Period:             15 * time.Second,
		UnifiedResource:    resource.Unified,
		// native is the default: the resource name is what carries vendor (and
		// often SKU) semantics, and a service pinned to nvidia.com/gpu must not
		// silently land on a PPU.
		ResourceMode:    ModeNative,
		WriteProfile:    true,
		WriteTopology:   true,
		WriteLabels:     true,
		PatchCondition:  true,
		RunDevicePlugin: true,
	}
}

// VendorState is one vendor's outcome for this cycle.
type VendorState struct {
	ID      vendors.ID
	Ready   bool
	Reason  string
	Driver  vendors.DriverInfo
	Runtime vendors.RuntimeInfo
	Devices []vendors.Device
}

// Agent runs the pipeline.
type Agent struct {
	cfg Config
	k8s kubernetes.Interface
	dp  *deviceplugin.Manager
	exp *metrics.Exporter
	pat *labeler.Patcher

	// lastTopology is the fingerprint of the last annotation this process wrote.
	// Without it the annotation would be patched every cycle just because
	// GeneratedAt moved (see topology.Fingerprint).
	lastTopology string

	// dyn is the lazily built dynamic client used for the profile CRD.
	dyn dynamic.Interface
}

// New builds an agent. Cluster access is optional so that the device plugin can
// be exercised on a node without API access.
func New(cfg Config, k8s kubernetes.Interface) *Agent {
	if cfg.Period <= 0 {
		cfg.Period = 15 * time.Second
	}
	if cfg.UnifiedResource == "" {
		cfg.UnifiedResource = resource.Unified
	}
	// Resolve the node name here, not in Run: the labeler and the profile writer
	// capture it at construction, so filling it in later leaves them with "" and
	// every patch fails with a confusing 404. The DaemonSet always sets NODE_NAME,
	// but an agent started by hand must work too.
	if cfg.NodeName == "" {
		cfg.NodeName, _ = os.Hostname()
	}
	a := &Agent{cfg: cfg, k8s: k8s, exp: metrics.New()}
	if cfg.RunDevicePlugin {
		a.dp = deviceplugin.NewManager(cfg.DevicePluginDir, cfg.AllocateEnv)
	}
	if k8s != nil {
		a.pat = &labeler.Patcher{Client: k8s, NodeName: cfg.NodeName}
	}
	return a
}

// Run blocks until ctx is cancelled.
func (a *Agent) Run(ctx context.Context) error {
	if a.cfg.MetricsAddr != "" {
		go a.serveMetrics(ctx)
	}

	klog.Infof("agent starting: node=%s period=%s unified=%s native=%v",
		a.cfg.NodeName, a.cfg.Period, a.cfg.UnifiedResource, a.cfg.ResourceMode != ModeUnified)

	ticker := time.NewTicker(a.cfg.Period)
	defer ticker.Stop()

	for {
		if err := a.cycle(ctx); err != nil {
			klog.Errorf("cycle: %v", err)
		}
		select {
		case <-ctx.Done():
			if a.dp != nil {
				a.dp.Stop()
			}
			return nil
		case <-ticker.C:
		}
	}
}

// cycle is one full pipeline pass.
func (a *Agent) cycle(ctx context.Context) error {
	snap := discovery.Discover(discovery.Options{
		ProcRoot: a.cfg.ProcRoot,
		SysRoot:  a.cfg.SysRoot,
		DevRoot:  a.cfg.DevRoot,
	})

	states := a.evaluate(ctx, snap)
	devices, byResource := a.merge(states)

	if a.dp != nil {
		if err := a.dp.Sync(ctx, byResource); err != nil {
			// Do NOT return: the device plugin is one publisher among five. A
			// failed socket bind (read-only mount, kubelet dir not shared, a
			// leftover socket owned by another user) used to skip labels, metrics,
			// topology and the profile as well — so the node looked completely
			// dead when only allocation was broken, and the metrics one would
			// actually debug it with were missing too.
			klog.Errorf("device plugin sync: %v", err)
		}
	}

	a.publish(ctx, snap, states, devices)
	return nil
}

// evaluate runs each detected vendor through driver → runtime → enumerate.
func (a *Agent) evaluate(ctx context.Context, snap *discovery.Snapshot) []VendorState {
	detected := vendors.Detect(snap)
	states := make([]VendorState, 0, len(detected))

	for _, v := range detected {
		st := VendorState{ID: v.ID()}

		if containsString(a.cfg.DisabledVendors, string(v.ID())) {
			continue
		}

		// Managed driver installation is not implemented for any vendor. Refuse
		// loudly instead of silently falling back to validation, so that nobody
		// believes the driver is being provisioned by the operator. A per-vendor
		// override wins over the cluster default.
		mode := a.cfg.DriverMode
		if perVendor, ok := a.cfg.VendorDriverModes[string(v.ID())]; ok && perVendor != "" {
			mode = perVendor
		}
		if mode == "managed" {
			st.Ready = false
			st.Reason = "DriverInstallNotImplemented: this build validates the host driver only"
			states = append(states, st)
			continue
		}

		in := vendors.EnumerateInput{
			Node:      vendors.NodeContext{NodeName: a.cfg.NodeName},
			Discovery: snap,
			DevRoot:   a.cfg.DevRoot,
			SysRoot:   a.cfg.SysRoot,
			ProcRoot:  a.cfg.ProcRoot,
			SMIPath:   a.cfg.SDKPath,
			CDIRoot:   a.cfg.CDIRoot,
		}

		driverProvider := v.Driver()
		if min := a.cfg.MinDriverVersions[string(v.ID())]; min != "" {
			// The requirement comes from the policy, the inspection from the
			// adapter; wrapping keeps both owners honest.
			driverProvider = driver.MinVersion{Inner: driverProvider, Min: min}
		}

		drv, err := driverProvider.Validate(ctx, vendors.ValidateInput{
			Node:      in.Node,
			Discovery: snap,
			SysRoot:   a.cfg.SysRoot,
			ProcRoot:  a.cfg.ProcRoot,
			DevRoot:   a.cfg.DevRoot,
		})
		st.Driver = drv
		if err != nil || !drv.Ready {
			st.Ready = false
			st.Reason = "DriverNotReady"
			if drv.Message != "" {
				st.Reason = "DriverNotReady: " + drv.Message
			}
			states = append(states, st)
			continue
		}

		if v.Runtime().Required() {
			rtm, err := v.Runtime().Ensure(ctx, vendors.RuntimeInput{
				Node:      in.Node,
				Discovery: snap,
				SysRoot:   a.cfg.SysRoot,
			})
			st.Runtime = rtm
			if a.runtimeBlocksVendor(rtm, err) {
				st.Ready = false
				st.Reason = "RuntimeNotReady"
				if rtm.Message != "" {
					st.Reason = "RuntimeNotReady: " + rtm.Message
				}
				states = append(states, st)
				continue
			}
			if err != nil || !rtm.Ready {
				// The gate was explicitly waived. Keep the reason visible on an
				// otherwise-ready vendor so the Profile still explains why a
				// workload on this node might not see the driver libraries.
				klog.Warningf("vendor %s: runtime not ready but the gate is waived (components.runtime.state): %s",
					v.ID(), rtm.Message)
				st.Reason = "RuntimeWaived: " + rtm.Message
			}
		}

		devices, err := v.Enumerate(ctx, in)
		if err != nil {
			st.Ready = false
			st.Reason = "EnumerateFailed: " + err.Error()
			states = append(states, st)
			continue
		}

		st.Devices = devices
		st.Ready = true
		states = append(states, st)
	}

	return states
}

// runtimeBlocksVendor decides whether a missing runtime stops enumeration.
//
// Default is yes: a container that starts without the vendor's runtime cannot open
// the device, so advertising capacity only moves the failure to the workload.
// SkipRuntimeGate exists so a policy can say "I know, advertise anyway" — and it
// has to be an explicit flag, because the alternative (silently ignoring the
// policy) is exactly the kind of dead knob this operator has been getting rid of.
func (a *Agent) runtimeBlocksVendor(rtm vendors.RuntimeInfo, err error) bool {
	if a.cfg.SkipRuntimeGate {
		return false
	}
	return err != nil || !rtm.Ready
}

// Resource modes. The string values match the CRD enum.
const (
	ModeNative  = "native"
	ModeUnified = "unified"
)

// merge flattens vendor results and builds the per-resource device lists.
//
// The invariant that matters: **one card, one resource name**. Advertising the
// same card under nvidia.com/gpu and accelerator.com/gpu makes kubelet account for
// two units, and then two pods — each asking for a different name — can be handed
// the same card. Earlier versions did exactly that; this function is the fix.
//
// In native mode each device contributes the name it declares (per-card
// gpu.intel.com/i915 vs .../xe, or a SKU-specific Ascend name), falling back to the
// adapter's own default. In unified mode every card contributes exactly one name:
// the unified resource.
func (a *Agent) merge(states []VendorState) ([]vendors.Device, map[string][]vendors.Device) {
	all := make([]vendors.Device, 0, 16)
	byResource := map[string][]vendors.Device{}

	for _, st := range states {
		if !st.Ready {
			continue
		}
		all = append(all, st.Devices...)
		for _, d := range st.Devices {
			name := a.resourceNameFor(st.ID, d)
			if name == "" {
				// A vendor with no resource name cannot be advertised at all; the
				// profile still reports its devices so the gap is visible.
				continue
			}
			byResource[name] = append(byResource[name], d)
		}
	}

	// No devices means no endpoints at all: Manager.Sync retires the ones that
	// existed, the sockets disappear, and kubelet drops the stale capacity. The
	// alternative (publishing a resource with 0 devices) keeps a name alive that
	// nothing serves, which is how pods end up Pending with "insufficient" on a
	// node that appears to have the resource.
	return all, byResource
}

// resourceNameFor decides the single name a card is advertised under.
func (a *Agent) resourceNameFor(id vendors.ID, d vendors.Device) string {
	if a.cfg.ResourceMode == ModeUnified {
		return a.cfg.UnifiedResource
	}
	if d.NativeResource != "" {
		return d.NativeResource
	}
	return vendors.DefaultNativeResource(id)
}

// publish fans the snapshot out to labels, metrics, topology and the profile.
func (a *Agent) publish(ctx context.Context, snap *discovery.Snapshot, states []VendorState, devices []vendors.Device) {
	vendorReady := map[vendors.ID]bool{}
	vendorErr := map[vendors.ID]string{}
	detected := make([]vendors.ID, 0, len(states))
	for _, st := range states {
		vendorReady[st.ID] = st.Ready
		detected = append(detected, st.ID)
		if !st.Ready {
			vendorErr[st.ID] = st.Reason
		}
	}

	vendorLabels := map[string]string{}
	driverVersion := ""
	for _, st := range states {
		if !st.Ready {
			continue
		}
		if v, ok := vendors.Get(st.ID); ok {
			for k, val := range v.Labels(st.Devices) {
				if k != "" && val != "" {
					vendorLabels[k] = val
				}
			}
		}
		if driverVersion == "" && st.Driver.Version != "" {
			driverVersion = st.Driver.Version
		}
	}
	if driverVersion != "" {
		vendorLabels["accelerator.com/driver-version"] = driverVersion
	}

	in := labeler.Input{
		Devices:      devices,
		PCI:          snap.PCI,
		Detected:     detected,
		VendorReady:  vendorReady,
		VendorLabels: vendorLabels,
		Incomplete:   anyVendorFailed(states),
	}

	collected, err := collectMetrics(ctx, states)
	if err != nil {
		klog.V(4).Infof("collect metrics: %v", err)
	}
	var allocations map[string]metrics.PodRef
	if a.cfg.MetricsAddr != "" {
		if m, err := listPodResources(ctx, a.cfg.PodResourcesSocket); err != nil {
			klog.V(3).Infof("pod resources: %v", err)
		} else {
			allocations = m
		}
	}
	a.exp.Set(metrics.Snapshot{
		Devices:     devices,
		Metrics:     collected,
		VendorReady: vendorReady,
		VendorError: vendorErr,
		NodeName:    a.cfg.NodeName,
		Allocations: allocations,
	})

	if a.k8s != nil && a.cfg.WriteTopology {
		report := topology.Build(devices)
		if fp := topology.Fingerprint(report); fp != a.lastTopology {
			if err := topology.Annotate(ctx, a.k8s, a.cfg.NodeName, report); err != nil {
				// Do not update lastTopology on failure: the next cycle retries.
				klog.Errorf("topology: %v", err)
			} else {
				a.lastTopology = fp
			}
		}
	}

	if a.k8s != nil && a.cfg.WriteProfile {
		if err := a.writeProfile(ctx, snap, states); err != nil {
			// Profile is not on the data path: a failure here must not stop
			// allocation. Log once per cycle at reduced verbosity.
			klog.V(2).Infof("profile write: %v", err)
		}
	}

	// The condition patch is also the node read: it returns the labels it saw, so
	// the labeler can correct drift without a second API call. That is why labels
	// are synced after it, not before.
	observed := a.patchCondition(ctx, states, devices)
	if a.pat != nil && a.cfg.WriteLabels {
		if err := a.pat.Sync(ctx, in, observed); err != nil {
			klog.Errorf("label sync: %v", err)
		}
	}
}

// patchCondition publishes AcceleratorReady and returns the node's live metadata as
// read during that call, so the label writer can correct drift and retract retired
// keys without a second API call.
func (a *Agent) patchCondition(ctx context.Context, states []VendorState, devices []vendors.Device) labeler.Observed {
	if a.k8s == nil || !a.cfg.PatchCondition {
		return labeler.Observed{}
	}

	status := corev1.ConditionFalse
	reason := "DriverNotReady"
	message := ""

	switch {
	case len(states) == 0:
		// Not a failure: compute nodes legitimately have no accelerator.
		status, reason, message = corev1.ConditionUnknown, "NoAcceleratorHardware", "no accelerator PCI functions on this node"
	case !allVendorsReady(states):
		for _, st := range states {
			if !st.Ready {
				reason = firstReasonToken(st.Reason)
				message = "vendor " + string(st.ID) + " is not ready: " + st.Reason
				break
			}
		}
	case len(vendors.Allocatable(devices)) == 0 && len(devices) > 0:
		// Hardware enumerated but nothing may be handed out. Reporting
		// "DriverNotReady" here (the old behaviour) sends the reader to the wrong
		// subsystem: the driver is fine, the cards are not.
		status, reason, message = corev1.ConditionFalse, "NoAllocatableDevice",
			fmt.Sprintf("%d device(s) enumerated but none healthy enough to advertise", len(devices))
	default:
		status, reason, message = corev1.ConditionTrue, "Ready", ""
	}

	labels, managed, err := labeler.PatchCondition(ctx, a.k8s, a.cfg.NodeName, status, reason, message)
	if err != nil {
		klog.V(3).Infof("patch condition: %v", err)
	}
	return labeler.ObservedFrom(labels, managed)
}

func allVendorsReady(states []VendorState) bool {
	for _, st := range states {
		if !st.Ready {
			return false
		}
	}
	return true
}

// anyVendorFailed reports whether a detected vendor failed this cycle. Disabled
// vendors never appear in states, so they do not count; a detected vendor whose
// driver, runtime or enumeration failed does. The labeler uses this to keep its
// vendor labels instead of retracting them on a transient error.
func anyVendorFailed(states []VendorState) bool {
	for _, st := range states {
		if !st.Ready {
			return true
		}
	}
	return false
}

// firstReasonToken turns "DriverNotReady: missing kernel modules: alixpu" into
// "DriverNotReady": a node condition reason is a short CamelCase token, and the
// detail belongs in the message.
func firstReasonToken(reason string) string {
	if i := strings.Index(reason, ":"); i > 0 {
		return strings.TrimSpace(reason[:i])
	}
	if reason == "" {
		return "NotReady"
	}
	return reason
}

func collectMetrics(ctx context.Context, states []VendorState) ([]vendors.Metric, error) {
	var out []vendors.Metric
	for _, st := range states {
		if !st.Ready {
			continue
		}
		v, ok := vendors.Get(st.ID)
		if !ok {
			continue
		}
		ms, err := v.Collect(ctx, st.Devices)
		if err != nil {
			continue
		}
		for i := range ms {
			if ms[i].Labels == nil {
				ms[i].Labels = map[string]string{}
			}
			ms[i].Labels["vendor"] = string(st.ID)
		}
		out = append(out, ms...)
	}
	return out, nil
}

func (a *Agent) serveMetrics(ctx context.Context) {
	if a.cfg.MetricsAddr == "" {
		// http.Server treats an empty Addr as ":http", i.e. port 80. An empty
		// value is how the labeler role says "no metrics endpoint"; it must not
		// become a listener on a privileged port.
		return
	}
	srv := &http.Server{Addr: a.cfg.MetricsAddr, Handler: a.exp.Handler()}
	go func() {
		<-ctx.Done()
		shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
	}()
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		klog.Errorf("metrics server: %v", err)
	}
}

// InClusterClient builds a client, or returns nil when not running in a pod.
func InClusterClient() kubernetes.Interface {
	cfg, err := rest.InClusterConfig()
	if err != nil {
		klog.Warningf("no in-cluster config: %v", err)
		return nil
	}
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		klog.Errorf("build client: %v", err)
		return nil
	}
	return cs
}

func containsString(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}
