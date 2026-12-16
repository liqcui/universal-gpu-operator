// Package deviceplugin implements the kubelet device plugin surface for a
// multi-vendor node.
//
// kubelet keys plugins by resource name, so "one unified resource plus optional
// native aliases" means one endpoint per resource name — possibly two for the
// same physical cards during a migration window. This package owns that fan-out.
package deviceplugin

import (
	"context"
	"fmt"
	"net"
	"os"
	"sort"
	"strings"
	"sync"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"k8s.io/klog/v2"
	pluginapi "k8s.io/kubelet/pkg/apis/deviceplugin/v1beta1"

	"github.com/liqcui/universal-gpu-operator/pkg/vendors"
)

// Endpoint hosts exactly one resource name on one socket.
type Endpoint struct {
	pluginapi.UnimplementedDevicePluginServer

	resourceName string
	allocateEnv  []string

	mu       sync.RWMutex
	devices  map[string]vendors.Device
	order    []string
	updateCh chan struct{}

	socketPath string
	srv        *grpc.Server
	stopOnce   sync.Once
	stopped    chan struct{}
}

// NewEndpoint builds an endpoint. allocateEnv entries may reference {INDICES},
// {UUIDS} and {VENDORS}.
func NewEndpoint(resourceName string, allocateEnv []string) *Endpoint {
	return &Endpoint{
		resourceName: resourceName,
		allocateEnv:  allocateEnv,
		devices:      map[string]vendors.Device{},
		updateCh:     make(chan struct{}, 1),
		stopped:      make(chan struct{}),
	}
}

// Start listens on the socket. kubelet deletes unknown sockets on restart, so a
// stale file is removed first.
func (e *Endpoint) Start(socketPath string) error {
	if err := os.Remove(socketPath); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove stale socket: %w", err)
	}
	lis, err := net.Listen("unix", socketPath)
	if err != nil {
		return fmt.Errorf("listen %s: %w", socketPath, err)
	}

	e.socketPath = socketPath
	e.srv = grpc.NewServer()
	pluginapi.RegisterDevicePluginServer(e.srv, e)

	go func() {
		if err := e.srv.Serve(lis); err != nil && err != grpc.ErrServerStopped {
			klog.Errorf("endpoint %s serve: %v", e.resourceName, err)
		}
	}()
	klog.Infof("device plugin endpoint %s listening on %s", e.resourceName, socketPath)
	return nil
}

// Stop shuts the endpoint down and removes the socket.
func (e *Endpoint) Stop() {
	e.stopOnce.Do(func() {
		if e.srv != nil {
			e.srv.Stop()
		}
		close(e.stopped)
		if e.socketPath != "" {
			_ = os.Remove(e.socketPath)
		}
	})
}

// SocketPath returns the socket path.
func (e *Endpoint) SocketPath() string { return e.socketPath }

// Update replaces the advertised device set, notifying kubelet only on change.
func (e *Endpoint) Update(devices []vendors.Device) {
	next := make(map[string]vendors.Device, len(devices))
	order := make([]string, 0, len(devices))
	for _, d := range devices {
		if !d.Health.Allocatable() {
			continue
		}
		id := d.ID()
		next[id] = d
		order = append(order, id)
	}
	sort.Strings(order)

	e.mu.Lock()
	changed := len(order) != len(e.order)
	if !changed {
		for i, id := range order {
			if e.order[i] != id {
				changed = true
				break
			}
		}
	}
	e.devices = next
	e.order = order
	e.mu.Unlock()

	if !changed {
		return
	}
	klog.Infof("endpoint %s now advertises %d device(s)", e.resourceName, len(order))
	select {
	case e.updateCh <- struct{}{}:
	default:
	}
}

func (e *Endpoint) snapshot() []*pluginapi.Device {
	e.mu.RLock()
	defer e.mu.RUnlock()
	out := make([]*pluginapi.Device, 0, len(e.order))
	for _, id := range e.order {
		d := e.devices[id]
		out = append(out, &pluginapi.Device{
			ID:     id,
			Health: pluginapi.Healthy,
			Topology: &pluginapi.TopologyInfo{Nodes: []*pluginapi.NUMANode{
				{ID: numaID(d.NUMA)},
			}},
		})
	}
	return out
}

