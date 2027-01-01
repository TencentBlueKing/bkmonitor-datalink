// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2025 Tencent. All rights reserved.
// Licensed under the MIT License.

package access

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/admission"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/historystore"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/internal/redistest"
)

// storageProvider serves the points it has of each host, by source time, as
// a provider does, but refuses under class a window that ended before
// refusesBefore: a storage that serves a query's recent window and not the
// same query's history.
type storageProvider struct {
	points        map[string]map[int64]string
	refusesBefore int64
	class         string
}

func hostDigest(t *testing.T, host string) string {
	t.Helper()
	digest, err := contract.DeriveDimensionIdentityDigestV2("tenant", "2", []contract.DimensionFieldV2{{Name: "host", Value: json.RawMessage(`"` + host + `"`)}})
	if err != nil {
		t.Fatal(err)
	}
	return digest
}

func (provider *storageProvider) Execute(ctx context.Context, attempt execution.QueryAttempt, sink execution.ProviderSeriesSink) (execution.ProviderCompletion, error) {
	completion := execution.ProviderCompletion{Ref: "provider-result", PhysicalQuery: attempt.Spec.Digest,
		RouteFacts: execution.ProviderRouteFacts{ProviderRouteRef: attempt.Spec.PlanFacts.ProviderRouteRef}}
	window := attempt.Spec.LogicalWindow
	if window.End < provider.refusesBefore {
		completion.Completeness, completion.DataState = execution.CompletenessUnavailable, execution.DataStateUnknown
		completion.RouteFacts.Attempts = []execution.RouteAttemptFact{{AttemptNo: 1, Endpoint: "uq", Result: execution.RouteAttemptFailed,
			ReasonCode: contract.ReasonQueryUnavailable, Detail: "http_status=400", HTTPStatus: 400,
			Rejection: &execution.ProviderRejection{Class: provider.class}}}
		return completion, nil
	}
	completion.Completeness, completion.DataState = execution.CompletenessFull, execution.DataStateEmpty
	hosts := make([]string, 0, len(provider.points))
	for host := range provider.points {
		hosts = append(hosts, host)
	}
	slices.Sort(hosts)
	for _, host := range hosts {
		fields := []contract.DimensionFieldV2{{Name: "host", Value: json.RawMessage(`"` + host + `"`)}}
		digest, err := contract.DeriveDimensionIdentityDigestV2("tenant", "2", fields)
		if err != nil {
			return completion, err
		}
		var records []contract.CanonicalRecordV2
		for at := window.Start; at < window.End; at += 60 {
			value, has := provider.points[host][at]
			if !has {
				continue
			}
			id, err := contract.DeriveRecordIDV2(digest, at)
			if err != nil {
				return completion, err
			}
			records = append(records, contract.CanonicalRecordV2{RecordID: id, SourceTime: at, BusinessID: "2",
				DimensionIdentity: contract.DimensionIdentityV2{Fields: fields, Digest: digest},
				Values:            map[string]json.RawMessage{"value": json.RawMessage(value)},
				Dimensions:        map[string]json.RawMessage{"host": json.RawMessage(`"` + host + `"`)}, ReceivedTime: window.End})
		}
		if len(records) == 0 {
			continue
		}
		proof, err := contract.DeriveCanonicalDigestV2("test-delivery", records)
		if err != nil {
			return completion, err
		}
		batch := execution.ProviderSeriesBatch{PhysicalQuery: attempt.Spec.Digest, CompletionRef: completion.Ref, Dataset: execution.NewDataset(records),
			Delivery: execution.SeriesDelivery{PhysicalQuery: attempt.Spec.Digest, QueryRevision: attempt.Spec.PlanFacts.QueryRevision,
				Series: 1, Records: uint64(len(records)), Digest: proof}}
		if err := sink.ConsumeProviderSeries(ctx, batch); err != nil {
			return completion, err
		}
		if completion.Delivery, err = execution.AccumulateSeriesDelivery(completion.Delivery, batch.Delivery); err != nil {
			return completion, err
		}
		completion.DataState = execution.DataStateData
		completion.Stats.Series++
		completion.Stats.Records += uint64(len(records))
	}
	return completion, nil
}

// heldPoints is a history store that holds points for whichever query asks,
// and notes what it was asked: by a Slot's queries, which run side by side.
type heldPoints struct {
	t       *testing.T
	store   *historystore.Store
	points  map[int64]historystore.Point
	mu      sync.Mutex
	asked   []historystore.Refusal
	current []historystore.Window
}

func (held *heldPoints) Current(window historystore.Window) {
	held.mu.Lock()
	defer held.mu.Unlock()
	held.current = append(held.current, window)
}

// holding is a store of points in a Redis of the test's own.
func holding(t *testing.T, points map[int64]historystore.Point) *heldPoints {
	t.Helper()
	server := redistest.Start(t)
	if server == nil {
		t.Skip("no redis-server")
	}
	store, err := historystore.NewStore(server.Client(), "test")
	if err != nil {
		t.Fatal(err)
	}
	return &heldPoints{t: t, store: store, points: points}
}

func (held *heldPoints) Refused(ctx context.Context, refusal historystore.Refusal) *historystore.Held {
	held.mu.Lock()
	defer held.mu.Unlock()
	noted := refusal
	noted.Room = nil
	held.asked = append(held.asked, noted)
	if held.points == nil {
		return nil
	}
	if _, err := held.store.Write(ctx, refusal.Query, time.Hour, held.points); err != nil {
		held.t.Error(err)
	}
	points, kept, _, err := held.store.Read(ctx, refusal.Query, refusal.Times, refusal.Room)
	if err != nil || len(kept) != len(refusal.Times) {
		points.Release()
		return nil
	}
	return points
}

// ringOffsets is the points a ring comparison reads behind the primary's.
var ringOffsets = []int64{60, 120, 180}

