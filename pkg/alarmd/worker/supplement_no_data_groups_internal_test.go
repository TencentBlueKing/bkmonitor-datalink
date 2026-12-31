// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package worker

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/nodata"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/state"
)

// readRecordingNoDataStore is the real store with every read of the groups
// recorded: a whole load, a scan, and each read by name with its keys.
type readRecordingNoDataStore struct {
	*state.ExecutionStore
	wholeLoads, scans int
	named             [][]string
}

func (store *readRecordingNoDataStore) LoadNoData(ctx context.Context, request execution.NoDataLoadRequest) (execution.NoDataLoadResult, error) {
	store.wholeLoads++
	return store.ExecutionStore.LoadNoData(ctx, request)
}

func (store *readRecordingNoDataStore) ScanNoDataGroups(ctx context.Context, request execution.NoDataScanRequest) (execution.NoDataScanPage, error) {
	store.scans++
	return store.ExecutionStore.ScanNoDataGroups(ctx, request)
}

func (store *readRecordingNoDataStore) ReadNoDataGroups(ctx context.Context, request execution.NoDataGroupsRequest) (execution.NoDataGroupsResult, error) {
	store.named = append(store.named, append([]string(nil), request.Keys...))
	return store.ExecutionStore.ReadNoDataGroups(ctx, request)
}

// A supplement reads its series' groups of the no-data memory by name and
// never the memory whole, and decides each series as the whole read did.
// The memory is the worker's own rounds' against a real store: four hosts
// report, then two stop, then a third. For every Slot of those rounds and the
// one after, a late series of each host, of a host never seen and of one
// no-data does not track is judged twice - over the whole load, as the
// supplement read it before, and through the supplement's own reads - and
// the two agree; the store saw no whole load and no scan, and every read by
// name asked for the supplement's groups and no others. A supplement of every
// series its read returned, as a Slot handed over is, names none of them and
// reads the same groups: a group recorded absent at the Slot is withheld
// under it as under any other (execution.SupplementScope).
func TestASupplementReadsItsOwnNoDataGroupsByNameAndDecidesAsTheWholeRead(t *testing.T) {
	t.Run("series named", func(t *testing.T) {
		supplementDecidesAsTheWholeNoDataRead(t, func(series execution.SeriesIdentityDigest) execution.SupplementScope {
			return execution.SupplementScope{Series: []execution.SeriesIdentityDigest{series}}
		})
	})
	t.Run("every series", func(t *testing.T) {
		supplementDecidesAsTheWholeNoDataRead(t, func(execution.SeriesIdentityDigest) execution.SupplementScope {
			return execution.SupplementScope{All: true}
		})
	})
}

func supplementDecidesAsTheWholeNoDataRead(t *testing.T, scopeOf func(execution.SeriesIdentityDigest) execution.SupplementScope) {
	address, _ := startLifetimeRedis(t)
	store := openLifetimeStore(t, address)
	due := noDataWiredPlan(t)
	rounds := &storeRounds{t: t, store: store, due: due}
	start := int64(noDataPreflightContract(t, []execution.DuePlan{due}).Slot.EvaluationTime)
	hosts := []map[string]string{massExpiryHost(0), massExpiryHost(1), massExpiryHost(2), massExpiryHost(3)}
	rounds.run(start, hosts)
	rounds.run(start+60, hosts[:2])
	rounds.run(start+120, hosts[:1])

	late := append(append([]map[string]string(nil), hosts...), massExpiryHost(9), map[string]string{"host": "a"})
	whole := nodata.WholeItemGroup().Key()
	answers := map[noDataStanding]int{}
	for _, at := range []int64{start, start + 60, start + 120, start + 180} {
		var series []preparedSeries
		ownKeys := map[string]struct{}{whole: {}}
		for _, dimensions := range late {
			prepared := supplementSeries(t, due, at, dimensions)
			series = append(series, prepared)
			if group, tracked := nodata.Project(dimensions, due.CompiledPlan.NoData().AggDimension); tracked {
				ownKeys[group.Key()] = struct{}{}
			}
		}
		// Before: the whole memory, as the supplement loaded it.
		before := noDataWiredStream(t, due, store)
		before.header.Contract.Slot.EvaluationTime = execution.EvaluationTime(at)
		items, err := noDataPreflightForHeader(before.header)
		if err != nil {
			t.Fatal(err)
		}
		loaded, err := store.LoadNoData(context.Background(), execution.NoDataLoadRequest{Contract: before.header.Contract, Items: items})
		if err != nil {
			t.Fatal(err)
		}
		before.noData = loaded
		before.supplement = newSupplementRun(scopeOf(series[0].identity))

		recording := &readRecordingNoDataStore{ExecutionStore: store}
		stream := noDataWiredStream(t, due, recording)
		stream.header.Contract.Slot.EvaluationTime = execution.EvaluationTime(at)
		stream.request = execution.SlotExecutionRequest{Contract: stream.header.Contract, Operation: execution.OperationSupplement}
		stream.supplement = newSupplementRun(scopeOf(series[0].identity))
		if err := stream.loadNoDataMemory(context.Background()); err != nil {
			t.Fatal(err)
		}
		if err := stream.readSupplementNoDataGroups(context.Background(), series); err != nil {
			t.Fatal(err)
		}
		for index, prepared := range series {
			want, got := before.noDataStandingAt(prepared), stream.noDataStandingAt(prepared)
			if got != want {
				t.Fatalf("Slot %d, series %v: standing %d through the supplement's reads, %d over the whole load",
					at, late[index], got, want)
			}
			answers[got]++
		}
		if recording.wholeLoads != 0 || recording.scans != 0 {
			t.Fatalf("Slot %d: the supplement read the memory whole %d times and scanned it %d times",
				at, recording.wholeLoads, recording.scans)
		}
		if len(recording.named) == 0 {
			t.Fatalf("Slot %d: the supplement read none of its groups", at)
		}
		for _, keys := range recording.named {
			for _, key := range keys {
				if _, own := ownKeys[key]; !own {
					t.Fatalf("Slot %d: the supplement read group %q, not one of its series'", at, key)
				}
			}
		}
	}
	// Both answers occur, so agreeing is not agreeing on nothing.
	if answers[noDataRecorded] == 0 || answers[noDataNone] == 0 {
		t.Fatalf("answers %v, want series recorded absent and series not", answers)
	}
	if answers[noDataUnknown] != 0 {
		t.Fatalf("%d series were judged on a memory that could not be read", answers[noDataUnknown])
	}
}

