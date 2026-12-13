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
	_ "github.com/liqcui/universal-gpu-operator/pkg/vendor/all" // register all adapters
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
	flag.DurationVar(&cfg.Period, "period", cfg.Period, "discovery interval")
	flag.BoolVar(&cfg.PublishNative, "publish-native", false, "also advertise vendor-native resources (migration only)")
	flag.StringVar(&cfg.UnifiedResource, "unified-resource", cfg.UnifiedResource, "the unified extended resource name")
	flag.StringVar(&cfg.DriverMode, "driver-mode", "validate", "validate|managed (managed is refused by this build)")
	flag.StringVar(&cfg.NodeName, "node", cfg.NodeName, "deprecated alias of --node-name")

	disabled := stringSliceFlag{}
	flag.Var(&disabled, "disabled-vendors", "comma-separated vendor IDs to ignore; repeatable")
	allocateEnv := stringSliceFlag{}
	flag.Var(&allocateEnv, "allocate-env", "Allocate-time env template with {INDICES}/{UUIDS}/{VENDORS}; repeatable")

	showVersion := flag.Bool("version", false, "print version and exit")
	klog.InitFlags(nil)
	flag.Parse()

	if *showVersion {
		klog.Infof("%s", version.String())
		os.Exit(0)
	}

	switch *role {
	case "labeler":
		cfg.RunDevicePlugin = false
		cfg.WriteTopology = false
		cfg.MetricsAddr = ""
		cfg.WriteProfile = true
	case "agent":
		cfg.RunDevicePlugin = true
	default:
		klog.Errorf("unknown --role %q (want agent|labeler)", *role)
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
