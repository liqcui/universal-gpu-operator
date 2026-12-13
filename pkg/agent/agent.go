// Package agent is the node-side pipeline: one discovery snapshot feeding every
// publisher.
//
// The ordering is the design: discover -> detect vendors -> validate driver ->
// ensure runtime -> enumerate -> publish. A vendor that fails at any step is
// marked not-ready and skipped; it never stops the other vendors on the node.
package agent

import (
	"context"
	"net/http"
	"os"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/klog/v2"

	"github.com/liqcui/universal-gpu-operator/pkg/deviceplugin"
	"github.com/liqcui/universal-gpu-operator/pkg/discovery"
	"github.com/liqcui/universal-gpu-operator/pkg/labeler"
	"github.com/liqcui/universal-gpu-operator/pkg/metrics"
	"github.com/liqcui/universal-gpu-operator/pkg/resource"
	"github.com/liqcui/universal-gpu-operator/pkg/topology"
	"github.com/liqcui/universal-gpu-operator/pkg/vendor"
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
	Period          time.Duration
	PublishNative   bool
	AllocateEnv     []string
	UnifiedResource string
	// DisabledVendors is the set of vendor IDs to ignore entirely. Derived from
	// policy spec.vendors[*].enabled=false and passed as a flag so the agent
	// needs no API access.
	DisabledVendors []string
	// DriverMode is "validate" (default) or "managed". managed is accepted by the
	// flag parser only to produce a clear refusal (ADR-0005).
	DriverMode      string
	WriteProfile    bool
	WriteTopology   bool
	WriteLabels     bool
	RunDevicePlugin bool
}

// DefaultConfig returns production defaults.
func DefaultConfig() Config {
	return Config{
		DevicePluginDir: "/var/lib/kubelet/device-plugins",
		DevRoot:         "/dev",
		SysRoot:         "/sys",
		ProcRoot:        "/proc",
		MetricsAddr:     ":9403",
		Period:          15 * time.Second,
		UnifiedResource: resource.Unified,
		WriteProfile:    true,
		WriteTopology:   true,
		WriteLabels:     true,
		RunDevicePlugin: true,
	}
}

// VendorState is one vendor's outcome for this cycle.
type VendorState struct {
	ID      vendor.ID
	Ready   bool
	Reason  string
	Driver  vendor.DriverInfo
	Runtime vendor.RuntimeInfo
	Devices []vendor.Device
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
	if a.cfg.NodeName == "" {
		a.cfg.NodeName, _ = os.Hostname()
	}
	if a.cfg.MetricsAddr != "" {
		go a.serveMetrics(ctx)
	}

	klog.Infof("agent starting: node=%s period=%s unified=%s native=%v",
		a.cfg.NodeName, a.cfg.Period, a.cfg.UnifiedResource, a.cfg.PublishNative)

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
			return err
		}
	}

	a.publish(ctx, snap, states, devices)
	return nil
}

