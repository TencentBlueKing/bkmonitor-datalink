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
	"slices"
	"sort"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// crossPieceHost is one host's group key, as the history roster names it.
func crossPieceHost(t *testing.T, ip string) string {
	t.Helper()
	group, projected := Project(map[string]string{HostIPDimension: ip, HostCloudDimension: "0"},
		[]string{HostIPDimension, HostCloudDimension})
	if !projected {
		t.Fatalf("host %s does not project", ip)
	}
	return group.Key()
}

// runPieceRound runs one round of a piece at evaluationTime, its memory groups and the hosts it saw, under
// confirmed; it fails the test unless the round says nothing - a piece judges no group - and returns its delta and
// the memory it would leave.
func runPieceRound(t *testing.T, evaluationTime int64, completeness execution.Completeness, horizon int64,
	tracking CrossPieceTracking, memory []execution.NoDataGroupMemory, seen ...string,
) (CrossPieceDelta, execution.NoDataMemorySnapshot) {
	t.Helper()
	snapshot := storedSnapshot(t, evaluationTime-60, memory...)
	var series []map[string]string
	for _, ip := range seen {
		series = append(series, map[string]string{HostIPDimension: ip, HostCloudDimension: "0"})
	}
	input := PlanSlotInput{
		NoData:   &contract.NoDataConfigV1{Continuous: 3, Level: 2, AggDimension: []string{HostIPDimension, HostCloudDimension}},
		Identity: planSlotIdentity(), Snapshot: snapshot, ScheduleRevision: "revision-1",
		ApplyVersion:   execution.ApplyVersion{StateApplyEpoch: 7, EvaluationTime: execution.EvaluationTime(evaluationTime), SlotDigest: "slot"},
		EvaluationTime: evaluationTime, PeriodSeconds: 60, Completeness: completeness, Series: series,
		KnownHosts: knownHosts("192.0.2.1|0", "192.0.2.2|0", "192.0.2.3|0"), HostsResolved: true,
		TrackingHorizonSeconds: horizon, CrossPiece: &tracking,
	}
	outcome, err := runSegmented(input, rand.New(rand.NewSource(evaluationTime)))
	if err != nil {
		t.Fatal(err)
	}
	if len(outcome.series) != 0 {
		t.Fatalf("round %d: a piece said %+v, want nothing said of a group spanning pieces", evaluationTime, outcome.series)
	}
	if outcome.result.CrossPiece == nil {
		t.Fatalf("round %d: no cross-piece delta", evaluationTime)
	}
	next := snapshot
	if outcome.result.Mutation != nil {
		next = storedAfter(t, snapshot, outcome.result.Mutation)
	}
	return *outcome.result.CrossPiece, next
}

func groupOf(snapshot execution.NoDataMemorySnapshot, key string) (execution.NoDataGroupMemory, bool) {
	for _, group := range snapshot.Groups {
		if group.GroupKey == key {
			return group, true
		}
	}
	return execution.NoDataGroupMemory{}, false
}

