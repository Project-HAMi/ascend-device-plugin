package server

import (
	"context"
	"fmt"
	"time"

	"github.com/Project-HAMi/HAMi/pkg/util"
	"github.com/Project-HAMi/HAMi/pkg/util/client"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/kubelet/pkg/apis/deviceplugin/v1beta1"
	podresources "k8s.io/kubelet/pkg/apis/podresources/v1"
)

// A successful Allocate can leave more containers to serve. Match the
// request against the next non-empty slots without changing the Pod.
func (ps *PluginServer) pendingContainers(pod *v1.Pod, req *v1beta1.AllocateRequest) []string {
	if pod.Spec.NodeName != ps.nodeName || pod.Status.Phase != v1.PodPending || pod.DeletionTimestamp != nil {
		return nil
	}
	if _, bound := pod.Annotations[util.BindTimeAnnotations]; !bound || pod.Annotations[util.AssignedNodeAnnotations] != ps.nodeName {
		return nil
	}
	phase := pod.Annotations[util.DeviceBindPhase]
	if phase != util.DeviceBindAllocating && phase != util.DeviceBindSuccess {
		return nil
	}
	slots, err := ps.decodeDeviceAnnotations(pod)
	if err != nil {
		return nil
	}
	var names []string
	for _, r := range req.GetContainerRequests() {
		devices, name, err := ps.popNextContainerDevices(pod, slots)
		if err != nil || name == "" || len(devices) != len(r.GetDevicesIds()) {
			return nil
		}
		names = append(names, name)
	}
	return names
}

// A timestamp-only Volcano lock cannot identify a Pod. Never hand an
// uncertain candidate to Allocate's deferred success/failure handler.
func (ps *PluginServer) pendingPod(ctx context.Context, req *v1beta1.AllocateRequest) (*v1.Pod, error) {
	owner, err := util.GetAllocatePodByNode(ctx, ps.nodeName)
	if err != nil {
		return nil, err
	}
	if owner != nil {
		return owner, nil
	}
	options := metav1.ListOptions{FieldSelector: "spec.nodeName=" + ps.nodeName}
	pods := client.GetClient().CoreV1().Pods("")
	list, err := pods.List(ctx, options)
	if err != nil {
		return nil, err
	}
	type candidate struct {
		pod   *v1.Pod
		names []string
	}
	var candidates []candidate
	for i := range list.Items {
		pod := &list.Items[i]
		if names := ps.pendingContainers(pod, req); len(names) > 0 {
			candidates = append(candidates, candidate{pod, names})
		}
	}
	switch len(candidates) {
	case 0:
		return nil, fmt.Errorf("no pending %s allocation on node %s", ps.commonWord, ps.nodeName)
	case 1:
		return candidates[0].pod, nil
	}

	// Kubelet lists a Pod before admission and records devices after Allocate
	// returns. Use a single snapshot and bound both the RPC and any retries.
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	waiting, err := ps.kubeletContainers(ctx)
	if err != nil {
		return nil, fmt.Errorf("ambiguous pending pods on node %s: %w", ps.nodeName, err)
	}
	matches := make(map[types.NamespacedName]*v1.Pod)
nextPod:
	for _, c := range candidates {
		key := types.NamespacedName{Namespace: c.pod.Namespace, Name: c.pod.Name}
		containers, held := waiting[key]
		if !held {
			continue
		}
		for _, name := range c.names {
			unassigned, listed := containers[name]
			if !listed {
				// Older kubelets may omit init containers.
				return nil, fmt.Errorf("incomplete PodResources for %s container %s", key, name)
			}
			if !unassigned {
				continue nextPod
			}
		}
		matches[key] = c.pod
	}

	// Older kubelets may also list a recently rejected Pod. Only reconsider
	// the original candidates while their API status catches up.
	for len(matches) > 1 {
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("ambiguous pending pods on node %s: %w", ps.nodeName, ctx.Err())
		case <-time.After(250 * time.Millisecond):
		}
		refreshed, err := pods.List(ctx, options)
		if err != nil {
			return nil, err
		}
		next := make(map[types.NamespacedName]*v1.Pod)
		for i := range refreshed.Items {
			pod := &refreshed.Items[i]
			key := types.NamespacedName{Namespace: pod.Namespace, Name: pod.Name}
			old := matches[key]
			if old == nil {
				continue
			}
			if old.UID != pod.UID ||
				old.Annotations[ps.toAllocDeviceAnno] != pod.Annotations[ps.toAllocDeviceAnno] ||
				old.Annotations[ps.allocAnno] != pod.Annotations[ps.allocAnno] {
				return nil, fmt.Errorf("pending allocation changed for %s", key)
			}
			if len(ps.pendingContainers(pod, req)) > 0 {
				next[key] = pod
			}
		}
		matches = next
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	for _, pod := range matches {
		return pod, nil
	}
	return nil, fmt.Errorf("no matching PodResources for %s on node %s", ps.commonWord, ps.nodeName)
}

// kubeletContainers indexes containers by Pod and reports whether each
// container is still missing a device for this plugin's resource.
func (ps *PluginServer) kubeletContainers(ctx context.Context) (map[types.NamespacedName]map[string]bool, error) {
	conn, err := grpc.NewClient("unix://"+ps.podResourcesSocket, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return nil, err
	}
	defer func() { _ = conn.Close() }()
	resp, err := podresources.NewPodResourcesListerClient(conn).List(ctx, &podresources.ListPodResourcesRequest{}, grpc.MaxCallRecvMsgSize(16*1024*1024))
	if err != nil {
		return nil, fmt.Errorf("list kubelet PodResources: %w", err)
	}
	waiting := make(map[types.NamespacedName]map[string]bool)
	resource := ps.mgr.ResourceName()
	for _, p := range resp.GetPodResources() {
		containers := make(map[string]bool)
		for _, c := range p.GetContainers() {
			containers[c.GetName()] = true
			for _, d := range c.GetDevices() {
				if d.GetResourceName() == resource && len(d.GetDeviceIds()) > 0 {
					containers[c.GetName()] = false
					break
				}
			}
		}
		waiting[types.NamespacedName{Namespace: p.GetNamespace(), Name: p.GetName()}] = containers
	}
	return waiting, nil
}