// evaluate runs each detected vendor through driver → runtime → enumerate.
func (a *Agent) evaluate(ctx context.Context, snap *discovery.Snapshot) []VendorState {
	detected := vendor.Detect(snap)
	states := make([]VendorState, 0, len(detected))

	for _, v := range detected {
		st := VendorState{ID: v.ID()}

		if containsString(a.cfg.DisabledVendors, string(v.ID())) {
			continue
		}

		// Managed driver installation is not implemented for any vendor. Refuse
		// loudly instead of silently falling back to validation, so that nobody
		// believes the driver is being provisioned by the operator.
		if a.cfg.DriverMode == "managed" {
			st.Ready = false
			st.Reason = "DriverInstallNotImplemented: this build validates the host driver only"
			states = append(states, st)
			continue
		}

		in := vendor.EnumerateInput{
			Node:      vendor.NodeContext{NodeName: a.cfg.NodeName},
			Discovery: snap,
			DevRoot:   a.cfg.DevRoot,
			SysRoot:   a.cfg.SysRoot,
			ProcRoot:  a.cfg.ProcRoot,
			SMIPath:   a.cfg.SDKPath,
		}

		drv, err := v.Driver().Validate(ctx, vendor.ValidateInput{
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
			rtm, err := v.Runtime().Ensure(ctx, vendor.RuntimeInput{
				Node:      in.Node,
				Discovery: snap,
				SysRoot:   a.cfg.SysRoot,
			})
			st.Runtime = rtm
			if err != nil || !rtm.Ready {
				st.Ready = false
				st.Reason = "RuntimeNotReady"
				if rtm.Message != "" {
					st.Reason = "RuntimeNotReady: " + rtm.Message
				}
				states = append(states, st)
				continue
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

// merge flattens vendor results and builds the per-resource device lists.
//
// On a mixed node the unified resource counts every card; the vendor prefix in
// each device ID is what lets Allocate route correctly. Native aliases, when
// enabled, carry only their own vendor's devices.
func (a *Agent) merge(states []VendorState) ([]vendor.Device, map[string][]vendor.Device) {
	all := make([]vendor.Device, 0, 16)
	byResource := map[string][]vendor.Device{}

	for _, st := range states {
		if !st.Ready {
			continue
		}
		all = append(all, st.Devices...)
		byResource[a.cfg.UnifiedResource] = append(byResource[a.cfg.UnifiedResource], st.Devices...)

		if a.cfg.PublishNative {
			if native := resource.NativeResource(string(st.ID)); native != "" {
				byResource[native] = append(byResource[native], st.Devices...)
			}
		}
	}

	if len(byResource[a.cfg.UnifiedResource]) == 0 {
		// Keep the resource present with zero devices so kubelet removes stale
		// capacity instead of showing a number nobody serves.
		byResource[a.cfg.UnifiedResource] = nil
	}
	return all, byResource
}

// publish fans the snapshot out to labels, metrics, topology and the profile.
func (a *Agent) publish(ctx context.Context, snap *discovery.Snapshot, states []VendorState, devices []vendor.Device) {
	vendorReady := map[vendor.ID]bool{}
	vendorErr := map[vendor.ID]string{}
	for _, st := range states {
		vendorReady[st.ID] = st.Ready
		if !st.Ready {
			vendorErr[st.ID] = st.Reason
		}
	}

	in := labeler.Input{
		Devices:     devices,
		PCI:         snap.PCI,
		VendorReady: vendorReady,
	}

	if a.pat != nil && a.cfg.WriteLabels {
		if err := a.pat.Sync(ctx, in); err != nil {
			klog.Errorf("label sync: %v", err)
		}
	}

	collected, err := collectMetrics(ctx, states)
	if err != nil {
		klog.V(4).Infof("collect metrics: %v", err)
	}
	a.exp.Set(metrics.Snapshot{
		Devices:     devices,
		Metrics:     collected,
		VendorError: vendorErr,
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
		if err := writeProfile(ctx, a.k8s, a.cfg.NodeName, snap, states, devices); err != nil {
			// Profile is not on the data path: a failure here must not stop
			// allocation. Log once per cycle at reduced verbosity.
			klog.V(2).Infof("profile write: %v", err)
		}
	}

	a.patchCondition(ctx, states, devices)
}

func (a *Agent) patchCondition(ctx context.Context, states []VendorState, devices []vendor.Device) {
	if a.k8s == nil {
		return
	}

	status := corev1.ConditionFalse
	reason := "DriverNotReady"
	message := ""

	switch {
	case len(states) == 0 && len(devices) == 0:
		// Not a failure: compute nodes legitimately have no accelerator.
		status, reason, message = corev1.ConditionUnknown, "NoAcceleratorHardware", "no accelerator PCI functions on this node"
	case len(vendor.Allocatable(devices)) > 0:
		allReady := true
		for _, st := range states {
			if !st.Ready {
				allReady = false
				reason = st.Reason
				message = "vendor " + string(st.ID) + " is not ready"
				break
			}
		}
		if allReady {
			status, reason, message = corev1.ConditionTrue, "Ready", ""
		}
	default:
		for _, st := range states {
			if !st.Ready {
				reason = st.Reason
				message = "no allocatable devices"
				break
			}
		}
	}

	if err := labeler.PatchCondition(ctx, a.k8s, a.cfg.NodeName, status, reason, message); err != nil {
		klog.V(3).Infof("patch condition: %v", err)
	}
}

func collectMetrics(ctx context.Context, states []VendorState) ([]vendor.Metric, error) {
	var out []vendor.Metric
	for _, st := range states {
		if !st.Ready {
			continue
		}
		v, ok := vendor.Get(st.ID)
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
