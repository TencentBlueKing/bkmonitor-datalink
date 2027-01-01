// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2025 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package access

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/historystore"
)

// HistoryStore holds the settled points of queries whose storage refuses to
// read their history back (017). It is asked only once a read was refused:
// a history that can be read is read, and judged as it always was.
type HistoryStore interface {
	// Refused hears a history read the storage refused for the samples it
	// would read, and answers every point the read was for, or nil.
	Refused(context.Context, historystore.Refusal) *historystore.Held
	// Current hears that a Slot has read its own window, whole.
	Current(historystore.Window)
}

// currentWindowOf is the window a Slot's own read was of, and false when the
// read was not whole or the Slot after it is not known.
func currentWindowOf(ctx context.Context, slot execution.SlotIdentity, query PlannedQuery, completion execution.ProviderCompletion) (historystore.Window, bool) {
	following := execution.FollowingSlotOf(ctx)
	if completion.Completeness != execution.CompletenessFull || following <= slot.EvaluationTime {
		return historystore.Window{}, false
	}
	return historystore.Window{Query: historystore.Query{QueryGroup: slot.QueryGroup, Revision: query.Spec.PlanFacts.QueryRevision},
		Spec: query.Spec, Interval: time.Duration(following-slot.EvaluationTime) * time.Second}, true
}

// historyRefusalOf is what query's comparisons read of a history the storage
// refused, and false for a completion refused for anything else, or a query
// that is not wholly a history of exact points: a primary's own window, or a
// dependency that reads a range, has no settled point to stand for it.
func historyRefusalOf(query PlannedQuery, slot execution.SlotIdentity, completion execution.ProviderCompletion) (historystore.Refusal, bool) {
	if completion.Completeness != execution.CompletenessUnavailable || queryFailureOf(completion, nil) != QueryFailureSampleLimit ||
		len(query.Requirements) == 0 {
		return historystore.Refusal{}, false
	}
	refusal := historystore.Refusal{Query: historystore.Query{QueryGroup: slot.QueryGroup, Revision: query.Spec.PlanFacts.QueryRevision}}
	step := query.Spec.PlanFacts.StepMillis / 1000
	for _, requirement := range query.Requirements {
		offsets := requirement.PointOffsetsSeconds
		if requirement.Role != execution.InputRoleAlgorithmDependency || len(offsets) == 0 || step <= 0 {
			return historystore.Refusal{}, false
		}
		// The window ends one step after its nearest point, the one the
		// smallest offset names, and each other lies further back by the
		// difference of their offsets.
		nearest := slices.Min(offsets)
		for _, offset := range offsets {
			if at := query.Spec.LogicalWindow.End - step - (offset - nearest); !slices.Contains(refusal.Times, at) {
				refusal.Times = append(refusal.Times, at)
			}
		}
	}
	slices.Sort(refusal.Times)
	if refusal.Times[0] <= 0 {
		return historystore.Refusal{}, false
	}
	refusal.Step = time.Duration(step) * time.Second
	refusal.Furthest = time.Duration(int64(slot.EvaluationTime)-refusal.Times[0]) * time.Second
	settledAt := time.Unix(refusal.Times[len(refusal.Times)-1]+step, 0).Add(historystore.SettleDelay)
	refusal.Recent = !settledAt.Before(time.Unix(int64(slot.EvaluationTime), 0))
	return refusal, true
}

// historyAsked is what a round's refused histories have in common.
type historyAsked struct {
	sliced        bool
	interval      time.Duration // between the round's Slot and the one after, zero when not known
	missingIsZero bool
}

// historyAskedBy is what the histories have in common of a round of slot that
// reads queries. An item one input of which is a log or an event takes a
// history it has not for zero (controlplane's missingHistoryAsZero): a Query
// Group's rounds read every input of its items, so one is among queries.
func historyAskedBy(ctx context.Context, slot execution.SlotIdentity, sliced bool, queries []PlannedQuery) historyAsked {
	asked := historyAsked{sliced: sliced}
	if following := execution.FollowingSlotOf(ctx); following > slot.EvaluationTime {
		asked.interval = time.Duration(following-slot.EvaluationTime) * time.Second
	}
	for _, query := range queries {
		for _, source := range query.Spec.PlanFacts.SourceSemantics {
			_, kind, _ := strings.Cut(source, "/")
			asked.missingIsZero = asked.missingIsZero || kind == "log" || kind == "event"
		}
	}
	return asked
}

