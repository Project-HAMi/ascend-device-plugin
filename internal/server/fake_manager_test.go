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
	"fmt"

	"github.com/Project-HAMi/ascend-device-plugin/internal/manager"
)

// FakeManager implements manager.Manager for testing.
// Each method delegates to the corresponding Func field if set;
// otherwise it returns a zero value.
type FakeManager struct {
	CommonWordFunc           func() string
	ResourceNameFunc         func() string
	ResourceMemoryNameFunc   func() string
	VDeviceCountFunc         func() int
	UpdateDeviceFunc         func() error
	GetDevicesFunc           func() []*manager.Device
	GetDeviceByUUIDFunc      func(UUID string) *manager.Device
	GetUnHealthIDsFunc       func() []int32
	ListVirtualDevicesFunc   func(logicID int32) ([]manager.VirtualDevice, error)
	DestroyVirtualDeviceFunc func(logicID int32, vdevID uint32) error
	IsHamiVnpuCoreFunc       func() bool
	IsEnpuFunc               func() bool
	DeviceCoreScalingFunc    func() float64
	IsDeviceInUseFunc        func(logicID int32) (bool, error)
	GetSuperPodIDFunc        func() (int32, error)
	GetRackIDFunc            func() (int32, error)
}

func (f *FakeManager) CommonWord() string {
	if f.CommonWordFunc != nil {
		return f.CommonWordFunc()
	}
	return ""
}

func (f *FakeManager) ResourceName() string {
	if f.ResourceNameFunc != nil {
		return f.ResourceNameFunc()
	}
	return ""
}

func (f *FakeManager) ResourceMemoryName() string {
	if f.ResourceMemoryNameFunc != nil {
		return f.ResourceMemoryNameFunc()
	}
	return ""
}

func (f *FakeManager) VDeviceCount() int {
	if f.VDeviceCountFunc != nil {
		return f.VDeviceCountFunc()
	}
	return 0
}

func (f *FakeManager) UpdateDevice() error {
	if f.UpdateDeviceFunc != nil {
		return f.UpdateDeviceFunc()
	}
	return nil
}

func (f *FakeManager) GetDevices() []*manager.Device {
	if f.GetDevicesFunc != nil {
		return f.GetDevicesFunc()
	}
	return nil
}

func (f *FakeManager) GetDeviceByUUID(UUID string) *manager.Device {
	if f.GetDeviceByUUIDFunc != nil {
		return f.GetDeviceByUUIDFunc(UUID)
	}
	return nil
}

func (f *FakeManager) GetUnHealthIDs() []int32 {
	if f.GetUnHealthIDsFunc != nil {
		return f.GetUnHealthIDsFunc()
	}
	return nil
}

func (f *FakeManager) ListVirtualDevices(logicID int32) ([]manager.VirtualDevice, error) {
	if f.ListVirtualDevicesFunc != nil {
		return f.ListVirtualDevicesFunc(logicID)
	}
	return nil, nil
}

func (f *FakeManager) DestroyVirtualDevice(logicID int32, vdevID uint32) error {
	if f.DestroyVirtualDeviceFunc != nil {
		return f.DestroyVirtualDeviceFunc(logicID, vdevID)
	}
	return nil
}

func (f *FakeManager) IsHamiVnpuCore() bool {
	if f.IsHamiVnpuCoreFunc != nil {
		return f.IsHamiVnpuCoreFunc()
	}
	return false
}

func (f *FakeManager) IsEnpu() bool {
	if f.IsEnpuFunc != nil {
		return f.IsEnpuFunc()
	}
	return false
}

func (f *FakeManager) DeviceCoreScaling() float64 {
	if f.DeviceCoreScalingFunc != nil {
		return f.DeviceCoreScalingFunc()
	}
	return 0
}

func (f *FakeManager) IsDeviceInUse(logicID int32) (bool, error) {
	if f.IsDeviceInUseFunc != nil {
		return f.IsDeviceInUseFunc(logicID)
	}
	return false, nil
}

func (f *FakeManager) GetSuperPodID() (int32, error) {
	if f.GetSuperPodIDFunc != nil {
		return f.GetSuperPodIDFunc()
	}
	return 0, fmt.Errorf("superpod ID not configured in test")
}
func (f *FakeManager) GetRackID() (int32, error) {
	if f.GetRackIDFunc != nil {
		return f.GetRackIDFunc()
	}
	return 0, fmt.Errorf("rack ID not configured in test")
}