// historyRun runs the frozen Slot with a ring comparison reading three points
// back, and is what each input of the Slot was handed: a line a point, its
// role, series, time and value, and the comparison's completion.
func historyRun(t *testing.T, provider *storageProvider, store HistoryStore) ([]string, execution.PhysicalQueryCompletion, []string) {
	t.Helper()
	contractRef, frozen := frozenExecution(t)
	withYesterdayDependency(t, &frozen)
	ring := &frozen.Requirements[1]
	ring.RelativeWindow = execution.RelativeQueryWindow{StartOffsetSeconds: -240, EndOffsetSeconds: -60, HalfOpen: true}
	ring.PointOffsetsSeconds = ringOffsets
	for _, offset := range ringOffsets {
		ring.NamedPoints = append(ring.NamedPoints, execution.NamedInputPoint{Name: fmt.Sprintf("history_%d", offset), OffsetSeconds: offset})
	}
	contractRef = bindFrozenDueDigest(t, contractRef, frozen)
	var failed sync.Mutex
	var failures []string
	source, err := NewSource(staticFrozenPlan{plan: frozen}, provider, &recordingQueryPermits{}, Config{MinReadyDelay: time.Second,
		History: store, ObserveQuery: func(_ time.Duration, failure string) {
			if failure != "" {
				failed.Lock()
				defer failed.Unlock()
				failures = append(failures, failure)
			}
		}})
	if err != nil {
		t.Fatal(err)
	}
	source.now = func() time.Time { return time.Unix(int64(contractRef.Slot.EvaluationTime)+2, 0) }
	source.wait = func(context.Context, time.Duration) error { return nil }
	consumer := &recordingConsumer{}
	ctx := execution.WithFollowingSlot(context.Background(), contractRef.Slot.EvaluationTime+60)
	completion, err := source.Execute(ctx, execution.QueryExecutionRequest{
		Contract: contractRef, Operation: execution.OperationNormal, AttemptNo: 1}, consumer)
	if err != nil {
		t.Fatal(err)
	}
	var handed []string
	for _, batch := range consumer.batches {
		for _, binding := range batch.Inputs {
			for index := range binding.View.Len() {
				record, _ := binding.View.Record(index)
				value, _ := record.Value("value")
				handed = append(handed, fmt.Sprintf("%s %s %d %s %s", binding.Role, record.DimensionIdentityDigest(), record.SourceTime(), value, record.RecordID()))
			}
		}
	}
	slices.Sort(handed)
	revision := frozen.QueryFacts[ring.LogicalQueryRef].QueryRevision
	for _, query := range completion.PhysicalQueries {
		if query.QueryRevision == revision {
			return handed, query, failures
		}
	}
	t.Fatal("the comparison's query has no completion")
	return nil, execution.PhysicalQueryCompletion{}, nil
}

const historySlot = int64(1_700_124_000)

// twoHosts is a primary point of two hosts and a history of one of them
// whole, and of the other with a point missing, a null and a zero.
func twoHosts() map[string]map[int64]string {
	primary := historySlot - 60
	return map[string]map[int64]string{
		"192.0.2.1": {primary: "50", primary - 60: "10", primary - 120: "10.25", primary - 180: "-3"},
		"192.0.2.2": {primary: "60", primary - 60: "null", primary - 120: "0"},
	}
}

func settledOf(t *testing.T, points map[string]map[int64]string) map[int64]historystore.Point {
	t.Helper()
	settled := make(map[int64]historystore.Point)
	for _, offset := range ringOffsets {
		at := historySlot - 60 - offset
		settled[at] = historystore.Point{}
		for host, of := range points {
			text, has := of[at]
			if !has {
				continue
			}
			value := historystore.Value{Null: text == "null"}
			if !value.Null {
				if err := json.Unmarshal([]byte(text), &value.Number); err != nil {
					t.Fatal(err)
				}
			}
			settled[at][execution.SeriesIdentityDigest(hostDigest(t, host))] = value
		}
	}
	return settled
}

// A history read refused for its samples is answered from the settled points,
// and what the Slot is handed is what the read would have handed it, to the
// record: series, times, values, a null and a zero and a point not there.
// The refusal is still counted, and the completion says what answered it.
func TestARefusedHistoryIsHandedOnFromItsSettledPointsAsTheReadWouldHaveBeen(t *testing.T) {
	points := twoHosts()
	readable, whole, _ := historyRun(t, &storageProvider{points: points}, nil)
	store := holding(t, settledOf(t, points))
	stored, completion, failures := historyRun(t, &storageProvider{points: points, refusesBefore: historySlot, class: execution.RejectionClassVMSampleLimit}, store)
	if len(readable) != 7 || !reflect.DeepEqual(stored, readable) {
		t.Fatalf("handed from the store:\n%v\nwant what the read hands:\n%v", stored, readable)
	}
	if completion.Completeness != whole.Completeness || completion.DataState != whole.DataState ||
		completion.Delivery.Series != whole.Delivery.Series || completion.Delivery.Records != whole.Delivery.Records {
		t.Fatalf("completion = %s %s %+v, want %s %s %+v", completion.Completeness, completion.DataState, completion.Delivery,
			whole.Completeness, whole.DataState, whole.Delivery)
	}
	if fact := completion.RouteFacts.HistoryStore; fact == nil || fact.Points != len(ringOffsets) || whole.RouteFacts.HistoryStore != nil {
		t.Fatalf("history store fact = %+v, and %+v on a read; want %d points, and none", fact, whole.RouteFacts.HistoryStore, len(ringOffsets))
	}
	if !reflect.DeepEqual(failures, []string{QueryFailureSampleLimit}) {
		t.Fatalf("query failures = %v, want the refusal counted once", failures)
	}
	want := historystore.Refusal{Query: historystore.Query{QueryGroup: unphasedQueryGroup, Revision: completion.QueryRevision},
		Times: []int64{historySlot - 240, historySlot - 180, historySlot - 120}, Furthest: 240 * time.Second, Recent: true, Step: time.Minute, Interval: time.Minute}
	if len(store.asked) != 1 || !reflect.DeepEqual(store.asked[0], want) {
		t.Fatalf("the store was asked %+v, want %+v once", store.asked, want)
	}
}

// A point the store does not hold leaves the whole read refused: a history
// with a hole is not a series that was not there.
func TestARefusedHistoryWithASettledPointMissingStaysRefused(t *testing.T) {
	points := twoHosts()
	settled := settledOf(t, points)
	delete(settled, historySlot-180)
	for name, store := range map[string]HistoryStore{"one point missing": holding(t, settled), "nothing held": &heldPoints{}, "no store": nil} {
		handed, completion, _ := historyRun(t, &storageProvider{points: points, refusesBefore: historySlot, class: execution.RejectionClassVMSampleLimit}, store)
		if completion.Completeness != execution.CompletenessUnavailable || completion.RouteFacts.HistoryStore != nil || len(handed) != 2 {
			t.Errorf("%s: the comparison is %s, %+v, and %v was handed on; want it unavailable and the two primary points",
				name, completion.Completeness, completion.RouteFacts.HistoryStore, handed)
		}
	}
}