// settledHistory is the settled points a refused read was for, all of them. A
// point the store does not hold leaves the read as refused as it was, and its
// comparisons not judged, rather than a history with a hole read as a series
// that was not there.
func (source *Source) settledHistory(ctx context.Context, slot execution.SlotIdentity, asked historyAsked, query PlannedQuery,
	refused execution.ProviderCompletion, room execution.RetainedBytesReserver) *historystore.Held {
	if source.config.History == nil {
		return nil
	}
	refusal, ok := historyRefusalOf(query, slot, refused)
	if !ok {
		return nil
	}
	refusal.Sliced, refusal.Room = asked.sliced, room
	refusal.Interval, refusal.MissingIsZero = asked.interval, asked.missingIsZero
	return source.config.History.Refused(ctx, refusal)
}

// answerFromHistory answers the round's refused histories from their settled
// points, once every other query of the round is answered: the points take
// the time and the memory those left, and a round that has neither for them
// is judged without, as it was before there was a store. An error is a
// consumer's that would not have what it held room for.
func (source *Source) answerFromHistory(ctx context.Context, request execution.QueryExecutionRequest, queries []PlannedQuery, results []physicalQueryResult) error {
	if source.config.History == nil {
		return nil
	}
	asked := historyAskedBy(ctx, request.Contract.Slot, !request.Slice.IsZero(), queries)
	for index, query := range queries {
		result := &results[index]
		// A read that handed series on before it was refused is not begun
		// again.
		if result.adapter == nil || result.adapter.forwarded.PhysicalQuery != "" || result.adapter.withheld != 0 {
			continue
		}
		left := time.UnixMilli(result.deadlineUnixMilli).Sub(source.now())
		if left <= 0 {
			continue
		}
		within, cancel := context.WithTimeout(ctx, left)
		held := source.settledHistory(within, request.Contract.Slot, asked, query, result.completion, settledRoom{consumer: result.adapter.consumer})
		cancel()
		answered, err := source.handSettled(ctx, query, held, result.completion, result.adapter)
		if err != nil {
			return fmt.Errorf("alarmd access: deliver settled history: %w", err)
		}
		result.completion = answered
	}
	return nil
}

// handSettled hands held's series to adapter in place of refused, query's
// read, and is that read answered; refused itself when nothing is held, or
// when the consumer has no room for all of it. The series are built, and their
// room held as they are, before the first is handed on.
func (source *Source) handSettled(ctx context.Context, query PlannedQuery, held *historystore.Held, refused execution.ProviderCompletion,
	adapter *seriesAdapter) (execution.ProviderCompletion, error) {
	if held == nil {
		return refused, nil
	}
	defer held.Release()
	room := settledRoom{consumer: adapter.consumer}
	defer room.giveRest()
	answered := refused
	answered.PhysicalQuery = query.Spec.Digest
	answered.Completeness, answered.DataState = execution.CompletenessFull, execution.DataStateEmpty
	answered.RouteFacts.HistoryStore = &execution.HistoryStoreFact{Points: held.Points()}
	receivedAt := source.now().Unix()
	var built []settledSeries
	err := held.Each(func(series execution.SeriesIdentityDigest, points []historystore.SeriesPoint) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		batch, err := storedBatch(query.Spec, refused.Ref, series, points, receivedAt)
		if err != nil {
			return err
		}
		bindings, err := dataBindings(query, batch, adapter.attemptNo, nil)
		if err != nil {
			return err
		}
		if err := room.take(execution.SeriesExecutionBatch{PhysicalQuery: batch.PhysicalQuery, QueryRevision: query.Spec.PlanFacts.QueryRevision,
			CompletionRef: batch.CompletionRef, Dataset: batch.Dataset, Inputs: bindings, Delivery: batch.Delivery}); err != nil {
			return err
		}
		built = append(built, settledSeries{batch: batch, bindings: bindings})
		return nil
	})
	if errors.Is(err, errNoSettledRoom) {
		held.NoRoom()
	}
	if err != nil {
		// Nothing was handed on: the read is as refused as it was.
		return refused, nil
	}
	for index, series := range built {
		built[index] = settledSeries{}
		if err := adapter.forward(ctx, series.batch, series.bindings, nil); err != nil {
			return refused, err
		}
		answered.DataState = execution.DataStateData
		answered.Stats.Series++
		answered.Stats.Records += series.batch.Delivery.Records
		if answered.Delivery, err = execution.AccumulateSeriesDelivery(answered.Delivery, series.batch.Delivery); err != nil {
			return refused, err
		}
	}
	held.Served()
	return answered, nil
}

