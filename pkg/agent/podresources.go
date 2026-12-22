package agent

import (
	"context"
	"fmt"
	"net"
	"os"
	"strings"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	podresourcesv1 "k8s.io/kubelet/pkg/apis/podresources/v1"

	"github.com/liqcui/universal-gpu-operator/pkg/metrics"
)

// listPodResources asks kubelet's local PodResources API which devices are
// assigned to which Pod/container.
//
// This is how the official exporters obtain pod-level allocation telemetry
// without cluster-wide pods list RBAC: the socket is node-local and returns the
// exact device IDs this plugin advertised (e.g. "amd:<uuid>").
//
// A missing socket is normal (feature disabled, or kubelet not started yet) and
// returns an empty map, not an error.
func listPodResources(ctx context.Context, socket string) (map[string]metrics.PodRef, error) {
	if socket == "" {
		return nil, nil
	}
	if _, err := os.Stat(socket); err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}

	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	conn, err := grpc.DialContext(ctx, "unix:"+socket,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithBlock(),
		grpc.WithContextDialer(func(ctx context.Context, addr string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", strings.TrimPrefix(addr, "unix:"))
		}))
	if err != nil {
		return nil, fmt.Errorf("dial podresources socket %s: %w", socket, err)
	}
	defer func() { _ = conn.Close() }()

	resp, err := podresourcesv1.NewPodResourcesListerClient(conn).List(ctx, &podresourcesv1.ListPodResourcesRequest{})
	if err != nil {
		return nil, fmt.Errorf("list podresources: %w", err)
	}

	out := map[string]metrics.PodRef{}
	for _, pod := range resp.GetPodResources() {
		for _, c := range pod.GetContainers() {
			for _, dev := range c.GetDevices() {
				for _, id := range dev.GetDeviceIds() {
					out[id] = metrics.PodRef{
						Namespace: pod.GetNamespace(),
						Pod:       pod.GetName(),
						Container: c.GetName(),
					}
				}
			}
		}
	}
	return out, nil
}