// The store is asked for nothing else: not a history that can be read, whose
// own values are judged whatever is settled, nor one refused for another
// reason, nor a primary's own window.
func TestTheStoreIsAskedOnlyForARefusedHistory(t *testing.T) {
	points := twoHosts()
	wrong := settledOf(t, map[string]map[int64]string{"192.0.2.9": twoHosts()["192.0.2.1"]})
	for name, test := range map[string]struct {
		provider *storageProvider
		history  execution.Completeness
	}{
		"readable":        {&storageProvider{points: points}, execution.CompletenessFull},
		"another refusal": {&storageProvider{points: points, refusesBefore: historySlot, class: execution.RejectionClassInvalidQuery}, execution.CompletenessUnavailable},
	} {
		store := holding(t, wrong)
		if _, completion, _ := historyRun(t, test.provider, store); completion.Completeness != test.history || len(store.asked) != 0 {
			t.Errorf("%s: the comparison is %s and the store was asked %+v; want %s and nothing", name, completion.Completeness, store.asked, test.history)
		}
		// Whatever became of its history, the Slot's own window was read, and
		// that alone is heard as it.
		if len(store.current) != 1 || store.current[0].Spec.LogicalWindow.End != historySlot || store.current[0].Interval != time.Minute {
			t.Errorf("%s: heard %+v as the Slot's own windows, want the one", name, store.current)
		}
	}
	// Refused past the Slot's own end, the primary is refused with its history.
	store := holding(t, wrong)
	historyRun(t, &storageProvider{points: points, refusesBefore: historySlot + 1, class: execution.RejectionClassVMSampleLimit}, store)
	if len(store.current) != 0 {
		t.Errorf("a primary refused was heard as a window read: %+v", store.current)
	}
	if len(store.asked) != 1 || store.asked[0].Times[0] != historySlot-240 {
		t.Errorf("with the primary refused too, the store was asked %+v; want the history alone", store.asked)
	}
}

// A slice's refused history is told as a slice's, and its own window is not
// heard as the query's; a whole read's is neither.
func TestARefusedHistoryOfASliceIsToldAsASlices(t *testing.T) {
	for name, slice := range map[string]execution.InputSlice{"sliced": hostEndingInA, "whole": {}} {
		contractRef, frozen := orGroupsExecution(t, nil)
		yesterday := &frozen.Requirements[1]
		yesterday.PointOffsetsSeconds = []int64{86400}
		yesterday.NamedPoints = []execution.NamedInputPoint{{Name: "history_86400", OffsetSeconds: 86400}}
		contractRef = bindFrozenDueDigest(t, contractRef, frozen)
		store := &heldPoints{}
		source, err := NewSource(staticFrozenPlan{plan: frozen}, &storageProvider{refusesBefore: int64(contractRef.Slot.EvaluationTime), class: execution.RejectionClassVMSampleLimit}, &recordingQueryPermits{},
			Config{MinReadyDelay: time.Second, History: store})
		if err != nil {
			t.Fatal(err)
		}
		source.now = func() time.Time { return time.Unix(int64(contractRef.Slot.EvaluationTime)+2, 0) }
		source.wait = func(context.Context, time.Duration) error { return nil }
		ctx := execution.WithFollowingSlot(context.Background(), contractRef.Slot.EvaluationTime+60)
		if _, err := source.Execute(ctx, execution.QueryExecutionRequest{
			Contract: contractRef, Operation: execution.OperationNormal, AttemptNo: 1, Slice: slice}, &recordingConsumer{}); err != nil {
			t.Fatal(err)
		}
		sliced := !slice.IsZero()
		if len(store.asked) != 1 || store.asked[0].Sliced != sliced || (len(store.current) == 0) != sliced {
			t.Errorf("%s: the store was asked %+v and heard %d windows; want one question, sliced %v, and the window heard only when whole",
				name, store.asked, len(store.current), sliced)
		}
	}
}

// refusedHistory is missedProvider with one query's reads refused for their
// samples.
type refusedHistory struct {
	missedProvider
	revision execution.QueryRevision
}

func (provider *refusedHistory) Execute(ctx context.Context, attempt execution.QueryAttempt, sink execution.ProviderSeriesSink) (execution.ProviderCompletion, error) {
	if attempt.Spec.PlanFacts.QueryRevision != provider.revision {
		return provider.missedProvider.Execute(ctx, attempt, sink)
	}
	provider.mu.Lock()
	provider.asked = append(provider.asked, attempt)
	provider.mu.Unlock()
	return execution.ProviderCompletion{Ref: "provider-result", PhysicalQuery: attempt.Spec.Digest,
		Completeness: execution.CompletenessUnavailable, DataState: execution.DataStateUnknown,
		RouteFacts: execution.ProviderRouteFacts{ProviderRouteRef: attempt.Spec.PlanFacts.ProviderRouteRef,
			Attempts: []execution.RouteAttemptFact{{AttemptNo: 1, Endpoint: "uq", Result: execution.RouteAttemptFailed, HTTPStatus: 400,
				ReasonCode: contract.ReasonQueryUnavailable, Rejection: &execution.ProviderRejection{Class: execution.RejectionClassVMSampleLimit}}}}}, nil
}

// fromStore is whether the missed round's supplement has its history from the
// settled points, and false for one it has none of.
func fromStore(t *testing.T, source *Source, contract execution.FrozenExecutionContractRef, round execution.MissedRoundRead, history execution.QueryRevision) bool {
	t.Helper()
	completion, err := source.Execute(execution.WithKeptRead(context.Background(), round.Read), execution.QueryExecutionRequest{
		Contract: contract, Operation: execution.OperationSupplement, AttemptNo: 1}, &recordingConsumer{})
	if err != nil {
		t.Fatalf("the supplement of Slot %d: %v", contract.Slot.EvaluationTime, err)
	}
	for _, query := range completion.PhysicalQueries {
		if query.QueryRevision != history {
			continue
		}
		answered := query.RouteFacts.HistoryStore != nil
		if want := map[bool]execution.Completeness{true: execution.CompletenessFull, false: execution.CompletenessUnavailable}[answered]; query.Completeness != want {
			t.Errorf("Slot %d has its history %s, answered from the store %t", contract.Slot.EvaluationTime, query.Completeness, answered)
		}
		return answered
	}
	t.Fatalf("the supplement of Slot %d is not told of its history", contract.Slot.EvaluationTime)
	return false
}

