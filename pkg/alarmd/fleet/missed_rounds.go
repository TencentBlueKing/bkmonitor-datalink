// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2025 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package fleet

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	model "github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// DiagnosisMissedRounds is what an object's persisted progress says of the
// rounds that were not judged in their time - the query service did not
// answer them, or their alerts could not be written: the ones waiting to be
// judged late, and how the last ones accounted for ended. A round given up is one
// whose points nobody judges: an alert it held was not sent.
type DiagnosisMissedRounds struct {
	// WaitingFrom is the first round waiting, an evaluation time in seconds,
	// and Waiting how many wait; zero when none does.
	WaitingFrom int64  `json:"waiting_from,omitempty"`
	Waiting     uint64 `json:"waiting,omitempty"`
	// From and To are the first and the last round accounted for, Judged how
	// many of them were judged late, and GivenUp the others by why
	// (alarmd_missed_rounds_total's outcomes). Zero when none was yet.
	From    int64             `json:"from,omitempty"`
	To      int64             `json:"to,omitempty"`
	Judged  uint64            `json:"judged,omitempty"`
	GivenUp map[string]uint64 `json:"given_up,omitempty"`
	// WithoutInput is how many of the Judged were without the history their
	// comparison is with, and LateMillis how much later the round that asked
	// for them was judged itself.
	WithoutInput uint64 `json:"without_input,omitempty"`
	LateMillis   int64  `json:"late_ms,omitempty"`
	Line         string `json:"line"`
}

// missedRoundWords is why a round was given up, as the page says it; the
// admin page's knowledge base heads the entry of each reason with it.
var missedRoundWords = map[model.ReaskOutcome]string{
	model.ReaskTooMany:          "连着失败的轮数太多，只补最近的几轮",
	model.ReaskContractExpired:  "隔得太久，当时的查询已经不保留",
	model.ReaskConfigChanged:    "中间这条策略或它的查询变过，之前的几轮不再适用",
	model.ReaskNoTime:           "那一轮剩下的时间不够补",
	model.ReaskBusy:             "同时在跑的查询太多，没有排上",
	model.ReaskAskFailed:        "恢复后再查一次，还是没查到",
	model.ReaskNoRoom:           "数据太多，内存放不下",
	model.ReaskNearGroupCap:     "分组太多，几轮的数据不能一次查回",
	model.ReaskNotCombinable:    "这种查询一次只能补一轮",
	model.ReaskReadsQueryTime:   "查询语句用了 now()，事后查到的不是当时的值",
	model.ReaskSaltSwitchover:   "中间切换过这张表的存储方式",
	model.ReaskPartial:          "再查时只回来一部分数据",
	model.ReaskNotTransient:     "不是暂时的失败，再查也不会成功",
	model.ReaskPlanFailed:       "没能重新生成当时的查询",
	model.ReaskSupplementFailed: "补的时候执行出错",
}

// diagnosisMissedRounds is nil for an object no round of was missed.
func diagnosisMissedRounds(waiting *model.MissedRounds, last *model.ReaskSummary) *DiagnosisMissedRounds {
	if waiting == nil && last == nil {
		return nil
	}
	missed := &DiagnosisMissedRounds{}
	var lines []string
	if waiting != nil {
		missed.WaitingFrom, missed.Waiting = int64(waiting.From), waiting.Rounds
		lines = append(lines, fmt.Sprintf("%s 起 %d 轮没判成或没判全（数据没查到、没回全，或者告警没写出去），恢复后会补上", missedRoundTime(missed.WaitingFrom), missed.Waiting))
	}
	if last != nil {
		missed.From, missed.To = int64(last.First), int64(last.Last)
		var total, givenUp uint64
		var why []string
		for _, counted := range last.Outcomes {
			total += counted.Rounds
			if counted.Outcome == model.ReaskReasked {
				missed.Judged = counted.Rounds
				continue
			}
			if missed.GivenUp == nil {
				missed.GivenUp = map[string]uint64{}
			}
			missed.GivenUp[string(counted.Outcome)] = counted.Rounds
			givenUp += counted.Rounds
			why = append(why, fmt.Sprintf("%s %d 轮", missedRoundWords[counted.Outcome], counted.Rounds))
		}
		// The one round, or several whose last is not known (ReaskSummary).
		when := missedRoundTime(missed.From) + " 起"
		if missed.To != missed.From {
			when = fmt.Sprintf("%s 到 %s 有", missedRoundTime(missed.From), missedRoundTime(missed.To))
		}
		line := fmt.Sprintf("%s %d 轮当时没判成，后来补上 %d 轮", when, total, missed.Judged)
		if missed.WithoutInput = last.WithoutInput; missed.WithoutInput > 0 {
			line += fmt.Sprintf("（其中 %d 轮没拿到用来对比的历史数据，要对比历史的算法没有判）", missed.WithoutInput)
		}
		if givenUp > 0 {
			line += fmt.Sprintf("，放弃 %d 轮：%s", givenUp, strings.Join(why, "、"))
		}
		if missed.LateMillis = last.LateMillis; missed.LateMillis >= time.Second.Milliseconds() {
			line += fmt.Sprintf("，补它们的那一轮因此晚了 %.1f 秒", float64(missed.LateMillis)/1000)
		}
		lines = append(lines, line)
	}
	missed.Line = strings.Join(lines, "；")
	return missed
}

