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

import "testing"

func TestResolveHamiCoreMode(t *testing.T) {
	tests := []struct {
		name         string
		podMode      string
		nodeHamiCore bool
		want         bool
	}{
		{name: "explicit hami-core on template node", podMode: VNPUModeHamiCore, want: true},
		{name: "explicit hami-core on hami-core node", podMode: VNPUModeHamiCore, nodeHamiCore: true, want: true},
		{name: "explicit template overrides hami-core node", podMode: VNPUModeTemplate, nodeHamiCore: true},
		{name: "explicit template on template node", podMode: VNPUModeTemplate},
		{name: "annotation-less hami-core node", nodeHamiCore: true, want: true},
		{name: "annotation-less template node"},
		{name: "explicit enpu on hami-core node", podMode: VNPUModeENPU, nodeHamiCore: true},
		{name: "unknown explicit mode does not inherit node default", podMode: "unknown", nodeHamiCore: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := resolveHamiCoreMode(tc.podMode, tc.nodeHamiCore); got != tc.want {
				t.Errorf("resolveHamiCoreMode(%q, %t) = %t, want %t", tc.podMode, tc.nodeHamiCore, got, tc.want)
			}
		})
	}
}
