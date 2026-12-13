package deviceplugin

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"k8s.io/klog/v2"
	pluginapi "k8s.io/kubelet/pkg/apis/deviceplugin/v1beta1"

	"github.com/liqcui/universal-gpu-operator/pkg/vendor"
)

// Manager owns one gRPC endpoint per advertised resource name, plus the kubelet
// registration lifecycle for all of them.
//
// The kubelet-restart problem is the classic silent failure: kubelet drops its
// plugin registry on restart while our process keeps running, so the node's
// allocatable capacity goes to zero with no error anywhere. Re-registration is
// driven by watching kubelet.sock.
type Manager struct {
	// DevicePluginDir is kubelet's --device-plugin-dir.
	DevicePluginDir string
	// AllocateEnv holds allocation-time env templates.
	AllocateEnv []string

	endpoints map[string]*Endpoint
	kubeletSig string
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
func (m *Manager) Sync(ctx context.Context, byResource map[string][]vendor.Device) error {
	// 1. Retire endpoints no longer desired.
	for name, ep := range m.endpoints {
		if _, ok := byResource[name]; ok {
			continue
		}
		ep.Stop()
		delete(m.endpoints, name)
		klog.Infof("retired device plugin endpoint %s", name)
	}

	// 2. Create/update desired endpoints.
	for name, devices := range byResource {
		ep, ok := m.endpoints[name]
		if !ok {
			ep = NewEndpoint(name, m.AllocateEnv)
			if err := ep.Start(filepath.Join(m.DevicePluginDir, SocketName(name))); err != nil {
				return fmt.Errorf("start endpoint %s: %w", name, err)
			}
			m.endpoints[name] = ep
		}
		ep.Update(devices)
	}

	// 3. Registration, including recovery after a kubelet restart.
	sig := kubeletSignature(m.DevicePluginDir)
	if sig != m.kubeletSig {
		if m.kubeletSig != "" {
			klog.Infof("kubelet socket changed, re-registering all endpoints")
		}
		m.kubeletSig = sig
		for name, ep := range m.endpoints {
			if err := m.register(ctx, name, ep); err != nil {
				klog.Errorf("register %s: %v", name, err)
			}
		}
		return nil
	}

	// A removed socket (kubelet cleaned it up) also requires a restart + register.
	for name, ep := range m.endpoints {
		if _, err := os.Stat(ep.SocketPath()); err == nil {
			continue
		}
		ep.Stop()
		fresh := NewEndpoint(name, m.AllocateEnv)
		if err := fresh.Start(filepath.Join(m.DevicePluginDir, SocketName(name))); err != nil {
			return err
		}
		m.endpoints[name] = fresh
		klog.Warningf("endpoint %s socket disappeared; restarted and re-registering", name)
		if err := m.register(ctx, name, fresh); err != nil {
			klog.Errorf("re-register %s: %v", name, err)
		}
	}

	return nil
}

func (m *Manager) register(ctx context.Context, name string, ep *Endpoint) error {
	if err := waitForEndpoint(ctx, ep.SocketPath()); err != nil {
		return err
	}

	kubeletSock := filepath.Join(m.DevicePluginDir, "kubelet.sock")
	conn, err := dialUnix(ctx, kubeletSock)
	if err != nil {
		return fmt.Errorf("dial kubelet: %w", err)
	}
	defer func() { _ = conn.Close() }()

	req := &pluginapi.RegisterRequest{
		Version:      pluginapi.Version,
		Endpoint:     filepath.Base(ep.SocketPath()),
		ResourceName: name,
	}
	if _, err := pluginapi.NewRegistrationClient(conn).Register(ctx, req); err != nil {
		return fmt.Errorf("register: %w", err)
	}
	klog.Infof("registered %s with kubelet (endpoint %s)", name, req.Endpoint)
	return nil
}

func waitForEndpoint(ctx context.Context, socket string) error {
	deadline := time.Now().Add(10 * time.Second)
	for {
		conn, err := dialUnix(ctx, socket)
		if err == nil {
			_, err = pluginapi.NewDevicePluginClient(conn).GetDevicePluginOptions(ctx, &pluginapi.Empty{})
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
