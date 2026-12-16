package deviceplugin

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"k8s.io/klog/v2"
	pluginapi "k8s.io/kubelet/pkg/apis/deviceplugin/v1beta1"

	"github.com/liqcui/universal-gpu-operator/pkg/vendors"
)

// registerInterval is how often registration is repeated even when nothing looks
// like it changed.
//
// The kubelet-restart problem is the classic silent failure: kubelet drops its
// plugin registry on restart while our process keeps running, so the node's
// allocatable capacity goes to zero with no error anywhere. Watching
// kubelet.sock's mtime is not sufficient — a socket can be replaced with the same
// size and mtime granularity, and a restart that happens between two samples is
// invisible. Registration is idempotent and costs one gRPC call, so it is simply
// refreshed on a timer.
const registerInterval = 30 * time.Second

// Manager owns one gRPC endpoint per advertised resource name, plus the kubelet
// registration lifecycle for all of them.
type Manager struct {
	// DevicePluginDir is kubelet's --device-plugin-dir.
	DevicePluginDir string
	// AllocateEnv holds allocation-time env templates.
	AllocateEnv []string

	endpoints  map[string]*Endpoint
	kubeletSig string
	lastReg    time.Time
}

// NewManager builds a manager.
func NewManager(devicePluginDir string, allocateEnv []string) *Manager {
	if devicePluginDir == "" {
		devicePluginDir = "/var/lib/kubelet/device-plugins"
	}
	return &Manager{
		DevicePluginDir: devicePluginDir,
		AllocateEnv:     allocateEnv,
		endpoints:       map[string]*Endpoint{},
	}
}

// Sync aligns endpoints with the desired resource→devices map and makes sure
// everything is registered.
//
// A resource that disappears from the map (e.g. native aliases turned off) has
// its endpoint stopped, which makes kubelet remove the resource.
func (m *Manager) Sync(ctx context.Context, byResource map[string][]vendors.Device) error {
	m.retire(byResource)
	if err := m.ensure(ctx, byResource); err != nil {
		return err
	}
	m.reregister(ctx)
	return nil
}

// retire stops endpoints that are no longer desired.
func (m *Manager) retire(byResource map[string][]vendors.Device) {
	for name, ep := range m.endpoints {
		if _, ok := byResource[name]; ok {
			continue
		}
		ep.Stop()
		delete(m.endpoints, name)
		klog.Infof("retired device plugin endpoint %s", name)
	}
}

// ensure creates or updates one endpoint per desired resource, and restarts any
// endpoint whose socket vanished underneath us.
func (m *Manager) ensure(ctx context.Context, byResource map[string][]vendors.Device) error {
	for name, devices := range byResource {
		ep, ok := m.endpoints[name]
		if ok {
			if _, err := os.Stat(ep.SocketPath()); err != nil {
				// The socket file disappeared (kubelet cleans unknown sockets at
				// start-up). The listener may still be alive on an unlinked inode,
				// which is unreachable, so the endpoint is rebuilt rather than
				// reused.
				ep.Stop()
				delete(m.endpoints, name)
				ok = false
				klog.Warningf("endpoint %s socket disappeared; rebuilding", name)
			}
		}
		if !ok {
			ep = NewEndpoint(name, m.AllocateEnv)
			if err := ep.Start(filepath.Join(m.DevicePluginDir, SocketName(name))); err != nil {
				return fmt.Errorf("start endpoint %s: %w", name, err)
			}
			m.endpoints[name] = ep
		}
		ep.Update(devices)
	}
	return nil
}

// reregister re-registers everything when the kubelet socket moved or the
// periodic interval elapsed. Errors are logged, not returned: a kubelet that is
// down while the agent starts must not put the whole reconcile loop in a retry
// storm that also skips label/metric publishing.
func (m *Manager) reregister(ctx context.Context) {
	sig := kubeletSignature(m.DevicePluginDir)
	if sig != m.kubeletSig {
		if m.kubeletSig != "" {
			klog.Infof("kubelet socket changed, re-registering all endpoints")
		}
		m.kubeletSig = sig
		m.lastReg = time.Time{}
	}
	if time.Since(m.lastReg) < registerInterval {
		return
	}
	m.lastReg = time.Now()
	for name, ep := range m.endpoints {
		if err := m.register(ctx, name, ep); err != nil {
			klog.Errorf("register %s: %v", name, err)
		}
	}
}

func (m *Manager) register(ctx context.Context, name string, ep *Endpoint) error {
	if err := waitForEndpoint(ctx, ep.SocketPath()); err != nil {
		return err
	}

	kubeletSock := filepath.Join(m.DevicePluginDir, "kubelet.sock")
	conn, err := dialUnix(kubeletSock)
	if err != nil {
		return fmt.Errorf("dial kubelet: %w", err)
	}
	defer func() { _ = conn.Close() }()

	req := &pluginapi.RegisterRequest{
		Version:      pluginapi.Version,
		Endpoint:     filepath.Base(ep.SocketPath()),
		ResourceName: name,
	}
	regCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if _, err := pluginapi.NewRegistrationClient(conn).Register(regCtx, req); err != nil {
		return fmt.Errorf("register: %w", err)
	}
	klog.Infof("registered %s with kubelet (endpoint %s)", name, req.Endpoint)
	return nil
}

func waitForEndpoint(ctx context.Context, socket string) error {
	deadline := time.Now().Add(10 * time.Second)
	for {
		conn, err := dialUnix(socket)
		if err == nil {
			probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
			_, err = pluginapi.NewDevicePluginClient(conn).GetDevicePluginOptions(probeCtx, &pluginapi.Empty{})
			cancel()
			_ = conn.Close()
			if err == nil {
				return nil
			}
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("endpoint %s not ready: %v", socket, err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// Stop shuts every endpoint down.
func (m *Manager) Stop() {
	for name, ep := range m.endpoints {
		ep.Stop()
		delete(m.endpoints, name)
	}
}

func kubeletSignature(dir string) string {
	fi, err := os.Stat(filepath.Join(dir, "kubelet.sock"))
	if err != nil {
		return "absent"
	}
	return fmt.Sprintf("%d-%d", fi.ModTime().UnixNano(), fi.Size())
}