// Three missed rounds whose comparison with yesterday the storage refuses,
// asked for in one query: each round whose own point was settled is judged
// with it, as it would have been in its own time, and the one whose was not
// goes without. The points take only the room the rounds' own answers left,
// the newest round's first: short of it a round goes without, and none is
// given up. All of it is given back.
func TestAMissedRoundsRefusedHistoryIsAnsweredFromItsSettledPoint(t *testing.T) {
	contractRef, frozen := frozenExecution(t)
	withYesterdayDependency(t, &frozen)
	dependency := &frozen.Requirements[1]
	dependency.PointOffsetsSeconds = []int64{86400}
	dependency.NamedPoints = []execution.NamedInputPoint{{Name: "history_86400", OffsetSeconds: 86400}}
	contractRef = bindFrozenDueDigest(t, contractRef, frozen)
	base := contractRef.Slot.EvaluationTime
	contractAt := func(round int) execution.FrozenExecutionContractRef {
		ref := contractRef
		ref.Slot.EvaluationTime = base + execution.EvaluationTime(round*60)
		plan, _ := roundlyFrozenPlan{plan: frozen, base: base}.ResolveFrozenPlan(context.Background(), ref)
		return bindFrozenDueDigest(t, ref, plan)
	}
	yesterday := frozen.QueryFacts[dependency.LogicalQueryRef].QueryRevision
	pointOf := func(round int) int64 { return int64(base) + int64(round)*60 - 60 - 86400 }
	host := hostDigest(t, "192.0.2.1")
	now := time.Unix(int64(base)+3*60+20, 0)
	run := func(t *testing.T, room *testMissedRoom, points map[int64]historystore.Point, slice execution.InputSlice) (*Source, *heldPoints, execution.MissedRead) {
		store := holding(t, points)
		source, err := NewSource(roundlyFrozenPlan{plan: frozen, base: base}, &refusedHistory{revision: yesterday}, &recordingQueryPermits{},
			Config{MinReadyDelay: time.Second, History: store, MissedReadPermit: func(context.Context, time.Time) (func(), error) { return func() {}, nil }})
		if err != nil {
			t.Fatal(err)
		}
		source.now = func() time.Time { return now }
		return source, store, source.ReadMissedRounds(context.Background(), execution.MissedReadRequest{Contract: contractAt(3), AttemptNo: 1,
			Slice:  slice,
			Rounds: []execution.FrozenExecutionContractRef{contractAt(0), contractAt(1), contractAt(2)}, AnsweredMillis: 10, AnsweredSeries: 1,
			Until: now.Add(time.Minute), RoundTime: 2 * time.Second, Room: room})
	}
	settled := map[int64]historystore.Point{
		pointOf(0): {execution.SeriesIdentityDigest(host): {Number: 10}},
		pointOf(2): {execution.SeriesIdentityDigest(host): {Null: true}},
	}
	room := &testMissedRoom{left: 1 << 40}
	source, store, got := run(t, room, settled, execution.InputSlice{})
	if len(store.asked) != 3 {
		t.Fatalf("the store was asked %+v, want each round's own point", store.asked)
	}
	for index, want := range []string{"10", "", "null"} {
		round := got.Rounds[index]
		if round.Outcome != "" {
			t.Fatalf("round %d is %q, want it read", index, round.Outcome)
		}
		consumer := &recordingConsumer{}
		completion, err := source.Execute(execution.WithKeptRead(context.Background(), round.Read), execution.QueryExecutionRequest{
			Contract: contractAt(index), Operation: execution.OperationSupplement, AttemptNo: 1}, consumer)
		if err != nil {
			t.Fatalf("round %d: its supplement: %v", index, err)
		}
		var delivered []execution.SeriesDelivery
		var values []string
		for _, batch := range consumer.batches {
			delivered = append(delivered, batch.Delivery)
			if batch.QueryRevision == yesterday {
				for _, record := range batch.Dataset.Records() {
					values = append(values, fmt.Sprintf("%d %s", record.SourceTime, record.Values["value"]))
				}
			}
		}
		if err := completion.Validate(consumer.header, delivered); err != nil {
			t.Fatalf("round %d: %v", index, err)
		}
		var wanted []string
		if want != "" {
			wanted = []string{fmt.Sprintf("%d %s", pointOf(index), want)}
		}
		if !reflect.DeepEqual(values, wanted) {
			t.Fatalf("round %d is compared with %v, want %v", index, values, wanted)
		}
		for _, query := range completion.PhysicalQueries {
			if answered := query.RouteFacts.HistoryStore != nil; query.QueryRevision == yesterday && answered != (want != "") {
				t.Fatalf("round %d: its comparison says it was answered from the store %t, want %t", index, answered, want != "")
			}
		}
		round.Release()
	}
	if room.left != 1<<40 {
		t.Fatalf("%d bytes of the room not given back", 1<<40-room.left)
	}

	// Every round's own point: in a room a byte short of them all, and in one
	// that holds the rounds and none of their points.
	settled[pointOf(1)] = historystore.Point{execution.SeriesIdentityDigest(host): {Number: 11}}
	takenBy := func(points map[int64]historystore.Point) (taken uint64) {
		_, _, got := run(t, room, points, execution.InputSlice{})
		taken = 1<<40 - room.left
		for _, round := range got.Rounds {
			round.Release()
		}
		return taken
	}
	whole, bare := takenBy(settled), takenBy(nil)
	for _, test := range []struct {
		left    uint64
		without []bool
	}{{whole, []bool{false, false, false}}, {whole - 1, []bool{true, false, false}}, {bare, []bool{true, true, true}}} {
		small := &testMissedRoom{left: test.left}
		source, _, got := run(t, small, settled, execution.InputSlice{})
		for index, round := range got.Rounds {
			if round.Outcome != "" {
				t.Errorf("in a room of %d bytes of %d, round %d is %q, want it read", test.left, whole, index, round.Outcome)
				continue
			}
			if without := !fromStore(t, source, contractAt(index), round, yesterday); without != test.without[index] {
				t.Errorf("in a room of %d bytes of %d, round %d is without its history %t, want %t", test.left, whole, index, without, test.without[index])
			}
			round.Release()
		}
		if small.left != test.left {
			t.Errorf("%d bytes of a room of %d not given back", test.left-small.left, test.left)
		}
	}
	// Refused to the round asking too, whether its own point was settled or
	// not: the storage is not asked for the missed rounds', and each has its
	// own point all the same.
	delete(settled, pointOf(1))
	for name, own := range map[string]historystore.Point{"its own answered from the store": {execution.SeriesIdentityDigest(host): {Number: 12}}, "its own not": nil} {
		points := maps.Clone(settled)
		if own != nil {
			points[pointOf(3)] = own
		}
		provider := &refusedHistory{revision: yesterday}
		source, err := NewSource(roundlyFrozenPlan{plan: frozen, base: base}, provider, &recordingQueryPermits{},
			Config{MinReadyDelay: time.Second, History: holding(t, points), MissedReadPermit: func(context.Context, time.Time) (func(), error) { return func() {}, nil }})
		if err != nil {
			t.Fatal(err)
		}
		source.now = func() time.Time { return now }
		asking, err := source.Execute(context.Background(), execution.QueryExecutionRequest{Contract: contractAt(3), Operation: execution.OperationNormal, AttemptNo: 1}, &recordingConsumer{})
		if err != nil {
			t.Fatal(err)
		}
		request := execution.MissedReadRequest{Contract: contractAt(3), AttemptNo: 1, AnsweredMillis: 10, AnsweredSeries: 1,
			Rounds: []execution.FrozenExecutionContractRef{contractAt(0), contractAt(1), contractAt(2)},
			Until:  now.Add(time.Minute), RoundTime: 2 * time.Second, Room: room}
		for _, query := range asking.PhysicalQueries {
			if query.QueryRevision == yesterday {
				if answered := query.RouteFacts.HistoryStore != nil; answered != (own != nil) {
					t.Fatalf("%s: the round's own history is answered from the store %t: the case tests nothing", name, answered)
				}
				request.Unanswered = append(request.Unanswered, query)
			}
		}
		provider.asked = nil
		got := source.ReadMissedRounds(context.Background(), request)
		for _, attempt := range provider.asked {
			if attempt.Spec.PlanFacts.QueryRevision == yesterday {
				t.Errorf("%s: the storage was asked for the missed rounds' again", name)
			}
		}
		if got.Queries != 1 || got.LeftOut != execution.MissedInputOwnUnanswered {
			t.Errorf("%s: %d queries, left out for %q", name, got.Queries, got.LeftOut)
		}
		for index, want := range []bool{true, false, true} {
			if round := got.Rounds[index]; round.Outcome != "" || fromStore(t, source, contractAt(index), round, yesterday) != want {
				t.Errorf("%s: round %d is %q, want it read, with its settled point %t", name, index, round.Outcome, want)
			}
		}
	}
	settled[pointOf(1)] = historystore.Point{execution.SeriesIdentityDigest(host): {Number: 11}}
	// A slice's is asked as a slice's: the store does not answer those.
	_, store, _ = run(t, room, settled, hostEndingInA)
	if len(store.asked) != 3 || !store.asked[0].Sliced || !store.asked[1].Sliced || !store.asked[2].Sliced {
		t.Fatalf("the store was asked %+v for a slice's missed rounds, want each said to be a slice's", store.asked)
	}
}