// ListAndWatch implements the mandatory streaming RPC.
func (e *Endpoint) ListAndWatch(_ *pluginapi.Empty, stream pluginapi.DevicePlugin_ListAndWatchServer) error {
	if err := stream.Send(&pluginapi.ListAndWatchResponse{Devices: e.snapshot()}); err != nil {
		return err
	}
	for {
		select {
		case <-e.stopped:
			return nil
		case <-e.updateCh:
			if err := stream.Send(&pluginapi.ListAndWatchResponse{Devices: e.snapshot()}); err != nil {
				return err
			}
		case <-stream.Context().Done():
			return nil
		}
	}
}

// Allocate returns everything the container needs for the requested devices.
//
// Device IDs carry a vendor prefix; that prefix is how a mixed node routes each
// allocation to the right adapter's data, which was captured at enumerate time.
func (e *Endpoint) Allocate(ctx context.Context, req *pluginapi.AllocateRequest) (*pluginapi.AllocateResponse, error) {
	resp := &pluginapi.AllocateResponse{}

	for _, creq := range req.ContainerRequests {
		cresp := &pluginapi.ContainerAllocateResponse{}
		indices := make([]string, 0, len(creq.DevicesIDs))
		uuids := make([]string, 0, len(creq.DevicesIDs))
		vendors := make([]string, 0, len(creq.DevicesIDs))
		// Env values are collected per key and then joined. A Pod asking for two
		// NVIDIA cards must see NVIDIA_VISIBLE_DEVICES=GPU-a,GPU-b; assigning
		// map[key]=value per device would silently keep only the last UUID.
		// Identical values (MACA_PATH, ...) collapse to one entry.
		envValues := map[string][]string{}
		envSeen := map[string]map[string]bool{}
		// Two cards on one node share /dev/alixpu, /dev/nvidiactl, /dev/kfd, ...
		// Emitting the same DeviceSpec twice makes kubelet process a duplicate
		// device entry per card; deduplicating keeps the response minimal and
		// makes it byte-stable across allocations of different card counts.
		seenDev := map[string]bool{}
		seenMount := map[string]bool{}
		seenCDI := map[string]bool{}

		for _, id := range creq.DevicesIDs {
			e.mu.RLock()
			d, ok := e.devices[id]
			e.mu.RUnlock()
			if !ok {
				return nil, fmt.Errorf("device %q is not advertised by %s", id, e.resourceName)
			}

			indices = append(indices, fmt.Sprintf("%d", d.Index))
			uuids = append(uuids, d.UUID)
			vendors = append(vendors, string(d.Vendor))

			// A CDI-qualified device already describes its device nodes, mounts,
			// hooks and environment. Returning raw edits as well duplicates the
			// device entries and can overwrite the toolkit's
			// NVIDIA_VISIBLE_DEVICES handling, so CDI wins when present.
			if len(d.CDI) > 0 {
				for _, name := range d.CDI {
					if name == "" || seenCDI[name] {
						continue
					}
					seenCDI[name] = true
					cresp.CDIDevices = append(cresp.CDIDevices, &pluginapi.CDIDevice{Name: name})
				}
				continue
			}

			for _, p := range d.DevNodes {
				if seenDev[p] {
					continue
				}
				seenDev[p] = true
				cresp.Devices = append(cresp.Devices, &pluginapi.DeviceSpec{
					ContainerPath: p,
					HostPath:      p,
					Permissions:   "rw",
				})
			}
			for _, m := range d.Mounts {
				key := m.HostPath + "->" + m.ContainerPath
				if seenMount[key] {
					continue
				}
				seenMount[key] = true
				cresp.Mounts = append(cresp.Mounts, &pluginapi.Mount{
					HostPath:      m.HostPath,
					ContainerPath: m.ContainerPath,
					ReadOnly:      m.ReadOnly,
				})
			}
			for k, v := range d.Envs {
				if v == "" {
					continue
				}
				if envSeen[k] == nil {
					envSeen[k] = map[string]bool{}
				}
				if envSeen[k][v] {
					continue
				}
				envSeen[k][v] = true
				envValues[k] = append(envValues[k], v)
			}
		}

		envs := make(map[string]string, len(envValues)+len(e.allocateEnv))
		for k, vals := range envValues {
			envs[k] = strings.Join(vals, ",")
		}
		for _, tmpl := range e.allocateEnv {
			kv := strings.SplitN(tmpl, "=", 2)
			if len(kv) != 2 {
				klog.Warningf("ignoring malformed allocate-env %q", tmpl)
				continue
			}
			val := strings.ReplaceAll(kv[1], "{INDICES}", strings.Join(indices, ","))
			val = strings.ReplaceAll(val, "{UUIDS}", strings.Join(uuids, ","))
			val = strings.ReplaceAll(val, "{VENDORS}", strings.Join(vendors, ","))
			envs[kv[0]] = val
		}
		if len(envs) > 0 {
			cresp.Envs = envs
		}

		resp.ContainerResponses = append(resp.ContainerResponses, cresp)
	}

	return resp, nil
}

