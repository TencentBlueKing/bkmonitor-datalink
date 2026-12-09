// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package nodata

import (
	"math/rand"
	"reflect"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// wholeRecords is n pieces' records of a period, each read whole, saw marking those that saw anything.
func wholeRecords(n int, saw ...int) []execution.CrossPieceRecordRead {
	records := make([]execution.CrossPieceRecordRead, n)
	for index := range records {
		records[index] = execution.CrossPieceRecordRead{Status: execution.CrossPieceRecordFound}
	}
	for _, index := range saw {
		records[index].Record.SawAny = true
	}
	return records
}

// pieceZero runs piece 0 over one period, carrying its taken-over groups from held and returning what it said and
// held after.
func pieceZero(t *testing.T, input CrossPieceJudgeInput, held map[string]execution.CrossPieceJudgedGroup,
) (CrossPieceJudgement, map[string]execution.CrossPieceJudgedGroup) {
	t.Helper()
	input.TakenOver = held
	if input.PeriodSeconds == 0 {
		input.PeriodSeconds = 60
	}
	judged, err := JudgeCrossPieces(input)
	if err != nil {
		t.Fatal(err)
	}
	next := make(map[string]execution.CrossPieceJudgedGroup, len(held))
	for key, group := range held {
		next[key] = group
	}
	for _, key := range judged.Drop {
		delete(next, key)
	}
	for key, group := range judged.Put {
		next[key] = group
	}
	return judged, next
}

// said is each series piece 0 said, by group key: its value, its periods and its source time.
func said(series []SyntheticSeries) map[string][3]int64 {
	out := make(map[string][3]int64, len(series))
	for _, entry := range series {
		out[entry.Group.Key()] = [3]int64{int64(entry.Value), entry.Periods, entry.SourceTime}
	}
	return out
}

// A group whose series are in two pieces, one of which did not see it in the period, is present: the other piece's
// memory saw it in the period (016 B9 section 6.2, item 10, cell 1). Nothing is said and nothing taken over.
func TestAGroupOnePieceStillSeesIsNotAbsent(t *testing.T) {
	one := crossPieceHost(t, "192.0.2.1")
	judged, held := pieceZero(t, CrossPieceJudgeInput{Judged: 1060, Records: wholeRecords(2, 1),
		Candidates: map[string]int64{one: 1000}, SeenByName: map[string]int64{one: 1060}}, nil)
	if !judged.Complete || len(judged.Series) != 0 || len(held) != 0 {
		t.Fatalf("%+v, held %+v; want the period judged, nothing said and nothing taken over", judged, held)
	}
}

// A period any piece did not record whole is judged not at all, by name and at which piece (cell 2): missing, a
// record this build cannot read, or one saying the piece did not read the period whole. Nothing is said, nothing
// taken over, and the candidates stay for the next period.
func TestAPeriodAPieceDidNotRecordWholeIsJudgedNotAtAll(t *testing.T) {
	two := crossPieceHost(t, "192.0.2.2")
	for want, record := range map[string]execution.CrossPieceRecordRead{
		CrossPieceStuckRecordMissing:    {Status: execution.CrossPieceRecordMissing},
		CrossPieceStuckRecordUnreadable: {Status: execution.CrossPieceRecordUnreadable},
		CrossPieceStuckPieceIncomplete: {Status: execution.CrossPieceRecordFound,
			Record: execution.CrossPieceRecord{Incomplete: execution.CrossPieceIncompletePartial}},
	} {
		records := wholeRecords(3)
		records[2] = record
		judged, held := pieceZero(t, CrossPieceJudgeInput{Judged: 1060, Records: records,
			Candidates: map[string]int64{two: 1000}}, nil)
		if judged.Complete || judged.Stuck != want || judged.StuckPiece != 2 || len(judged.Series) != 0 || len(held) != 0 {
			t.Errorf("%s: %+v, held %+v; want nothing judged, stuck at piece 2 for %s", want, judged, held, want)
		}
	}
}

// The whole item is absent when every piece recorded the period whole and none saw anything, and back when one did
// (cell 3); a piece missing its record judges nothing of it.
func TestTheWholeItemIsAbsentOnlyWhenEveryPieceRecordedItAndNoneSawAnything(t *testing.T) {
	whole := WholeItemGroup().Key()
	missing := wholeRecords(2)
	missing[1] = execution.CrossPieceRecordRead{Status: execution.CrossPieceRecordMissing}
	if judged, held := pieceZero(t, CrossPieceJudgeInput{Judged: 1060, Records: missing}, nil); judged.Complete || len(held) != 0 {
		t.Fatalf("one piece missing: %+v, held %+v; want the whole item judged not at all", judged, held)
	}
	judged, held := pieceZero(t, CrossPieceJudgeInput{Judged: 1060, Records: wholeRecords(2)}, nil)
	if got := said(judged.Series)[whole]; got != [3]int64{AbsentValue, absentPeriods(GroupMemory{FirstAbsent: 1060}, 1060, 60), 1000} {
		t.Fatalf("no piece saw anything: said %v of the whole item, held %+v", got, held)
	}
	judged, held = pieceZero(t, CrossPieceJudgeInput{Judged: 1120, Records: wholeRecords(2, 1)}, held)
	if got := said(judged.Series)[whole]; got != [3]int64{PresentValue, 0, 1060} || len(held) != 0 {
		t.Fatalf("piece 1 saw something: said %v, held %+v; want the whole item back and let go", got, held)
	}
}

// A group absent in both its pieces is taken over in the period and said absent once - one point, not one a piece -
// then again each period after, until a piece sees it again: a closing NORMAL, and it is let go (cell 4). A return
// seen after the period judged waits for the next one.
func TestAGroupAbsentInEveryPieceIsSaidOnceAPeriodUntilAPieceSeesItAgain(t *testing.T) {
	two := crossPieceHost(t, "192.0.2.2")
	judged, held := pieceZero(t, CrossPieceJudgeInput{Judged: 1060, Records: wholeRecords(2, 0),
		Candidates: map[string]int64{two: 1000}}, nil)
	if len(judged.Series) != 1 || held[two] != (execution.CrossPieceJudgedGroup{FirstAbsent: 1060, LastSeen: 1000}) {
		t.Fatalf("taken over: said %+v, held %+v; want one point and FirstAbsent 1060, LastSeen 1000", judged.Series, held)
	}
	judged, held = pieceZero(t, CrossPieceJudgeInput{Judged: 1120, Records: wholeRecords(2, 0),
		Returned: map[string]int64{two: 1180}}, held)
	if got := said(judged.Series)[two]; got[0] != AbsentValue || got[2] != 1060 {
		t.Fatalf("the period after, back only in the next: said %v; want it absent again", got)
	}
	judged, held = pieceZero(t, CrossPieceJudgeInput{Judged: 1180, Records: wholeRecords(2, 1),
		Returned: map[string]int64{two: 1180}}, held)
	if got := said(judged.Series)[two]; got != [3]int64{PresentValue, 0, 1120} || !judged.Series[0].Closing || len(held) != 0 {
		t.Fatalf("seen again: said %v (closing %t), held %+v; want a closing NORMAL and it let go", got,
			len(judged.Series) == 1 && judged.Series[0].Closing, held)
	}
}

// A taken-over group is counted on from the FirstAbsent piece 0 took it over with, after every piece forgot it, the
// same as an unsplit Plan counts the same absence (cell 8): the expectation is the unsplit Plan's, run over the same
// rounds, not this judge's.
func TestATakenOverAbsenceCountsAsTheUnsplitPlanCountsIt(t *testing.T) {
	one, two := crossPieceHost(t, "192.0.2.1"), crossPieceHost(t, "192.0.2.2")
	unsplit := make(map[int64][3]int64)
	groups := []execution.NoDataGroupMemory{{GroupKey: one, LastSeen: 1000}, {GroupKey: two, LastSeen: 1000}}
	for at := int64(1060); at <= 1300; at += 60 {
		snapshot := storedSnapshot(t, at-60, groups...)
		outcome, err := runSegmented(PlanSlotInput{
			NoData:   &contract.NoDataConfigV1{Continuous: 3, Level: 2, AggDimension: []string{HostIPDimension, HostCloudDimension}},
			Identity: planSlotIdentity(), Snapshot: snapshot, ScheduleRevision: "revision-1",
			ApplyVersion:   execution.ApplyVersion{StateApplyEpoch: 7, EvaluationTime: execution.EvaluationTime(at), SlotDigest: "slot"},
			EvaluationTime: at, PeriodSeconds: 60, Completeness: execution.CompletenessFull,
			Series:     []map[string]string{{HostIPDimension: "192.0.2.1", HostCloudDimension: "0"}},
			KnownHosts: knownHosts("192.0.2.1|0", "192.0.2.2|0"), HostsResolved: true,
		}, rand.New(rand.NewSource(at)))
		if err != nil {
			t.Fatal(err)
		}
		unsplit[at] = said(outcome.series)[two]
		if outcome.result.Mutation != nil {
			groups = storedAfter(t, snapshot, outcome.result.Mutation).Groups
		}
	}
	var held map[string]execution.CrossPieceJudgedGroup
	for at := int64(1060); at <= 1300; at += 60 {
		input := CrossPieceJudgeInput{Judged: at, Records: wholeRecords(2, 0)}
		if at == 1060 {
			// Listed in the first period; forgotten by its piece once the watermark passed it.
			input.Candidates = map[string]int64{two: 1000}
		}
		var judged CrossPieceJudgement
		judged, held = pieceZero(t, input, held)
		if got := said(judged.Series)[two]; got != unsplit[at] {
			t.Fatalf("period %d: piece 0 said %v of two, the unsplit Plan %v", at, got, unsplit[at])
		}
	}
}

// After a period judged not at all - a piece missing its record - a group absent through it is taken over in the next
// whole period, FirstAbsent that period: the first one judged whole (cells 11 and 13). One that came back during the
// period not judged is back in the next whole one (cell 15).
func TestAfterAPeriodNotJudgedTheNextWholeOneTakesOverAndReturns(t *testing.T) {
	two, three := crossPieceHost(t, "192.0.2.2"), crossPieceHost(t, "192.0.2.3")
	missing := wholeRecords(3)
	missing[2] = execution.CrossPieceRecordRead{Status: execution.CrossPieceRecordMissing}
	held := map[string]execution.CrossPieceJudgedGroup{three: {FirstAbsent: 940, LastSeen: 880}}
	for _, at := range []int64{1000, 1060, 1120} {
		judged, next := pieceZero(t, CrossPieceJudgeInput{Judged: at, Records: missing,
			Candidates: map[string]int64{two: 940}, Returned: map[string]int64{three: 1060}}, held)
		if judged.Complete || len(judged.Series) != 0 || !reflect.DeepEqual(next, held) {
			t.Fatalf("period %d, stuck: %+v; want nothing judged and nothing changed", at, judged)
		}
	}
	judged, next := pieceZero(t, CrossPieceJudgeInput{Judged: 1180, Records: wholeRecords(3, 0),
		Candidates: map[string]int64{two: 940}, Returned: map[string]int64{three: 1060}}, held)
	if next[two] != (execution.CrossPieceJudgedGroup{FirstAbsent: 1180, LastSeen: 940}) {
		t.Fatalf("the first whole period: two held as %+v, want FirstAbsent 1180, LastSeen 940", next[two])
	}
	if got := said(judged.Series)[three]; got[0] != PresentValue {
		t.Fatalf("three came back during the stuck periods: said %v, want it back", got)
	}
}

// Once after piece 0 took the split over or restarted, it reads every taken-over group by name: one some piece saw
// after it was taken over is back, though no returned hash says so (cell 16). Without that read the same group is said
// absent.
func TestPieceZerosRecheckBringsBackAGroupThatReturnedUnseen(t *testing.T) {
	two := crossPieceHost(t, "192.0.2.2")
	held := map[string]execution.CrossPieceJudgedGroup{two: {FirstAbsent: 1060, LastSeen: 1000}}
	seen := map[string]int64{two: 1120}
	judged, _ := pieceZero(t, CrossPieceJudgeInput{Judged: 1180, Records: wholeRecords(2, 0), SeenByName: seen}, held)
	if got := said(judged.Series)[two]; got[0] != AbsentValue {
		t.Fatalf("no recheck: said %v, want it absent", got)
	}
	judged, next := pieceZero(t, CrossPieceJudgeInput{Judged: 1180, Records: wholeRecords(2, 0), SeenByName: seen, Rechecked: true}, held)
	if got := said(judged.Series)[two]; got[0] != PresentValue || len(next) != 0 {
		t.Fatalf("rechecked: said %v, held %+v; want it back and let go", got, next)
	}
}

// A taken-over group absent past the tracking horizon is let go unsaid, as a history roster forgets (016 B9 section
// 6.2, item 4); and no more groups are taken over than the bound holds, the rest counted refused.
func TestPieceZeroLetsGoPastTheHorizonAndTakesOverNoMoreThanTheBound(t *testing.T) {
	one, two, three := crossPieceHost(t, "192.0.2.1"), crossPieceHost(t, "192.0.2.2"), crossPieceHost(t, "192.0.2.3")
	held := map[string]execution.CrossPieceJudgedGroup{one: {FirstAbsent: 1000, LastSeen: 940}}
	judged, next := pieceZero(t, CrossPieceJudgeInput{Judged: 1120, HorizonSeconds: 120, MaxGroups: 1, Records: wholeRecords(2, 0),
		Candidates: map[string]int64{two: 1000, three: 1000}}, held)
	if _, kept := next[one]; kept || said(judged.Series)[one] != [3]int64{} {
		t.Fatalf("past the horizon: held %+v, said %v; want one let go unsaid", next, said(judged.Series)[one])
	}
	if len(judged.Put) != 1 || judged.Refused != 1 {
		t.Fatalf("bound 1: took over %+v, refused %d; want one taken over and one refused", judged.Put, judged.Refused)
	}
}

// account is one piece's account of a period against a target roster: its version, its snapshot's time, its bits.
func account(version string, published int64, seen byte) execution.CrossPieceRosterRead {
	return execution.CrossPieceRosterRead{Status: execution.CrossPieceRecordFound,
		Roster: execution.CrossPieceRoster{Version: version, PublishedAtMillis: published, Seen: []byte{seen}}}
}

// The target groups no piece saw are those whose bit no piece set, read by piece 0's roster - or none are read, by
// name and at which piece (016 B9 section 6.2, item 5): an account not there is not a piece that saw none, nor is one
// this build cannot read; accounts of other versions on snapshots of different times are a passing skew, on one
// snapshot a defect; one version that is not piece 0's roster now is read by keys it was not written in; and bits of
// the right version but not the roster's length are a shape no account has - read as zeros, the targets past them
// would be absent everywhere.
func TestTheTargetGroupsNoPieceSawAreReadFromTheAccountsOrWhyNot(t *testing.T) {
	keys := []string{"a", "b", "c", "d"}
	for name, test := range map[string]struct {
		accounts []execution.CrossPieceRosterRead
		version  string
		unseen   []string
		stuck    string
		at       int
	}{
		"read":        {accounts: []execution.CrossPieceRosterRead{account("v1", 10, 0b0001), account("v1", 10, 0b0100)}, version: "v1", unseen: []string{"b", "d"}},
		"missing":     {accounts: []execution.CrossPieceRosterRead{account("v1", 10, 0b0001), {Status: execution.CrossPieceRecordMissing}}, version: "v1", stuck: CrossPieceStuckRosterMissing, at: 1},
		"unreadable":  {accounts: []execution.CrossPieceRosterRead{{Status: execution.CrossPieceRecordUnreadable}, account("v1", 10, 0)}, version: "v1", stuck: CrossPieceStuckRosterUnreadable},
		"skew":        {accounts: []execution.CrossPieceRosterRead{account("v1", 10, 0), account("v2", 20, 0)}, version: "v1", stuck: CrossPieceStuckRosterSnapshotSkew, at: 1},
		"mismatch":    {accounts: []execution.CrossPieceRosterRead{account("v1", 10, 0), account("v2", 10, 0)}, version: "v1", stuck: CrossPieceStuckRosterDigestMismatch, at: 1},
		"moved since": {accounts: []execution.CrossPieceRosterRead{account("v1", 10, 0), account("v1", 10, 0)}, version: "v2", stuck: CrossPieceStuckRosterSnapshotSkew},
		"short bits": {accounts: []execution.CrossPieceRosterRead{account("v1", 10, 0b0001), {Status: execution.CrossPieceRecordFound,
			Roster: execution.CrossPieceRoster{Version: "v1", PublishedAtMillis: 10, Seen: []byte{}}}}, version: "v1", stuck: CrossPieceStuckRosterUnreadable, at: 1},
	} {
		unseen, stuck, at := CrossPieceUnseen(CrossPieceRosterInput{Accounts: test.accounts, Version: test.version, Keys: keys})
		if !reflect.DeepEqual(unseen, test.unseen) || stuck != test.stuck || at != test.at {
			t.Errorf("%s: unseen %v, stuck %q at %d; want %v, %q at %d", name, unseen, stuck, at, test.unseen, test.stuck, test.at)
		}
	}
}

// Of a target roster, a group no piece saw is judged as any candidate - taken over, its LastSeen what the memories
// say, none for one never seen - and the whole item is no group of it, whatever the pieces saw (016 B9 section 6.2,
// item 5).
func TestATargetGroupNoPieceSawIsTakenOverAndTheWholeItemIsNoneOfIt(t *testing.T) {
	two := hostIDGroup(t, "102").Key()
	judged, held := pieceZero(t, CrossPieceJudgeInput{Judged: 1060, Records: wholeRecords(2), Targeted: true,
		Candidates: map[string]int64{two: 0}}, nil)
	if !judged.Complete || !reflect.DeepEqual(held, map[string]execution.CrossPieceJudgedGroup{two: {FirstAbsent: 1060}}) {
		t.Fatalf("held %+v, want only 102 taken over from 1060, never seen; the whole item none of it", held)
	}
}

// targetRound runs one whole round at at against a host target roster of members, seeing seen, over memory, as a piece
// when cross is set; it returns what it said and the memory it leaves.
func targetRound(t *testing.T, at int64, members []string, memory []execution.NoDataGroupMemory, cross *CrossPieceTracking,
	seen ...string,
) (segmentedOutcome, []execution.NoDataGroupMemory) {
	t.Helper()
	var series []map[string]string
	for _, id := range seen {
		series = append(series, map[string]string{"bk_host_id": id})
	}
	snapshot := storedSnapshot(t, at-60, memory...)
	outcome, err := runSegmented(PlanSlotInput{
		NoData: &contract.NoDataConfigV1{Continuous: 3, Level: 2, AggDimension: []string{"bk_host_id"}},
		Plan:   hostTargetPlan(), TargetResolution: &TargetResolution{State: TargetResolutionComplete, Members: members},
		Identity: planSlotIdentity(), Snapshot: snapshot, ScheduleRevision: "revision-1",
		ApplyVersion:   execution.ApplyVersion{StateApplyEpoch: 7, EvaluationTime: execution.EvaluationTime(at), SlotDigest: "slot"},
		EvaluationTime: at, PeriodSeconds: 60, Completeness: execution.CompletenessFull, Series: series, CrossPiece: cross,
	}, rand.New(rand.NewSource(at)))
	if err != nil {
		t.Fatal(err)
	}
	if outcome.result.Mutation != nil {
		memory = storedAfter(t, snapshot, outcome.result.Mutation).Groups
	}
	return outcome, memory
}

// A Plan of a target roster split in two judges its targets as the same Plan unsplit does, round by round, from the
// same data (016 B9 section 6.2, item 5): the expectation is the unsplit Plan's. A target no piece ever saw is absent
// from the first round and counted from it, with no last sight; one seen by one piece and then by none is absent from
// the first round no piece saw it; one coming back is closed in the round it came back. Piece 0 judges each period as
// the pieces wrote it, the lag left out; the unsplit Plan's NORMAL for a group never absent is not compared - a piece
// says nothing of a group present, by design.
func TestASplitTargetRosterJudgesItsTargetsAsTheUnsplitPlanDoes(t *testing.T) {
	members := []string{"101", "102", "103"}
	seenAt := map[int64][]string{1000: {"101", "103"}, 1060: {"101", "103"}, 1120: {"101"}, 1180: {"101"}, 1240: {"101", "103"}}
	pieceOf := map[string]int{"101": 0, "103": 1}
	periods := []int64{1000, 1060, 1120, 1180, 1240}

	compared := func(series []SyntheticSeries, absentBefore map[string]bool) map[string][3]int64 {
		out := map[string][3]int64{}
		for key, point := range said(series) {
			if point[0] == AbsentValue || absentBefore[key] {
				out[key] = point
			}
		}
		return out
	}
	unsplit := map[int64]map[string][3]int64{}
	absent := map[string]bool{}
	var memory []execution.NoDataGroupMemory
	for _, at := range periods {
		outcome, next := targetRound(t, at, members, memory, nil, seenAt[at]...)
		memory = next
		unsplit[at] = compared(outcome.series, absent)
		absent = map[string]bool{}
		for key, point := range unsplit[at] {
			absent[key] = point[0] == AbsentValue
		}
	}

	// The fixture's own check: the unsplit Plan says the never-seen target absent, the other absent when it went and
	// back when it came, or the comparison proves nothing of them.
	two, three := hostIDGroup(t, "102").Key(), hostIDGroup(t, "103").Key()
	if unsplit[1000][two][0] != AbsentValue || unsplit[1120][three][0] != AbsentValue || unsplit[1240][three] != [3]int64{PresentValue, 0, 1180} {
		t.Fatalf("fixture: the unsplit Plan said %v at 1000, %v at 1120 and %v at 1240", unsplit[1000], unsplit[1120], unsplit[1240])
	}
	var pieceMemory [2][]execution.NoDataGroupMemory
	candidates := [2]map[string]int64{{}, {}}
	returned := [2]map[string]int64{{}, {}}
	held := map[string]execution.CrossPieceJudgedGroup{}
	for _, at := range periods {
		var deltas [2]CrossPieceDelta
		for piece := range deltas {
			var seen []string
			for _, id := range seenAt[at] {
				if pieceOf[id] == piece {
					seen = append(seen, id)
				}
			}
			outcome, next := targetRound(t, at, members, pieceMemory[piece], &CrossPieceTracking{}, seen...)
			pieceMemory[piece] = next
			if len(outcome.series) != 0 || outcome.result.CrossPiece == nil || outcome.result.CrossPiece.Roster == nil {
				t.Fatalf("period %d, piece %d: said %v, delta %+v; want nothing said and a roster account", at, piece,
					outcome.series, outcome.result.CrossPiece)
			}
			deltas[piece] = *outcome.result.CrossPiece
			for group, lastSeen := range deltas[piece].Put {
				candidates[piece][group] = lastSeen
			}
			for _, group := range deltas[piece].Drop {
				delete(candidates[piece], group)
			}
			for group, back := range deltas[piece].Returned {
				returned[piece][group] = int64(back.At)
			}
		}
		accounts := []execution.CrossPieceRosterRead{
			{Status: execution.CrossPieceRecordFound, Roster: *deltas[0].Roster},
			{Status: execution.CrossPieceRecordFound, Roster: *deltas[1].Roster},
		}
		unseen, stuck, _ := CrossPieceUnseen(CrossPieceRosterInput{Accounts: accounts, Version: deltas[0].Roster.Version,
			Keys: deltas[0].RosterKeys})
		if stuck != "" {
			t.Fatalf("period %d: the accounts did not read: %s", at, stuck)
		}
		union, back, byName := map[string]int64{}, map[string]int64{}, map[string]int64{}
		for piece := range deltas {
			for group, lastSeen := range candidates[piece] {
				union[group] = max(union[group], lastSeen)
			}
			for group, when := range returned[piece] {
				back[group] = max(back[group], when)
			}
			for _, group := range pieceMemory[piece] {
				byName[group.GroupKey] = max(byName[group.GroupKey], group.LastSeen)
			}
		}
		for _, group := range unseen {
			if _, listed := union[group]; !listed {
				union[group] = 0
			}
		}
		records := wholeRecords(2)
		for piece := range deltas {
			records[piece].Record.SawAny = deltas[piece].SawAny
		}
		judged, next := pieceZero(t, CrossPieceJudgeInput{Judged: at, Records: records, Candidates: union, SeenByName: byName,
			Returned: back, Targeted: true}, held)
		held = next
		if got := said(judged.Series); !reflect.DeepEqual(got, unsplit[at]) {
			t.Fatalf("period %d: split in two said %v, unsplit %v", at, got, unsplit[at])
		}
	}
}

// Piece 0 takes a group over from where its absence began, not from the period it first judged it in (016 B9 section
// 6.1, item 3, point 6): the latest absence start any piece holds for it within the period - a later one is a piece's
// that never saw the group since it took its memory up, an earlier one an absence that ended - or the period where no
// piece holds one. One whose absence began past the tracking horizon is forgotten unsaid, as the unsplit Plan forgot
// it, not taken over and not refused.
func TestPieceZeroTakesAGroupOverFromWhereItsAbsenceBegan(t *testing.T) {
	two, three := crossPieceHost(t, "192.0.2.2"), crossPieceHost(t, "192.0.2.3")
	four, six := crossPieceHost(t, "192.0.2.4"), crossPieceHost(t, "192.0.2.6")
	judged, held := pieceZero(t, CrossPieceJudgeInput{Judged: 1180, HorizonSeconds: 360, Records: wholeRecords(2, 0),
		Candidates:   map[string]int64{two: 1000, three: 1000, four: 1000, six: 700},
		AbsentByName: map[string][]int64{two: {1060, 1240}, three: {940, 1060}, four: {1240}, six: {760}}}, nil)
	want := map[string]execution.CrossPieceJudgedGroup{
		two: {FirstAbsent: 1060, LastSeen: 1000}, three: {FirstAbsent: 1060, LastSeen: 1000}, four: {FirstAbsent: 1180, LastSeen: 1000},
	}
	if !reflect.DeepEqual(held, want) || judged.Refused != 0 {
		t.Fatalf("took over %+v, refused %d; want %+v and none refused", held, judged.Refused, want)
	}
	if got := said(judged.Series)[two]; got[1] != absentPeriods(GroupMemory{FirstAbsent: 1060}, 1180, 60) {
		t.Fatalf("said %v of two; want its periods counted from 1060", got)
	}
	if got := said(judged.Series)[six]; got != [3]int64{} {
		t.Fatalf("said %v of six, absent past the horizon; want nothing", got)
	}
}

// An absence across pieces a user closed by hand stops being said, as an unsplit Plan's memory stops it (decision-024,
// 016 B9 section 6.2): a taken-over group whose absence began at or before the close is held suppressed from the
// period, said nothing and counted closed; one taken over in the period whose absence the close covers is held
// suppressed from the start, counted closed and in no other column. An absence that began after the close - held, or
// taken over in the period - is said as any other: the close stops the absence it was recorded on and none after.
func TestPieceZeroStopsAnAbsenceAUserClosed(t *testing.T) {
	two, three, four := crossPieceHost(t, "192.0.2.2"), crossPieceHost(t, "192.0.2.3"), crossPieceHost(t, "192.0.2.4")
	five := crossPieceHost(t, "192.0.2.5")
	closes := &ManualCloses{Fingerprint: func(group Group) (string, error) { return group.Key(), nil },
		ClosedAt: map[string]int64{two: 1150, three: 1150, four: 1000, five: 1100}}
	held := map[string]execution.CrossPieceJudgedGroup{two: {FirstAbsent: 1060, LastSeen: 1000}, four: {FirstAbsent: 1060, LastSeen: 1000}}
	judged, next := pieceZero(t, CrossPieceJudgeInput{Judged: 1180, Records: wholeRecords(2, 0),
		Candidates:   map[string]int64{three: 1000, five: 1000},
		AbsentByName: map[string][]int64{three: {1120}, five: {1120}}, ManualCloses: closes}, held)
	want := map[string]execution.CrossPieceJudgedGroup{
		two:   {FirstAbsent: 1060, LastSeen: 1000, SuppressedAt: 1180},
		three: {FirstAbsent: 1120, LastSeen: 1000, SuppressedAt: 1180},
		four:  {FirstAbsent: 1060, LastSeen: 1000},
		five:  {FirstAbsent: 1120, LastSeen: 1000},
	}
	if !reflect.DeepEqual(next, want) || judged.ManualClosed != 2 || judged.Refused != 0 {
		t.Fatalf("held %+v, %d closed, %d refused; want %+v, two closed and none refused", next, judged.ManualClosed, judged.Refused, want)
	}
	got := said(judged.Series)
	if len(got) != 2 || got[four][0] != AbsentValue || got[five][0] != AbsentValue {
		t.Fatalf("said %v; want four and five, absent: their absences began after their closes", got)
	}
}

// A taken-over group piece 0 rechecks by name is back only by a sighting in the period: one after it never speaks for
// it, as piece 0 judges a period behind and a piece may have run past it (016 B9 section 6.2).
func TestARecheckedGroupIsBackOnlyByASightingInThePeriod(t *testing.T) {
	two := crossPieceHost(t, "192.0.2.2")
	held := map[string]execution.CrossPieceJudgedGroup{two: {FirstAbsent: 1060, LastSeen: 1000}}
	judged, next := pieceZero(t, CrossPieceJudgeInput{Judged: 1180, Records: wholeRecords(2, 0), Rechecked: true,
		SeenByName: map[string]int64{two: 1240}}, held)
	if got := said(judged.Series)[two]; got[0] != AbsentValue || next[two] != held[two] {
		t.Fatalf("seen only after the period: said %v, held %+v; want it absent still", got, next)
	}
	judged, next = pieceZero(t, CrossPieceJudgeInput{Judged: 1180, Records: wholeRecords(2, 0), Rechecked: true,
		SeenByName: map[string]int64{two: 1180}}, held)
	if got := said(judged.Series)[two]; got[0] != PresentValue || len(next) != 0 {
		t.Fatalf("seen in the period: said %v, held %+v; want it back and let go", got, next)
	}
}
