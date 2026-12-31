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
	"encoding/json"
	"slices"
	"sort"
	"sync"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/strategy"
)

// A stale close (016 B16) closes an alert because its series was not seen. That is a reason only where the series would
// have been seen had it reported, and this file holds what a round asks before it takes it for one. Its Plan says of
// every series of an alert the index holds that it is there (staleCloseAlerts), so a round's silence is absence. For an
// alert that is of one series (alertOfOneSeries), that series' own State, which whichever piece or process reads it
// writes, holds nothing later than the index does (holdSeenSince). For any other - of several series, or seeded, naming
// none - this process brought the index every round's word since the entry's last record (noDataEndWatch), and no other
// piece can be reading a series of it. What it cannot show, it does not close.

// staleCloseAlerts is, per Plan, the alerts its index holds a stale close's entry of: the ones whose series a round
// says are present whatever alarmd's record of its open episodes says (execution.EvaluationRequest.AbsenceHeld).
func staleCloseAlerts(plans []execution.DuePlan, indexes map[execution.PlanIdentity]execution.NoDataEndLoaded) map[execution.PlanIdentity]map[string]struct{} {
	held := make(map[execution.PlanIdentity]map[string]struct{}, len(indexes))
	for _, due := range plans {
		for _, entry := range indexes[due.Identity].Entries {
			if due.CompiledPlan.AbsenceTracking(entry.LevelID) != strategy.AbsenceStaleClose {
				continue
			}
			if held[due.Identity] == nil {
				held[due.Identity] = map[string]struct{}{}
			}
			held[due.Identity][entry.Fingerprint] = struct{}{}
		}
	}
	return held
}

// alertOfOneSeries is whether an entry's alert can be of no series but the entry's own. An alert's dimensions may be
// coarser than its series' - an identity field the alert's leaves out, a host overlay written over the record's own -
// and then another series of it may report, in another piece or in a round the index did not hear of, that the entry's
// says nothing of. It is of one series where every field that tells series apart is one the fingerprint is taken over,
// the series those fields derive is the entry's - an overlay that wrote over one derives another - and no overlay can
// have written the entry's alert over another series' own fields.
func (stream *streamedExecution) alertOfOneSeries(due execution.DuePlan) func(execution.NoDataEndEntry) bool {
	facts, found := stream.header.PrimaryQueryFacts(due.Identity)
	identity := due.CompiledPlan.OutputIdentity()
	if !found || identity == nil {
		return func(execution.NoDataEndEntry) bool { return false }
	}
	dataset := facts.Normalization.DatasetContract
	// Of dynamic dimensions both are over every one (strategy compiler: the two are dynamic together).
	covered := identity.DynamicDimensions || !slices.ContainsFunc(dataset.IdentityFields, func(name string) bool {
		return !slices.Contains(identity.DimensionFields, name)
	})
	return func(entry execution.NoDataEndEntry) bool {
		if !covered {
			return false
		}
		dimensions := make(map[string]json.RawMessage, len(entry.Dimensions))
		for name, value := range entry.Dimensions {
			dimensions[name] = value
		}
		derived, err := execution.DeriveSeriesIdentity(facts, dimensions)
		if err != nil || derived.Encoding.Digest != string(entry.Series) {
			return false
		}
		address, placed := false, false
		for _, field := range derived.Fields {
			address = address || slices.Contains(overlaidAddressFields, field.Name)
			placed = placed || slices.Contains(overlayPlacingFields, field.Name)
		}
		return !(address && placed)
	}
}

// The host overlay writes the address CMDB holds (overlaidAddressFields) over that of a record placed by its host,
// agent or service instance (overlayPlacingFields; cmdbcache/fuller.go): of series told apart by both, one reporting
// another address of the same host is of the alert the host's own address is.
var (
	overlaidAddressFields = []string{"bk_target_ip", "bk_target_cloud_id"}
	overlayPlacingFields  = []string{"bk_host_id", "bk_agent_id", "bk_target_service_instance_id", "bk_service_instance_id"}
)