// settledRoomConsumer has room for bytes of a settled history, and notes what
// it was asked for and what it holds.
type settledRoomConsumer struct {
	admissionConsumer
	bytes, held uint64
	refusals    int
}

var _ execution.SettledSeriesConsumer = (*settledRoomConsumer)(nil)

func (consumer *settledRoomConsumer) ConsumeSeries(ctx context.Context, batch execution.SeriesExecutionBatch) error {
	consumer.held -= min(consumer.held, consumer.SettledBytes(batch))
	return consumer.admissionConsumer.ConsumeSeries(ctx, batch)
}

func (*settledRoomConsumer) SettledBytes(execution.SeriesExecutionBatch) uint64 { return 1000 }

func (consumer *settledRoomConsumer) TakeSettled(bytes uint64) bool {
	if consumer.held+bytes > consumer.bytes {
		consumer.refusals++
		return false
	}
	consumer.held += bytes
	return true
}

func (consumer *settledRoomConsumer) GiveSettled(bytes uint64) {
	consumer.held -= min(consumer.held, bytes)
}

// handTwo hands two settled series, of a query whose Plan's target is a node
// no series of a host can be told to be of, to a consumer with room for bytes.
func handTwo(t *testing.T, ctx context.Context, bytes uint64) (*settledRoomConsumer, execution.ProviderCompletion, map[string]int, *seriesAdapter) {
	t.Helper()
	_, frozen := frozenExecution(t)
	requirement := frozen.Requirements[0]
	requirement.Role = execution.InputRoleAlgorithmDependency
	target := &admission.TargetScope{Groups: []admission.TargetScopeGroup{{Conditions: []admission.TargetScopeCondition{{
		Field: admission.TargetScopeTopoNode, Method: admission.TargetScopeInclude, Keys: map[string]struct{}{"module|7": {}}}}}}}
	plan := requirement.Consumers[0].Consumer.Plan
	consumer := &settledRoomConsumer{bytes: bytes}
	adapter := &seriesAdapter{consumer: consumer, query: plannedQueryForTest(requirement), attemptNo: 1, admission: scopedChain(),
		scopes: planScopes{plan: {StrategyID: plan.StrategyID, TargetScope: target}}}
	server := redistest.Start(t)
	if server == nil {
		t.Skip("no redis-server")
	}
	store, err := historystore.NewStore(server.Client(), "test")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(historySlot, 0)
	keeper, err := historystore.NewKeeper(historystore.Options{Store: store, Now: func() time.Time { return now },
		Read: func(context.Context, execution.PhysicalQuerySpec, execution.ProviderSeriesSink) (execution.ProviderCompletion, error) {
			return execution.ProviderCompletion{}, errors.New("nothing is settled here")
		},
		Permit:    func() (func(), <-chan struct{}, string) { return nil, nil, "none" },
		ArrivedBy: func(execution.QueryGroupIdentity) (historystore.Arrival, bool) { return historystore.Arrival{}, false },
		Room:      func(context.Context, uint64) (bool, error) { return false, nil }})
	if err != nil {
		t.Fatal(err)
	}
	query, at := historystore.Query{QueryGroup: "group", Revision: "revision"}, historySlot-120
	point := historystore.Point{}
	for _, host := range []string{"192.0.2.1", "192.0.2.2"} {
		point[execution.SeriesIdentityDigest(hostDigest(t, host))] = historystore.Value{Number: 1}
	}
	if _, err := store.Write(context.Background(), query, time.Hour, map[int64]historystore.Point{at: point}); err != nil {
		t.Fatal(err)
	}
	held := keeper.Refused(context.Background(), historystore.Refusal{Query: query, Times: []int64{at}, Furthest: time.Hour})
	if held == nil {
		t.Fatal("the settled point is not held")
	}
	source := &Source{now: func() time.Time { return now }}
	refused := execution.ProviderCompletion{Ref: "result", Completeness: execution.CompletenessUnavailable, DataState: execution.DataStateUnknown}
	answered, err := source.handSettled(ctx, adapter.query, held, refused, adapter)
	if err != nil {
		t.Fatal(err)
	}
	_, points := keeper.Stats()
	became := map[string]int{}
	for outcome, count := range points {
		if count != 0 {
			became[outcome] = int(count)
		}
	}
	return consumer, answered, became, adapter
}