type settledSeries struct {
	batch    execution.ProviderSeriesBatch
	bindings []execution.NamedInputBinding
}

// errNoSettledRoom is a settled history the Slot does without for the memory.
var errNoSettledRoom = errors.New("alarmd access: no room for a settled history beside the Slot's own reads")

// settledRoom is the room a consumer has for a settled history
// (execution.SettledSeriesConsumer): for its points as they are kept, and for
// its series as they are built.
type settledRoom struct {
	consumer execution.QueryExecutionConsumer
}

var _ execution.RetainedBytesReserver = settledRoom{}

func (room settledRoom) ReserveRetainedBytes(_ context.Context, bytes uint64) error {
	if of, ok := room.consumer.(execution.SettledSeriesConsumer); ok && !of.TakeSettled(bytes) {
		return errNoSettledRoom
	}
	return nil
}

func (room settledRoom) ReleaseRetainedBytes(bytes uint64) {
	if of, ok := room.consumer.(execution.SettledSeriesConsumer); ok {
		of.GiveSettled(bytes)
	}
}

func (room settledRoom) take(batch execution.SeriesExecutionBatch) error {
	if of, ok := room.consumer.(execution.SettledSeriesConsumer); ok && !of.TakeSettled(of.SettledBytes(batch)) {
		return errNoSettledRoom
	}
	return nil
}

// giveRest gives back all that is held and was not consumed.
func (room settledRoom) giveRest() { room.ReleaseRetainedBytes(math.MaxUint64) }

// storedBatch is a series' points as their provider would have delivered
// them.
func storedBatch(spec execution.PhysicalQuerySpec, ref execution.ProviderResultRef, series execution.SeriesIdentityDigest,
	points []historystore.SeriesPoint, receivedAt int64) (execution.ProviderSeriesBatch, error) {
	records := make([]contract.CanonicalRecordV2, 0, len(points))
	for _, point := range points {
		id, err := contract.DeriveRecordIDV2(string(series), point.At)
		if err != nil {
			return execution.ProviderSeriesBatch{}, err
		}
		records = append(records, contract.CanonicalRecordV2{RecordID: id, SourceTime: point.At,
			BusinessID: spec.PlanFacts.BusinessID, DimensionIdentity: contract.DimensionIdentityV2{Digest: string(series)},
			Values: map[string]json.RawMessage{spec.PlanFacts.Normalization.CanonicalValueField: storedValue(point.Value)}, ReceivedTime: receivedAt})
	}
	digest, err := contract.DeriveSeriesRecordsDigestV2("alarmd-history-store-delivery-v1", records, contract.DimensionIdentityEncodingV2{})
	if err != nil {
		return execution.ProviderSeriesBatch{}, err
	}
	return execution.ProviderSeriesBatch{PhysicalQuery: spec.Digest, CompletionRef: ref,
		Dataset: execution.NewDatasetOfDerivedRecordIDs(records),
		Delivery: execution.SeriesDelivery{PhysicalQuery: spec.Digest, QueryRevision: spec.PlanFacts.QueryRevision,
			Series: 1, Records: uint64(len(records)), Digest: digest}}, nil
}

func storedValue(value historystore.Value) json.RawMessage {
	if value.Null || math.IsNaN(value.Number) || math.IsInf(value.Number, 0) {
		return json.RawMessage("null")
	}
	return json.RawMessage(strconv.FormatFloat(value.Number, 'g', -1, 64))
}
