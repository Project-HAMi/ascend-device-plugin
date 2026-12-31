package server

import (
	"context"
	"net"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/Project-HAMi/HAMi/pkg/util"
	"github.com/Project-HAMi/HAMi/pkg/util/client"
	"github.com/Project-HAMi/HAMi/pkg/util/nodelock"
	"google.golang.org/grpc"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/kubelet/pkg/apis/deviceplugin/v1beta1"
	podresources "k8s.io/kubelet/pkg/apis/podresources/v1"
)

type testPodResources struct {
	podresources.UnimplementedPodResourcesListerServer
	pods   []*podresources.PodResources
	onList func(context.Context) error
}

func (s *testPodResources) List(ctx context.Context, _ *podresources.ListPodResourcesRequest) (*podresources.ListPodResourcesResponse, error) {
	if s.onList != nil {
		if err := s.onList(ctx); err != nil {
			return nil, err
		}
	}
	return &podresources.ListPodResourcesResponse{PodResources: s.pods}, nil
}

func (backend *testPodResources) serve(t *testing.T, socket string) {
	t.Helper()
	l, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	s := grpc.NewServer()
	podresources.RegisterPodResourcesListerServer(s, backend)
	t.Cleanup(s.Stop)
	go func() { _ = s.Serve(l) }()
}

