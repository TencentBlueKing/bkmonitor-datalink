// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package fleet

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/controlplane"
)

// offChannelRig is the rig whose pod-a owns 4101's qg-4101-a and 4103's same object, pod-b 4101's qg-4101-b, with what
// each worker says of its realtime input.
func offChannelRig(t *testing.T, onA, onB *RealtimeWorkerFacts) *diagnosisRig {
	t.Helper()
	rig := newDiagnosisRigFrom(t, diagnosisFacts(), nil, offChannelSnapshots(onA, onB))
	rig.universe = []string{"4101", "4102", "4103"}
	return rig
}

func offChannelSnapshots(onA, onB *RealtimeWorkerFacts) []Snapshot {
	snapshots := healthySnapshots()
	snapshots[0].Owned, snapshots[0].Determined, snapshots[0].OwnedObjects = 2, 2, []string{"qg-4101-a", "qg-other"}
	snapshots[1].Owned, snapshots[1].Determined, snapshots[1].OwnedObjects = 1, 1, []string{"qg-4101-b"}
	snapshots[0].RealtimeWorker, snapshots[1].RealtimeWorker = onA, onB
	return snapshots
}

// A strategy with realtime objects judged on the query service carries on its board row how many, and since when and
// why for the one judged so longest; the facet counts such strategies and realtime_by_query=true selects them, page
// after page. One the channel is read for again carries nothing, so the line goes away by itself; an object its worker's
// list was cut before makes the count a lower bound.
func TestTheBoardSaysWhichStrategiesAreJudgedOffTheirRealtimeChannels(t *testing.T) {
	early, late := now.Add(-40*time.Minute).Unix(), now.Add(-5*time.Minute).Unix()
	rig := offChannelRig(t,
		&RealtimeWorkerFacts{Held: 2, OffChannelCount: 1, OffChannel: map[string]RealtimeOffChannel{"qg-4101-a": {Reason: "coverage_gap", SinceUnix: late}}},
		&RealtimeWorkerFacts{Held: 1, OffChannelCount: 1, OffChannel: map[string]RealtimeOffChannel{"qg-4101-b": {Reason: "topic_silent", SinceUnix: early}}})
	code, board, raw := rig.board(t, "board=1")
	if code != http.StatusOK || !reflect.DeepEqual(board.Facets.RealtimeByQuery, &BoardCount{Value: 2}) || board.Matched != 3 {
		t.Fatalf("status %d, facet %+v of %d strategies, want two of three: %v", code, board.Facets.RealtimeByQuery, board.Matched, raw)
	}
	rows := map[string]*StrategyRealtimeByQuery{}
	for _, row := range board.Rows {
		rows[row.StrategyID] = row.RealtimeByQuery
	}
	want := map[string]*StrategyRealtimeByQuery{
		"4101": {Since: time.Unix(early, 0).UTC(), Reason: "topic_silent", Word: "topic 里没有新消息", Objects: BoardCount{Value: 2}},
		"4102": nil,
		"4103": {Since: time.Unix(late, 0).UTC(), Reason: "coverage_gap", Word: "topic 里有一段数据已经读不到（消息过期，或读取位置丢失）", Objects: BoardCount{Value: 1}}}
	if !reflect.DeepEqual(rows, want) {
		encoded, _ := json.Marshal(rows)
		t.Fatalf("rows say %s", encoded)
	}
	_, first, _ := rig.board(t, "board=1&realtime_by_query=true&limit=1")
	_, second, _ := rig.board(t, "board=1&realtime_by_query=true&limit=1&cursor="+url.QueryEscape(first.NextCursor))
	if first.Matched != 2 || len(first.Rows) != 1 || len(second.Rows) != 1 || second.Reread || second.NextCursor != "" ||
		first.Rows[0].RealtimeByQuery == nil || second.Rows[0].RealtimeByQuery == nil || first.Rows[0].StrategyID == second.Rows[0].StrategyID {
		t.Fatalf("the selection answers %+v then %+v, want the two strategies on a page each", first, second)
	}
	if _, whole, _ := rig.board(t, "board=1&limit=1&cursor="+url.QueryEscape(first.NextCursor)); !whole.Reread {
		t.Fatal("a cursor of the selection continued the board of every strategy")
	}
	if code, _, raw := rig.board(t, "board=1&realtime_by_query=yes"); code != http.StatusBadRequest || raw["facet"] != "realtime_by_query" {
		t.Fatalf("realtime_by_query=yes: %d %v, want it refused by name", code, raw)
	}

	_, again, raw := offChannelRig(t, &RealtimeWorkerFacts{Held: 2}, &RealtimeWorkerFacts{Held: 1}).board(t, "board=1")
	if encoded, _ := json.Marshal(raw["rows"]); !reflect.DeepEqual(again.Facets.RealtimeByQuery, &BoardCount{}) || strings.Contains(string(encoded), "realtime_by_query") {
		t.Fatalf("with the channels read again the facet is %+v and the rows %s, want none", again.Facets.RealtimeByQuery, encoded)
	}
	if _, _, raw := offChannelRig(t, nil, nil).board(t, "board=1"); strings.Contains(mustJSON(t, raw), "realtime_by_query") {
		t.Fatalf("a deployment with no realtime input says %v, want nothing of it", raw)
	}
	unread := newDiagnosisRigFrom(t, nil, nil, offChannelSnapshots(&RealtimeWorkerFacts{Held: 2}, &RealtimeWorkerFacts{Held: 1}))
	unread.universe = []string{"4101", "4102", "4103"}
	if _, _, raw := unread.board(t, "board=1"); strings.Contains(mustJSON(t, raw), "realtime_by_query") {
		t.Fatalf("with no catalog to tell whose the objects are, the board says %v, want no count of strategies", raw)
	}
}