// GetDevicePluginOptions implements vendor-neutral options.
func (e *Endpoint) GetDevicePluginOptions(context.Context, *pluginapi.Empty) (*pluginapi.DevicePluginOptions, error) {
	// GetPreferredAllocation is implemented below. Advertising it is not
	// optional: kubelet only calls the RPC for plugins that set this flag, so
	// without it the NUMA preference silently never runs.
	return &pluginapi.DevicePluginOptions{GetPreferredAllocationAvailable: true}, nil
}

// GetPreferredAllocation prefers devices on one NUMA node, then the lowest
// indices. Vendor-agnostic on purpose: interconnect-aware placement belongs to
// the scheduler extender, which can see the whole node.
func (e *Endpoint) GetPreferredAllocation(_ context.Context, req *pluginapi.PreferredAllocationRequest) (*pluginapi.PreferredAllocationResponse, error) {
	resp := &pluginapi.PreferredAllocationResponse{}

	e.mu.RLock()
	defer e.mu.RUnlock()

	for _, creq := range req.ContainerRequests {
		picked := make([]string, 0, creq.AllocationSize)
		chosenNUMA := -1
		for _, id := range creq.AvailableDeviceIDs {
			if len(picked) == int(creq.AllocationSize) {
				break
			}
			d, ok := e.devices[id]
			if !ok {
				continue
			}
			if chosenNUMA == -1 || d.NUMA == chosenNUMA {
				picked = append(picked, id)
				chosenNUMA = d.NUMA
			}
		}
		for _, id := range creq.AvailableDeviceIDs {
			if len(picked) == int(creq.AllocationSize) {
				break
			}
			if contains(picked, id) {
				continue
			}
			if _, ok := e.devices[id]; ok {
				picked = append(picked, id)
			}
		}
		resp.ContainerResponses = append(resp.ContainerResponses, &pluginapi.ContainerPreferredAllocationResponse{DeviceIDs: picked})
	}
	return resp, nil
}

func contains(ss []string, s string) bool {
	for _, v := range ss {
		if v == s {
			return true
		}
	}
	return false
}

func numaID(n int) int64 {
	if n < 0 {
		return 0
	}
	return int64(n)
}

// SocketName derives the endpoint file name from the resource name. Slashes and
// dots are the only characters kubelet resource names may contain, so a simple
// replacement is safe.
func SocketName(resourceName string) string {
	safe := strings.NewReplacer("/", "-", ".", "-").Replace(resourceName)
	return safe + "-device-plugin.sock"
}

// dialUnix creates a lazily connecting gRPC client for a unix socket.
//
// grpc.NewClient replaced the deprecated grpc.DialContext + WithBlock pair.
// The connection is established by the first RPC, so callers must bound that
// RPC with their own context.
func dialUnix(socket string) (*grpc.ClientConn, error) {
	return grpc.NewClient("unix:"+socket,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, addr string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", strings.TrimPrefix(addr, "unix:"))
		}),
	)
}
