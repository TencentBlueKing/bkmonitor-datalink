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
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	model "github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// A strategy whose rounds an outage lost says so where it is read: how many
// wait to be judged late, how many were, and how many nobody judges, by why.
func TestADiagnosisSaysWhatBecameOfTheRoundsAnOutageLost(t *testing.T) {
	const at = 1790150400 // 2026-09-23 08:00Z
	counted := func(outcome model.ReaskOutcome, rounds uint64) model.ReaskOutcomeCount {
		return model.ReaskOutcomeCount{Outcome: outcome, Rounds: rounds}
	}
	for _, test := range []struct {
		name  string
		facts ProgressFacts
		want  string
	}{
		{"none missed", ProgressFacts{}, `null`},
		{"waiting", ProgressFacts{Missed: &model.MissedRounds{From: at, Rounds: 3}},
			`{"waiting_from":1790150400,"waiting":3,"line":"2026-09-23 08:00Z 起 3 轮没判成或没判全（数据没查到、没回全，或者告警没写出去），恢复后会补上"}`},
		{"judged late", ProgressFacts{LastReask: &model.ReaskSummary{First: at, Last: at + 120,
			Outcomes: []model.ReaskOutcomeCount{counted(model.ReaskReasked, 3)}}},
			`{"from":1790150400,"to":1790150520,"judged":3,"line":"2026-09-23 08:00Z 到 2026-09-23 08:02Z 有 3 轮当时没判成，后来补上 3 轮"}`},
		{"judged late without the history", ProgressFacts{LastReask: &model.ReaskSummary{First: at, Last: at + 120, WithoutInput: 2, LateMillis: 28_932,
			Outcomes: []model.ReaskOutcomeCount{counted(model.ReaskReasked, 2), counted(model.ReaskNoTime, 1)}}},
			`{"from":1790150400,"to":1790150520,"judged":2,"given_up":{"no_time":1},"without_input":2,"late_ms":28932,` +
				`"line":"2026-09-23 08:00Z 到 2026-09-23 08:02Z 有 3 轮当时没判成，后来补上 2 轮（其中 2 轮没拿到用来对比的历史数据，要对比历史的算法没有判），放弃 1 轮：那一轮剩下的时间不够补 1 轮，补它们的那一轮因此晚了 28.9 秒"}`},
		{"judged late at once", ProgressFacts{LastReask: &model.ReaskSummary{First: at, Last: at, LateMillis: 40,
			Outcomes: []model.ReaskOutcomeCount{counted(model.ReaskReasked, 1)}}},
			`{"from":1790150400,"to":1790150400,"judged":1,"late_ms":40,"line":"2026-09-23 08:00Z 起 1 轮当时没判成，后来补上 1 轮"}`},
		{"several, the last of them not known", ProgressFacts{LastReask: &model.ReaskSummary{First: at, Last: at,
			Outcomes: []model.ReaskOutcomeCount{counted(model.ReaskConfigChanged, 5)}}},
			`{"from":1790150400,"to":1790150400,"given_up":{"config_changed":5},` +
				`"line":"2026-09-23 08:00Z 起 5 轮当时没判成，后来补上 0 轮，放弃 5 轮：中间这条策略或它的查询变过，之前的几轮不再适用 5 轮"}`},
		{"given up, and a new outage on", ProgressFacts{Missed: &model.MissedRounds{From: at + 600, Rounds: 1},
			LastReask: &model.ReaskSummary{First: at, Last: at + 180, Outcomes: []model.ReaskOutcomeCount{
				counted(model.ReaskReasked, 1), counted(model.ReaskTooMany, 2), counted(model.ReaskContractExpired, 1)}}},
			`{"waiting_from":1790151000,"waiting":1,"from":1790150400,"to":1790150580,"judged":1,"given_up":{"contract_expired":1,"too_many":2},` +
				`"line":"2026-09-23 08:10Z 起 1 轮没判成或没判全（数据没查到、没回全，或者告警没写出去），恢复后会补上；2026-09-23 08:00Z 到 2026-09-23 08:03Z 有 4 轮当时没判成，后来补上 1 轮，放弃 3 轮：连着失败的轮数太多，只补最近的几轮 2 轮、隔得太久，当时的查询已经不保留 1 轮"}`},
	} {
		rig := newDiagnosisRig(t, diagnosisFacts(), func(context.Context, []string) (map[string]ProgressFacts, map[string]string, error) {
			return map[string]ProgressFacts{"qg-4101-a": test.facts}, nil, nil
		})
		rig.universe = []string{"4103"}
		got, err := json.Marshal(rig.page(t, "", 0).Strategies[0].Plans[0].MissedRounds)
		if err != nil || string(got) != test.want {
			t.Errorf("%s: missed_rounds is %s, %v; want %s", test.name, got, err, test.want)
		}
	}
}