// A piece judges none of the groups spanning its pieces and remembers what it saw (016 B9 section 6.2, item 2): a
// group it remembers and did not see in a whole round is listed - its FirstAbsent the round, put among the candidates
// with the LastSeen it had - once, not again while it stays listed; seen again, it is dropped from the candidates,
// remembered as seen, and returned with the round it came back in; a group it never remembered is returned when it
// first comes. Nothing is said of any of them.
func TestAPieceListsWhatItDidNotSeeOnceAndReturnsWhatItSawAgain(t *testing.T) {
	one, two, three := crossPieceHost(t, "192.0.2.1"), crossPieceHost(t, "192.0.2.2"), crossPieceHost(t, "192.0.2.3")
	memory := []execution.NoDataGroupMemory{{GroupKey: one, LastSeen: 940}, {GroupKey: two, LastSeen: 940}}
	unknown := CrossPieceTracking{}

	delta, next := runPieceRound(t, 1000, execution.CompletenessFull, 0, unknown, memory, "192.0.2.1")
	want := CrossPieceDelta{Put: map[string]int64{two: 940}, Returned: map[string]execution.CrossPieceReturn{}, SawAny: true, Listed: 1}
	if !reflect.DeepEqual(delta, want) {
		t.Fatalf("the round two went absent in: %+v, want %+v", delta, want)
	}
	if got, _ := groupOf(next, two); got != (execution.NoDataGroupMemory{GroupKey: two, LastSeen: 940, FirstAbsent: 1000}) {
		t.Fatalf("two remembered as %+v, want last seen 940 and listed since 1000", got)
	}

	delta, next = runPieceRound(t, 1060, execution.CompletenessFull, 0, unknown, next.Groups, "192.0.2.1")
	want = CrossPieceDelta{Put: map[string]int64{}, Returned: map[string]execution.CrossPieceReturn{}, SawAny: true, Listed: 1}
	if !reflect.DeepEqual(delta, want) {
		t.Fatalf("the round after, two still absent: %+v, want it listed and not put again", delta)
	}

	delta, next = runPieceRound(t, 1120, execution.CompletenessFull, 0, unknown, next.Groups, "192.0.2.1", "192.0.2.2", "192.0.2.3")
	// Two back, with the last round it was seen in before - 940, its gap (940, 1120) - and three new, from nothing.
	want = CrossPieceDelta{Put: map[string]int64{}, Drop: []string{two},
		Returned: map[string]execution.CrossPieceReturn{two: {At: 1120, Since: 940}, three: {At: 1120}}, SawAny: true}
	if !reflect.DeepEqual(delta, want) {
		t.Fatalf("two back, three new: %+v, want %+v", delta, want)
	}
	if got, _ := groupOf(next, two); got != (execution.NoDataGroupMemory{GroupKey: two, LastSeen: 1120}) {
		t.Fatalf("two back remembered as %+v, want seen at 1120 and listed no more", got)
	}
}

// A piece forgets a group only once piece 0 has confirmed a whole period after the group was last seen here - J at
// least its LastSeen and one period - and never while J is unknown (016 B9 section 6.2, item 4): before that it stays
// remembered and listed, however long it is absent; forgotten, it leaves the candidates too.
func TestAPieceForgetsAGroupOnlyOncePieceZeroConfirmedThePeriodAfterItWasLastSeen(t *testing.T) {
	one, two := crossPieceHost(t, "192.0.2.1"), crossPieceHost(t, "192.0.2.2")
	memory := []execution.NoDataGroupMemory{{GroupKey: one, LastSeen: 1060}, {GroupKey: two, LastSeen: 940, FirstAbsent: 1000}}
	for name, test := range map[string]struct {
		tracking CrossPieceTracking
		forgets  bool
	}{
		"J unknown":                      {CrossPieceTracking{}, false},
		"J a period short of past it":    {CrossPieceTracking{Confirmed: 999, ConfirmedKnown: true}, false},
		"J a whole period past its last": {CrossPieceTracking{Confirmed: 1000, ConfirmedKnown: true}, true},
	} {
		delta, next := runPieceRound(t, 1120, execution.CompletenessFull, 0, test.tracking, memory, "192.0.2.1")
		_, kept := groupOf(next, two)
		if kept == test.forgets {
			t.Fatalf("%s: two kept %t, want it forgotten %t", name, kept, test.forgets)
		}
		wantDrop := []string(nil)
		if test.forgets {
			wantDrop = []string{two}
		}
		if !reflect.DeepEqual(delta.Drop, wantDrop) || len(delta.Put) != 0 {
			t.Fatalf("%s: delta %+v, want it dropped from the candidates %t and nothing put", name, delta, test.forgets)
		}
	}
}

// A round that did not read its period whole lists nothing it did not see - a group absent in it might have been cut
// - and the next whole round lists it with the LastSeen it had, so a PARTIAL loses no candidate (016 B9 section 6.2,
// item 2). What it did see it still remembers.
func TestAPartialRoundListsNoneAndTheNextWholeRoundDoes(t *testing.T) {
	one, two := crossPieceHost(t, "192.0.2.1"), crossPieceHost(t, "192.0.2.2")
	memory := []execution.NoDataGroupMemory{{GroupKey: one, LastSeen: 940}, {GroupKey: two, LastSeen: 940}}
	delta, next := runPieceRound(t, 1000, execution.CompletenessPartial, 0, CrossPieceTracking{}, memory, "192.0.2.1")
	if len(delta.Put) != 0 || delta.Listed != 0 {
		t.Fatalf("a partial round: %+v, want nothing listed", delta)
	}
	// A group remembered with no absence is seen as of the record's present-as-of.
	if got, _ := groupOf(next, one); got.FirstAbsent != 0 || next.PresentAsOf != 1000 {
		t.Fatalf("one seen in a partial round remembered as %+v as of %d, want seen as of 1000", got, next.PresentAsOf)
	}
	delta, _ = runPieceRound(t, 1060, execution.CompletenessFull, 0, CrossPieceTracking{}, next.Groups, "192.0.2.1")
	if !reflect.DeepEqual(delta.Put, map[string]int64{two: 940}) {
		t.Fatalf("the whole round after: put %v, want two with the 940 it was last seen at", delta.Put)
	}
}