// A settled history is handed on whole or not at all: with room for all its
// series each goes to every Plan, whose own look up in it only the series its
// target let in, for a stored series has no dimensions a target could be
// asked by; with room for all but one, or out of time, none does and the
// read is as refused as it was. Its points are counted as what became of
// them, and nothing stays held.
func TestASettledHistoryIsHandedOnWholeOrNotAtAll(t *testing.T) {
	over, cancel := context.WithCancel(context.Background())
	cancel()
	for name, test := range map[string]struct {
		ctx    context.Context
		bytes  uint64
		handed int
		became map[string]int
	}{
		"room for both": {context.Background(), 2000, 2, map[string]int{historystore.PointServed: 1}},
		"room for one":  {context.Background(), 1999, 0, map[string]int{historystore.PointNoRoom: 1}},
		"out of time":   {over, 2000, 0, map[string]int{historystore.PointUnused: 1}},
	} {
		consumer, answered, became, adapter := handTwo(t, test.ctx, test.bytes)
		if len(consumer.batches) != test.handed || !reflect.DeepEqual(became, test.became) || consumer.held != 0 {
			t.Errorf("%s: %d series handed on, points %v, %d bytes still held; want %d, %v and none", name, len(consumer.batches), became, consumer.held, test.handed, test.became)
		}
		whole := answered.Completeness == execution.CompletenessFull && answered.DataState == execution.DataStateData && answered.Stats.Series == 2 &&
			answered.RouteFacts.HistoryStore != nil
		asItWas := answered.Completeness == execution.CompletenessUnavailable && answered.DataState == execution.DataStateUnknown && answered.Stats.Series == 0 &&
			answered.RouteFacts.HistoryStore == nil
		if whole != (test.handed != 0) || asItWas == whole {
			t.Errorf("%s: the read is answered %+v", name, answered)
		}
		// The same series from a read is asked by its target, and turned away.
		series, err := storedBatch(adapter.query.Spec, "result", execution.SeriesIdentityDigest(hostDigest(t, "192.0.2.1")),
			[]historystore.SeriesPoint{{At: historySlot - 60, Value: historystore.Value{Number: 1}}}, historySlot)
		if err != nil {
			t.Fatal(err)
		}
		if err := adapter.ConsumeProviderSeries(context.Background(), series); err != nil || len(consumer.batches) != test.handed {
			t.Errorf("%s: a series from a read past the target was handed on: %d, %v", name, len(consumer.batches), err)
		}
	}
}

// lastRead is a storageProvider whose query of the Slot's own window comes
// back last.
type lastRead struct{ storageProvider }

func (provider *lastRead) Execute(ctx context.Context, attempt execution.QueryAttempt, sink execution.ProviderSeriesSink) (execution.ProviderCompletion, error) {
	if attempt.Spec.LogicalWindow.End >= provider.refusesBefore {
		time.Sleep(100 * time.Millisecond) // fixed-wait: the round's own series are to come after its refused history, for as long as a wrong order needs to show
	}
	return provider.storageProvider.Execute(ctx, attempt, sink)
}

// noSettledRoom has no room for a settled history, and notes how many series
// it had when it was asked for some.
type noSettledRoom struct {
	recordingConsumer
	series atomic.Int64
	asked  []int
}

func (consumer *noSettledRoom) ConsumeSeries(ctx context.Context, batch execution.SeriesExecutionBatch) error {
	defer consumer.series.Add(1)
	return consumer.recordingConsumer.ConsumeSeries(ctx, batch)
}

func (*noSettledRoom) SettledBytes(execution.SeriesExecutionBatch) uint64 { return 1 }

func (consumer *noSettledRoom) TakeSettled(uint64) bool {
	consumer.asked = append(consumer.asked, int(consumer.series.Load()))
	return false
}

func (*noSettledRoom) GiveSettled(uint64) {}

// A round whose settled history there is no room for is judged as it was
// before there was a store: its own series handed on, its comparison refused,
// and no failure. The room is asked for once the round's own reads are in,
// and none is asked for of a round out of time.
func TestARoundWithoutRoomForItsSettledHistoryIsReadWithoutIt(t *testing.T) {
	points := twoHosts()
	for name, test := range map[string]struct {
		late  time.Duration
		asked bool
	}{"in time": {2 * time.Second, true}, "out of time": {time.Hour, false}} {
		contractRef, frozen := frozenExecution(t)
		withYesterdayDependency(t, &frozen)
		dependency := &frozen.Requirements[1]
		dependency.PointOffsetsSeconds = []int64{86400}
		dependency.NamedPoints = []execution.NamedInputPoint{{Name: "history_86400", OffsetSeconds: 86400}}
		contractRef = bindFrozenDueDigest(t, contractRef, frozen)
		slot := int64(contractRef.Slot.EvaluationTime)
		store := holding(t, map[int64]historystore.Point{slot - 60 - 86400: {execution.SeriesIdentityDigest(hostDigest(t, "192.0.2.1")): {Number: 10}}})
		source, err := NewSource(staticFrozenPlan{plan: frozen}, &lastRead{storageProvider{points: points, refusesBefore: slot, class: execution.RejectionClassVMSampleLimit}},
			&recordingQueryPermits{}, Config{MinReadyDelay: time.Second, History: store})
		if err != nil {
			t.Fatal(err)
		}
		consumer := &noSettledRoom{}
		source.now = func() time.Time {
			if consumer.series.Load() == 2 {
				return time.Unix(slot, 0).Add(test.late)
			}
			return time.Unix(slot+2, 0)
		}
		source.wait = func(context.Context, time.Duration) error { return nil }
		completion, err := source.Execute(execution.WithFollowingSlot(context.Background(), contractRef.Slot.EvaluationTime+60),
			execution.QueryExecutionRequest{Contract: contractRef, Operation: execution.OperationNormal, AttemptNo: 1}, consumer)
		if err != nil || len(consumer.batches) != 2 {
			t.Errorf("%s: the round is %v with %d series; want it whole with its own two", name, err, len(consumer.batches))
			continue
		}
		for _, query := range completion.PhysicalQueries {
			if history := query.QueryRevision == frozen.QueryFacts[dependency.LogicalQueryRef].QueryRevision; history != (query.Completeness == execution.CompletenessUnavailable) {
				t.Errorf("%s: a query is %s, its history %t; want the history alone refused", name, query.Completeness, history)
			}
		}
		for _, had := range consumer.asked {
			if had != 2 {
				t.Errorf("%s: room was asked for with %d of the round's own series in, want both", name, had)
			}
		}
		if (len(consumer.asked) != 0) != test.asked || (len(store.asked) != 0) != test.asked {
			t.Errorf("%s: room was asked for %d times and the store %d, want %t", name, len(consumer.asked), len(store.asked), test.asked)
		}
	}
}

// toldStore holds nothing, and notes what it was asked.
type toldStore struct{ asked []historystore.Refusal }

func (*toldStore) Current(historystore.Window) {}

func (store *toldStore) Refused(_ context.Context, refusal historystore.Refusal) *historystore.Held {
	store.asked = append(store.asked, refusal)
	return nil
}