// A catalog that came, or went, while the strategies were being decided left some of them without their objects: the
// board says no count of strategies rather than an exact one short of them.
func TestTheBoardCountsNoStrategiesJudgedByQueryWhenItsCatalogChangedMidway(t *testing.T) {
	view := Aggregate(Expectation{Known: true, IDs: []string{"qg-4101-a", "qg-4101-b", "qg-other"}, QueryGroups: 3},
		offChannelSnapshots(&RealtimeWorkerFacts{Held: 2}, &RealtimeWorkerFacts{Held: 1}), replicas(), now, freshness)
	for _, c := range []struct {
		name          string
		before, after bool
		want          *BoardCount
	}{{"held throughout", true, true, &BoardCount{}}, {"came midway", false, true, nil}, {"went midway", true, false, nil}} {
		decided := false
		lookup := func(id string) StrategyLookupFacts {
			decided = decided || id == "4101"
			return StrategyLookupFacts{Available: c.before && !decided || c.after && decided}
		}
		counted := &summaryCache{}
		countDiagnosis(counted, &diagnosisEntry{id: "d1", universe: []string{"4101"}, view: &view}, "pod-a", now, lookup, nil)
		if got := counted.board.facets.RealtimeByQuery; !reflect.DeepEqual(got, c.want) {
			t.Errorf("catalog %s: the facet says %+v, want %+v", c.name, got, c.want)
		}
	}
}