func missedRoundTime(evaluation int64) string {
	return time.Unix(evaluation, 0).UTC().Format("2006-01-02 15:04Z")
}

// StrategyMissedRounds is what the drawer says of the rounds a strategy's
// objects missed: the ones waiting to be judged late, and how the last ones
// accounted for ended. Objects is how many of its objects this is the same of:
// an outage takes the same rounds of most.
type StrategyMissedRounds struct {
	Objects      int                   `json:"objects"`
	WaitingFrom  *time.Time            `json:"waiting_from,omitempty"`
	Waiting      uint64                `json:"waiting,omitempty"`
	From         *time.Time            `json:"from,omitempty"`
	To           *time.Time            `json:"to,omitempty"`
	Judged       uint64                `json:"judged,omitempty"`
	GivenUp      []MissedRoundsGivenUp `json:"given_up,omitempty"`
	WithoutInput uint64                `json:"without_input,omitempty"`
}

// MissedRoundsGivenUp is how many rounds nobody judges for one reason, in
// words in Word.
type MissedRoundsGivenUp struct {
	Reason string `json:"reason"`
	Word   string `json:"word"`
	Rounds uint64 `json:"rounds"`
}

// StrategyMissedRoundsShown is how many of them a drawer lists, and
// StrategyMissedRoundsRecent how long it says what became of the last ones: an
// object's progress keeps them until it misses others, which may be never.
// missedRoundsReadTimeout is how long it waits for them: within the channel's
// own 3 s, so that the rest of it is answered without them.
const (
	StrategyMissedRoundsShown  = 10
	StrategyMissedRoundsRecent = 24 * time.Hour
	missedRoundsReadTimeout    = time.Second
)

// readMissedRounds fills the view with what the persisted progress of the
// strategy's plans says, at the instant at, of the rounds their objects
// missed. An object whose progress was not read marks the view unread; one
// without a record has judged no round yet, and missed none.
func (view *StrategyViewActual) readMissedRounds(ctx context.Context, progress ProgressReader, plans []StrategyPlanRef, at time.Time) {
	if progress == nil || len(plans) == 0 {
		return
	}
	queryGroups := make([]string, 0, len(plans))
	for _, plan := range plans {
		queryGroups = append(queryGroups, plan.QueryGroup)
	}
	ctx, cancel := context.WithTimeout(ctx, missedRoundsReadTimeout)
	defer cancel()
	found, unread, err := progress(ctx, queryGroups)
	view.MissedRoundsUnread = err != nil || len(unread) > 0
	if err != nil {
		return
	}
	view.MissedRounds, view.MissedRoundsObjects = strategyMissedRoundsOf(found, at)
}

// strategyMissedRoundsOf groups the objects whose missed rounds are the same,
// and counts the objects that missed any: the ones waiting first, the longest
// first, then the latest accounted for, StrategyMissedRoundsShown at most. The
// ones accounted for longer than StrategyMissedRoundsRecent before at are over.
func strategyMissedRoundsOf(progress map[string]ProgressFacts, at time.Time) (groups []StrategyMissedRounds, objects int) {
	same := map[string]*DiagnosisMissedRounds{}
	counted := map[string]int{}
	for _, facts := range progress {
		last := facts.LastReask
		if last != nil && at.Sub(time.Unix(int64(last.Last), 0)) > StrategyMissedRoundsRecent {
			last = nil
		}
		missed := diagnosisMissedRounds(facts.Missed, last)
		if missed == nil {
			continue
		}
		objects++
		missed.LateMillis, missed.Line = 0, ""
		key := fmt.Sprintf("%+v", *missed)
		same[key] = missed
		counted[key]++
	}
	keys := make([]string, 0, len(same))
	for key := range same {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(left, right int) bool {
		one, other := same[keys[left]], same[keys[right]]
		switch {
		case (one.Waiting > 0) != (other.Waiting > 0):
			return one.Waiting > 0
		case one.WaitingFrom != other.WaitingFrom:
			return one.WaitingFrom < other.WaitingFrom
		case one.To != other.To:
			return one.To > other.To
		}
		return keys[left] < keys[right]
	})
	for _, key := range keys[:min(len(keys), StrategyMissedRoundsShown)] {
		missed := same[key]
		group := StrategyMissedRounds{Objects: counted[key], WaitingFrom: evaluationTimeOf(missed.WaitingFrom), Waiting: missed.Waiting,
			From: evaluationTimeOf(missed.From), To: evaluationTimeOf(missed.To), Judged: missed.Judged, WithoutInput: missed.WithoutInput}
		for _, outcome := range model.ReaskOutcomes {
			if rounds := missed.GivenUp[string(outcome)]; rounds > 0 {
				group.GivenUp = append(group.GivenUp, MissedRoundsGivenUp{Reason: string(outcome), Word: missedRoundWords[outcome], Rounds: rounds})
			}
		}
		groups = append(groups, group)
	}
	return groups, objects
}

// evaluationTimeOf is an evaluation time as an instant, nil for none.
func evaluationTimeOf(evaluation int64) *time.Time {
	if evaluation == 0 {
		return nil
	}
	at := time.Unix(evaluation, 0).UTC()
	return &at
}