func TestAllocatePendingPod(t *testing.T) {
	const resource = "huawei.com/Ascend910"
	const empty = ";;"
	// A sorts before B in the fake API server's list.
	for _, tc := range []struct {
		name     string
		phase    string
		lock     string
		snapshot string
		wantErr  bool
	}{
		{"completed A", util.DeviceBindSuccess, "timestamp", "", false},
		{"completed A without lock", util.DeviceBindSuccess, "none", "", false},
		{"no slots left", util.DeviceBindSuccess, "timestamp", "no B", true},
		{"named lock selects B", util.DeviceBindAllocating, "named", "", false},
		{"only B admitted", util.DeviceBindAllocating, "timestamp", "B", false},
		{"A already has devices", util.DeviceBindAllocating, "timestamp", "A assigned", false},
		{"missing socket", util.DeviceBindAllocating, "timestamp", "", true},
		{"no match", util.DeviceBindAllocating, "timestamp", "empty", true},
		{"rejected A leaves Pending", util.DeviceBindAllocating, "timestamp", "rejected", false},
		{"A replaced while waiting", util.DeviceBindAllocating, "timestamp", "replaced", true},
		{"missing container", util.DeviceBindAllocating, "timestamp", "incomplete", true},
		{"still ambiguous", util.DeviceBindAllocating, "timestamp", "both", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ps, b, req := setupPendingShareAllocate(t)
			ps.setPendingDeviceShare(nil)
			ps.mgr.(*FakeManager).ResourceNameFunc = func() string { return resource }
			ps.podResourcesSocket = filepath.Join(t.TempDir(), "k.sock")
			ctx := context.Background()
			api := client.KubeClient.CoreV1()
			nodes, pods := api.Nodes(), api.Pods(b.Namespace)
			node, err := nodes.Get(ctx, ps.nodeName, metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			switch tc.lock {
			case "timestamp":
				node.Annotations[nodelock.NodeLockKey] = time.Now().UTC().Format(time.RFC3339)
			case "none":
				delete(node.Annotations, nodelock.NodeLockKey)
			}
			if _, err = nodes.Update(ctx, node, metav1.UpdateOptions{}); err != nil {
				t.Fatal(err)
			}
			a := b.DeepCopy()
			a.Name, a.UID = "a-previous", "a-uid"
			a.Annotations[util.DeviceBindPhase] = tc.phase
			if tc.phase == util.DeviceBindSuccess {
				a.Annotations[ps.toAllocDeviceAnno] = empty
			}
			if _, err = pods.Create(ctx, a, metav1.CreateOptions{}); err != nil {
				t.Fatal(err)
			}

			row := func(p *v1.Pod) *podresources.PodResources {
				return &podresources.PodResources{Name: p.Name, Namespace: p.Namespace, Containers: []*podresources.ContainerResources{{Name: "ctr-0"}}}
			}
			backend := &testPodResources{}
			switch tc.snapshot {
			case "no B":
				if err := pods.Delete(ctx, b.Name, metav1.DeleteOptions{}); err != nil {
					t.Fatal(err)
				}
			case "B":
				backend.pods = []*podresources.PodResources{row(b)}
			case "A assigned":
				held := row(a)
				held.Containers[0].Devices = []*podresources.ContainerDevices{{ResourceName: resource, DeviceIds: []string{"slot-0"}}}
				backend.pods = []*podresources.PodResources{held, row(b)}
			case "incomplete":
				backend.pods = []*podresources.PodResources{row(a), row(b)}
				backend.pods[0].Containers = nil
			case "both", "rejected", "replaced":
				backend.pods = []*podresources.PodResources{row(a), row(b)}
				// Change the API view after the initial list, without racing a timer.
				backend.onList = func(ctx context.Context) error {
					updated := a.DeepCopy()
					switch tc.snapshot {
					case "rejected":
						updated.Status.Phase = v1.PodFailed
					case "replaced":
						updated.UID = "different-uid"
					default:
						return nil
					}
					_, err := pods.Update(ctx, updated, metav1.UpdateOptions{})
					return err
				}
			}
			if tc.snapshot != "" && tc.snapshot != "no B" {
				backend.serve(t, ps.podResourcesSocket)
			}

			resp, allocErr := ps.Allocate(ctx, req)
			got, err := pods.Get(ctx, a.Name, metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got.Annotations, a.Annotations) {
				t.Errorf("unrelated Pod A changed: %v", got.Annotations)
			}
			if tc.wantErr {
				if allocErr == nil {
					t.Fatal("expected no unique allocation")
				}
				current, err := nodes.Get(ctx, ps.nodeName, metav1.GetOptions{})
				if err != nil {
					t.Fatal(err)
				}
				if current.Annotations[nodelock.NodeLockKey] != node.Annotations[nodelock.NodeLockKey] {
					t.Error("node lock changed")
				}
				if tc.snapshot != "no B" {
					got, err := pods.Get(ctx, b.Name, metav1.GetOptions{})
					if err != nil {
						t.Fatal(err)
					}
					if !reflect.DeepEqual(got.Annotations, b.Annotations) {
						t.Error("unconfirmed allocation changed Pod B")
					}
				}
				return
			}
			if allocErr != nil {
				t.Fatal(allocErr)
			}
			if len(resp.ContainerResponses) != 1 || resp.ContainerResponses[0].Envs["ASCEND_VISIBLE_DEVICES"] != "3" {
				t.Fatalf("unexpected response: %v", resp)
			}
			got, err = pods.Get(ctx, b.Name, metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if got.Annotations[util.DeviceBindPhase] != util.DeviceBindSuccess || got.Annotations[ps.toAllocDeviceAnno] == b.Annotations[ps.toAllocDeviceAnno] {
				t.Fatalf("B was not served: %v", got.Annotations)
			}
		})
	}
}

func TestPendingContainers(t *testing.T) {
	ps, b, req := setupPendingShareAllocate(t)
	b.Annotations[util.DeviceBindPhase] = util.DeviceBindSuccess
	b.Spec.InitContainers = []v1.Container{{Name: "init"}}
	b.Spec.Containers = append(b.Spec.Containers, v1.Container{Name: "later"})
	slot := b.Annotations[ps.toAllocDeviceAnno]
	b.Annotations[ps.toAllocDeviceAnno] = ";" + slot + slot
	if got := ps.pendingContainers(b, req); !reflect.DeepEqual(got, []string{"ctr-0"}) {
		t.Fatalf("next container = %v", got)
	}
	req.ContainerRequests = append(req.ContainerRequests, &v1beta1.ContainerAllocateRequest{DevicesIds: []string{"other"}})
	if got := ps.pendingContainers(b, req); !reflect.DeepEqual(got, []string{"ctr-0", "later"}) {
		t.Fatalf("batch = %v", got)
	}
	req.ContainerRequests[1].DevicesIds = append(req.ContainerRequests[1].DevicesIds, "extra")
	if got := ps.pendingContainers(b, req); len(got) != 0 {
		t.Fatalf("matched incorrect device count: %v", got)
	}
}