// A listed group absent past the tracking horizon is suppressed, as an unsplit Plan's is, and leaves the candidates:
// it is no candidate any more (016 B9 section 6.2, item 4).
func TestAListedGroupAbsentPastTheHorizonLeavesTheCandidates(t *testing.T) {
	one, two := crossPieceHost(t, "192.0.2.1"), crossPieceHost(t, "192.0.2.2")
	memory := []execution.NoDataGroupMemory{{GroupKey: one, LastSeen: 1120}, {GroupKey: two, LastSeen: 940, FirstAbsent: 1000}}
	delta, next := runPieceRound(t, 1180, execution.CompletenessFull, 120, CrossPieceTracking{}, memory, "192.0.2.1")
	if !reflect.DeepEqual(delta.Drop, []string{two}) || delta.Listed != 0 {
		t.Fatalf("two absent past the horizon: %+v, want it dropped and none listed", delta)
	}
	if got, _ := groupOf(next, two); got.SuppressedAt != 1180 {
		t.Fatalf("two remembered as %+v, want suppressed at 1180", got)
	}
}

// targetPieceRound runs one whole round of a piece against a host target roster of members, at 1000, seeing seen.
func targetPieceRound(t *testing.T, members []string, publishedAt int64, seen ...string) CrossPieceDelta {
	t.Helper()
	var series []map[string]string
	for _, id := range seen {
		series = append(series, map[string]string{"bk_host_id": id})
	}
	outcome, err := runSegmented(PlanSlotInput{
		NoData: &contract.NoDataConfigV1{Continuous: 3, Level: 2, AggDimension: []string{"bk_host_id"}},
		Plan:   hostTargetPlan(), TargetResolution: &TargetResolution{State: TargetResolutionComplete, Members: members},
		Identity: planSlotIdentity(), Snapshot: storedSnapshot(t, 940), ScheduleRevision: "revision-1",
		ApplyVersion:   execution.ApplyVersion{StateApplyEpoch: 7, EvaluationTime: 1000, SlotDigest: "slot"},
		EvaluationTime: 1000, PeriodSeconds: 60, Completeness: execution.CompletenessFull, Series: series,
		CrossPiece: &CrossPieceTracking{RosterPublishedAt: publishedAt},
	}, rand.New(rand.NewSource(1000)))
	if err != nil {
		t.Fatal(err)
	}
	if outcome.result.CrossPiece == nil {
		t.Fatal("no cross-piece delta")
	}
	return *outcome.result.CrossPiece
}

// A piece reads a target roster as every piece does - each target is expected everywhere - so it says which it saw:
// one bit a roster group, in key order, beside the roster's version and when the host snapshot it was resolved on was
// published (016 B9 section 6.2, item 5). Two pieces of one roster carry one version and their own bits; a roster of
// other members another version; a history roster none of this.
func TestAPieceSaysWhichTargetsItSawAgainstTheRostersVersion(t *testing.T) {
	members := []string{"101", "102", "103"}
	keys := []string{hostIDGroup(t, "101").Key(), hostIDGroup(t, "102").Key(), hostIDGroup(t, "103").Key()}
	sort.Strings(keys)
	bit := func(ids ...string) []byte {
		seen := make([]byte, 1)
		for _, id := range ids {
			seen[0] |= 1 << slices.Index(keys, hostIDGroup(t, id).Key())
		}
		return seen
	}
	one := targetPieceRound(t, members, 1_700_000_000_000, "102")
	two := targetPieceRound(t, members, 1_700_000_000_000, "101", "103")
	if one.Roster == nil || two.Roster == nil {
		t.Fatalf("rosters %+v and %+v, want an account from each piece", one.Roster, two.Roster)
	}
	if one.Roster.Version == "" || one.Roster.Version != two.Roster.Version || one.Roster.PublishedAtMillis != 1_700_000_000_000 {
		t.Fatalf("versions %q and %q, published %d; want one version of one roster and the snapshot's time",
			one.Roster.Version, two.Roster.Version, one.Roster.PublishedAtMillis)
	}
	if !reflect.DeepEqual(one.Roster.Seen, bit("102")) || !reflect.DeepEqual(two.Roster.Seen, bit("101", "103")) {
		t.Fatalf("bits %08b and %08b, want %08b and %08b in key order", one.Roster.Seen, two.Roster.Seen, bit("102"), bit("101", "103"))
	}
	if other := targetPieceRound(t, []string{"101", "102"}, 1_700_000_000_000, "102"); other.Roster == nil || other.Roster.Version == one.Roster.Version {
		t.Fatalf("a roster of other members said %+v, want another version", other.Roster)
	}
	if history, _ := runPieceRound(t, 1000, execution.CompletenessFull, 0, CrossPieceTracking{}, nil, "192.0.2.1"); history.Roster != nil {
		t.Fatalf("a history roster said %+v, want no roster account", history.Roster)
	}
}