// The store is told whether a comparison reaches up to windows not settled at
// its Slot: those that ended ten minutes before it and later.
func TestTheStoreIsToldHowNearTheSlotAComparisonReads(t *testing.T) {
	for _, test := range []struct {
		offsets []int64
		recent  bool
	}{{[]int64{86400}, false}, {[]int64{660}, false}, {[]int64{600}, true}, {[]int64{60, 86400}, true}, {[]int64{86400, 7 * 86400}, false}} {
		contractRef, frozen := frozenExecution(t)
		withYesterdayDependency(t, &frozen)
		dependency := &frozen.Requirements[1]
		dependency.PointOffsetsSeconds, dependency.NamedPoints = test.offsets, nil
		for _, offset := range test.offsets {
			dependency.NamedPoints = append(dependency.NamedPoints, execution.NamedInputPoint{Name: fmt.Sprintf("history_%d", offset), OffsetSeconds: offset})
		}
		dependency.RelativeWindow.StartOffsetSeconds = -slices.Max(test.offsets) - 60
		dependency.RelativeWindow.EndOffsetSeconds = -slices.Min(test.offsets)
		contractRef = bindFrozenDueDigest(t, contractRef, frozen)
		slot := int64(contractRef.Slot.EvaluationTime)
		store := &toldStore{}
		source, err := NewSource(staticFrozenPlan{plan: frozen}, &refusedHistory{revision: frozen.QueryFacts[dependency.LogicalQueryRef].QueryRevision},
			&recordingQueryPermits{}, Config{MinReadyDelay: time.Second, History: store})
		if err != nil {
			t.Fatal(err)
		}
		source.now = func() time.Time { return time.Unix(slot+2, 0) }
		source.wait = func(context.Context, time.Duration) error { return nil }
		if _, err := source.Execute(execution.WithFollowingSlot(context.Background(), contractRef.Slot.EvaluationTime+60),
			execution.QueryExecutionRequest{Contract: contractRef, Operation: execution.OperationNormal, AttemptNo: 1}, &recordingConsumer{}); err != nil {
			t.Fatal(err)
		}
		if len(store.asked) != 1 || store.asked[0].Recent != test.recent {
			t.Errorf("offsets %v: the store was asked %+v, want once and recent %t", test.offsets, store.asked, test.recent)
		}
	}
}

// A round's refused histories are of an item that takes what is missing for
// zero when any query of the round reads logs or events, and its Slots are as
// far apart as this one and the next.
func TestWhatARoundsHistoriesAreAskedBy(t *testing.T) {
	slot := execution.SlotIdentity{EvaluationTime: 1200}
	reads := func(sources ...string) PlannedQuery {
		var query PlannedQuery
		query.Spec.PlanFacts.SourceSemantics = sources
		return query
	}
	for _, test := range []struct {
		following execution.EvaluationTime
		queries   []PlannedQuery
		want      historyAsked
	}{
		{1260, []PlannedQuery{reads()}, historyAsked{interval: time.Minute}},
		{1500, []PlannedQuery{reads("bk_monitor/time_series"), reads("bk_log_search/time_series", "prometheus/time_series")}, historyAsked{interval: 5 * time.Minute}},
		{0, []PlannedQuery{reads("custom/time_series", "custom/event")}, historyAsked{missingIsZero: true}},
		{1260, []PlannedQuery{reads(), reads("bk_monitor/log")}, historyAsked{interval: time.Minute, missingIsZero: true}},
		{1260, []PlannedQuery{reads("bk_log_search/log"), reads()}, historyAsked{interval: time.Minute, missingIsZero: true}},
		{1260, []PlannedQuery{reads("custom/event", "custom/time_series"), reads("bk_monitor/time_series")}, historyAsked{interval: time.Minute, missingIsZero: true}},
	} {
		ctx := execution.WithFollowingSlot(context.Background(), test.following)
		if got := historyAskedBy(ctx, slot, false, test.queries); got != test.want {
			t.Errorf("following %d, %d queries: %+v, want %+v", test.following, len(test.queries), got, test.want)
		}
	}
}

// partlyRead hands on what it has of a history, and is refused after it: a
// read whose answer the storage broke off. It notes when each read is to be
// answered by.
type partlyRead struct {
	storageProvider
	hands     bool
	mu        sync.Mutex
	deadlines map[execution.QueryRevision]int64
}

func (provider *partlyRead) Execute(ctx context.Context, attempt execution.QueryAttempt, sink execution.ProviderSeriesSink) (execution.ProviderCompletion, error) {
	provider.mu.Lock()
	provider.deadlines[attempt.Spec.PlanFacts.QueryRevision] = attempt.DeadlineUnixMilli
	provider.mu.Unlock()
	if !provider.hands || attempt.Spec.LogicalWindow.End >= provider.refusesBefore {
		return provider.storageProvider.Execute(ctx, attempt, sink)
	}
	completion, err := (&storageProvider{points: provider.points}).Execute(ctx, attempt, sink)
	if err != nil {
		return completion, err
	}
	completion.Completeness, completion.DataState = execution.CompletenessUnavailable, execution.DataStateUnknown
	completion.RouteFacts.Attempts = []execution.RouteAttemptFact{{AttemptNo: 1, Endpoint: "uq", Result: execution.RouteAttemptFailed,
		ReasonCode: contract.ReasonQueryUnavailable, HTTPStatus: 400, Rejection: &execution.ProviderRejection{Class: provider.class}}}
	return completion, nil
}

// timedStore notes how long it is given to answer.
type timedStore struct {
	*heldPoints
	given []time.Duration
}

func (store *timedStore) Refused(ctx context.Context, refusal historystore.Refusal) *historystore.Held {
	given := time.Duration(-1)
	if deadline, has := ctx.Deadline(); has {
		given = time.Until(deadline)
	}
	store.given = append(store.given, given)
	return store.heldPoints.Refused(ctx, refusal)
}