// noDataEndWatch is, per no-data end index that holds an alert its series' absence closes, the last period this process
// brought the index the word of. A round that does not follow it - the first since the process took the Plan, one after
// a round that did not run, or after one whose word did not reach the index: read as unavailable, not written, or left
// as it was because the round's output did not land - may follow one that saw an alert's series and left no word of it
// (noDataEndPlan.unwatched).
type noDataEndWatch struct {
	mu   sync.Mutex
	last map[execution.NoDataEndKey]int64
	// sweepAt is the size at which the indexes no round follows any more - their Plans gone to another process, or
	// to another generation - are let go of.
	sweepAt int
}

const (
	noDataEndWatchSweep = 1024
	// noDataEndWatchLife is far past the longest evaluation interval: an index not brought a word this long is not
	// followed by any round.
	noDataEndWatchLife = 2 * 86400
)

func (watch *noDataEndWatch) follows(key execution.NoDataEndKey, judgedAt, interval int64) bool {
	watch.mu.Lock()
	defer watch.mu.Unlock()
	last, watched := watch.last[key]
	return watched && judgedAt-last <= interval
}

// keep has the index's word of judgedAt brought, holding an alert to watch on; one holding none is not watched.
func (watch *noDataEndWatch) keep(key execution.NoDataEndKey, judgedAt int64, holds bool) {
	watch.mu.Lock()
	defer watch.mu.Unlock()
	if !holds {
		delete(watch.last, key)
		return
	}
	if watch.last == nil {
		watch.last = map[execution.NoDataEndKey]int64{}
	}
	watch.last[key] = max(watch.last[key], judgedAt)
	if len(watch.last) < max(watch.sweepAt, noDataEndWatchSweep) {
		return
	}
	for held, last := range watch.last {
		if judgedAt-last > noDataEndWatchLife {
			delete(watch.last, held)
		}
	}
	watch.sweepAt = 2 * len(watch.last)
}

func (watch *noDataEndWatch) lose(key execution.NoDataEndKey) {
	watch.mu.Lock()
	defer watch.mu.Unlock()
	delete(watch.last, key)
}

// holdSeenSince asks, of each alert a round is about to end for its series' absence, the State of those series: the
// record of each series' own rounds, one key whichever piece of the strategy reads it, written beside the index and
// not after it - and by a missed round judged late, after a round read in slices loaded the index
// (keepSupplementedEnds). An alert one of whose series has a record later than its entries, and not gone through the
// tolerance from there, is not ended and its entries are set right; one whose State cannot be read is not ended
// either. An end on no data is of its series' own Level, and timed from its last real point there. It counts the
// entries it held of each kind. A series with no State has none later: what the index holds stands. A seeded entry
// names no series and has none to ask.
func (coordinator *SlotExecutionCoordinator) holdSeenSince(ctx context.Context, request execution.SlotExecutionRequest, judgedAt int64,
	due execution.DuePlan, decision *noDataEndDecision) (seenSince, unread int) {
	stale := func(entry execution.NoDataEndEntry) bool {
		return due.CompiledPlan.AbsenceTracking(entry.LevelID) == strategy.AbsenceStaleClose
	}
	alerts := map[execution.SeriesIdentityDigest]string{}
	for series, entries := range decision.ends {
		for _, entry := range entries {
			if series != seedSeries(entry.Fingerprint) {
				alerts[series] = entry.Fingerprint
			}
		}
	}
	// The constructor requires the port; the guard is for tests that build the struct.
	if len(alerts) == 0 || coordinator.ports.State == nil {
		return 0, 0
	}
	last := coordinator.lastRecords(ctx, request, due, alerts)
	latest, dark := map[string]int64{}, map[string]bool{}
	for series, fingerprint := range alerts {
		seen, read := last[series]
		latest[fingerprint] = max(latest[fingerprint], seen.record)
		dark[fingerprint] = dark[fingerprint] || !read
	}
	for series, entries := range decision.ends {
		kept := entries[:0:0]
		for _, entry := range entries {
			seen, unseen := latest[entry.Fingerprint], dark[entry.Fingerprint]
			if !stale(entry) {
				own, read := last[series]
				seen, unseen = own.realPoints[entry.LevelID], !read
			}
			switch {
			case unseen:
				unread++
			case seen > entry.LastRealPoint:
				entry.LastRealPoint = seen
				if absenceDue(due, entry, judgedAt) {
					kept = append(kept, entry)
					continue
				}
				seenSince++
				decision.write.Puts = append(decision.write.Puts, entry)
			default:
				kept = append(kept, entry)
			}
		}
		if len(kept) == 0 {
			delete(decision.ends, series)
			continue
		}
		decision.ends[series] = kept
	}
	return seenSince, unread
}

