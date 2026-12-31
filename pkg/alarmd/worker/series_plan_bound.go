// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package worker

import (
	"sync"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// The series bound of a Query Group's Slot (016 B9 3): how many series ×
// Plans one Slot of it can hold, its input and its State within half its
// share, (S/2 − P_state) / c_in.
const (
	// initialInputBytesPerSeriesPlan is c_in before any Slot of the group
	// said what it held: the most a series × Plan's input held in a Slot
	// read whole on the build host (016 B10 2.5: 1979–2059 B, eight labels,
	// a point a period).
	initialInputBytesPerSeriesPlan = 2_060
	// initialStatePeakBytes is P_state before any Slot said: the most such a
	// Slot's State held (128,018,626 B at 200,000 series), never more than a
	// quarter of the share, so that a small replica's bound starts above
	// nothing and its first Slot can run.
	initialStatePeakBytes = 128 << 20
)

const (
	// seriesPlanReadings is how many of a group's Slots that ran whole its
	// estimate is the most of.
	seriesPlanReadings = 10
	// seriesPlanGroupsKept bounds the groups an estimate is kept for; the
	// one read least recently goes first.
	seriesPlanGroupsKept = 4096
)

// InitialSeriesPlanBound is a new group's bound before any readings or operator cap.
// The Leader uses it to size new pieces whose identities have no history.
func InitialSeriesPlanBound(share uint64) uint64 {
	perSeriesPlan, statePeak := initialSeriesPlanEstimate(share)
	return seriesPlanBoundOf(share, statePeak, perSeriesPlan)
}

func initialSeriesPlanEstimate(share uint64) (uint64, uint64) {
	return initialInputBytesPerSeriesPlan, min(uint64(initialStatePeakBytes), share/4)
}

// SeriesPlanBound is the most series × Plans one Slot of group can hold
// within its share; 0 is none. c_in and P_state are the most this group's
// last Slots that ran whole held - the input's highest over its series ×
// Plans, the State's highest - with c_in never below what a refusal by the
// share said it needs; before any such Slot, the initial values.
//
// A function rather than a method: the coordinator's one method is Execute
// (as RetainedShare).
func SeriesPlanBound(coordinator *SlotExecutionCoordinator, group execution.QueryGroupIdentity) uint64 {
	share := coordinator.qgShareBytes()
	perSeriesPlan, statePeak := coordinator.seriesPlans.estimate(group, share)
	bound := seriesPlanBoundOf(share, statePeak, perSeriesPlan)
	if limit := coordinator.budget.PieceSeriesPlansCap; limit > 0 && bound > limit {
		// The operator's cap below the share: more pieces, each holding less.
		return limit
	}
	return bound
}

// seriesPlanBoundOf is the bound SeriesPlanBound gives for an estimate under
// share.
func seriesPlanBoundOf(share, statePeak, perSeriesPlan uint64) uint64 {
	if bound := seriesPlanBound(share, statePeak, perSeriesPlan); bound > 0 || statePeak <= share/4 {
		return bound
	}
	// A State that held half the share or more leaves no room by the bound's
	// own line, and a bound of nothing never lets the group fill a Slot that
	// could read otherwise: the State is taken at the most the initial values
	// allow it.
	return seriesPlanBound(share, share/4, perSeriesPlan)
}

// seriesPlanReading is what one Slot that ran whole held: its input's highest
// over its series × Plans, none where it read no series, and its State's
// highest.
type seriesPlanReading struct {
	inputPerSeriesPlan uint64
	statePeak          uint64
}

// seriesPlanEstimate is one group's last readings, and the most a refusal by
// its share said a series × Plan needs.
type seriesPlanEstimate struct {
	readings [seriesPlanReadings]seriesPlanReading
	count    int
	next     int
	floor    uint64
	read     uint64
}

// seriesPlanEstimates are the groups' estimates on this Worker.
type seriesPlanEstimates struct {
	mu     sync.Mutex
	groups map[execution.QueryGroupIdentity]*seriesPlanEstimate
	clock  uint64
}

// entryLocked is group's estimate, made where it has none; the one read least
// recently goes when the groups kept are full.
func (estimates *seriesPlanEstimates) entryLocked(group execution.QueryGroupIdentity) *seriesPlanEstimate {
	if estimates.groups == nil {
		estimates.groups = make(map[execution.QueryGroupIdentity]*seriesPlanEstimate)
	}
	estimates.clock++
	entry := estimates.groups[group]
	if entry == nil {
		if len(estimates.groups) >= seriesPlanGroupsKept {
			var oldest execution.QueryGroupIdentity
			var oldestRead uint64
			for key, kept := range estimates.groups {
				if oldest == "" || kept.read < oldestRead {
					oldest, oldestRead = key, kept.read
				}
			}
			delete(estimates.groups, oldest)
		}
		entry = &seriesPlanEstimate{}
		estimates.groups[group] = entry
	}
	entry.read = estimates.clock
	return entry
}

// observeCompleted takes a Slot that ran whole into group's estimate: its
// State's highest always, its input's over its series × Plans only where it
// read some.
func (estimates *seriesPlanEstimates) observeCompleted(group execution.QueryGroupIdentity, usage execution.SlotBudgetUsage) {
	reading := seriesPlanReading{statePeak: usage.RetainedStatePeakBytes}
	if usage.Series > 0 {
		reading.inputPerSeriesPlan = (usage.RetainedInputPeakBytes + usage.Series - 1) / usage.Series
	}
	estimates.mu.Lock()
	defer estimates.mu.Unlock()
	entry := estimates.entryLocked(group)
	entry.readings[entry.next] = reading
	entry.next = (entry.next + 1) % seriesPlanReadings
	entry.count = min(entry.count+1, seriesPlanReadings)
}

// observeRefused raises what group's series × Plan needs to at least the
// input held per series × Plan when its share refused it: never lower.
func (estimates *seriesPlanEstimates) observeRefused(group execution.QueryGroupIdentity, input, seriesPlans uint64) {
	if seriesPlans == 0 || input == 0 {
		return
	}
	needs := (input + seriesPlans - 1) / seriesPlans
	estimates.mu.Lock()
	defer estimates.mu.Unlock()
	entry := estimates.entryLocked(group)
	entry.floor = max(entry.floor, needs)
}

// estimate is group's c_in and P_state under share.
func (estimates *seriesPlanEstimates) estimate(group execution.QueryGroupIdentity, share uint64) (uint64, uint64) {
	perSeriesPlan, statePeak := initialSeriesPlanEstimate(share)
	estimates.mu.Lock()
	defer estimates.mu.Unlock()
	entry := estimates.groups[group]
	if entry == nil {
		return perSeriesPlan, statePeak
	}
	var input, state uint64
	read := false
	for index := range entry.count {
		reading := entry.readings[index]
		state = max(state, reading.statePeak)
		if reading.inputPerSeriesPlan > 0 {
			input, read = max(input, reading.inputPerSeriesPlan), true
		}
	}
	if read {
		perSeriesPlan = input
	}
	if entry.count > 0 {
		statePeak = state
	}
	return max(perSeriesPlan, entry.floor), statePeak
}

// seriesPlanBound is (share/2 − statePeak) / perSeriesPlan, 0 where the
// State alone takes half the share.
func seriesPlanBound(share, statePeak, perSeriesPlan uint64) uint64 {
	half := share / 2
	if perSeriesPlan == 0 || statePeak >= half {
		return 0
	}
	return (half - statePeak) / perSeriesPlan
}
