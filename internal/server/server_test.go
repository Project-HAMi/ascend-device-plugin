/*
 * Copyright 2024 The HAMi Authors.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/grpclog"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/kubelet/pkg/apis/deviceplugin/v1beta1"

	"github.com/Project-HAMi/HAMi/pkg/device"
	"github.com/Project-HAMi/HAMi/pkg/device/ascend"
	"github.com/Project-HAMi/HAMi/pkg/util"
	"github.com/Project-HAMi/HAMi/pkg/util/client"
	"github.com/Project-HAMi/HAMi/pkg/util/nodelock"
	"github.com/Project-HAMi/ascend-device-plugin/internal/cleanup"
	"github.com/Project-HAMi/ascend-device-plugin/internal/manager"
)

const testCommonWord = "Ascend910"

// CleanupFunc is the return type of test setup helpers that modify global state.
// Callers typically pass the returned function to t.Cleanup.
type CleanupFunc func()

// cd is a test helper that constructs a device.ContainerDevice.
func cd(uuid, typ string, usedmem, usedcores int32) device.ContainerDevice {
	return device.ContainerDevice{
		UUID:      uuid,
		Type:      typ,
		Usedmem:   usedmem,
		Usedcores: usedcores,
	}
}

// setupInRequestDevices registers the test commonWord in device.InRequestDevices
// and DevicesToHandle, and returns a cleanup function to restore the original state.
func setupInRequestDevices(commonWord string) CleanupFunc {
	origAnno := device.InRequestDevices[commonWord]
	device.InRequestDevices[commonWord] = fmt.Sprintf("hami.io/%s-devices-to-allocate", commonWord)

	origDevicesToHandle := device.DevicesToHandle
	device.DevicesToHandle = append(device.DevicesToHandle, commonWord)

	return func() {
		delete(device.InRequestDevices, commonWord)
		if origAnno != "" {
			device.InRequestDevices[commonWord] = origAnno
		}
		device.DevicesToHandle = origDevicesToHandle
	}
}

// setupFakeClient sets client.KubeClient to a fake clientset pre-loaded with
// the given pods and nodes, and returns a cleanup function to restore the
// original client.
func setupFakeClient(pods []*v1.Pod, nodes []*v1.Node) CleanupFunc {
	orig := client.KubeClient
	fc := fake.NewSimpleClientset()
	for _, p := range pods {
		_, _ = fc.CoreV1().Pods(p.Namespace).Create(context.Background(), p, metav1.CreateOptions{})
	}
	for _, n := range nodes {
		_, _ = fc.CoreV1().Nodes().Create(context.Background(), n, metav1.CreateOptions{})
	}
	client.KubeClient = fc
	return func() { client.KubeClient = orig }
}

// setupAllocateEnv creates a fake clientset with a node (with nodelock annotation
// pointing to the pod) and a pod with the specified number of containers, returning
// both along with a cleanup function.
func setupAllocateEnv(nodeName, podName, podNamespace string, numContainers int, podAnnotations map[string]string) (*v1.Node, *v1.Pod, CleanupFunc) {
	lockValue := fmt.Sprintf("2024-01-01T00:00:00Z,%s,%s", podNamespace, podName)
	node := &v1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: nodeName,
			Annotations: map[string]string{
				nodelock.NodeLockKey: lockValue,
			},
		},
	}
	containers := make([]v1.Container, numContainers)
	for i := range containers {
		containers[i].Name = fmt.Sprintf("ctr-%d", i)
	}
	pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:        podName,
			Namespace:   podNamespace,
			Annotations: podAnnotations,
		},
		Spec: v1.PodSpec{
			NodeName:   nodeName,
			Containers: containers,
		},
	}
	cleanup := setupFakeClient([]*v1.Pod{pod}, []*v1.Node{node})
	return node, pod, cleanup
}

// ============================================================================
// Allocate tests
// ============================================================================

// composeCleanup combines multiple CleanupFuncs into one that runs in reverse order.
func composeCleanup(fns ...CleanupFunc) CleanupFunc {
	return func() {
		for _, fn := range slices.Backward(fns) {
			fn()
		}
	}
}

func TestAllocate(t *testing.T) {
	type allocateArgs struct {
		ps   *PluginServer
		reqs *v1beta1.AllocateRequest
	}

	type allocateWant struct {
		containerResponses []*v1beta1.ContainerAllocateResponse
		nodeLockReleased   bool
	}

	tests := []struct {
		name    string
		args    allocateArgs
		want    allocateWant
		wantErr string
		setup   func() CleanupFunc
	}{
		{
			name: "GetPendingPodFails",
			args: allocateArgs{
				ps: &PluginServer{
					commonWord:        testCommonWord,
					nodeName:          "missing-node",
					toAllocDeviceAnno: "hami.io/Ascend910-devices-to-allocate",
					allocAnno:         "huawei.com/Ascend910",
					mgr:               &FakeManager{},
				},
				reqs: &v1beta1.AllocateRequest{
					ContainerRequests: []*v1beta1.ContainerAllocateRequest{
						{DevicesIds: []string{"uuid1-0"}},
					},
				},
			},
			wantErr: "get pending pod",
			setup:   func() CleanupFunc { return setupFakeClient(nil, nil) },
		},
		{
			name: "SingleContainerSingleDevice",
			args: allocateArgs{
				ps: &PluginServer{
					commonWord:        testCommonWord,
					nodeName:          "test-node",
					toAllocDeviceAnno: "hami.io/Ascend910-devices-to-allocate",
					allocAnno:         "huawei.com/Ascend910",
					mgr: &FakeManager{
						GetDeviceByUUIDFunc: func(uuid string) *manager.Device {
							return &manager.Device{UUID: "uuid1", PhyID: 3}
						},
					},
				},
				reqs: &v1beta1.AllocateRequest{
					ContainerRequests: []*v1beta1.ContainerAllocateRequest{
						{DevicesIds: []string{"uuid1-0"}},
					},
				},
			},
			want: allocateWant{
				containerResponses: []*v1beta1.ContainerAllocateResponse{
					{Envs: map[string]string{"ASCEND_VISIBLE_DEVICES": "3", "ASCEND_VNPU_SPECS": "vir01"}},
				},
				nodeLockReleased: true,
			},
			setup: func() CleanupFunc {
				c1 := setupInRequestDevices("Ascend910")
				toAllocAnno := "hami.io/Ascend910-devices-to-allocate"
				allocAnno := "huawei.com/Ascend910"
				containerDevs := device.EncodePodSingleDevice(device.PodSingleDevice{
					{cd("uuid1", "Ascend910", 1024, 4)},
				})
				rtInfo := []ascend.RuntimeInfo{{UUID: "uuid1", Temp: "vir01"}}
				rtData, _ := json.Marshal(rtInfo)
				_, _, c2 := setupAllocateEnv("test-node", "test-pod", "default", 1, map[string]string{
					toAllocAnno:                           containerDevs,
					allocAnno:                             string(rtData),
					util.BindTimeAnnotations:              "2024-01-01T00:00:00Z",
					util.DeviceBindPhase:                  util.DeviceBindAllocating,
					"hami.io/Ascend910-devices-allocated": containerDevs,
				})
				return composeCleanup(c2, c1)
			},
		},
		{
			name: "DeviceNumberMismatch",
			args: allocateArgs{
				ps: &PluginServer{
					commonWord:        testCommonWord,
					nodeName:          "test-node",
					toAllocDeviceAnno: "hami.io/Ascend910-devices-to-allocate",
					allocAnno:         "huawei.com/Ascend910",
					mgr: &FakeManager{
						GetDeviceByUUIDFunc: func(uuid string) *manager.Device {
							return &manager.Device{UUID: uuid, PhyID: 0}
						},
					},
				},
				reqs: &v1beta1.AllocateRequest{
					ContainerRequests: []*v1beta1.ContainerAllocateRequest{
						{DevicesIds: []string{"uuid1-0"}},
					},
				},
			},
			wantErr: "device number not matched",
			setup: func() CleanupFunc {
				c1 := setupInRequestDevices("Ascend910")
				toAllocAnno := "hami.io/Ascend910-devices-to-allocate"
				allocAnno := "huawei.com/Ascend910"
				containerDevs := device.EncodePodSingleDevice(device.PodSingleDevice{
					{cd("uuid1", "Ascend910", 1024, 4), cd("uuid2", "Ascend910", 2048, 8)},
				})
				rtInfo := []ascend.RuntimeInfo{
					{UUID: "uuid1", Temp: "vir01"},
					{UUID: "uuid2", Temp: "vir01"},
				}
				rtData, _ := json.Marshal(rtInfo)
				_, _, c2 := setupAllocateEnv("test-node", "test-pod", "default", 1, map[string]string{
					toAllocAnno:              containerDevs,
					allocAnno:                string(rtData),
					util.BindTimeAnnotations: "2024-01-01T00:00:00Z",
					util.DeviceBindPhase:     util.DeviceBindAllocating,
				})
				return composeCleanup(c2, c1)
			},
		},
		{
			name: "MultiContainer",
			args: allocateArgs{
				ps: &PluginServer{
					commonWord:        testCommonWord,
					nodeName:          "test-node",
					toAllocDeviceAnno: "hami.io/Ascend910-devices-to-allocate",
					allocAnno:         "huawei.com/Ascend910",
					mgr: &FakeManager{
						GetDeviceByUUIDFunc: func(uuid string) *manager.Device {
							switch uuid {
							case "uuid1":
								return &manager.Device{UUID: "uuid1", PhyID: 0}
							case "uuid2":
								return &manager.Device{UUID: "uuid2", PhyID: 1}
							default:
								return nil
							}
						},
					},
				},
				reqs: &v1beta1.AllocateRequest{
					ContainerRequests: []*v1beta1.ContainerAllocateRequest{
						{DevicesIds: []string{"uuid1-0"}},
						{DevicesIds: []string{"uuid2-0"}},
					},
				},
			},
			want: allocateWant{
				containerResponses: []*v1beta1.ContainerAllocateResponse{
					{Envs: map[string]string{"ASCEND_VISIBLE_DEVICES": "0", "ASCEND_VNPU_SPECS": "vir01"}},
					{Envs: map[string]string{"ASCEND_VISIBLE_DEVICES": "1", "ASCEND_VNPU_SPECS": "vir02"}},
				},
			},
			setup: func() CleanupFunc {
				c1 := setupInRequestDevices("Ascend910")
				toAllocAnno := "hami.io/Ascend910-devices-to-allocate"
				allocAnno := "huawei.com/Ascend910"
				containerDevs := device.EncodePodSingleDevice(device.PodSingleDevice{
					{cd("uuid1", "Ascend910", 1024, 4)},
					{cd("uuid2", "Ascend910", 2048, 8)},
				})
				rtInfo := []ascend.RuntimeInfo{
					{UUID: "uuid1", Temp: "vir01"},
					{UUID: "uuid2", Temp: "vir02"},
				}
				rtData, _ := json.Marshal(rtInfo)
				_, _, c2 := setupAllocateEnv("test-node", "test-pod", "default", 2, map[string]string{
					toAllocAnno:              containerDevs,
					allocAnno:                string(rtData),
					util.BindTimeAnnotations: "2024-01-01T00:00:00Z",
					util.DeviceBindPhase:     util.DeviceBindAllocating,
				})
				return composeCleanup(c2, c1)
			},
		},
		{
			name: "BuildResponseError",
			args: allocateArgs{
				ps: &PluginServer{
					commonWord:        testCommonWord,
					nodeName:          "test-node",
					toAllocDeviceAnno: "hami.io/Ascend910-devices-to-allocate",
					allocAnno:         "huawei.com/Ascend910",
					mgr:               &FakeManager{},
				},
				reqs: &v1beta1.AllocateRequest{
					ContainerRequests: []*v1beta1.ContainerAllocateRequest{
						{DevicesIds: []string{"unknown-uuid-0"}},
					},
				},
			},
			wantErr: "unknown uuid",
			setup: func() CleanupFunc {
				c1 := setupInRequestDevices("Ascend910")
				toAllocAnno := "hami.io/Ascend910-devices-to-allocate"
				allocAnno := "huawei.com/Ascend910"
				containerDevs := device.EncodePodSingleDevice(device.PodSingleDevice{
					{cd("unknown-uuid", "Ascend910", 1024, 4)},
				})
				rtInfo := []ascend.RuntimeInfo{{UUID: "unknown-uuid", Temp: "vir01"}}
				rtData, _ := json.Marshal(rtInfo)
				_, _, c2 := setupAllocateEnv("test-node", "test-pod", "default", 1, map[string]string{
					toAllocAnno:              containerDevs,
					allocAnno:                string(rtData),
					util.BindTimeAnnotations: "2024-01-01T00:00:00Z",
					util.DeviceBindPhase:     util.DeviceBindAllocating,
				})
				return composeCleanup(c2, c1)
			},
		},
		{
			name: "NodeLockReleasedOnError",
			args: allocateArgs{
				ps: &PluginServer{
					commonWord:        testCommonWord,
					nodeName:          "test-node",
					toAllocDeviceAnno: "hami.io/Ascend910-devices-to-allocate",
					allocAnno:         "huawei.com/Ascend910",
					mgr:               &FakeManager{},
				},
				reqs: &v1beta1.AllocateRequest{
					ContainerRequests: []*v1beta1.ContainerAllocateRequest{
						{DevicesIds: []string{"uuid1-0"}},
					},
				},
			},
			want: allocateWant{
				nodeLockReleased: true,
			},
			wantErr: "annotation",
			setup: func() CleanupFunc {
				c1 := setupInRequestDevices("Ascend910")
				toAllocAnno := "hami.io/Ascend910-devices-to-allocate"
				containerDevs := device.EncodePodSingleDevice(device.PodSingleDevice{
					{cd("uuid1", "Ascend910", 1024, 4)},
				})
				_, _, c2 := setupAllocateEnv("test-node", "test-pod", "default", 1, map[string]string{
					toAllocAnno:              containerDevs,
					util.BindTimeAnnotations: "2024-01-01T00:00:00Z",
					util.DeviceBindPhase:     util.DeviceBindAllocating,
				})
				return composeCleanup(c2, c1)
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Cleanup(tc.setup())

			resp, err := tc.args.ps.Allocate(context.Background(), tc.args.reqs)

			if tc.wantErr != "" {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				if !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("error should contain %q, got: %v", tc.wantErr, err)
				}
			} else {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
			}

			// Check container responses
			if tc.want.containerResponses != nil && resp != nil {
				if len(resp.ContainerResponses) != len(tc.want.containerResponses) {
					t.Fatalf("expected %d container responses, got %d", len(tc.want.containerResponses), len(resp.ContainerResponses))
				}
				for i, wantCR := range tc.want.containerResponses {
					gotCR := resp.ContainerResponses[i]
					for k, wantVal := range wantCR.Envs {
						if gotCR.Envs[k] != wantVal {
							t.Fatalf("container[%d] env[%q] = %q, want %q", i, k, gotCR.Envs[k], wantVal)
						}
					}
				}
			}

			// Check node lock state
			if tc.want.nodeLockReleased && tc.args.ps.nodeName != "missing-node" {
				updatedNode, nErr := client.KubeClient.CoreV1().Nodes().Get(context.Background(), tc.args.ps.nodeName, metav1.GetOptions{})
				if nErr != nil {
					t.Fatalf("failed to get node: %v", nErr)
				}
				if _, hasLock := updatedNode.Annotations[nodelock.NodeLockKey]; hasLock {
					t.Fatal("node lock should have been released")
				}
			}
		})
	}
}

func setupPendingShareAllocate(t *testing.T) (*PluginServer, *v1.Pod, *v1beta1.AllocateRequest) {
	t.Helper()
	const nodeName = "test-node"
	const uuid = "uuid1"
	const toAllocate = "hami.io/Ascend910-devices-to-allocate"
	const allocated = "huawei.com/Ascend910"
	ctx := context.Background()
	t.Cleanup(setupInRequestDevices(testCommonWord))
	node, pod, cleanup := setupAllocateEnv(nodeName, "test-pod", "default", 1, map[string]string{
		toAllocate: device.EncodePodSingleDevice(device.PodSingleDevice{
			{cd(uuid, testCommonWord, 1024, 4)},
		}),
		allocated:                    `[{"UUID":"uuid1","Temp":"vir01"}]`,
		util.BindTimeAnnotations:     time.Now().Format(time.RFC3339),
		util.DeviceBindPhase:         util.DeviceBindAllocating,
		util.AssignedNodeAnnotations: nodeName,
	})
	t.Cleanup(cleanup)
	pod.Status.Phase = v1.PodPending
	if _, err := client.KubeClient.CoreV1().Pods(pod.Namespace).UpdateStatus(ctx, pod, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	node.Annotations[nodelock.NodeLockKey] = nodelock.GenerateNodeLockKeyByPod(pod)
	if _, err := client.KubeClient.CoreV1().Nodes().Update(ctx, node, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	ps := &PluginServer{
		commonWord:        testCommonWord,
		nodeName:          nodeName,
		toAllocDeviceAnno: toAllocate,
		allocAnno:         allocated,
		mgr: &FakeManager{GetDeviceByUUIDFunc: func(uuid string) *manager.Device {
			return &manager.Device{UUID: uuid, PhyID: 3}
		}},
		pendingDeviceShare: []shareTarget{{uuid: uuid, hardFailure: true}},
	}
	request := &v1beta1.AllocateRequest{ContainerRequests: []*v1beta1.ContainerAllocateRequest{
		{DevicesIds: []string{uuid + "-0"}},
	}}
	return ps, pod, request
}

type pendingShareWaitContext struct {
	context.Context
	started chan struct{}
}

func (ctx pendingShareWaitContext) Deadline() (time.Time, bool) {
	select {
	case ctx.started <- struct{}{}:
	default:
	}
	return ctx.Context.Deadline()
}

type pendingShareAllocateResult struct {
	response *v1beta1.AllocateResponse
	err      error
}

func startPendingShareAllocate(t *testing.T, ps *PluginServer, request *v1beta1.AllocateRequest) (context.CancelFunc, <-chan pendingShareAllocateResult) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	waitContext := pendingShareWaitContext{Context: ctx, started: make(chan struct{}, 1)}
	result := make(chan pendingShareAllocateResult, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		response, err := ps.Allocate(waitContext, request)
		result <- pendingShareAllocateResult{response: response, err: err}
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	select {
	case <-waitContext.started:
	case got := <-result:
		t.Fatalf("Allocate returned before waiting for device-share: %v", got.err)
	case <-ctx.Done():
		t.Fatalf("Allocate did not reach the device-share wait: %v", ctx.Err())
	}
	return cancel, result
}

func assertPendingShareBinding(t *testing.T, ps *PluginServer, pod *v1.Pod, wantPhase string, wantLocked bool) {
	t.Helper()
	ctx := context.Background()
	current, err := client.KubeClient.CoreV1().Pods(pod.Namespace).Get(ctx, pod.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if current.Annotations[util.DeviceBindPhase] != wantPhase {
		t.Fatalf("bind phase = %q, want %q", current.Annotations[util.DeviceBindPhase], wantPhase)
	}
	if wantPhase != util.DeviceBindSuccess && current.Annotations[ps.toAllocDeviceAnno] != pod.Annotations[ps.toAllocDeviceAnno] {
		t.Fatal("allocation annotation changed before allocation succeeded")
	}
	node, err := client.KubeClient.CoreV1().Nodes().Get(ctx, ps.nodeName, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	lock, locked := node.Annotations[nodelock.NodeLockKey]
	if wantLocked != locked || locked && !strings.HasSuffix(lock, ","+pod.Namespace+","+pod.Name) {
		t.Fatalf("node lock = %q, want locked = %v for %s/%s", lock, wantLocked, pod.Namespace, pod.Name)
	}
}

func TestAllocatePendingDeviceShare(t *testing.T) {
	t.Run("RecoversWithoutReleasingLock", func(t *testing.T) {
		ps, pod, request := setupPendingShareAllocate(t)
		withFakeNpuSmi(t, func(...string) ([]byte, error) { return nil, nil })
		_, result := startPendingShareAllocate(t, ps, request)
		assertPendingShareBinding(t, ps, pod, util.DeviceBindAllocating, true)
		otherPod := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "other-pod", Namespace: pod.Namespace}}
		if err := nodelock.LockNode(ps.nodeName, NodeLockAscend, otherPod); err == nil {
			t.Fatal("another pod acquired the node lock during device-share recovery")
		}
		ps.retryPendingDeviceShare()
		got := <-result
		if got.err != nil {
			t.Fatalf("Allocate failed after device-share recovered: %v", got.err)
		}
		if got.response == nil || len(got.response.ContainerResponses) != 1 || got.response.ContainerResponses[0].Envs["ASCEND_VISIBLE_DEVICES"] != "3" {
			t.Fatalf("unexpected allocation response: %v", got.response)
		}
		assertPendingShareBinding(t, ps, pod, util.DeviceBindSuccess, false)
	})
	t.Run("TimeoutReleasesLock", func(t *testing.T) {
		ps, pod, request := setupPendingShareAllocate(t)
		originalTimeout := deviceShareAllocateTimeout
		deviceShareAllocateTimeout = 10 * time.Millisecond
		t.Cleanup(func() { deviceShareAllocateTimeout = originalTimeout })
		if _, err := ps.Allocate(context.Background(), request); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Allocate error = %v, want deadline exceeded", err)
		}
		assertPendingShareBinding(t, ps, pod, util.DeviceBindFailed, false)
	})
	t.Run("CancellationPreservesBinding", func(t *testing.T) {
		ps, pod, request := setupPendingShareAllocate(t)
		cancel, result := startPendingShareAllocate(t, ps, request)
		cancel()
		if got := <-result; !errors.Is(got.err, context.Canceled) {
			t.Fatalf("Allocate error = %v, want canceled", got.err)
		}
		assertPendingShareBinding(t, ps, pod, util.DeviceBindAllocating, true)
	})
	t.Run("LostLockPreservesBinding", func(t *testing.T) {
		ps, pod, request := setupPendingShareAllocate(t)
		_, result := startPendingShareAllocate(t, ps, request)
		if err := nodelock.ReleaseNodeLock(ps.nodeName, NodeLockAscend, pod, false); err != nil {
			t.Fatal(err)
		}
		ps.setPendingDeviceShare(nil)
		if got := <-result; got.err == nil || !strings.Contains(got.err.Error(), "node lock is missing") {
			t.Fatalf("Allocate error = %v, want missing node lock", got.err)
		}
		assertPendingShareBinding(t, ps, pod, util.DeviceBindAllocating, false)
	})
	t.Run("ChangedOwnerPreservesBindings", func(t *testing.T) {
		ps, pod, request := setupPendingShareAllocate(t)
		_, result := startPendingShareAllocate(t, ps, request)
		ctx := context.Background()
		otherPod := pod.DeepCopy()
		otherPod.Name = "other-pod"
		if _, err := client.KubeClient.CoreV1().Pods(pod.Namespace).Create(ctx, otherPod, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
		node, err := client.KubeClient.CoreV1().Nodes().Get(ctx, ps.nodeName, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		node.Annotations[nodelock.NodeLockKey] = nodelock.GenerateNodeLockKeyByPod(otherPod)
		if _, err := client.KubeClient.CoreV1().Nodes().Update(ctx, node, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
		ps.setPendingDeviceShare(nil)
		if got := <-result; got.err == nil || !strings.Contains(got.err.Error(), "allocation binding changed") {
			t.Fatalf("Allocate error = %v, want binding changed", got.err)
		}
		assertPendingShareBinding(t, ps, otherPod, util.DeviceBindAllocating, true)
		current, err := client.KubeClient.CoreV1().Pods(pod.Namespace).Get(ctx, pod.Name, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if current.Annotations[util.DeviceBindPhase] != util.DeviceBindAllocating || current.Annotations[ps.toAllocDeviceAnno] != pod.Annotations[ps.toAllocDeviceAnno] {
			t.Fatal("the original pod's binding changed after it lost the node lock")
		}
	})
}

// ============================================================================
// NewPluginServer tests
// ============================================================================

func TestNewPluginServer(t *testing.T) {
	// The constructor writes HAMi's shared registration map, so these cases
	// must run sequentially and restore their registrations.

	type newPluginServerArgs struct {
		commonWord string
		nodeName   string
	}

	type newPluginServerWant struct {
		registerAnno  string
		handshakeAnno string
		allocAnno     string
		toAllocAnno   string
	}

	tests := []struct {
		name    string
		args    newPluginServerArgs
		want    newPluginServerWant
		wantErr bool
	}{
		{
			name: "Ascend910A",
			args: newPluginServerArgs{commonWord: "Ascend910A", nodeName: "test-node"},
			want: newPluginServerWant{
				registerAnno:  "hami.io/node-register-Ascend910A",
				handshakeAnno: "hami.io/node-handshake-Ascend910A",
				allocAnno:     "huawei.com/Ascend910A",
				toAllocAnno:   "hami.io/Ascend910A-devices-to-allocate",
			},
		},
		{
			name: "Ascend910B2",
			args: newPluginServerArgs{commonWord: "Ascend910B2", nodeName: "test-node"},
			want: newPluginServerWant{
				registerAnno:  "hami.io/node-register-Ascend910B2",
				handshakeAnno: "hami.io/node-handshake-Ascend910B2",
				allocAnno:     "huawei.com/Ascend910B2",
				toAllocAnno:   "hami.io/Ascend910B2-devices-to-allocate",
			},
		},
		{
			name: "Ascend910B3",
			args: newPluginServerArgs{commonWord: "Ascend910B3", nodeName: "test-node"},
			want: newPluginServerWant{
				registerAnno:  "hami.io/node-register-Ascend910B3",
				handshakeAnno: "hami.io/node-handshake-Ascend910B3",
				allocAnno:     "huawei.com/Ascend910B3",
				toAllocAnno:   "hami.io/Ascend910B3-devices-to-allocate",
			},
		},
		{
			name: "Ascend910B4-1",
			args: newPluginServerArgs{commonWord: "Ascend910B4-1", nodeName: "test-node"},
			want: newPluginServerWant{
				registerAnno:  "hami.io/node-register-Ascend910B4-1",
				handshakeAnno: "hami.io/node-handshake-Ascend910B4-1",
				allocAnno:     "huawei.com/Ascend910B4-1",
				toAllocAnno:   "hami.io/Ascend910B4-1-devices-to-allocate",
			},
		},
		{
			name: "Ascend910B4",
			args: newPluginServerArgs{commonWord: "Ascend910B4", nodeName: "test-node"},
			want: newPluginServerWant{
				registerAnno:  "hami.io/node-register-Ascend910B4",
				handshakeAnno: "hami.io/node-handshake-Ascend910B4",
				allocAnno:     "huawei.com/Ascend910B4",
				toAllocAnno:   "hami.io/Ascend910B4-devices-to-allocate",
			},
		},
		{
			name: "Ascend310P",
			args: newPluginServerArgs{commonWord: "Ascend310P", nodeName: "test-node"},
			want: newPluginServerWant{
				registerAnno:  "hami.io/node-register-Ascend310P",
				handshakeAnno: "hami.io/node-handshake-Ascend310P",
				allocAnno:     "huawei.com/Ascend310P",
				toAllocAnno:   "hami.io/Ascend310P-devices-to-allocate",
			},
		},
		{
			name: "Ascend910C",
			args: newPluginServerArgs{commonWord: "Ascend910C", nodeName: "test-node"},
			want: newPluginServerWant{
				registerAnno:  "hami.io/node-register-Ascend910C",
				handshakeAnno: "hami.io/node-handshake-Ascend910C",
				allocAnno:     "huawei.com/Ascend910C",
				toAllocAnno:   "hami.io/Ascend910C-devices-to-allocate",
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			original, existed := device.InRequestDevices[tc.args.commonWord]
			t.Cleanup(func() {
				if existed {
					device.InRequestDevices[tc.args.commonWord] = original
				} else {
					delete(device.InRequestDevices, tc.args.commonWord)
				}
			})
			mgr := &FakeManager{CommonWordFunc: func() string { return tc.args.commonWord }}
			ps, err := NewPluginServer(mgr, tc.args.nodeName, 60, false)
			if (err != nil) != tc.wantErr {
				t.Fatalf("NewPluginServer() error = %v, wantErr %v", err, tc.wantErr)
			}
			if ps.registerAnno != tc.want.registerAnno {
				t.Errorf("registerAnno = %q, want %q", ps.registerAnno, tc.want.registerAnno)
			}
			if ps.handshakeAnno != tc.want.handshakeAnno {
				t.Errorf("handshakeAnno = %q, want %q", ps.handshakeAnno, tc.want.handshakeAnno)
			}
			if ps.allocAnno != tc.want.allocAnno {
				t.Errorf("allocAnno = %q, want %q", ps.allocAnno, tc.want.allocAnno)
			}
			if ps.toAllocDeviceAnno != tc.want.toAllocAnno {
				t.Errorf("toAllocDeviceAnno = %q, want %q", ps.toAllocDeviceAnno, tc.want.toAllocAnno)
			}
		})
	}
}

func TestNewPluginServerCleanupInterval(t *testing.T) {
	const commonWord = "TestCleanupInterval"
	original, existed := device.InRequestDevices[commonWord]
	t.Cleanup(func() {
		if existed {
			device.InRequestDevices[commonWord] = original
		} else {
			delete(device.InRequestDevices, commonWord)
		}
	})

	for _, tc := range []struct {
		name     string
		interval int
		enabled  bool
		wantErr  bool
	}{
		{name: "enabled positive interval", interval: 60, enabled: true},
		{name: "enabled zero interval", interval: 0, enabled: true, wantErr: true},
		{name: "enabled negative interval", interval: -1, enabled: true, wantErr: true},
		{name: "disabled zero interval", interval: 0},
		{name: "disabled negative interval", interval: -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mgr := &FakeManager{CommonWordFunc: func() string { return commonWord }}
			ps, err := NewPluginServer(mgr, "test-node", tc.interval, tc.enabled)
			if tc.wantErr {
				if err == nil || ps != nil {
					t.Fatalf("NewPluginServer() = (%v, %v), want rejected cleanup interval", ps, err)
				}
				return
			}
			if err != nil || ps == nil {
				t.Fatalf("NewPluginServer() = (%v, %v), want valid configuration", ps, err)
			}
		})
	}
}

func TestNewPluginServer_RegistersInRequestDevices(t *testing.T) {
	commonWord := "Ascend910"
	origVal := device.InRequestDevices[commonWord]
	delete(device.InRequestDevices, commonWord)
	defer func() {
		if origVal != "" {
			device.InRequestDevices[commonWord] = origVal
		} else {
			delete(device.InRequestDevices, commonWord)
		}
	}()

	mgr := &FakeManager{
		CommonWordFunc: func() string { return commonWord },
	}
	ps, err := NewPluginServer(mgr, "test-node", 60, false)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	got, ok := device.InRequestDevices[commonWord]
	if !ok {
		t.Fatal("InRequestDevices[commonWord] not registered")
	}
	want := ps.toAllocDeviceAnno
	if got != want {
		t.Errorf("InRequestDevices[%q] = %q, want %q", commonWord, got, want)
	}
}

// ============================================================================
// apiDevices tests
// ============================================================================

func TestApiDevices(t *testing.T) {
	type apiDevicesArgs struct {
		mgr *FakeManager
	}

	tests := []struct {
		name string
		args apiDevicesArgs
		want []*v1beta1.Device
	}{
		{
			name: "EmptyDeviceList",
			args: apiDevicesArgs{
				mgr: &FakeManager{
					GetDevicesFunc:   func() []*manager.Device { return nil },
					VDeviceCountFunc: func() int { return 1 },
				},
			},
			want: nil,
		},
		{
			name: "SingleDeviceVCount1",
			args: apiDevicesArgs{
				mgr: &FakeManager{
					GetDevicesFunc: func() []*manager.Device {
						return []*manager.Device{{UUID: "uuid1", Health: true}}
					},
					VDeviceCountFunc: func() int { return 1 },
				},
			},
			want: []*v1beta1.Device{
				{ID: "uuid1-0", Health: v1beta1.Healthy},
			},
		},
		{
			name: "SingleDeviceVCount3",
			args: apiDevicesArgs{
				mgr: &FakeManager{
					GetDevicesFunc: func() []*manager.Device {
						return []*manager.Device{{UUID: "uuid1", Health: true}}
					},
					VDeviceCountFunc: func() int { return 3 },
				},
			},
			want: []*v1beta1.Device{
				{ID: "uuid1-0", Health: v1beta1.Healthy},
				{ID: "uuid1-1", Health: v1beta1.Healthy},
				{ID: "uuid1-2", Health: v1beta1.Healthy},
			},
		},
		{
			name: "UnhealthyDevice",
			args: apiDevicesArgs{
				mgr: &FakeManager{
					GetDevicesFunc: func() []*manager.Device {
						return []*manager.Device{{UUID: "uuid1", Health: false}}
					},
					VDeviceCountFunc: func() int { return 1 },
				},
			},
			want: []*v1beta1.Device{
				{ID: "uuid1-0", Health: v1beta1.Unhealthy},
			},
		},
		{
			name: "MultipleDevicesDifferentHealth",
			args: apiDevicesArgs{
				mgr: &FakeManager{
					GetDevicesFunc: func() []*manager.Device {
						return []*manager.Device{
							{UUID: "uuid1", Health: true},
							{UUID: "uuid2", Health: false},
						}
					},
					VDeviceCountFunc: func() int { return 2 },
				},
			},
			want: []*v1beta1.Device{
				{ID: "uuid1-0", Health: v1beta1.Healthy},
				{ID: "uuid1-1", Health: v1beta1.Healthy},
				{ID: "uuid2-0", Health: v1beta1.Unhealthy},
				{ID: "uuid2-1", Health: v1beta1.Unhealthy},
			},
		},
		{
			name: "VDeviceCountZero",
			args: apiDevicesArgs{
				mgr: &FakeManager{
					GetDevicesFunc: func() []*manager.Device {
						return []*manager.Device{{UUID: "uuid1", Health: true}}
					},
					VDeviceCountFunc: func() int { return 0 },
				},
			},
			want: nil,
		},
		{
			name: "EmptySliceDeviceList",
			args: apiDevicesArgs{
				mgr: &FakeManager{
					GetDevicesFunc:   func() []*manager.Device { return []*manager.Device{} },
					VDeviceCountFunc: func() int { return 1 },
				},
			},
			want: nil,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ps := &PluginServer{mgr: tc.args.mgr}
			got := ps.apiDevices()

			if len(got) != len(tc.want) {
				t.Fatalf("expected %d devices, got %d", len(tc.want), len(got))
			}
			for i, wantDev := range tc.want {
				if got[i].ID != wantDev.ID {
					t.Errorf("device[%d].ID = %q, want %q", i, got[i].ID, wantDev.ID)
				}
				if got[i].Health != wantDev.Health {
					t.Errorf("device[%d].Health = %v, want %v", i, got[i].Health, wantDev.Health)
				}
			}
		})
	}
}

// ============================================================================
// CleanupIdleVNPUs tests
// ============================================================================

func TestCleanupIdleVNPUs(t *testing.T) {
	type cleanupIdleVNPUsArgs struct {
		reconciler cleanup.IdleVNPUReconciler
	}

	tests := []struct {
		name    string
		args    cleanupIdleVNPUsArgs
		wantErr bool
	}{
		{
			name: "DelegatesToReconciler",
			args: cleanupIdleVNPUsArgs{
				reconciler: cleanup.ReconcilerFunc(func(context.Context) (cleanup.ReconcileResult, error) {
					return cleanup.ReconcileResult{}, nil
				}),
			},
		},
		{
			name: "ReturnsReconcilerError",
			args: cleanupIdleVNPUsArgs{
				reconciler: cleanup.ReconcilerFunc(func(context.Context) (cleanup.ReconcileResult, error) {
					return cleanup.ReconcileResult{}, fmt.Errorf("cleanup failed")
				}),
			},
			wantErr: true,
		},
		{
			name: "ReconcilerReturnsNil",
			args: cleanupIdleVNPUsArgs{
				reconciler: cleanup.ReconcilerFunc(func(context.Context) (cleanup.ReconcileResult, error) {
					return cleanup.ReconcileResult{}, nil
				}),
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ps := &PluginServer{idleVNPUReconciler: tc.args.reconciler}
			err := ps.CleanupIdleVNPUs()
			if (err != nil) != tc.wantErr {
				t.Fatalf("CleanupIdleVNPUs() error = %v, wantErr %v", err, tc.wantErr)
			}
		})
	}
}

// ============================================================================
// gRPC restart tests
// ============================================================================

// panicOnFatalLogger is a gRPC logger that converts Fatalf calls to panics.
// This allows tests to verify that gRPC does NOT call Fatalf (which would
// otherwise call os.Exit(1) and abort the test process).
//
// Usage:
//
//	defer grpclog.SetLoggerV2(grpclog.NewLoggerV2(os.Stderr, os.Stderr, os.Stderr))
//	grpclog.SetLoggerV2(newPanicOnFatalLogger())
type panicOnFatalLogger struct {
	inner grpclog.LoggerV2
}

func newPanicOnFatalLogger() *panicOnFatalLogger {
	return &panicOnFatalLogger{
		inner: grpclog.NewLoggerV2(os.Stderr, os.Stderr, os.Stderr),
	}
}

var _ grpclog.LoggerV2 = (*panicOnFatalLogger)(nil)

func (l *panicOnFatalLogger) Info(args ...any)   { l.inner.Info(args...) }
func (l *panicOnFatalLogger) Infoln(args ...any) { l.inner.Infoln(args...) }
func (l *panicOnFatalLogger) Infof(format string, args ...any) {
	l.inner.Infof(format, args...)
}
func (l *panicOnFatalLogger) Warning(args ...any)   { l.inner.Warning(args...) }
func (l *panicOnFatalLogger) Warningln(args ...any) { l.inner.Warningln(args...) }
func (l *panicOnFatalLogger) Warningf(format string, args ...any) {
	l.inner.Warningf(format, args...)
}
func (l *panicOnFatalLogger) Error(args ...any)   { l.inner.Error(args...) }
func (l *panicOnFatalLogger) Errorln(args ...any) { l.inner.Errorln(args...) }
func (l *panicOnFatalLogger) Errorf(format string, args ...any) {
	l.inner.Errorf(format, args...)
}
func (l *panicOnFatalLogger) V(level int) bool { return l.inner.V(level) }

func (l *panicOnFatalLogger) Fatalf(format string, args ...any) {
	panic(fmt.Sprintf("grpc FATAL: "+format, args...))
}

func (l *panicOnFatalLogger) Fatalln(args ...any) {
	panic(fmt.Sprintf("grpc FATAL: %v", fmt.Sprintln(args...)))
}

func (l *panicOnFatalLogger) Fatal(args ...any) {
	panic(fmt.Sprintf("grpc FATAL: %v", fmt.Sprint(args...)))
}

// setupRestartablePluginServer creates a PluginServer with all test hooks
// injected so that Start()/Stop() work without real socket files or a kubelet.
func setupRestartablePluginServer(t *testing.T) *PluginServer {
	t.Helper()

	ps := &PluginServer{
		commonWord:                    "test-ascend",
		registerAnno:                  "hami.io/node-register-test-ascend",
		handshakeAnno:                 "hami.io/node-handshake-test-ascend",
		allocAnno:                     "huawei.com/test-ascend",
		toAllocDeviceAnno:             "hami.io/test-ascend-devices-to-allocate",
		mgr:                           &FakeManager{ResourceNameFunc: func() string { return "test-ascend" }},
		socket:                        path.Join(t.TempDir(), "test-ascend.sock"),
		stopCh:                        make(chan any),
		healthCh:                      make(chan int32),
		checkIdleVNPUInterval:         3600,
		enablePeriodicIdleVNPUCleanup: true,
		dialFunc:                      nil,
		registerKubeletFunc: func() error {
			return nil
		},
		prepareHostResourcesFunc: func() error {
			return nil
		},
	}
	return ps
}

// TestGrpcServer_RestartDoesNotPanic verifies that a single Stop+Start cycle
// does not trigger the gRPC "RegisterService after Serve" fatal error.
func TestGrpcServer_RestartDoesNotPanic(t *testing.T) {
	defer grpclog.SetLoggerV2(grpclog.NewLoggerV2(os.Stderr, os.Stderr, os.Stderr))
	grpclog.SetLoggerV2(newPanicOnFatalLogger())

	ps := setupRestartablePluginServer(t)

	// First Start
	if err := ps.Start(); err != nil {
		t.Fatalf("first Start() failed: %v", err)
	}

	// Stop
	if err := ps.Stop(); err != nil {
		t.Fatalf("Stop() failed: %v", err)
	}

	// Second Start — this must not trigger grpc Fatalf
	if err := ps.Start(); err != nil {
		t.Fatalf("second Start() after restart failed: %v", err)
	}

	// Cleanup
	if err := ps.Stop(); err != nil {
		t.Fatalf("final Stop() failed: %v", err)
	}
}

// TestGrpcServer_MultipleRestarts verifies that the server can survive
// multiple Stop+Start cycles without panic.
func TestGrpcServer_MultipleRestarts(t *testing.T) {
	defer grpclog.SetLoggerV2(grpclog.NewLoggerV2(os.Stderr, os.Stderr, os.Stderr))
	grpclog.SetLoggerV2(newPanicOnFatalLogger())

	ps := setupRestartablePluginServer(t)

	for i := range 5 {
		if err := ps.Start(); err != nil {
			t.Fatalf("Start() iteration %d failed: %v", i, err)
		}
		if err := ps.Stop(); err != nil {
			t.Fatalf("Stop() iteration %d failed: %v", i, err)
		}
	}
}

// TestGrpcServer_StopWithoutStart verifies that Stop() is safe when
// Start() was never called (no goroutines to wait for).
func TestGrpcServer_StopWithoutStart(t *testing.T) {
	ps := setupRestartablePluginServer(t)
	if err := ps.Stop(); err != nil {
		t.Fatalf("Stop() without Start() should be safe: %v", err)
	}
}

// TestGrpcServer_DoubleStop verifies that calling Stop() twice is safe.
func TestGrpcServer_DoubleStop(t *testing.T) {
	ps := setupRestartablePluginServer(t)

	if err := ps.Start(); err != nil {
		t.Fatalf("Start() failed: %v", err)
	}

	if err := ps.Stop(); err != nil {
		t.Fatalf("first Stop() failed: %v", err)
	}

	if err := ps.Stop(); err != nil {
		t.Fatalf("second Stop() should be safe: %v", err)
	}
}

// TestGrpcServer_StopWaitForAllGoroutines verifies that Stop() returns
// only after all goroutines have exited. We verify this indirectly by
// checking that Start() after Stop() does not race (goroutine leak would
// manifest as stale channel reads).
func TestGrpcServer_StopWaitForAllGoroutines(t *testing.T) {
	ps := setupRestartablePluginServer(t)

	if err := ps.Start(); err != nil {
		t.Fatalf("Start() failed: %v", err)
	}

	if err := ps.Stop(); err != nil {
		t.Fatalf("Stop() failed: %v", err)
	}

	// bgWG and serveWG should be zero after Stop() returns.
	// A new cycle confirms there is no deadlock or hang.
	if err := ps.Start(); err != nil {
		t.Fatalf("Start() after Stop() failed: %v", err)
	}

	if err := ps.Stop(); err != nil {
		t.Fatalf("Stop() failed: %v", err)
	}
}

// kubelet must not be offered a chip that is still laid out as a whole chip
// because the driver refused to enable device-share on it.
func TestApiDevices_PendingChipIsNotAdvertised(t *testing.T) {
	t.Parallel()

	devs := []*manager.Device{
		{UUID: "uuid0", CardID: 0, DeviceID: 0, Health: true},
		{UUID: "uuid1", CardID: 0, DeviceID: 1, Health: true},
	}
	ps := &PluginServer{
		mgr: &FakeManager{
			GetDevicesFunc:   func() []*manager.Device { return devs },
			VDeviceCountFunc: func() int { return 2 },
		},
	}

	if got := len(ps.apiDevices()); got != 4 {
		t.Fatalf("with no chip pending, apiDevices returned %d devices, want 4", got)
	}

	ps.setPendingDeviceShare([]shareTarget{{chipKey: chipKey{Card: 0, Chip: 1}, LogicID: 1}})
	got := ps.apiDevices()
	if len(got) != 2 {
		t.Fatalf("apiDevices returned %d devices, want 2 (uuid1 is waiting for device-share)", len(got))
	}
	for _, d := range got {
		if strings.HasPrefix(d.ID, "uuid1-") {
			t.Fatalf("apiDevices still advertises the withheld chip: %s", d.ID)
		}
	}

	ps.setPendingDeviceShare(nil)
	if got := len(ps.apiDevices()); got != 4 {
		t.Fatalf("after the chip is switched, apiDevices returned %d devices, want 4", got)
	}
}
