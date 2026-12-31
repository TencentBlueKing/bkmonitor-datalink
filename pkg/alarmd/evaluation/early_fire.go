// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package evaluation

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strconv"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/strategy"
)

// How a realtime point is judged early (016 B5-1): what every way its open
// periods may close says about its record. The set is closed.
const (
	// EarlyAbnormal: every way gives the record ABNORMAL with the same
	// result at every Level - the event the period's Slot writes as it
	// closes - so it may be written now.
	EarlyAbnormal = "abnormal"
	// EarlyDeferredOpenPeriod: a Level's result turns on how an open period
	// closes, or more periods are open than are judged; the period's Slot
	// judges the record as it closes.
	EarlyDeferredOpenPeriod = "deferred_open_period"
	// EarlyNotAbnormal: every way gives the same results, the record not
	// ABNORMAL: there is nothing to write early.
	EarlyNotAbnormal = "not_abnormal"
)

// EarlyOpenPeriodsMax is the most open periods a point is judged over: each
// may close three ways, so two are nine evaluations, and in the usual case
// one is open (the one before, within its lateness).
const EarlyOpenPeriodsMax = 2

// EarlyJudgement is how a point was judged early, and for EarlyAbnormal the
// evaluation whose events are the ones to write: that of the open periods
// closing without crossing, so an event counts the anomalies known by then,
// and begins at the first of them. How the open periods do close is told by
// the event the period's Slot writes, which may count more.
type EarlyJudgement struct {
	Result string
	Plan   execution.PlanEvaluationResult
}

// JudgeEarly judges the record request holds - one series' first point of
// its period to cross a Level, of the due Plan its inputs name, request.State
// its committed State, read once - for every way the periods in open, in Unix seconds, may close: each
// crossing (ANOMALOUS), not crossing (NORMAL) or a hole (UNAVAILABLE, as a
// PARTIAL period short of a provable trigger is written, B3b), at every Level
// alike, every combination evaluated as the Slot evaluates it. An open period
// is one before the point's whose State is not committed: in the buckets
// still, or handed over and its Slot not applied. Nothing is written.
func (e *Evaluator) JudgeEarly(ctx context.Context, request execution.EvaluationRequest, open []int64) (EarlyJudgement, error) {
	if len(open) > EarlyOpenPeriodsMax {
		return EarlyJudgement{Result: EarlyDeferredOpenPeriod}, nil
	}
	if len(request.Inputs) == 0 || len(request.State.Items) != 1 {
		return EarlyJudgement{}, errors.New("alarmd evaluation: an early judgement is of one series, its inputs and its State read")
	}
	// The series' Plan is the one its inputs name, among every due Plan of
	// the group the Slot's header holds - as Evaluate takes it.
	var plan *strategy.CompiledPlan
	for _, due := range request.Header.DuePlans {
		if due.Identity == request.Inputs[0].Consumer.Plan {
			plan = due.CompiledPlan
			break
		}
	}
	if plan == nil {
		return EarlyJudgement{}, errors.New("alarmd evaluation: an early judgement's Plan is not due")
	}
	view := request.State.Items[0]
	for index, start := range open {
		if index > 0 && start <= open[index-1] {
			return EarlyJudgement{}, fmt.Errorf("alarmd evaluation: open periods %v are not in order", open)
		}
		if slices.ContainsFunc(view.History, func(point execution.StateHistoryPoint) bool { return point.SourceTime == start }) {
			return EarlyJudgement{}, fmt.Errorf("alarmd evaluation: the period at %d is committed, not open", start)
		}
	}
	var first earlyResults
	var judged EarlyJudgement
	for combination := 0; combination < combinations(len(open)); combination++ {
		result, err := e.Evaluate(ctx, withOpenPeriods(request, plan, view, open, combination))
		if err != nil {
			return EarlyJudgement{}, err
		}
		if len(result.Plans) != 1 {
			return EarlyJudgement{}, fmt.Errorf("alarmd evaluation: an early judgement evaluated %d Plans", len(result.Plans))
		}
		results := earlyResultsOf(result.Plans[0])
		if combination == 0 {
			first, judged.Plan = results, result.Plans[0]
			continue
		}
		if !first.equal(results) {
			return EarlyJudgement{Result: EarlyDeferredOpenPeriod}, nil
		}
	}
	if len(first.abnormal) == 0 {
		return EarlyJudgement{Result: EarlyNotAbnormal}, nil
	}
	judged.Result = EarlyAbnormal
	return judged, nil
}

// earlyClosings is how an open period may close, at every Level alike: each
// Level's result turns on its own position alone, so the three taken for all
// Levels at once are every result a Level may come to. Not crossing is first:
// the combination judged first is the one whose events are written
// (EarlyJudgement).
var earlyClosings = [...]execution.LevelFactResult{execution.LevelFactNormal, execution.LevelFactAnomalous, execution.LevelFactUnavailable}

// combinations is how many ways periods open periods may close together.
func combinations(periods int) int {
	ways := 1
	for range periods {
		ways *= len(earlyClosings)
	}
	return ways
}

// withOpenPeriods is request with the series' history holding each open
// period closed as combination says - its digits in base three, the first
// period's the lowest - beside the committed points, in time order.
func withOpenPeriods(request execution.EvaluationRequest, plan *strategy.CompiledPlan, view execution.RuntimeStateView,
	open []int64, combination int) execution.EvaluationRequest {
	history := slices.Clone(view.History)
	for _, start := range open {
		closed := earlyClosings[combination%len(earlyClosings)]
		combination /= len(earlyClosings)
		point := execution.StateHistoryPoint{RecordID: openPeriodRecordID(view.Identity.SeriesIdentityDigest, start), SourceTime: start}
		for _, level := range plan.Levels().All() {
			point.Levels = append(point.Levels, execution.StateLevelFact{LevelID: level.Definition().LevelID,
				DetectFingerprint: level.Fingerprints().Detect, Result: closed})
		}
		history = append(history, point)
	}
	slices.SortStableFunc(history, func(left, right execution.StateHistoryPoint) int {
		return cmp.Compare(left.SourceTime, right.SourceTime)
	})
	view.History = history
	request.State.Items = []execution.RuntimeStateView{view}
	return request
}

// openPeriodRecordID is the record an open period's position stands for in
// a judgement: one per series and period, never written.
func openPeriodRecordID(series execution.SeriesIdentityDigest, start int64) string {
	sum := sha256.Sum256([]byte("alarmd-early-open-period\x00" + string(series) + "\x00" + strconv.FormatInt(start, 10)))
	return hex.EncodeToString(sum[:])
}

// earlyResults is what an evaluation said of the record: every Level's
// outcome, and the ABNORMAL events it wrote.
type earlyResults struct {
	outcomes []string
	abnormal []string
}

func earlyResultsOf(plan execution.PlanEvaluationResult) earlyResults {
	var results earlyResults
	for _, outcome := range plan.LevelOutcomes {
		results.outcomes = append(results.outcomes, strconv.FormatUint(uint64(outcome.LevelID), 10)+":"+string(outcome.Outcome))
	}
	for _, state := range plan.StateResults {
		for _, event := range state.Events {
			if event.EventKind == contract.TriggerEventAbnormal {
				results.abnormal = append(results.abnormal, event.EventID)
			}
		}
	}
	slices.Sort(results.outcomes)
	slices.Sort(results.abnormal)
	return results
}

func (results earlyResults) equal(other earlyResults) bool {
	return slices.Equal(results.outcomes, other.outcomes) && slices.Equal(results.abnormal, other.abnormal)
}