// A supplement of every series asks its Plan's memory about each of them, a
// group a series at worst: what that costs grows with the series, not with
// their square. Told by the ratio of two sizes eight apart: about eight when
// each group is looked at once, about sixty-four when each series looks at
// every group.
func TestAskingEverySeriesOfASupplementCostsInStepWithTheSeries(t *testing.T) {
	due := noDataWiredPlan(t)
	at := int64(noDataPreflightContract(t, []execution.DuePlan{due}).Slot.EvaluationTime)
	took := func(count int) time.Duration {
		series := make([]preparedSeries, count)
		groups := make([]execution.NoDataGroupMemory, count)
		for index := range series {
			dimensions := massExpiryHost(index)
			series[index] = supplementSeries(t, due, at, dimensions)
			group, tracked := nodata.Project(dimensions, due.CompiledPlan.NoData().AggDimension)
			if !tracked {
				t.Fatal("the series has no group of its own")
			}
			groups[index] = execution.NoDataGroupMemory{GroupKey: group.Key()}
			if index%2 == 0 {
				groups[index].FirstAbsent = at - 60
			}
		}
		least := time.Duration(0)
		for run := 0; run < 3; run++ { // fixed-wait: three measurements to take the least of, not a wait
			stream := noDataWiredStream(t, due, nil)
			stream.supplement = newSupplementRun(execution.SupplementScope{All: true})
			stream.noData = execution.NoDataLoadResult{Items: []execution.NoDataMemorySnapshot{{Identity: due.NoDataIdentity(),
				Status: execution.NoDataMemoryFound, Groups: groups}}}
			started := time.Now()
			for index := range series {
				want := noDataNone
				if index%2 == 0 {
					want = noDataRecorded
				}
				if got := stream.noDataStandingAt(series[index]); got != want {
					t.Fatalf("series %d of %d: standing %d, want %d", index, count, got, want)
				}
			}
			if elapsed := time.Since(started); least == 0 || elapsed < least {
				least = elapsed
			}
		}
		return least
	}
	small, large := took(2000), took(16000)
	if ratio := float64(large) / float64(small); ratio > 24 {
		t.Fatalf("eight times the series took %.1f times as long (%v, %v)", ratio, small, large)
	}
}

// Of the groups a supplement reads it holds the ones recorded absent by its
// Slot, each once: a present group answers as one never read, and the whole
// item, asked for with every batch, is held once.
func TestASupplementHoldsEachAbsentGroupOnceAcrossItsBatches(t *testing.T) {
	address, _ := startLifetimeRedis(t)
	store := openLifetimeStore(t, address)
	due := noDataWiredPlan(t)
	rounds := &storeRounds{t: t, store: store, due: due}
	start := int64(noDataPreflightContract(t, []execution.DuePlan{due}).Slot.EvaluationTime)
	hosts := []map[string]string{massExpiryHost(0), massExpiryHost(1), massExpiryHost(2), massExpiryHost(3)}
	rounds.run(start, hosts)
	rounds.run(start+60, hosts[:2])

	stream := noDataWiredStream(t, due, store)
	stream.header.Contract.Slot.EvaluationTime = execution.EvaluationTime(start + 60)
	stream.request = execution.SlotExecutionRequest{Contract: stream.header.Contract, Operation: execution.OperationSupplement}
	stream.supplement = newSupplementRun(execution.SupplementScope{All: true})
	if err := stream.loadNoDataMemory(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, batch := range [][]map[string]string{hosts[:3], hosts[1:], hosts} {
		var series []preparedSeries
		for _, dimensions := range batch {
			series = append(series, supplementSeries(t, due, start+60, dimensions))
		}
		if err := stream.readSupplementNoDataGroups(context.Background(), series); err != nil {
			t.Fatal(err)
		}
	}
	want := map[string]int{}
	for _, dimensions := range hosts[2:] {
		group, _ := nodata.Project(dimensions, due.CompiledPlan.NoData().AggDimension)
		want[group.Key()] = 1
	}
	got := map[string]int{}
	for _, group := range stream.noData.Items[0].Groups {
		got[group.GroupKey]++
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("the supplement holds %v, want the two absent groups once each %v", got, want)
	}
}
