package deviceplugin

import (
	"context"
	"net"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"google.golang.org/grpc"
	pluginapi "k8s.io/kubelet/pkg/apis/deviceplugin/v1beta1"

	"github.com/liqcui/universal-gpu-operator/pkg/vendors"
)

func allocate(t *testing.T, devices []vendors.Device) *pluginapi.AllocateResponse {
	t.Helper()
	return allocateIDs(t, devices, []string{devices[0].ID()})
}

func allocateIDs(t *testing.T, devices []vendors.Device, ids []string) *pluginapi.AllocateResponse {
	t.Helper()
	ep := NewEndpoint("nvidia.com/gpu", nil)
	ep.Update(devices)
	resp, err := ep.Allocate(context.Background(), &pluginapi.AllocateRequest{
		ContainerRequests: []*pluginapi.ContainerAllocateRequest{{DevicesIDs: ids}},
	})
	if err != nil {
		t.Fatalf("allocate: %v", err)
	}
	if len(resp.ContainerResponses) != 1 {
		t.Fatalf("want one container response, got %d", len(resp.ContainerResponses))
	}
	return resp
}

// When a CDI spec describes the device, returning raw device nodes and env as
// well duplicates the edits and can overwrite the toolkit's environment. The
// CDI path must be exclusive.
func TestAllocatePrefersCDI(t *testing.T) {
	const cdi = "k8s.device-plugin.nvidia.com/gpu=GPU-x"
	devices := []vendors.Device{{
		Vendor: vendors.NVIDIA, UUID: "GPU-x", Index: 0, Health: vendors.HealthHealthy,
		DevNodes: []string{"/dev/nvidia0", "/dev/nvidiactl"},
		Envs:     map[string]string{"NVIDIA_VISIBLE_DEVICES": "GPU-x"},
		CDI:      []string{cdi},
	}}

	resp := allocate(t, devices)
	cresp := resp.ContainerResponses[0]
	if len(cresp.CDIDevices) != 1 || cresp.CDIDevices[0].Name != cdi {
		t.Fatalf("CDI devices = %+v, want %q", cresp.CDIDevices, cdi)
	}
	if len(cresp.Devices) != 0 || len(cresp.Envs) != 0 {
		t.Fatalf("raw edits must not accompany CDI: devices=%+v envs=%+v", cresp.Devices, cresp.Envs)
	}
}

// Without CDI, two cards in one container must produce a comma-separated
// visibility list. Assigning per-device map values kept only the last UUID,
// silently giving the container one GPU while kubelet accounted for two.
func TestAllocateAggregatesPerDeviceEnv(t *testing.T) {
	devices := []vendors.Device{
		{
			Vendor: vendors.NVIDIA, UUID: "GPU-a", Index: 0, Health: vendors.HealthHealthy,
			Envs: map[string]string{"NVIDIA_VISIBLE_DEVICES": "GPU-a", "MACA_PATH": "/opt/maca"},
		},
		{
			Vendor: vendors.NVIDIA, UUID: "GPU-b", Index: 1, Health: vendors.HealthHealthy,
			Envs: map[string]string{"NVIDIA_VISIBLE_DEVICES": "GPU-b", "MACA_PATH": "/opt/maca"},
		},
	}
	resp := allocateIDs(t, devices, []string{devices[0].ID(), devices[1].ID()})
	envs := resp.ContainerResponses[0].Envs
	if got := envs["NVIDIA_VISIBLE_DEVICES"]; got != "GPU-a,GPU-b" {
		t.Fatalf("NVIDIA_VISIBLE_DEVICES = %q, want GPU-a,GPU-b", got)
	}
	if got := envs["MACA_PATH"]; got != "/opt/maca" {
		t.Fatalf("identical values must collapse, got %q", got)
	}
}

// Without a CDI spec the adapter's device nodes and environment are the only
// way to hand the card to the container.
func TestAllocateFallsBackToDeviceNodes(t *testing.T) {
	devices := []vendors.Device{{
		Vendor: vendors.NVIDIA, UUID: "GPU-x", Index: 0, Health: vendors.HealthHealthy,
		DevNodes: []string{"/dev/nvidia0", "/dev/nvidiactl"},
		Envs:     map[string]string{"NVIDIA_VISIBLE_DEVICES": "GPU-x"},
	}}

	resp := allocate(t, devices)
	cresp := resp.ContainerResponses[0]
	if len(cresp.CDIDevices) != 0 {
		t.Fatalf("unexpected CDI devices: %+v", cresp.CDIDevices)
	}
	if len(cresp.Devices) != 2 {
		t.Fatalf("want two device specs, got %+v", cresp.Devices)
	}
	if cresp.Envs["NVIDIA_VISIBLE_DEVICES"] != "GPU-x" {
		t.Fatalf("NVIDIA_VISIBLE_DEVICES = %q", cresp.Envs["NVIDIA_VISIBLE_DEVICES"])
	}
}

// grpc.NewClient is lazy: it only parses the target. This test proves the unix
// resolver + custom dialer still establish the connection on the first RPC
// after replacing the deprecated DialContext + WithBlock pair.
func TestDialUnixConnectsOnFirstRPC(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("unix-domain sockets are exercised on linux")
	}

	socket := filepath.Join(t.TempDir(), "plugin.sock")
	lis, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer()
	pluginapi.RegisterDevicePluginServer(srv, NewEndpoint("example.com/gpu", nil))
	go func() { _ = srv.Serve(lis) }()
	defer srv.Stop()

	conn, err := dialUnix(socket)
	if err != nil {
		t.Fatalf("dialUnix: %v", err)
	}
	defer func() { _ = conn.Close() }()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if _, err := pluginapi.NewDevicePluginClient(conn).GetDevicePluginOptions(ctx, &pluginapi.Empty{}); err != nil {
		t.Fatalf("RPC over lazily connected client: %v", err)
	}
}
