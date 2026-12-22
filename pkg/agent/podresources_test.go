package agent

import (
	"context"
	"net"
	"path/filepath"
	"testing"

	"google.golang.org/grpc"
	podresourcesv1 "k8s.io/kubelet/pkg/apis/podresources/v1"
)

type fakePodResources struct {
	podresourcesv1.UnimplementedPodResourcesListerServer
	resp *podresourcesv1.ListPodResourcesResponse
}

func (f *fakePodResources) List(context.Context, *podresourcesv1.ListPodResourcesRequest) (*podresourcesv1.ListPodResourcesResponse, error) {
	return f.resp, nil
}

func TestListPodResourcesMapsDeviceIDsToPods(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "kubelet.sock")
	lis, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer()
	podresourcesv1.RegisterPodResourcesListerServer(srv, &fakePodResources{resp: &podresourcesv1.ListPodResourcesResponse{
		PodResources: []*podresourcesv1.PodResources{{
			Name:      "trainer",
			Namespace: "default",
			Containers: []*podresourcesv1.ContainerResources{{
				Name: "app",
				Devices: []*podresourcesv1.ContainerDevices{{
					ResourceName: "amd.com/gpu",
					DeviceIds:    []string{"amd:u0"},
				}, {
					ResourceName: "alibabacloud.com/ppu",
					DeviceIds:    []string{"theader:GPU-1"},
				}},
			}},
		}},
	}})
	go func() { _ = srv.Serve(lis) }()
	defer srv.Stop()

	got, err := listPodResources(context.Background(), sock)
	if err != nil {
		t.Fatalf("listPodResources: %v", err)
	}
	if got["amd:u0"].Pod != "trainer" || got["amd:u0"].Namespace != "default" || got["amd:u0"].Container != "app" {
		t.Errorf("amd allocation wrong: %+v", got["amd:u0"])
	}
	if got["theader:GPU-1"].Pod != "trainer" {
		t.Errorf("ppu allocation wrong: %+v", got["theader:GPU-1"])
	}
}

func TestListPodResourcesMissingSocketIsNotAnError(t *testing.T) {
	got, err := listPodResources(context.Background(), filepath.Join(t.TempDir(), "absent.sock"))
	if err != nil || len(got) != 0 {
		t.Fatalf("want empty map and nil error, got %v %v", got, err)
	}
}