// A round's refused history is asked of the store within what is left of the
// read's own time, and not at all where the read had handed series on: they
// would be handed on twice.
func TestARoundsSettledHistoryIsReadInTheReadsTimeAndNotAfterSomeOfIt(t *testing.T) {
	for name, hands := range map[string]bool{"refused at once": false, "refused after some of it": true} {
		contractRef, frozen := frozenExecution(t)
		withYesterdayDependency(t, &frozen)
		dependency := &frozen.Requirements[1]
		dependency.PointOffsetsSeconds = []int64{86400}
		dependency.NamedPoints = []execution.NamedInputPoint{{Name: "history_86400", OffsetSeconds: 86400}}
		contractRef = bindFrozenDueDigest(t, contractRef, frozen)
		slot := int64(contractRef.Slot.EvaluationTime)
		yesterday := frozen.QueryFacts[dependency.LogicalQueryRef].QueryRevision
		at := slot - 60 - 86400
		store := &timedStore{heldPoints: holding(t, map[int64]historystore.Point{at: {execution.SeriesIdentityDigest(hostDigest(t, "192.0.2.1")): {Number: 10}}})}
		provider := &partlyRead{hands: hands, deadlines: map[execution.QueryRevision]int64{},
			storageProvider: storageProvider{points: map[string]map[int64]string{"192.0.2.1": {slot - 60: "50", at: "10"}}, refusesBefore: slot, class: execution.RejectionClassVMSampleLimit}}
		source, err := NewSource(staticFrozenPlan{plan: frozen}, provider, &recordingQueryPermits{}, Config{MinReadyDelay: time.Second, History: store})
		if err != nil {
			t.Fatal(err)
		}
		now := time.Unix(slot+2, 0)
		source.now = func() time.Time { return now }
		source.wait = func(context.Context, time.Duration) error { return nil }
		consumer := &recordingConsumer{}
		completion, err := source.Execute(execution.WithFollowingSlot(context.Background(), contractRef.Slot.EvaluationTime+60),
			execution.QueryExecutionRequest{Contract: contractRef, Operation: execution.OperationNormal, AttemptNo: 1}, consumer)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		series := 0
		for _, batch := range consumer.batches {
			if batch.QueryRevision == yesterday {
				series++
			}
		}
		if series != 1 {
			t.Errorf("%s: the series of yesterday was handed on %d times, want once", name, series)
		}
		for _, query := range completion.PhysicalQueries {
			if query.QueryRevision == yesterday && (query.RouteFacts.HistoryStore != nil) == hands {
				t.Errorf("%s: answered from the store %t, want %t", name, hands, !hands)
			}
		}
		if hands {
			if len(store.given) != 0 {
				t.Errorf("%s: the store was asked %d times, want none", name, len(store.given))
			}
			continue
		}
		left := time.UnixMilli(provider.deadlines[yesterday]).Sub(now)
		if len(store.given) != 1 || store.given[0] > left || store.given[0] < left-5*time.Second {
			t.Errorf("%s: the store was given %v, want once the %s left of the read", name, store.given, left)
		}
	}
}

// slowStore answers nothing, five seconds a question unless it is told to
// stop.
type slowStore struct{}

func (slowStore) Current(historystore.Window) {}

func (slowStore) Refused(ctx context.Context, _ historystore.Refusal) *historystore.Held {
	select {
	case <-ctx.Done():
	case <-time.After(5 * time.Second): // fixed-wait: how long this store takes over a question it is not told to leave
	}
	return nil
}

// The read of the missed rounds is back by its limit with the store's part in
// it, and the rounds go without what was not answered by then.
func TestTheSettledHistoryOfMissedRoundsIsReadWithinTheirLimit(t *testing.T) {
	contractRef, frozen := frozenExecution(t)
	withYesterdayDependency(t, &frozen)
	dependency := &frozen.Requirements[1]
	dependency.PointOffsetsSeconds = []int64{86400}
	dependency.NamedPoints = []execution.NamedInputPoint{{Name: "history_86400", OffsetSeconds: 86400}}
	contractRef = bindFrozenDueDigest(t, contractRef, frozen)
	base := contractRef.Slot.EvaluationTime
	contractAt := func(round int) execution.FrozenExecutionContractRef {
		ref := contractRef
		ref.Slot.EvaluationTime = base + execution.EvaluationTime(round*60)
		plan, _ := roundlyFrozenPlan{plan: frozen, base: base}.ResolveFrozenPlan(context.Background(), ref)
		return bindFrozenDueDigest(t, ref, plan)
	}
	source, err := NewSource(roundlyFrozenPlan{plan: frozen, base: base}, &refusedHistory{revision: frozen.QueryFacts[dependency.LogicalQueryRef].QueryRevision},
		&recordingQueryPermits{}, Config{MinReadyDelay: time.Second, History: slowStore{}, MissedReadPermit: func(context.Context, time.Time) (func(), error) { return func() {}, nil }})
	if err != nil {
		t.Fatal(err)
	}
	// The rounds are told as far apart as they are, not as each is from the
	// round that asks for them.
	told := &toldStore{}
	asking, err := NewSource(roundlyFrozenPlan{plan: frozen, base: base}, &refusedHistory{revision: frozen.QueryFacts[dependency.LogicalQueryRef].QueryRevision},
		&recordingQueryPermits{}, Config{MinReadyDelay: time.Second, History: told, MissedReadPermit: func(context.Context, time.Time) (func(), error) { return func() {}, nil }})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(int64(base)+3*60+20, 0)
	asking.now = func() time.Time { return now }
	asking.ReadMissedRounds(execution.WithFollowingSlot(context.Background(), base+4*60), execution.MissedReadRequest{Contract: contractAt(3), AttemptNo: 1,
		Rounds:         []execution.FrozenExecutionContractRef{contractAt(0), contractAt(1), contractAt(2)},
		AnsweredMillis: 10, AnsweredSeries: 1, Until: now.Add(20 * time.Second), RoundTime: 200 * time.Millisecond, Room: &testMissedRoom{left: 1 << 40}})
	if len(told.asked) != 3 {
		t.Errorf("the store was asked %d times, want for each of the three rounds", len(told.asked))
	}
	for _, refusal := range told.asked {
		if refusal.Interval != time.Minute || refusal.Step != time.Minute {
			t.Errorf("a missed round's history is asked as of rounds %v apart and points %v", refusal.Interval, refusal.Step)
		}
	}

	began, start := time.Now(), time.Unix(int64(base)+3*60+20, 0)
	source.now = func() time.Time { return start.Add(time.Since(began)) }
	// Two seconds, and a fifth of one kept for each of the three rounds.
	got := source.ReadMissedRounds(context.Background(), execution.MissedReadRequest{Contract: contractAt(3), AttemptNo: 1,
		Rounds:         []execution.FrozenExecutionContractRef{contractAt(0), contractAt(1), contractAt(2)},
		AnsweredMillis: 10, AnsweredSeries: 1, Until: start.Add(2 * time.Second), RoundTime: 200 * time.Millisecond, Room: &testMissedRoom{left: 1 << 40}})
	if took := time.Since(began); took > 1900*time.Millisecond {
		t.Errorf("the round waited %s for its missed ones, which are to be judged within two seconds", took)
	}
	for index, round := range got.Rounds {
		if round.Outcome != "" || fromStore(t, source, contractAt(index), round, frozen.QueryFacts[dependency.LogicalQueryRef].QueryRevision) {
			t.Errorf("round %d is %q, want it read without its history", index, round.Outcome)
		}
	}
}