// Every reason a round is given up for has the page's words.
func TestEveryReasonARoundIsGivenUpForHasWords(t *testing.T) {
	for _, outcome := range model.ReaskOutcomes {
		if (missedRoundWords[outcome] == "") != (outcome == model.ReaskReasked) {
			t.Errorf("outcome %q: words %q", outcome, missedRoundWords[outcome])
		}
	}
	if len(missedRoundWords) != len(model.ReaskOutcomes)-1 {
		t.Errorf("%d reasons have words, %d exist", len(missedRoundWords), len(model.ReaskOutcomes)-1)
	}
}

// viewMissed is the drawer's missed rounds of strategy 4101, whose objects are
// qg-4101-a and qg-4101-b, with the rest of the drawer answered.
func viewMissed(t *testing.T, progress ProgressReader) string {
	t.Helper()
	rig := newDiagnosisRig(t, diagnosisFacts(), progress)
	rig.universe = []string{"4101", "4102"}
	w := httptest.NewRecorder()
	rig.handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/diagnose?view=1&strategy_id=4101", nil))
	var view StrategyViewActual
	if err := json.Unmarshal(w.Body.Bytes(), &view); w.Code != http.StatusOK || err != nil || view.Row.StrategyID != "4101" {
		t.Fatalf("status %d, %v: %s", w.Code, err, w.Body.String())
	}
	got, _ := json.Marshal(map[string]any{"rounds": view.MissedRounds, "objects": view.MissedRoundsObjects, "unread": view.MissedRoundsUnread})
	return string(got)
}

// The drawer says which rounds the strategy's objects missed, once for the
// objects they are the same of; and that it could not say, when an object's
// record was not read or none was, with the rest of it as it is.
func TestAStrategyViewSaysWhichRoundsWereNotJudged(t *testing.T) {
	const at = 1790150400 // 2026-09-23 08:00Z
	waiting := ProgressFacts{Missed: &model.MissedRounds{From: at, Rounds: 3}}
	given := ProgressFacts{LastReask: &model.ReaskSummary{First: at, Last: at + 420, WithoutInput: 1, LateMillis: 40, Outcomes: []model.ReaskOutcomeCount{
		{Outcome: model.ReaskReasked, Rounds: 5}, {Outcome: model.ReaskTooMany, Rounds: 2}, {Outcome: model.ReaskNoTime, Rounds: 1}}}}
	sameGiven := ProgressFacts{LastReask: &model.ReaskSummary{First: at, Last: at + 420, WithoutInput: 1, LateMillis: 90, Outcomes: given.LastReask.Outcomes}}
	const waitingJSON = `"waiting_from":"2026-09-23T08:00:00Z","waiting":3}`
	const givenJSON = `"from":"2026-09-23T08:00:00Z","to":"2026-09-23T08:07:00Z","judged":5,"given_up":[` +
		`{"reason":"too_many","word":"连着失败的轮数太多，只补最近的几轮","rounds":2},{"reason":"no_time","word":"那一轮剩下的时间不够补","rounds":1}],"without_input":1}`
	read := func(found map[string]ProgressFacts, unread map[string]string) ProgressReader {
		return func(_ context.Context, objects []string) (map[string]ProgressFacts, map[string]string, error) {
			if fmt.Sprint(objects) != "[qg-4101-a qg-4101-b]" {
				t.Errorf("read the progress of %v", objects)
			}
			return found, unread, nil
		}
	}
	for name, test := range map[string]struct {
		progress ProgressReader
		want     string
	}{
		"none missed": {read(map[string]ProgressFacts{"qg-4101-a": {}, "qg-4101-b": {}}, nil), `{"objects":0,"rounds":null,"unread":false}`},
		"no record":   {read(nil, nil), `{"objects":0,"rounds":null,"unread":false}`},
		"the same of both": {read(map[string]ProgressFacts{"qg-4101-a": given, "qg-4101-b": sameGiven}, nil),
			`{"objects":2,"rounds":[{"objects":2,` + givenJSON + `],"unread":false}`},
		"one waiting": {read(map[string]ProgressFacts{"qg-4101-a": given, "qg-4101-b": waiting}, nil),
			`{"objects":2,"rounds":[{"objects":1,` + waitingJSON + `,{"objects":1,` + givenJSON + `],"unread":false}`},
		"one not read": {read(map[string]ProgressFacts{"qg-4101-a": waiting}, map[string]string{"qg-4101-b": ProgressDeferred}),
			`{"objects":1,"rounds":[{"objects":1,` + waitingJSON + `],"unread":true}`},
		"none read": {func(context.Context, []string) (map[string]ProgressFacts, map[string]string, error) {
			return nil, nil, errors.New(ProgressUnreadable)
		}, `{"objects":0,"rounds":null,"unread":true}`},
		"no reader": {nil, `{"objects":0,"rounds":null,"unread":false}`},
	} {
		if got := viewMissed(t, test.progress); got != test.want {
			t.Errorf("%s: %s\nwant %s", name, got, test.want)
		}
	}
}