// lastSeen is what a series' State says of when it last came: the source time of the last record it was written of, and
// of each Level's last real point.
type lastSeen struct {
	record     int64
	realPoints map[uint32]int64
}

// lastRecords is what each series' State says of when it last came, nothing for a series with none; a series whose
// State was not read is not in it. Read from the store and not from what this process last wrote
// (StatePreflightItem.Sharded), and remembered for no apply (StatePreflightRequest.Unwitnessed).
func (coordinator *SlotExecutionCoordinator) lastRecords(ctx context.Context, request execution.SlotExecutionRequest, due execution.DuePlan,
	of map[execution.SeriesIdentityDigest]string) map[execution.SeriesIdentityDigest]lastSeen {
	last := make(map[execution.SeriesIdentityDigest]lastSeen, len(of))
	version, err := execution.BuildApplyVersion(request.Contract, due.StateApplyEpoch)
	if err != nil {
		return last
	}
	digests := make([]execution.SeriesIdentityDigest, 0, len(of))
	for digest := range of {
		digests = append(digests, digest)
	}
	sort.Slice(digests, func(i, j int) bool { return digests[i] < digests[j] })
	for batch := range slices.Chunk(digests, execution.StatePreflightBatchItems) {
		items := make([]execution.StatePreflightItem, 0, len(batch))
		for _, digest := range batch {
			items = append(items, execution.StatePreflightItem{Identity: execution.StateKeyIdentity{
				Plan: due.Identity, StateGeneration: due.StateGeneration, SeriesIdentityDigest: digest}, ApplyVersion: version, Sharded: true})
		}
		wanted := execution.StatePreflightRequest{Contract: request.Contract, Items: items, Unwitnessed: true}
		loaded, err := coordinator.ports.State.LoadRuntime(ctx, wanted)
		if err == nil {
			loaded, err = execution.ClassifyStatePreflight(wanted, loaded)
		}
		if err != nil {
			continue
		}
		for _, view := range loaded.Items {
			digest := view.Identity.SeriesIdentityDigest
			switch view.Status {
			case execution.StateMissingWarming:
				last[digest] = lastSeen{}
			case execution.StateFoundReady, execution.StateFoundWarming, execution.StateFoundGapped:
				seen := lastSeen{record: lastRecordOf(view), realPoints: make(map[uint32]int64, len(view.Levels))}
				for _, level := range view.Levels {
					seen.realPoints[level.LevelID] = level.LastRealPointTime
				}
				last[digest] = seen
			}
		}
	}
	return last
}

// lastRecordOf is the source time of the last record a State was written of.
func lastRecordOf(view execution.RuntimeStateView) int64 {
	last := view.LastProcessedEventTime
	for _, level := range view.Levels {
		last = max(last, level.LastProcessedEventTime, level.LastRealPointTime)
	}
	for _, point := range view.History {
		last = max(last, point.SourceTime)
	}
	return last
}