func mustJSON(t *testing.T, value any) string {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

// What is not known of a strategy's objects makes its count, and the facet, a lower bound and never an exact number: a
// worker not read, an object two workers claim while it changes hands, and one its worker's list was cut before. The
// drawer says the same as the row. With every object known the counts are exact.
func TestACountOfObjectsJudgedOffTheirChannelsIsALowerBoundWhileOneIsNotKnown(t *testing.T) {
	early, late := now.Add(-40*time.Minute).Unix(), now.Add(-5*time.Minute).Unix()
	off := func(count int, objects map[string]int64) *RealtimeWorkerFacts {
		facts := &RealtimeWorkerFacts{Held: 2, OffChannelCount: count, OffChannel: map[string]RealtimeOffChannel{}}
		for object, since := range objects {
			facts.OffChannel[object] = RealtimeOffChannel{Reason: "not_held", SinceUnix: since}
		}
		return facts
	}
	onA, onB := off(1, map[string]int64{"qg-4101-a": early}), off(1, map[string]int64{"qg-4101-b": late})
	both := offChannelSnapshots(onA, off(2, map[string]int64{"qg-4101-a": early, "qg-4101-b": late}))
	both[1].Owned, both[1].Determined, both[1].OwnedObjects = 2, 2, []string{"qg-4101-a", "qg-4101-b"}
	// The worker it left says since when it judged it so, which is no longer so.
	released := offChannelSnapshots(onA, off(2, map[string]int64{"qg-4101-a": early - 600, "qg-4101-b": late}))
	cut := offChannelSnapshots(onA, off(3, map[string]int64{"qg-b-longest": late}))
	cut[1].Owned, cut[1].Determined, cut[1].OwnedObjects = 2, 2, []string{"qg-4101-b", "qg-b-longest"}
	for _, c := range []struct {
		name      string
		snapshots []Snapshot
		objects   BoardCount
		since     int64
		facet     BoardCount
		overview  BoardCount
	}{
		{"every object known", offChannelSnapshots(onA, onB), BoardCount{Value: 2}, early, BoardCount{Value: 2}, BoardCount{Value: 2}},
		{"pod-b not read", offChannelSnapshots(onA, onB)[:1], BoardCount{Value: 1, AtLeast: true}, early, BoardCount{Value: 2, AtLeast: true}, BoardCount{Value: 1, AtLeast: true}},
		{"qg-4101-a claimed by both, both listing it", both, BoardCount{Value: 1, AtLeast: true}, late, BoardCount{Value: 1, AtLeast: true}, BoardCount{Value: 2}},
		{"qg-4101-a listed by the worker it left too", released, BoardCount{Value: 2}, early, BoardCount{Value: 2}, BoardCount{Value: 2}},
		{"pod-b's list cut before qg-4101-b", cut, BoardCount{Value: 1, AtLeast: true}, early, BoardCount{Value: 2, AtLeast: true}, BoardCount{Value: 4}},
	} {
		rig := newDiagnosisRigFrom(t, diagnosisFacts(), nil, c.snapshots)
		rig.universe = []string{"4101", "4102", "4103"}
		_, board, _ := rig.board(t, "board=1&strategy_id=4101")
		if len(board.Rows) != 1 || board.Rows[0].RealtimeByQuery == nil || board.Rows[0].RealtimeByQuery.Objects != c.objects ||
			board.Rows[0].RealtimeByQuery.Since.Unix() != c.since || !reflect.DeepEqual(board.Facets.RealtimeByQuery, &c.facet) {
			t.Errorf("%s: the row says %s and the facet %+v, want %+v objects and %+v strategies", c.name, mustJSON(t, board.Rows), board.Facets.RealtimeByQuery, c.objects, c.facet)
		}
		view := Aggregate(Expectation{Known: true, IDs: []string{"qg-4101-a", "qg-4101-b", "qg-other"}, QueryGroups: 3}, c.snapshots, replicas(), now, freshness)
		standing := StrategyStandingOf("4101", "", "", "pod-a", diagnosisFacts()["4101"], &view, now)
		groups := ComposeStrategyView(StrategyViewActual{}, &standing).Actual.RealtimeByQuery
		if len(groups) != 1 || groups[0].Objects != c.objects.Value || groups[0].AtLeast != c.objects.AtLeast {
			t.Errorf("%s: the drawer says %+v, want what the row says, %+v", c.name, groups, c.objects)
		}
		if line := overviewRealtimeByQueryOf(&view); line == nil || line.Objects != c.overview {
			t.Errorf("%s: the overview says %+v, want %+v", c.name, line, c.overview)
		}
	}
}

// The overview's runtime says how many realtime objects are judged on the query service and since when the longest, all
// workers added; none while every channel is read, absent where no worker has a realtime input, and a lower bound while
// a replica was not read.
func TestTheOverviewSaysHowManyObjectsAreJudgedOffTheirRealtimeChannels(t *testing.T) {
	early, late := now.Add(-40*time.Minute).Unix(), now.Add(-5*time.Minute).Unix()
	overview := func(snapshots []Snapshot) *OverviewRealtimeByQuery {
		t.Helper()
		w := httptest.NewRecorder()
		handlerWith(t, snapshots, Expectation{QueryGroups: 3, Known: true, IDs: []string{"qg-4101-a", "qg-4101-b", "qg-other"}}, replicas()).
			ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/overview", nil))
		var answer Overview
		if err := json.Unmarshal(w.Body.Bytes(), &answer); w.Code != http.StatusOK || err != nil {
			t.Fatalf("status %d: %v %s", w.Code, err, w.Body.String())
		}
		return answer.Runtime.RealtimeByQuery
	}
	onA := &RealtimeWorkerFacts{Held: 2, OffChannelCount: 1, OffChannel: map[string]RealtimeOffChannel{"qg-4101-a": {Reason: "topic_silent", SinceUnix: early}}}
	onB := &RealtimeWorkerFacts{Held: 1, OffChannelCount: 3, OffChannel: map[string]RealtimeOffChannel{"qg-4101-b": {Reason: "coverage_gap", SinceUnix: late}}}
	since := time.Unix(early, 0).UTC()
	if line := overview(offChannelSnapshots(onA, onB)); !reflect.DeepEqual(line, &OverviewRealtimeByQuery{Objects: BoardCount{Value: 4}, LongestSince: &since}) {
		t.Fatalf("line = %+v, want four objects since the earliest", line)
	}
	// The longest is neither the first named nor the last, and the object both name counts once.
	changing := &RealtimeWorkerFacts{Held: 2, OffChannelCount: 4, OffChannel: map[string]RealtimeOffChannel{
		"qg-4101-a": {Reason: "topic_silent", SinceUnix: late}, "qg-4101-b": {Reason: "topic_silent", SinceUnix: late},
		"qg-other": {Reason: "topic_silent", SinceUnix: early - 600}, "qg-z": {Reason: "topic_silent", SinceUnix: late}}}
	longest := time.Unix(early-600, 0).UTC()
	if line := overview(offChannelSnapshots(onA, changing)); !reflect.DeepEqual(line, &OverviewRealtimeByQuery{Objects: BoardCount{Value: 4}, LongestSince: &longest}) {
		t.Fatalf("with one object named by both, line = %+v, want four objects since %s", line, longest)
	}
	if line := overview(offChannelSnapshots(onA, onB)[1:]); line == nil || line.Objects != (BoardCount{Value: 3, AtLeast: true}) {
		t.Fatalf("with pod-a not read, line = %+v, want at least pod-b's three", line)
	}
	if line := overview(offChannelSnapshots(&RealtimeWorkerFacts{Held: 2}, nil)); !reflect.DeepEqual(line, &OverviewRealtimeByQuery{}) {
		t.Fatalf("with every channel read, line = %+v, want none", line)
	}
	if line := overview(offChannelSnapshots(nil, nil)); line != nil {
		t.Fatalf("with no realtime input, line = %+v, want nothing said", line)
	}
}

// A strategy's drawer says why its realtime items are read polled whatever check decides its line: each reason once,
// in words, with the round's own words for it - which workers - and nothing for a note that is no polled read. The
// reasons are the control plane's, every one.
func TestTheDrawerSaysWhyRealtimeItemsAreReadPolled(t *testing.T) {
	standing := &StrategyStanding{Dispositions: []StrategyDisposition{
		{Disposition: "ACCEPTED"},
		{Disposition: dispositionConfigNoted, Reason: "PRIORITY_IGNORED", Detail: "not about its reading"},
		{Disposition: dispositionConfigNoted, Reason: "REALTIME_DECODE_FAILING", Detail: "schema_unsupported on workers: w1"},
		{Disposition: dispositionConfigNoted, Reason: "REALTIME_DECODE_FAILING", Detail: "a second item of it"},
		{Disposition: dispositionConfigNoted, Reason: "REALTIME_SCOPE_NARROWED_NO_DATA_UNDECIDED"}}}
	actual := StrategyViewActual{Row: BoardRow{StrategyID: "1", State: StateDataAbsent}, Check: CheckNoDataPersistent}
	polled := ComposeStrategyView(actual, standing).Actual.RealtimePolled
	if len(polled) != 1 || polled[0].Reason != "REALTIME_DECODE_FAILING" || polled[0].Word != "这张表的实时消息持续解析不出来" ||
		polled[0].Detail != "schema_unsupported on workers: w1" {
		t.Fatalf("polled = %+v, want the one reason with its words and the workers", polled)
	}
	if encoded, _ := json.Marshal(ComposeStrategyView(actual, &StrategyStanding{}).Actual); strings.Contains(string(encoded), "realtime") {
		t.Fatalf("a strategy with no realtime item says %s", encoded)
	}
	internalName := regexp.MustCompile(`[a-zA-Z]+[_.-][a-zA-Z0-9]|REAL|worker|fleet|topic|UQ`)
	reasons := controlplane.RealtimePolledReasons()
	for reason := range realtimePolledWords {
		if !slices.Contains(reasons, reason) {
			t.Errorf("%s is no reason the control plane polls an item for", reason)
		}
	}
	for _, reason := range reasons {
		got := realtimePolledOf(&StrategyStanding{Dispositions: []StrategyDisposition{{Disposition: dispositionConfigNoted, Reason: reason}}})
		if len(got) != 1 || got[0].Word == "" || internalName.MatchString(got[0].Word) {
			t.Errorf("%s reads %+v on the drawer, want it in words, no name of alarmd's own", reason, got)
		}
	}
}
