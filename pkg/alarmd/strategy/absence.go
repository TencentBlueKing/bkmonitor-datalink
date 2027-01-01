// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package strategy

import (
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
)

// AbsenceTracking is what a Level's open alert does once its series stops reporting (016 B16 section 4). Every place
// that decides whether a Level keeps an entry in the no-data end index, reads it, carries it to a new piece, or
// withholds a round from judging absence asks here, so the three cannot drift apart.
type AbsenceTracking uint8

const (
	// AbsenceUntracked is a Level whose alert nothing ends on absence: an event Plan's, one whose signal this build
	// cannot name, and the no-data view's, whose series are the absence itself.
	AbsenceUntracked AbsenceTracking = iota
	// AbsenceNoDataEnd is a Level written to end on no data (status_setter recovery-nodata or close-nodata,
	// contract.RecoveryMissingDataEvaluateAsZero): its alert recovers or closes (R + T + 1) periods after the series'
	// last real point, as the platform's recovery check (recover.py) ends it.
	AbsenceNoDataEnd
	// AbsenceStaleClose is any other Level of a metric or log Plan, status_setter recovery or close alike: its alert
	// is closed, every level at once, once the series has been gone through the platform's tolerance
	// (checker/close.py:267-326) - an alert the platform calls expired.
	AbsenceStaleClose
)

// String names the tracking for a test's or a line's reading.
func (tracking AbsenceTracking) String() string {
	switch tracking {
	case AbsenceNoDataEnd:
		return "no_data_end"
	case AbsenceStaleClose:
		return "stale_close"
	default:
		return "untracked"
	}
}

// The platform's tolerance of a series gone (checker/close.py:311-316): a metric's at least
// EVENT_NO_DATA_TOLERANCE_WINDOW_SIZE periods and half an hour, a log's at least five minutes.
const (
	staleCloseMetricMinWindows = 5
	staleCloseMetricMinSeconds = 1800
	staleCloseLogMinSeconds    = 300
	// staleCloseStrideParts is how finely the stride cuts the span: the entry of a present series is written once
	// its last real point moved on a sixth of the span, so the close lands at most a sixth late.
	staleCloseStrideParts = 6
)

// AbsenceSourceFallback is how long past its series' last real point a stale close held on a source that cannot be
// shown alive waits before it closes all the same (016 B16 section 3.5): a night's or a day's outage of the source
// does not close the alerts in bulk to open them again once it is back, and a source not shown alive after a day,
// or a strategy with no series left at all, is more likely a target gone. A program constant: an operator knows no
// better how long to wait.
const AbsenceSourceFallback = 24 * time.Hour

// AbsenceTracking is what absence does to the Level's open alert.
func (p *CompiledPlan) AbsenceTracking(levelID uint32) AbsenceTracking {
	if p == nil || p.noDataView {
		return AbsenceUntracked
	}
	for _, level := range p.levels {
		if level.Definition().LevelID != levelID {
			continue
		}
		return p.levelAbsenceTracking(level)
	}
	return AbsenceUntracked
}

func (p *CompiledPlan) levelAbsenceTracking(level CompiledLevel) AbsenceTracking {
	if level.Recovery().MissingData == contract.RecoveryMissingDataEvaluateAsZero {
		return AbsenceNoDataEnd
	}
	switch p.signalType {
	case contract.SignalTypeMetric, contract.SignalTypeLog:
		return AbsenceStaleClose
	}
	return AbsenceUntracked
}

// TracksAbsence is whether any Level of the Plan is tracked.
func (p *CompiledPlan) TracksAbsence() bool {
	if p == nil || p.noDataView {
		return false
	}
	for _, level := range p.levels {
		if p.levelAbsenceTracking(level) != AbsenceUntracked {
			return true
		}
	}
	return false
}

// AbsenceSpanSeconds is how long the Level's series is gone, from its last real point, before its absence ends the
// alert: (R + T + 1) periods for a no-data end; for a stale close the platform's tolerance, a metric's
// max(max(T, 5) x step, 1800 s), a log's max((T + R) x step, 300 s), T and R the Level's trigger and recovery
// windows. Zero for a Level not tracked.
func (p *CompiledPlan) AbsenceSpanSeconds(levelID uint32) int64 {
	level, tracking, found := p.absenceLevel(levelID)
	if !found {
		return 0
	}
	window, recovery := int64(level.Trigger().WindowSize), int64(level.Recovery().ConsecutiveWindows)
	step := int64(level.Trigger().StepSeconds)
	if tracking == AbsenceNoDataEnd {
		return (recovery + window + 1) * step
	}
	return StaleCloseSpanSeconds(p.signalType, window, recovery, step)
}

// StaleCloseSpanSeconds is the platform's tolerance of a series gone, in
// seconds, for a Level of the signal type with trigger window T, recovery
// window R and a period of step seconds: a metric's max(max(T, 5) x step,
// 1800), a log's max((T + R) x step, 300); zero for any other signal. The one
// formula every reader of the span asks - the Plan's, and a page that words
// the strategy.
func StaleCloseSpanSeconds(signal string, window, recovery, step int64) int64 {
	switch signal {
	case contract.SignalTypeLog:
		return max((window+recovery)*step, staleCloseLogMinSeconds)
	case contract.SignalTypeMetric:
		return max(max(window, staleCloseMetricMinWindows)*step, staleCloseMetricMinSeconds)
	}
	return 0
}

// StaleCloseStrideSeconds is the stride of a stale close of span seconds at a
// period of step seconds: a sixth of the span cut to a whole period, a period
// at least.
func StaleCloseStrideSeconds(span, step int64) int64 {
	stride := span / staleCloseStrideParts
	if step <= 0 {
		return stride
	}
	return max(step, stride/step*step)
}

// AbsenceStrideSeconds is how far a present series' last real point moves before a stale close's entry is written
// again: a sixth of the span cut to a whole period, a period at least. The close then lands in [span, span + stride]
// past the last real point. Zero for a no-data end, whose entry is written each round, and for a Level not tracked.
func (p *CompiledPlan) AbsenceStrideSeconds(levelID uint32) int64 {
	level, tracking, found := p.absenceLevel(levelID)
	if !found || tracking != AbsenceStaleClose {
		return 0
	}
	return StaleCloseStrideSeconds(p.AbsenceSpanSeconds(levelID), int64(level.Trigger().StepSeconds))
}

func (p *CompiledPlan) absenceLevel(levelID uint32) (CompiledLevel, AbsenceTracking, bool) {
	if p == nil || p.noDataView {
		return CompiledLevel{}, AbsenceUntracked, false
	}
	for _, level := range p.levels {
		if level.Definition().LevelID != levelID {
			continue
		}
		tracking := p.levelAbsenceTracking(level)
		return level, tracking, tracking != AbsenceUntracked
	}
	return CompiledLevel{}, AbsenceUntracked, false
}
