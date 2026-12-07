/*
 * Copyright 2026 The HAMi Authors.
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
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/klog/v2"

	"github.com/Project-HAMi/ascend-device-plugin/internal/manager"
)

// chipKey identifies an NPU chip by npu-smi's -i (card) and -c (chip) coordinates.
type chipKey struct {
	Card int32
	Chip int32
}

// npuSmiCandidates lists host paths where npu-smi may live, in priority order.
// A package var so tests can point it at a temp dir.
var npuSmiCandidates = []string{
	"/usr/local/Ascend/driver/tools/npu-smi",
	"/usr/local/sbin/npu-smi",
	"/usr/local/bin/npu-smi",
}

// npuSmiTimeout bounds a single npu-smi invocation. runNpuSmi is called from
// the watchAndRegister loop while chips wait for device-share, so a hung
// npu-smi must not stall that loop, and with it the kubelet device updates and
// the HAMi node registration. A variable so tests can shorten it.
var npuSmiTimeout = 30 * time.Second

// multiDiePolicyTimeout bounds the multi-die-policy probe, which runs before
// the plugin serves anything.
var multiDiePolicyTimeout = 10 * time.Second

// deviceShareAllocateTimeout allows one regular 30-second device-share retry cycle before failing allocation.
var deviceShareAllocateTimeout = 40 * time.Second

// runNpuSmi runs npu-smi and returns combined output. A package var so tests
// can substitute a fake.
//
// Enabling device-share (-d 1) prompts "continue setting?(Y/N)" and exits 200
// if stdin is closed; npu-smi has no -y flag, so we feed "Y\n" unconditionally
// (commands that don't prompt ignore the unread stdin).
var runNpuSmi = func(args ...string) ([]byte, error) {
	bin, err := resolveNpuSmi()
	if err != nil {
		return nil, err
	}
	timeout := npuSmiTimeout
	if len(args) == 3 && args[0] == "info" && args[1] == "-t" && args[2] == "multi-die-policy" {
		// The multi-die-policy probe gates startup, so give it a shorter leash
		// than the set commands the retry loop drives.
		timeout = multiDiePolicyTimeout
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Stdin = strings.NewReader("Y\n")
	// Do not wait forever on the output pipe if a killed npu-smi left a child
	// holding it open.
	cmd.WaitDelay = time.Second
	out, err := cmd.CombinedOutput()
	if ctx.Err() == context.DeadlineExceeded {
		return out, fmt.Errorf("npu-smi %s: timed out after %s", strings.Join(args, " "), timeout)
	}
	return out, err
}

func resolveNpuSmi() (string, error) {
	for _, p := range npuSmiCandidates {
		st, err := os.Stat(p)
		if err == nil && !st.IsDir() && st.Mode()&0111 != 0 {
			return p, nil
		}
	}
	if p, err := exec.LookPath("npu-smi"); err == nil {
		return p, nil
	}
	return "", fmt.Errorf("npu-smi not found in %v or PATH", npuSmiCandidates)
}

// shareTarget identifies a chip and records whether setting device-share failed at startup.
type shareTarget struct {
	chipKey
	LogicID     int32
	uuid        string
	hardFailure bool
}

type pendingShareDevices struct {
	busyChips       map[chipKey]bool
	busyUUIDs       map[string]bool
	hardFailedUUIDs map[string]bool
}

func (pending pendingShareDevices) contains(dev *manager.Device) bool {
	return pending.hardFailedUUIDs[dev.UUID] || pending.busyChips[chipKey{Card: dev.CardID, Chip: dev.DeviceID}]
}

// blocksAllocation preserves busy-only startup behavior while a hard failure opens the retry path.
func (pending pendingShareDevices) blocksAllocation(uuid string) bool {
	return len(pending.hardFailedUUIDs) > 0 && pending.containsUUID(uuid)
}

func (pending pendingShareDevices) containsUUID(uuid string) bool {
	return pending.hardFailedUUIDs[uuid] || pending.busyUUIDs[uuid]
}

func (ps *PluginServer) waitForDeviceShare(ctx context.Context, uuids []string) error {
	return wait.PollUntilContextTimeout(ctx, 200*time.Millisecond, deviceShareAllocateTimeout, true, func(context.Context) (bool, error) {
		return !slices.ContainsFunc(uuids, ps.pendingShareDevices().containsUUID), nil
	})
}

// applyDeviceShare sets device-share on every chip unconditionally; npu-smi
// accepts redundant set commands, so this is cheaper than a query+set round
// trip. Fails fast on the first per-chip error, leaving later chips to be
// re-driven by the next Allocate. The enabled=false path exists only for tests.
func applyDeviceShare(chips []chipKey, enabled bool) error {
	if len(chips) == 0 {
		return nil
	}
	flag := "0"
	if enabled {
		flag = "1"
	}
	for _, c := range chips {
		card := strconv.Itoa(int(c.Card))
		chip := strconv.Itoa(int(c.Chip))
		out, err := runNpuSmi("set", "-t", "device-share", "-i", card, "-c", chip, "-d", flag)
		if err != nil {
			return fmt.Errorf("npu-smi set device-share -i %s -c %s -d %s: %w: %s",
				card, chip, flag, err, strings.TrimSpace(string(out)))
		}
	}
	return nil
}

// enableNodeDeviceShare enables sharing and queues chips that cannot enable it at startup.
func (ps *PluginServer) enableNodeDeviceShare() error {
	if !ps.mgr.IsHamiVnpuCore() && !managerUsesENPU(ps.mgr) {
		klog.V(3).Infof("node %s has no runtime soft-slice backend, skipping device-share", ps.nodeName)
		return nil
	}
	seen := map[chipKey]bool{}
	var pending []shareTarget
	var errs []error
	for _, d := range ps.mgr.GetDevices() {
		key := chipKey{Card: d.CardID, Chip: d.DeviceID}
		if seen[key] {
			continue
		}
		seen[key] = true
		c := shareTarget{chipKey: key, LogicID: d.LogicID, uuid: d.UUID}
		busy, err := ps.tryEnableDeviceShare(c)
		switch {
		case err != nil:
			errs = append(errs, err)
			c.hardFailure = true
			pending = append(pending, c)
		case busy:
			klog.Warningf("device-share not enabled on card %d chip %d of node %s yet: a workload still runs on it, will retry once it is free",
				c.Card, c.Chip, ps.nodeName)
			pending = append(pending, c)
		}
	}
	ps.setPendingDeviceShare(pending)
	if len(seen) == 0 {
		klog.Warningf("node %s is hami-vnpu-core but no devices found for device-share", ps.nodeName)
		return nil
	}
	klog.Infof("device-share enabled on %d of %d chip(s) of node %s", len(seen)-len(pending), len(seen), ps.nodeName)
	if len(errs) > 0 {
		return fmt.Errorf("enable node device-share: %w", errors.Join(errs...))
	}
	return nil
}

// tryEnableDeviceShare enables device-share on one chip unless the driver
// reports a workload on it. busy=true means the chip has to be retried later;
// a non-nil error means npu-smi failed for some other reason.
//
// The process list is read again after a refused set: a workload can start
// between the check and the set, and the refusal then still only means "chip
// in use", not a reason to abort startup. If the process list itself cannot
// be read the set is attempted anyway and its result decides.
func (ps *PluginServer) tryEnableDeviceShare(c shareTarget) (busy bool, err error) {
	inUse, err := ps.mgr.IsDeviceInUse(c.LogicID)
	if err != nil {
		klog.Warningf("cannot tell whether card %d chip %d is in use, setting device-share anyway: %v", c.Card, c.Chip, err)
	} else if inUse {
		return true, nil
	}
	if !ps.shareTargetMatchesInventory(c) {
		return false, fmt.Errorf("device mapping changed for %s", c.uuid)
	}
	setErr := applyDeviceShare([]chipKey{c.chipKey}, true)
	if setErr == nil {
		if !ps.shareTargetMatchesInventory(c) {
			return false, fmt.Errorf("device mapping changed for %s", c.uuid)
		}
		return false, nil
	}
	if inUse, err := ps.mgr.IsDeviceInUse(c.LogicID); err == nil && inUse {
		return true, nil
	}
	return false, setErr
}

func (ps *PluginServer) shareTargetMatchesInventory(c shareTarget) bool {
	if !c.hardFailure {
		return true
	}
	d := ps.mgr.GetDeviceByUUID(c.uuid)
	return d != nil && d.CardID == c.Card && d.DeviceID == c.Chip && d.LogicID == c.LogicID
}

// retryPendingDeviceShare removes each queued chip once sharing is enabled.
func (ps *PluginServer) retryPendingDeviceShare() {
	queued := ps.snapshotPendingDeviceShare()
	if len(queued) == 0 {
		return
	}
	var pending []shareTarget
	for _, c := range queued {
		if c.hardFailure {
			d := ps.mgr.GetDeviceByUUID(c.uuid)
			if d == nil {
				pending = append(pending, c)
				continue
			}
			c.chipKey = chipKey{Card: d.CardID, Chip: d.DeviceID}
			c.LogicID = d.LogicID
		}
		busy, err := ps.tryEnableDeviceShare(c)
		switch {
		case err != nil:
			klog.Warningf("device-share still not enabled on card %d chip %d, will retry: %v", c.Card, c.Chip, err)
			pending = append(pending, c)
		case busy:
			klog.V(3).Infof("card %d chip %d still in use, device-share will be retried", c.Card, c.Chip)
			pending = append(pending, c)
		}
	}
	if switched := len(queued) - len(pending); switched > 0 {
		klog.Infof("device-share enabled on %d more chip(s) of node %s, %d still pending", switched, ps.nodeName, len(pending))
	}
	ps.setPendingDeviceShare(pending)
}

// setPendingDeviceShare replaces the queue of chips waiting for device-share.
func (ps *PluginServer) setPendingDeviceShare(pending []shareTarget) {
	ps.pendingMu.Lock()
	defer ps.pendingMu.Unlock()
	ps.pendingDeviceShare = pending
}

// snapshotPendingDeviceShare copies the queue so the retry loop can drive
// npu-smi without holding the lock.
func (ps *PluginServer) snapshotPendingDeviceShare() []shareTarget {
	ps.pendingMu.RLock()
	defer ps.pendingMu.RUnlock()
	if len(ps.pendingDeviceShare) == 0 {
		return nil
	}
	return append([]shareTarget(nil), ps.pendingDeviceShare...)
}

// pendingShareDevices reports the devices withheld until device-share succeeds.
func (ps *PluginServer) pendingShareDevices() pendingShareDevices {
	ps.pendingMu.RLock()
	defer ps.pendingMu.RUnlock()
	var pending pendingShareDevices
	if len(ps.pendingDeviceShare) == 0 {
		return pending
	}
	pending.busyChips = make(map[chipKey]bool, len(ps.pendingDeviceShare))
	pending.busyUUIDs = make(map[string]bool)
	pending.hardFailedUUIDs = make(map[string]bool)
	for _, c := range ps.pendingDeviceShare {
		if c.hardFailure {
			pending.hardFailedUUIDs[c.uuid] = true
		} else {
			pending.busyChips[c.chipKey] = true
			pending.busyUUIDs[c.uuid] = true
		}
	}
	return pending
}
