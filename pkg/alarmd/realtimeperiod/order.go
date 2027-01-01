// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package realtimeperiod

import (
	"context"
	"strconv"
	"strings"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeinput"
)

// A period owns its selection until Commit. TakeFor freezes the index
// under group.mu, so all output windows and retries read the same IDs.
type selection struct {
	at            int64
	compatibility string
	ids           map[string]string
}

func (b *PeriodBuckets) Selected(slot execution.SlotIdentity, plan execution.PlanIdentity, compatibility string) map[string]string {
	g := b.group(slot.QueryGroup)
	if g == nil {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, p := range g.taken {
		if s := p.selected[plan]; s != nil && s.at == int64(slot.EvaluationTime) && s.compatibility == compatibility {
			return s.ids
		}
	}
	return nil
}

// At most one wait per first crossing. The open period already owns the
// labels, values and Plan. Taking the period drops its waits.
type waitingCrossing struct {
	plan     execution.PlanIdentity
	identity string
	record   *planRecord
	created  int64
}

// order registers a wait under the same lock as the preceding commit.
// The lease, plan, State and effective time are read again on release.
func (writer *EarlyWriter) order(ctx context.Context, point EarlyPoint, v EarlyVerdict, followsACK bool) string {
	g := writer.buckets.group(point.QueryGroup)
	if g == nil {
		return observability.RealtimeEarlyPlanRevised
	}
	identity := point.Point.Identity()
	g.mu.Lock()
	defer g.mu.Unlock()
	// On takeover the cursor can already be past a short answer.
	if !g.progressKnown {
		g.mu.Unlock()
		id := execution.ProgressIdentity{QueryGroup: point.QueryGroup}
		loaded, err := writer.config.LoadProgress(ctx, id)
		g.mu.Lock()
		if err != nil || loaded.Validate(id) != nil {
			return observability.RealtimeEarlyStateUnread
		}
		if !g.progressKnown {
			g.progressKnown = true
			g.missed = loaded.Progress != nil && loaded.Progress.Missed != nil
		}
	}
	p := g.periods[point.PeriodStart]
	plan, held := g.plans[point.Plan]
	if !held || plan.Revision != point.Held.Revision || p == nil || p.series[identity] == nil || p.series[identity].plans[point.Plan] != point.record {
		return observability.RealtimeEarlyPlanRevised
	}
	from := max(g.committedBefore, g.committedThrough)
	if !g.missed && from > 0 {
		if followsACK && from+execution.RealtimePeriodSeconds == point.PeriodStart {
			// The immediately preceding window already has a winner.
			// It cannot also recover this fingerprint.
			from = point.PeriodStart
		}
		if shard := point.Held.Facts.Shard; from < point.PeriodStart && shard != nil && execution.JudgesAbsenceAcrossPieces(*shard) {
			goto wait
		}
		for prior := from; prior < point.PeriodStart; prior += execution.RealtimePeriodSeconds {
			// A regular read already taken may be writing a recovery. Only a
			// confirmed single-level crossing can prove continuity of that series.
			prev := g.periods[prior]
			if prev != nil && prev.series[identity] != nil && plan.Levels == 1 {
				if old := prev.series[identity].plans[point.Plan]; old != nil {
					if ack := old.early; ack != nil && ack.fingerprint == v.Event.DedupeMD5 && ack.compatibility == v.Event.PlanRef.StateCompatibilityHash {
						continue
					}
					if old.crossing {
						goto wait
					}
				}
			}
			if !v.NoRecovery || g.committedThrough == 0 || prior < g.closedBefore || prior+execution.RealtimePeriodSeconds != point.PeriodStart {
				goto wait
			}
		}
		// A previous crossing may be followed only after its ACK. In
		// contrast, the choice of ID in THIS period precedes I/O: a failed
		// call may already have delivered it. Never choose a second ID.
		if plan.Levels == 1 && point.Held.Facts.Shard == nil {
			if p.selected == nil {
				p.selected = make(map[execution.PlanIdentity]*selection)
			}
			s := p.selected[point.Plan]
			e := v.Event
			if s == nil || s.compatibility != e.PlanRef.StateCompatibilityHash || s.at != e.EvaluationTime {
				s = &selection{at: e.EvaluationTime, compatibility: e.PlanRef.StateCompatibilityHash, ids: make(map[string]string)}
				p.selected[point.Plan] = s
			}
			if s.ids[e.DedupeMD5] != "" {
				return observability.RealtimeEarlySameAlert
			}
			s.ids[e.DedupeMD5] = e.EventID
		}
		return ""
	}
wait:
	p.waiting = append(p.waiting, waitingCrossing{point.Plan, identity, point.record, point.Point.CreateTimeMs})
	return observability.RealtimeEarlyDeferredOpenPeriod
}

// Committed requeues only the next period. The regular Slot still owns
// output when the queue fills or a supplement may still write.
func (b *PeriodBuckets) Committed(group execution.QueryGroupIdentity, start int64, missed bool) {
	g := b.group(group)
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	next := start + execution.RealtimePeriodSeconds
	if next < g.committedThrough {
		return
	}
	g.committedThrough, g.progressKnown, g.missed = next, true, missed
	p := g.periods[next]
	if p == nil || missed {
		return
	}
	for _, w := range p.waiting {
		s := p.series[w.identity]
		if s == nil || s.plans[w.plan] != w.record || w.record.early != nil {
			continue
		}
		first := w.record.first
		b.sendEarly(EarlyPoint{QueryGroup: group, Plan: w.plan, PeriodStart: next, Held: g.plans[w.plan], record: w.record, Crossed: first.crossed,
			Point: realtimeinput.Point{Metric: s.metric, Labels: s.labels, Value: first.value, EventTimeMs: first.eventMs, CreateTimeMs: w.created}})
	}
	p.waiting = nil
}

// piecesReady checks one batch, never one row at a time. A local
// commit does not order another piece's recovery. Cache only a proven
// lower bound for this holding. On lag or a failed read the regular
// Slot retains delivery and no cursor is changed.
func (writer *EarlyWriter) piecesReady(ctx context.Context, point EarlyPoint) bool {
	return writer.buckets.previousPieces(ctx, point.QueryGroup, point.Held.Facts, point.PeriodStart, writer.config.PieceGroups, writer.config.ReadPieces, checkEarly) == piecesClosed
}

type pieceGroups func(execution.QueryPlanFacts) ([]execution.ProgressIdentity, error)

type pieceReadiness uint8

const (
	piecesClosed pieceReadiness = iota
	piecesUnknown
	piecesSupplement
	piecesPending
)

type pieceCheck uint8

const (
	checkEarly pieceCheck = iota
	checkRegular
	checkCarry
	checkLastReplay
)

func (b *PeriodBuckets) previousPieces(ctx context.Context, group execution.QueryGroupIdentity, facts execution.QueryPlanFacts, start int64, groups pieceGroups, reader PieceProgress, check pieceCheck) pieceReadiness {
	regular := check != checkEarly
	g := b.group(group)
	if groups == nil || reader == nil {
		return piecesUnknown
	}
	if g != nil {
		g.mu.Lock()
		ready := g.peersThrough >= start
		g.mu.Unlock()
		if ready {
			return piecesClosed
		}
	}
	ids, err := groups(facts)
	shard := facts.Shard
	if err != nil || shard == nil || len(ids) < 2 || len(ids) != shard.Count || shard.Index < 0 || shard.Index >= len(ids) || ids[shard.Index].QueryGroup != group {
		return piecesUnknown
	}
	results, errs := reader.LoadProgressBatch(ctx, ids)
	if len(results) != len(ids) || len(errs) != len(ids) {
		return piecesUnknown
	}
	// A new split with no cursor must be allowed to take its first Slot.
	// A regular Slot must also be allowed to retry its own missed period.
	first := regular && results[shard.Index].Status == execution.ProgressMissing
	previous := start + facts.QueryDelaySeconds
	status := piecesClosed
	local := results[shard.Index].Progress
	for i, res := range results {
		if errs[i] != nil || res.Validate(ids[i]) != nil {
			status = max(status, piecesUnknown)
			continue
		}
		if regular && i == shard.Index {
			continue
		}
		peer := res.Progress
		if peer == nil {
			if !first {
				status = max(status, piecesUnknown)
			}
			continue
		}
		if int64(peer.NextSlot) <= previous {
			// A peer may be waiting for this supplement to settle a low
			// at the same time. Only the supplement can run ahead.
			if check == checkRegular && int64(peer.NextSlot) == previous && peer.UnfinishedSlot != nil && peer.Missed == nil &&
				local != nil && local.Missed != nil && int64(local.Missed.From) == previous {
				status = max(status, piecesSupplement)
				continue
			}
			if check == checkEarly || check == checkRegular || check == checkCarry && peer.Missed != nil {
				return piecesPending
			}
			// Only the earlier cursor is beyond ordinary replay distance
			// on the same grid. A peer already at our Slot can still
			// supplement the preceding one, even on its last replay.
			status = max(status, piecesUnknown)
			continue
		}
		if peer.Missed != nil && int64(peer.Missed.From) <= previous {
			if !regular {
				return piecesPending
			}
			if int64(peer.NextSlot) != previous+execution.RealtimePeriodSeconds {
				status = max(status, piecesUnknown)
				continue
			}
			if local == nil || local.Missed == nil || local.Missed.From > peer.Missed.From {
				return piecesPending
			}
			// Both pieces need this Slot to answer an older one. Let
			// each finish the supplement before judging this Slot.
			status = piecesSupplement
		}
	}
	if status != piecesClosed {
		return status
	}
	if g != nil && !regular {
		g.mu.Lock()
		g.peersThrough = max(g.peersThrough, start)
		g.mu.Unlock()
	}
	return piecesClosed
}

// PassedPieces is only for missing markers during rolling upgrade. Read
// Progress before reading the votes again. Never infer a vote from silence.
func (b *PeriodBuckets) PassedPieces(ctx context.Context, slot execution.SlotIdentity, plan execution.PlanIdentity, groups pieceGroups, reader PieceProgress) string {
	h, ok := b.heldPlan(slot.QueryGroup, plan)
	if !ok || reader == nil || h.Facts.Shard == nil {
		return ""
	}
	shard := h.Facts.Shard
	ids, err := groups(h.Facts)
	if err != nil || len(ids) != shard.Count || shard.Index < 0 || shard.Index >= len(ids) || ids[shard.Index].QueryGroup != slot.QueryGroup {
		return ""
	}
	results, errs := reader.LoadProgressBatch(ctx, ids)
	if len(results) != len(ids) || len(errs) != len(ids) {
		return ""
	}
	var passed []string
	for i, res := range results {
		p := res.Progress
		if i != shard.Index && errs[i] == nil && res.Validate(ids[i]) == nil && p != nil && p.NextSlot > slot.EvaluationTime && (p.Missed == nil || p.Missed.From > slot.EvaluationTime) {
			passed = append(passed, strconv.Itoa(i))
		}
	}
	return strings.Join(passed, ",")
}