// A store that does not answer holds the drawer back for its missed rounds a
// second, not the request's whole time.
func TestAStrategyViewIsAnsweredWithoutTheMissedRoundsItCannotRead(t *testing.T) {
	began := time.Now()
	got := viewMissed(t, func(ctx context.Context, _ []string) (map[string]ProgressFacts, map[string]string, error) {
		select {
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		case <-time.After(10 * time.Second): // fixed-wait: a store that answers later than the drawer waits for is the input under test
			return nil, nil, nil
		}
	})
	if took := time.Since(began); got != `{"objects":0,"rounds":null,"unread":true}` || took > 3*time.Second {
		t.Errorf("%s after %s", got, took)
	}
}

// Of more kinds than it lists, the drawer keeps the objects waiting, the
// longest first, and the latest accounted for, and counts them all.
func TestAStrategyViewListsTheMissedRoundsThatMatterFirst(t *testing.T) {
	const at = 1790150400
	progress := map[string]ProgressFacts{}
	for index := range 8 {
		progress[fmt.Sprintf("done-%d", index)] = ProgressFacts{LastReask: &model.ReaskSummary{First: at, Last: model.EvaluationTime(at + 60*(index+1)),
			Outcomes: []model.ReaskOutcomeCount{{Outcome: model.ReaskReasked, Rounds: 1}}}}
	}
	for index := range 4 {
		progress[fmt.Sprintf("waiting-%d", index)] = ProgressFacts{Missed: &model.MissedRounds{From: model.EvaluationTime(at + 60*(index+20)), Rounds: 1}}
	}
	groups, objects := strategyMissedRoundsOf(progress, time.Unix(at, 0))
	var order []int64
	for _, group := range groups {
		if group.WaitingFrom != nil {
			order = append(order, (group.WaitingFrom.Unix()-at)/60)
		} else {
			order = append(order, (group.To.Unix()-at)/60)
		}
	}
	if got := fmt.Sprint(order); objects != 12 || got != "[20 21 22 23 8 7 6 5 4 3]" {
		t.Errorf("%d objects, listed %s", objects, got)
	}
}

// What became of the rounds an object missed is said for a day; its progress
// keeps the last ones for good, and one outage would stay on every strategy it
// took rounds of. Rounds still waiting are said however long they wait.
func TestAStrategyViewDropsWhatBecameOfMissedRoundsAfterADay(t *testing.T) {
	accounted := func(outcome model.ReaskOutcome, last time.Time) *model.ReaskSummary {
		return &model.ReaskSummary{First: model.EvaluationTime(last.Unix() - 60), Last: model.EvaluationTime(last.Unix()),
			Outcomes: []model.ReaskOutcomeCount{{Outcome: outcome, Rounds: 2}}}
	}
	dayAgo := now.Add(-24 * time.Hour)
	const judged = `{"objects":1,"rounds":[{"objects":1,"from":"2026-09-08T11:59:00Z","to":"2026-09-08T12:00:00Z","judged":2}],"unread":false}`
	const givenUp = `{"objects":1,"rounds":[{"objects":1,"from":"2026-09-08T11:59:00Z","to":"2026-09-08T12:00:00Z",` +
		`"given_up":[{"reason":"too_many","word":"连着失败的轮数太多，只补最近的几轮","rounds":2}]}],"unread":false}`
	const none = `{"objects":0,"rounds":null,"unread":false}`
	for name, test := range map[string]struct {
		facts ProgressFacts
		want  string
	}{
		"judged a day ago":               {ProgressFacts{LastReask: accounted(model.ReaskReasked, dayAgo)}, judged},
		"judged a second earlier":        {ProgressFacts{LastReask: accounted(model.ReaskReasked, dayAgo.Add(-time.Second))}, none},
		"given up a day ago":             {ProgressFacts{LastReask: accounted(model.ReaskTooMany, dayAgo)}, givenUp},
		"given up a second earlier":      {ProgressFacts{LastReask: accounted(model.ReaskTooMany, dayAgo.Add(-time.Second))}, none},
		"waiting for longer than a day":  {ProgressFacts{Missed: &model.MissedRounds{From: model.EvaluationTime(dayAgo.Unix() - 86400), Rounds: 2}}, `{"objects":1,"rounds":[{"objects":1,"waiting_from":"2026-09-07T12:00:00Z","waiting":2}],"unread":false}`},
		"waiting, and an older outage's": {ProgressFacts{Missed: &model.MissedRounds{From: model.EvaluationTime(now.Unix() - 60), Rounds: 1}, LastReask: accounted(model.ReaskReasked, dayAgo.Add(-time.Second))}, `{"objects":1,"rounds":[{"objects":1,"waiting_from":"2026-09-09T11:59:00Z","waiting":1}],"unread":false}`},
	} {
		if got := viewMissed(t, func(context.Context, []string) (map[string]ProgressFacts, map[string]string, error) {
			return map[string]ProgressFacts{"qg-4101-a": test.facts, "qg-4101-b": {}}, nil, nil
		}); got != test.want {
			t.Errorf("%s: %s\nwant %s", name, got, test.want)
		}
	}
}