// A whole round of a piece whose state is of uncertain provenance puts again every group its memory lists and does
// not see, with its LastSeen, as if newly absent, keeping when it was first absent so its horizon runs on (016 B9
// section 6.2, item 6); not one seen, nor one suppressed past the horizon. A partial round puts nothing, and a round
// of certain provenance puts no group already listed.
func TestAPieceOfUncertainProvenancePutsAgainWhatItListsAndDoesNotSee(t *testing.T) {
	one, two, three := crossPieceHost(t, "192.0.2.1"), crossPieceHost(t, "192.0.2.2"), crossPieceHost(t, "192.0.2.3")
	memory := []execution.NoDataGroupMemory{{GroupKey: one, LastSeen: 940, FirstAbsent: 1000},
		{GroupKey: two, LastSeen: 940, FirstAbsent: 1000}, {GroupKey: three, LastSeen: 880, FirstAbsent: 940, SuppressedAt: 1060}}
	delta, next := runPieceRound(t, 1120, execution.CompletenessFull, 0, CrossPieceTracking{Relist: true}, memory, "192.0.2.2")
	if !reflect.DeepEqual(delta.Put, map[string]int64{one: 940}) || delta.Listed != 1 {
		t.Fatalf("uncertain provenance: put %v, listed %d; want one again with the 940 it was last seen at, and only it", delta.Put, delta.Listed)
	}
	if got, _ := groupOf(next, one); got.FirstAbsent != 1000 {
		t.Fatalf("one remembered as %+v, want first absent still at 1000", got)
	}
	if delta, _ = runPieceRound(t, 1120, execution.CompletenessFull, 0, CrossPieceTracking{}, memory, "192.0.2.2"); len(delta.Put) != 0 {
		t.Fatalf("certain provenance: put %v, want nothing put again", delta.Put)
	}
	if delta, _ = runPieceRound(t, 1120, execution.CompletenessPartial, 0, CrossPieceTracking{Relist: true}, memory, "192.0.2.2"); len(delta.Put) != 0 {
		t.Fatalf("a partial round of uncertain provenance: put %v, want nothing", delta.Put)
	}
}

// The round a piece's memory was taken up from its sources says every group it sees returned, a group its memory holds
// present among them (016 B9 6.1, item 3): piece 0 reads a group the sources listed and this piece sees as present by
// its returned time, not by name. Another round says returned only what came back or was never remembered here.
func TestAnInheritingRoundSaysEveryGroupItSeesReturned(t *testing.T) {
	one := crossPieceHost(t, "192.0.2.1")
	memory := []execution.NoDataGroupMemory{{GroupKey: one, LastSeen: 1000}}
	delta, _ := runPieceRound(t, 1060, execution.CompletenessFull, 0, CrossPieceTracking{Inherited: true}, memory, "192.0.2.1")
	if _, back := delta.Returned[one]; !back {
		t.Fatalf("an inheriting round: returned %v, want one, seen and remembered present", delta.Returned)
	}
	delta, _ = runPieceRound(t, 1060, execution.CompletenessFull, 0, CrossPieceTracking{}, memory, "192.0.2.1")
	if _, back := delta.Returned[one]; back {
		t.Fatalf("another round: returned %v, want one not said back, remembered present", delta.Returned)
	}
}
