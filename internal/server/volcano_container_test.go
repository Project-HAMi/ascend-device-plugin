package server

import (
	"testing"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
)

func TestPopNextContainerDevices_ContainerNames(t *testing.T) {
	const (
		card      = "huawei.com/Ascend910"
		memory    = "huawei.com/vnpu-memory"
		allocated = "hami.io/Ascend910-devices-allocated"
		first     = "dev-a,Ascend910,4096,25:;"
		second    = "dev-b,Ascend910,4096,25:;"
	)
	t.Cleanup(setupInRequestDevices(testCommonWord))
	ps := newTestPluginServer(card, "hami.io/Ascend910-devices-to-allocate")
	ps.mgr = &FakeManager{
		ResourceNameFunc:       func() string { return card },
		ResourceMemoryNameFunc: func() string { return memory },
	}
	cpu := v1.Container{Name: "wait"}
	npu := func(name string) v1.Container {
		c := v1.Container{Name: name}
		c.Resources.Limits = v1.ResourceList{
			card:           resource.MustParse("1"),
			memory:         resource.MustParse("4096"),
			card + "-core": resource.MustParse("25"),
		}
		return c
	}
	a, b := npu("check"), npu("next")
	memoryOnly := v1.Container{Name: "mem"}
	memoryOnly.Resources.Limits = v1.ResourceList{memory: resource.MustParse("4096")}
	unrelated := v1.Container{Name: "other"}
	unrelated.Resources.Limits = v1.ResourceList{card + "-memory": resource.MustParse("4096")}

	// Volcano only encodes NPU consumers. HAMi preserves empty container slots.
	for _, tc := range []struct {
		name, scheduler   string
		init, regular     []v1.Container
		original, pending string
		want              []string
	}{
		{"CPU first", "volcano", nil, []v1.Container{cpu, a}, first, first, []string{"check"}},
		{"custom memory only", "volcano", nil, []v1.Container{cpu, memoryOnly}, first, first, []string{"mem"}},
		{"ignore derived memory name", "volcano", nil, []v1.Container{unrelated, a}, first, first, []string{"check"}},
		{"NPU first", "volcano", nil, []v1.Container{a, cpu}, first, first, []string{"check"}},
		{"two NPUs", "volcano", nil, []v1.Container{cpu, a, b}, first + second, first + second, []string{"check", "next"}},
		{"first NPU consumed", "volcano", nil, []v1.Container{cpu, a, b}, first + second, ";" + second + ";", []string{"next"}},
		{"CPU init", "volcano", []v1.Container{cpu}, []v1.Container{a}, first, first, []string{"check"}},
		{"full slots", "hami-scheduler", []v1.Container{a}, []v1.Container{cpu, b}, first + ";" + second, first + ";" + second, []string{"check", "next"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pod := &v1.Pod{Spec: v1.PodSpec{SchedulerName: tc.scheduler, InitContainers: tc.init, Containers: tc.regular}}
			pod.Annotations = map[string]string{allocated: tc.original, ps.toAllocDeviceAnno: tc.pending}
			slots, err := ps.decodeDeviceAnnotations(pod)
			if err != nil {
				t.Fatal(err)
			}
			for i, want := range tc.want {
				_, got, err := ps.popNextContainerDevices(pod, slots)
				if err != nil || got != want {
					t.Fatalf("pop %d: got %q, err %v, want %q", i, got, err, want)
				}
			}
			if _, _, err := ps.popNextContainerDevices(pod, slots); err == nil {
				t.Fatal("expected no pending allocation")
			}
		})
	}
}
