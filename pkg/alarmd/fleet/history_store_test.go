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
	"strings"
	"testing"
	"time"

	routedetail "github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// A strategy whose history is refused says so, and what becomes of it: when
// alarmd's own points will answer, why they are not being kept, or that this
// round's were not all held. One refused for its own window says none of it.
func TestARefusedHistorysSentenceSaysWhatItsStoreIsAt(t *testing.T) {
	at := time.Date(2026, 1, 2, 12, 0, 0, 0, time.UTC)
	since := at.Add(-24 * time.Hour)
	from := func(later time.Duration) *time.Time {
		serves := at.Add(later)
		return &serves
	}
	refused := func(of string) Anomaly {
		return Anomaly{QueryGroup: of, Failure: &FailureRef{Code: "400", Rejection: &RejectionRef{Class: routedetail.RejectionClassVMSampleLimit}}}
	}
	rows := []Anomaly{refused("warming"), refused("served"), refused("late"), refused("none"), refused("starting"), {QueryGroup: "other", Failure: &FailureRef{Code: "400"}}}
	AttachHistoryStore(rows, map[string]HistoryStoreFacts{
		"warming":  {Since: &since, ServesFrom: from(6 * 24 * time.Hour), LastOutcome: "ok"},
		"served":   {Since: &since, ServesFrom: from(-time.Hour), LastOutcome: "backfilled"},
		"late":     {Since: &since, ServesFrom: from(time.Hour), LastOutcome: "late"},
		"other":    {Since: &since, ServesFrom: from(0), LastOutcome: "ok"},
		"starting": {},
	})
	for index, want := range []string{"2026-01-01 12:00Z 起自己留存历史点，约 6 天后攒够，自动恢复检测", "没有留全，不检测", "没有留成：这个指标的数据在窗口结束十分钟以后还在到"} {
		sentence, facts, given := factSentence(CheckPlanUnevaluable, rows[index], at)
		if !given || !strings.HasSuffix(sentence, want) || !strings.Contains(sentence, "策略负责人加过滤条件") || facts.HistoryStore == nil || facts.Refusal == nil {
			t.Errorf("%s: %q, %+v; want it to end %q", rows[index].QueryGroup, sentence, facts, want)
		}
	}
	if sentence, facts, _ := factSentence(CheckPlanUnevaluable, rows[3], at); strings.Contains(sentence, "历史") || facts.HistoryStore != nil {
		t.Errorf("without a store: %q, %+v; want nothing of one", sentence, facts)
	}
	if sentence, _, _ := factSentence(CheckPlanUnevaluable, rows[4], at); !strings.HasSuffix(sentence, "还没有留下第一个：先要量出这个指标的数据多久到齐，一般在一小时内") {
		t.Errorf("before a point is kept: %q; want it to say what it waits for", sentence)
	}
	if rows[5].HistoryStore != nil {
		t.Error("a row refused for something else carries the store")
	}
}

// A query the Redis has no room for says whether it never had any or was
// stopped, and since when: the points after that are the hole a comparison
// will read later.
func TestARefusedHistoryWithoutRoomSaysWhetherItsPointsWereKeptBefore(t *testing.T) {
	at := time.Date(2026, 1, 2, 12, 0, 0, 0, time.UTC)
	since, last, serves := at.Add(-24*time.Hour), at.Add(-3*time.Hour), at.Add(time.Hour)
	for name, tc := range map[string]struct {
		facts HistoryStoreFacts
		want  string
	}{
		"never":                                 {HistoryStoreFacts{LastOutcome: "over_budget"}, "没有留成：alarmd 的 Redis 没有余量，一个点也没留过，每小时再看一次"},
		"stopped":                               {HistoryStoreFacts{Since: &since, ServesFrom: &serves, LastSettled: &last, LastOutcome: "over_budget_stopped"}, "没有留成：alarmd 的 Redis 没有余量了，2026-01-02 09:00Z 以后的点没有留，每小时再看一次"},
		"stopped, before this process kept any": {HistoryStoreFacts{Since: &since, ServesFrom: &serves, LastOutcome: "over_budget_stopped"}, "没有留成：alarmd 的 Redis 没有余量了，停了留存，每小时再看一次"},
	} {
		if got := historyStoreWords(&tc.facts, at); !strings.HasSuffix(got, tc.want) {
			t.Errorf("%s: %q, want it to end %q", name, got, tc.want)
		}
	}
}
