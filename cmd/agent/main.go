// Command accelerator-agent is the node-side binary.
//
// Two roles share one image:
//
//	--role=agent    on accelerator nodes: device plugin + metrics + topology + profile
//	--role=labeler  on every node: labels + profile (installed=false included)
//
// The split is a scheduling-domain split, not an architectural one: the labeler
// must run where there is no accelerator, the device plugin must not.
package main

import (
	"context"
	"flag"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"k8s.io/klog/v2"

	"github.com/liqcui/universal-gpu-operator/internal/version"
	"github.com/liqcui/universal-gpu-operator/pkg/agent"
	"github.com/liqcui/universal-gpu-operator/pkg/driver"
	_ "github.com/liqcui/universal-gpu-operator/pkg/vendors/all" // register all adapters
)

type stringSliceFlag []string

func (s *stringSliceFlag) String() string { return strings.Join(*s, ",") }

func (s *stringSliceFlag) Set(v string) error {
	*s = append(*s, v)
	return nil
}

func main() {
	cfg := agent.DefaultConfig()

	role := flag.String("role", "agent", "agent|labeler")
	flag.StringVar(&cfg.NodeName, "node-name", "", "node name; defaults to $NODE_NAME")
	flag.StringVar(&cfg.DevicePluginDir, "kubelet-device-plugin-path", cfg.DevicePluginDir, "kubelet device plugin dir")
	flag.StringVar(&cfg.DevRoot, "dev-root", cfg.DevRoot, "host /dev")
	flag.StringVar(&cfg.SysRoot, "sys-root", cfg.SysRoot, "host /sys")
	flag.StringVar(&cfg.ProcRoot, "proc-root", cfg.ProcRoot, "host /proc")
	flag.StringVar(&cfg.SDKPath, "sdk-path", "", "vendor SDK root (e.g. /usr/local/PPU_SDK) enabling ppu-smi metrics; empty disables")
	flag.StringVar(&cfg.MetricsAddr, "metrics-addr", cfg.MetricsAddr, "listen address for /metrics; empty disables")
	flag.StringVar(&cfg.CDIRoot, "cdi-root", cfg.CDIRoot,
		"CDI spec directories, colon-separated (e.g. /var/run/cdi:/etc/cdi); empty disables CDI-based allocation")
	flag.StringVar(&cfg.PodResourcesSocket, "pod-resources-socket", cfg.PodResourcesSocket,
		"kubelet PodResources API socket for pod/allocation metrics; empty disables")
	flag.DurationVar(&cfg.Period, "period", cfg.Period, "discovery interval")
	flag.StringVar(&cfg.ResourceMode, "resource-mode", cfg.ResourceMode,
		"native (default): advertise each vendor's own resource name | unified: advertise only the unified one")
	flag.StringVar(&cfg.UnifiedResource, "unified-resource", cfg.UnifiedResource, "the unified extended resource name")
	flag.StringVar(&cfg.DriverMode, "driver-mode", "validate", "validate|managed (managed is refused by this build)")
	flag.BoolVar(&cfg.WriteLabels, "write-labels", false,
		"agent role only: also maintain accelerator.com/* node labels (use when the labeler component is disabled)")
	flag.BoolVar(&cfg.SkipRuntimeGate, "skip-runtime-gate", false,
		"enumerate a vendor even when its container-runtime integration is missing (policy components.runtime.state=ignored)")
	flag.StringVar(&cfg.NodeName, "node", cfg.NodeName, "deprecated alias of --node-name")

	disabled := stringSliceFlag{}
	flag.Var(&disabled, "disabled-vendors", "comma-separated vendor IDs to ignore; repeatable")
	allocateEnv := stringSliceFlag{}
	flag.Var(&allocateEnv, "allocate-env", "Allocate-time env template with {INDICES}/{UUIDS}/{VENDORS}; repeatable")
	minVersions := stringSliceFlag{}
	flag.Var(&minVersions, "driver-min-version", "minimum driver version as <vendor>=<version>; repeatable")
	vendorModes := stringSliceFlag{}
	flag.Var(&vendorModes, "vendor-driver-mode", "per-vendor driver mode as <vendor>=validate|managed; repeatable")

	showVersion := flag.Bool("version", false, "print version and exit")
	klog.InitFlags(nil)
	flag.Parse()

	// A stray positional argument means the caller's quoting broke, and the value
	// it intended to pass is now silently missing (e.g. a --kubelet-device-plugin-path
	// containing a space, split by a shell). Refusing to start beats starting with
	// half the configuration.
	if flag.NArg() > 0 {
		klog.Errorf("unexpected positional arguments %q (missing quotes around a flag value?)", flag.Args())
		os.Exit(2)
	}

	if *showVersion {
		klog.Infof("%s", version.String())
		os.Exit(0)
	}

	switch *role {
	case "labeler":
		// The labeler owns node labels on every node, and nothing else. It must
		// not write the profile or the node condition: it runs without the
		// policy-derived flags below in older builds, and two writers for one
		// status subresource produce conflicts rather than updates.
		cfg.RunDevicePlugin = false
		cfg.WriteTopology = false
		cfg.MetricsAddr = ""
		cfg.WriteProfile = false
		cfg.WriteLabels = true
		cfg.PatchCondition = false
	case "agent":
		// On accelerator nodes the agent is the single writer of the profile and
		// the AcceleratorReady condition; labels belong to the labeler.
		cfg.RunDevicePlugin = true
		// --write-labels (default false) is left as parsed: the controller sets it
		// when the labeler component is disabled, and then the agent is the only
		// label writer that exists.
		cfg.WriteProfile = true
		cfg.PatchCondition = true
	default:
		klog.Errorf("unknown --role %q (want agent|labeler)", *role)
		os.Exit(2)
	}

	if cfg.ResourceMode != agent.ModeNative && cfg.ResourceMode != agent.ModeUnified {
		klog.Errorf("unknown --resource-mode %q (want native|unified)", cfg.ResourceMode)
		os.Exit(2)
	}

	cfg.AllocateEnv = allocateEnv
	cfg.DisabledVendors = nil
	for _, part := range disabled {
		for _, id := range strings.Split(part, ",") {
			if id = strings.TrimSpace(id); id != "" {
				cfg.DisabledVendors = append(cfg.DisabledVendors, id)
			}
		}
	}
	cfg.MinDriverVersions = map[string]string{}
	for _, part := range minVersions {
		for _, item := range strings.Split(part, ",") {
			id, ver, ok := driver.ParseRequirement(item)
			if !ok {
				klog.Errorf("ignoring malformed --driver-min-version %q (want <vendor>=<version>)", item)
				continue
			}
			cfg.MinDriverVersions[id] = ver
		}
	}
	cfg.VendorDriverModes = map[string]string{}
	for _, part := range vendorModes {
		for _, item := range strings.Split(part, ",") {
			id, mode, ok := driver.ParseRequirement(item)
			if !ok {
				klog.Errorf("ignoring malformed --vendor-driver-mode %q (want <vendor>=<mode>)", item)
				continue
			}
			if mode != "validate" && mode != "managed" {
				klog.Errorf("ignoring --vendor-driver-mode %q (mode must be validate|managed)", item)
				continue
			}
			cfg.VendorDriverModes[id] = mode
		}
	}
	if cfg.NodeName == "" {
		cfg.NodeName = os.Getenv("NODE_NAME")
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	a := agent.New(cfg, agent.InClusterClient())
	if err := a.Run(ctx); err != nil {
		klog.Errorf("agent exited: %v", err)
		os.Exit(1)
	}
}
