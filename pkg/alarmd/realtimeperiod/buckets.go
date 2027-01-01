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
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeinput"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/strategy"
)

// Why a group's period is read PARTIAL as its points are filed.
const (
	// PeriodPartialOverQuota: a series with no bucket yet found the group's
	// share taken (016 section 3.2).
	PeriodPartialOverQuota = "over_quota"
	// PeriodPartialPlanChanged: a Plan held again with another revision let
	// go of its records of the period, taken by its levels before. The
	// Plan's own (PeriodInput.PlanPartial).
	PeriodPartialPlanChanged = "plan_changed"
	// PeriodPartialPlanAdded: a Plan the held group was held with anew had
	// not seen the points of a period begun before. The Plan's own.
	PeriodPartialPlanAdded = "plan_added"
)

// What a series holds of its group's share (016 section 3.2): its identity
// and the map entry it is kept by while it is filed in an open period, and
// for each period it is filed in, each Plan's record of it - a fixed part
// and a part for each of the Plan's levels.
const (
	seriesEntryBytes = 80
	planPeriodBytes  = 16
	levelPeriodBytes = 24
)

// defaultEarlyQueue is the early queue's bound when the config gives none.
const defaultEarlyQueue = 1024

// HeldPlan is one Plan of a realtime Query Group the buckets file points
// for: its identity and revision, the metric it reads, how a point's value
// is judged against its levels, and the compiled Plan and facts a point
// that goes early is judged and recorded by.
type HeldPlan struct {
	// Holding is the local runner that owns this point, never part of Plan identity.
	Holding  uint64
	Identity execution.PlanIdentity
	Revision string
	Metric   string
	// Levels is how many levels the Plan has: what each record of it holds
	// of the share, whatever a point's judgement came to.
	Levels int
	Judge  LevelJudge
	// Compiled is the Plan as the worker's executable catalog compiled it,
	// the one its Slot evaluates: what a point that goes early is judged by
	// (016 B5). It is of the revision Revision is: the two are taken from
	// one frozen Plan, and held again together.
	Compiled *strategy.CompiledPlan
	// Facts is the Plan's realtime query facts, as its group was frozen
	// with them: what the record of a point that goes early is derived by,
	// as the period's Slot derives it.
	Facts execution.QueryPlanFacts
}

// heldRevisionDomain is the digest domain of a held revision (HeldRevision).
const heldRevisionDomain = "alarmd-realtime-held-revision-v2"

// heldRevisionInput is what a held revision is the digest of.
type heldRevisionInput struct {
	Detections []string          `json:"detections"`
	Realtime   *heldRealtimePart `json:"realtime,omitempty"`
}

// heldRealtimePart is what of a Plan's realtime part chooses the points filed for it.
type heldRealtimePart struct {
	Metric     string                           `json:"metric"`
	Conditions [][]contract.RealtimeConditionV2 `json:"conditions,omitempty"`
	// Scope is the item's space filter (016 B15): a route that changed is a Plan to hold again. Left out where there
	// is none, so a Plan without one is held at the revision it was.
	Scope [][]contract.RealtimeConditionV2 `json:"scope,omitempty"`
}

// HeldRevision is the revision a Plan is held at (HeldPlan.Revision): what chooses the records it keeps. Its levels'
// detection fingerprints in the Plan's order - what a point's crossings are judged by, and in that order its records
// keep them - and its realtime part's metric and condition groups, which choose the points filed for it and are judged
// on the point stream only, never again as its period closes (016 B6). A Plan held again whose thresholds
// moved, whose levels changed, or whose metric or conditions changed is held at another revision and lets go of the
// records its old revision chose. Its trigger is not in it, nor its state's compatibility, which closes over the trigger
// too: a point's crossing does not turn on either, and an edit to them alone leaves the records good. Nor is its target:
// the Slot judges it again as it delivers the period. The frozen Plan's PlanRevision is not on the object path, and is
// not this.
func HeldRevision(compiled *strategy.CompiledPlan) (string, error) {
	if compiled == nil {
		return "", errors.New("alarmd realtimeperiod: a held revision is a compiled Plan's")
	}
	input := heldRevisionInput{Detections: make([]string, 0, compiled.Levels().Len())}
	for _, level := range compiled.Levels().All() {
		input.Detections = append(input.Detections, level.Fingerprints().Detect)
	}
	if item := compiled.Realtime(); item != nil {
		input.Realtime = &heldRealtimePart{Metric: item.Metric}
		if len(item.Conditions) > 0 {
			input.Realtime.Conditions = item.Conditions
		}
		if len(item.Scope) > 0 {
			input.Realtime.Scope = item.Scope
		}
	}
	return contract.DeriveCanonicalDigestV2(heldRevisionDomain, input)
}

// own says the Plan's compiled Plan and facts are its own: compiled for its
// tenant's strategy, and the realtime facts of its tenant and business, of
// the revision they say.
func (plan HeldPlan) own() error {
	if plan.Compiled == nil {
		return errors.New("needs its compiled Plan")
	}
	if ref := plan.Compiled.StrategyRef(); ref.TenantID != plan.Identity.TenantID || ref.StrategyID != plan.Identity.StrategyID {
		return fmt.Errorf("its compiled Plan is of strategy %s of tenant %s", ref.StrategyID, ref.TenantID)
	}
	if plan.Facts.Provider != execution.ProviderRealtime {
		return fmt.Errorf("its facts are provider %q's, not a realtime group's", plan.Facts.Provider)
	}
	if plan.Facts.TenantID != plan.Identity.TenantID || plan.Facts.BusinessID != plan.Identity.BusinessID {
		return fmt.Errorf("its facts are of business %s of tenant %s", plan.Facts.BusinessID, plan.Facts.TenantID)
	}
	return plan.Facts.Validate()
}

// BucketsConfig is how many early points the queue holds.
type BucketsConfig struct {
	// EarlyQueue is the bounded queue of points first to cross a level of
	// their series in their period (Early); a point that finds it full is
	// still filed and counted (BucketStats.EarlyDropped). Zero is
	// defaultEarlyQueue.
	EarlyQueue int
	// Now is the clock a Hold is read at; zero is time.Now.
	Now func() time.Time
	// ObserveEarly hears a point that found the early queue full
	// (observability.RealtimeEarlyQueueFull), in the family the early
	// writer counts the points it is handed in (EarlyWriterConfig.Observe).
	ObserveEarly func(result string)
}

// PeriodRecord is a Plan's record of one series for one period, as the
// period closes with it (016 section 3.2): its first point to cross a level,
// or its last point when none did - the point's metric, labels, value and
// event time - and the levels it crosses, in the Plan's order.
type PeriodRecord struct {
	Point   realtimeinput.Point
	Crossed []bool
	// Early is the event written early for the record's point (NoteEarly),
	// nil when none was: the period's Slot holds the event it writes as the
	// period closes against it (016 B5 section 3).
	Early *EarlyEvent
}

// EarlyEvent is an event written early for a series' first point of a
// period to cross a level: its event id, and the event time of the point it
// was judged on.
type EarlyEvent struct {
	fingerprint, compatibility string
	EventID                    string
	EventTimeMs                int64
}

// PeriodInput is a closed period of a group as the buckets hand it over:
// its start in Unix seconds, why it is read PARTIAL ("" when it is not), and
// each Plan's records, by series identity.
type PeriodInput struct {
	selected map[execution.PlanIdentity]*selection
	Start    int64
	Partial  string
	// PlanPartial is why a Plan reads the period PARTIAL of its own
	// (PeriodPartialPlanChanged, PeriodPartialPlanAdded), the group's other
	// Plans reading it whole: none for a Plan that reads it whole.
	PlanPartial map[execution.PlanIdentity]string
	Records     map[execution.PlanIdentity][]PeriodRecord
	// LatestCreateTimeMs is the latest Kafka timestamp of the points filed in the period, zero when none is known: the
	// close path's latency is counted from it (016 B8 section 4).
	LatestCreateTimeMs int64
}

// EarlyPoint is a point first of its series in its period to cross a level
// of a Plan, handed to the early writer (016 section 3.4).
type EarlyPoint struct {
	record      *planRecord
	QueryGroup  execution.QueryGroupIdentity
	Plan        execution.PlanIdentity
	PeriodStart int64
	Point       realtimeinput.Point
	Crossed     []bool
	// Held is the Plan as held when the point was judged by it: its revision,
	// compiled Plan and facts are the ones its levels were crossed by. The
	// writer judges and records the point by them, not by the Plan held as
	// it writes, which a Hold since may have replaced.
	Held HeldPlan
}

// BucketStats is what the buckets counted besides their AddResults.
type BucketStats struct {
	// EarlyDropped is the early points that found the queue full: filed,
	// their period's close judging them.
	EarlyDropped uint64
	// JudgeFailed is the points whose judgement failed: filed as crossing
	// no level.
	JudgeFailed uint64
	// NotHeld is the points of a group or Plan not held: dropped.
	NotHeld uint64
	// PeriodsPassedOver and RecordsPassedOver are the periods, and their
	// records, a later period was handed over before: never handed over.
	PeriodsPassedOver uint64
	RecordsPassedOver uint64
}

// PeriodBuckets is the buckets of the realtime Query Groups a worker holds
// (Buckets): each group's series filed by period, each series one record a
// Plan, within the group's share.
type PeriodBuckets struct {
	mu     sync.RWMutex
	groups map[execution.QueryGroupIdentity]*groupBuckets
	early  chan EarlyPoint

	now          func() time.Time
	observeEarly func(result string)
	earlyDropped atomic.Uint64
	judgeFailed  atomic.Uint64
	notHeld      atomic.Uint64
	passedOver   atomic.Uint64
	recordsOver  atomic.Uint64
}

// groupBuckets is one group's: its Plans, its share and what it holds of
// it, the periods it has handed over or were committed before it was taken
// over, its series filed in an open period and its open periods, the
// periods handed over and not yet committed, and the periods begun before
// a Plan was held anew or with another revision, which it reads PARTIAL.
type groupBuckets struct {
	mu    sync.Mutex
	plans map[execution.PlanIdentity]HeldPlan
	share uint64
	held  uint64
	// seriesPlanBound bounds the (series, Plan) records each period files
	// (WithSeriesPlanBound), read as a series enters a period; nil bounds
	// the group by its share of bytes alone.
	seriesPlanBound func() uint64
	// observed are the (series, Plan) records the group's last periods
	// handed over filed and refused, observedNext the slot the next one
	// takes, observedCount how many are kept (SeriesPlansObserved).
	observed        [seriesPlansObservedPeriods]uint64
	observedNext    int
	observedCount   int
	committedBefore int64
	// committedThrough is past the latest period a Slot said committed
	// (Commit): what the early writer judges a point's open periods from,
	// beside committedBefore. Apart from it, so a point of a period
	// committed since it was held is passed over as late, not as a replay.
	progressKnown, missed bool
	peersThrough          int64
	committedThrough      int64
	closedBefore          int64
	series                map[string]int
	periods               map[int64]*periodBucket
	taken                 map[int64]PeriodInput
	planPartial           map[execution.PlanIdentity]planPartialMark
}

// planPartialMark is a Plan reading PARTIAL, for reason, every period
// beginning before before.
type planPartialMark struct {
	before int64
	reason string
}

// periodBucket is one open period of a group: why the group reads it
// PARTIAL, why a Plan reads it PARTIAL of its own, and its series by
// identity.
type periodBucket struct {
	selected map[execution.PlanIdentity]*selection
	waiting  []waitingCrossing
	// seriesPlans are the (series, Plan) records the period's series file,
	// one for each Plan each series entered it judged for
	// (WithSeriesPlanBound); refused every (series, Plan) it refused, once
	// each (SeriesPlansObserved), nil while it refused none.
	seriesPlans uint64
	refused     *distinctCount
	partial     string
	planPartial map[execution.PlanIdentity]string
	series      map[string]*seriesPeriod
	// latestCreateMs is the latest Kafka timestamp of the points filed in the period (PeriodInput.LatestCreateTimeMs).
	latestCreateMs int64
}

// seriesPeriod is one series in one period: its metric and labels, and
// each Plan's record of it.
type seriesPeriod struct {
	metric string
	labels []realtimeinput.Label
	plans  map[execution.PlanIdentity]*planRecord
	// seriesPlans is the series' part of its period's records.
	seriesPlans uint64
}

// planRecord is a Plan's record of a series in a period: its first point
// to cross a level, when one did, its last point by event time, and the
// share it holds.
type planRecord struct {
	first, last pointAt
	crossing    bool
	bytes       uint64
	// early is the event written early for first (NoteEarly), nil when
	// none was.
	early *EarlyEvent
}

// pointAt is a point's value, event time and the levels it crosses.
type pointAt struct {
	value   float64
	eventMs int64
	crossed []bool
}

// NewPeriodBuckets is the buckets, holding no group.
func NewPeriodBuckets(config BucketsConfig) *PeriodBuckets {
	queue := config.EarlyQueue
	if queue <= 0 {
		queue = defaultEarlyQueue
	}
	now := config.Now
	if now == nil {
		now = time.Now
	}
	return &PeriodBuckets{groups: make(map[execution.QueryGroupIdentity]*groupBuckets), early: make(chan EarlyPoint, queue), now: now,
		observeEarly: config.ObserveEarly}
}

// HoldOption is a bound a Hold takes beside its share of bytes.
type HoldOption func(*holdOptions)

type holdOptions struct {
	seriesPlanBound func() uint64
}

// WithSeriesPlanBound bounds the (series, Plan) records each period of a
// held group files: a series entering a period is over_quota, every Plan's
// record of it together, when the period's records with its own - one for
// each Plan it is judged for - would pass bound. A Slot reads a period's
// records, and bound is how many of them its share fits (016 B9 section 3),
// so the bucket takes no more than the Slot can read, whichever Plans read
// which metric. bound is read as each series enters a period, since it
// moves as the worker measures what a Slot holds, and each period counts
// its own: a series the group already holds enters each period anew, so a
// bound that shrinks refuses it from the next period, which reads PARTIAL,
// and a group whose series turn over is not held to the records of two
// periods at once. Which series a period refuses is which came last. bound
// must not call back into the buckets; zero takes none. A Hold without it
// bounds the group by its share of bytes alone.
func WithSeriesPlanBound(bound func() uint64) HoldOption {
	return func(options *holdOptions) {
		options.seriesPlanBound = bound
	}
}

// Hold holds queryGroup with plans and a share of shareBytes, as the worker
// takes it. Each Plan comes with its compiled Plan and facts, its own, and
// a Plan of another revision with those of that revision; a Plan without
// them, or with another's, is refused and nothing is held. Points are filed
// for these Plans from now on, and the periods
// starting before uncommittedFrom were committed before it was taken over,
// so the replay that places its reader reads their points again and they
// are skipped (016 section 4). uncommittedFrom is the start of the first
// period not committed: its Progress' next Slot's period - the PRIMARY
// window of that Slot, which begins before the Slot's evaluation time,
// never the evaluation time itself. Held again, it
// takes the Plans given and the later of the two uncommittedFrom, what Take
// kept of the periods before it let go of: a Plan no longer held lets go of
// its records; one held with another revision lets go of its records of the
// open periods and reads every period begun before now PARTIAL as
// plan_changed; one held anew files from its next point and reads every
// period begun before now PARTIAL as plan_added. The group's first Hold is
// its takeover, which the replay from uncommittedFrom covers: it marks
// nothing.
func (buckets *PeriodBuckets) Hold(queryGroup execution.QueryGroupIdentity, plans []HeldPlan, shareBytes uint64,
	uncommittedFrom time.Time, options ...HoldOption) error {
	if queryGroup == "" {
		return errors.New("alarmd realtimeperiod: a held group needs its identity")
	}
	held := make(map[execution.PlanIdentity]HeldPlan, len(plans))
	for _, plan := range plans {
		if err := plan.Identity.Validate(); err != nil {
			return fmt.Errorf("alarmd realtimeperiod: held plan: %w", err)
		}
		if plan.Revision == "" || plan.Metric == "" || plan.Levels <= 0 || plan.Judge == nil {
			return fmt.Errorf("alarmd realtimeperiod: held plan %+v needs its revision, its metric, its levels and its judge", plan.Identity)
		}
		if err := plan.own(); err != nil {
			return fmt.Errorf("alarmd realtimeperiod: held plan %+v: %w", plan.Identity, err)
		}
		if _, twice := held[plan.Identity]; twice {
			return fmt.Errorf("alarmd realtimeperiod: plan %+v held twice", plan.Identity)
		}
		held[plan.Identity] = plan
	}
	buckets.mu.Lock()
	group := buckets.groups[queryGroup]
	if group == nil {
		group = &groupBuckets{series: make(map[string]int), periods: make(map[int64]*periodBucket),
			taken: make(map[int64]PeriodInput), planPartial: make(map[execution.PlanIdentity]planPartialMark)}
		buckets.groups[queryGroup] = group
	}
	buckets.mu.Unlock()
	now := buckets.now().Unix()
	group.mu.Lock()
	defer group.mu.Unlock()
	revised := make(map[execution.PlanIdentity]bool)
	if group.plans != nil {
		for identity, plan := range held {
			before, kept := group.plans[identity]
			switch {
			case !kept:
				group.markPlan(identity, now, PeriodPartialPlanAdded)
			case before.Revision != plan.Revision:
				revised[identity] = true
				group.markPlan(identity, now, PeriodPartialPlanChanged)
			}
		}
	}
	group.plans, group.share = held, shareBytes
	var bound holdOptions
	for _, option := range options {
		option(&bound)
	}
	group.seriesPlanBound = bound.seriesPlanBound
	if !uncommittedFrom.IsZero() {
		group.committedBefore = max(group.committedBefore, uncommittedFrom.Unix())
		for start := range group.taken {
			if start < group.committedBefore {
				delete(group.taken, start)
			}
		}
	}
	for _, period := range group.periods {
		for identity, series := range period.series {
			for plan, record := range series.plans {
				if _, kept := held[plan]; kept && !revised[plan] {
					continue
				}
				group.held -= record.bytes
				delete(series.plans, plan)
				delete(period.selected, plan)
			}
			if len(series.plans) == 0 {
				group.leave(period, identity)
			}
		}
	}
	return nil
}

// Release lets go of queryGroup's buckets, as the worker lets go of the
// group: what they held is given back, and its points are not_held.
func (buckets *PeriodBuckets) Release(queryGroup execution.QueryGroupIdentity) {
	buckets.mu.Lock()
	defer buckets.mu.Unlock()
	delete(buckets.groups, queryGroup)
}

// Add files point (Buckets): for each of plans the group holds, in its
// series' record of the period its event time falls in. The point is
// judged by each Plan before the group is locked, so the goroutines of the
// group's partitions judge at once and file one after another.
func (buckets *PeriodBuckets) Add(queryGroup execution.QueryGroupIdentity, plans []execution.PlanIdentity, point realtimeinput.Point) AddResult {
	group := buckets.group(queryGroup)
	if group == nil {
		buckets.notHeld.Add(1)
		return AddNotHeld
	}
	group.mu.Lock()
	judged := make([]HeldPlan, 0, len(plans))
	for _, identity := range plans {
		if plan, ok := group.plans[identity]; ok && !slices.ContainsFunc(judged, func(seen HeldPlan) bool { return seen.Identity == identity }) {
			judged = append(judged, plan)
		}
	}
	group.mu.Unlock()
	if len(judged) == 0 {
		buckets.notHeld.Add(1)
		return AddNotHeld
	}
	crossings := make([][]bool, len(judged))
	for index, plan := range judged {
		crossed, err := plan.Judge.Crossed(context.Background(), point.Value)
		if err != nil || len(crossed) != plan.Levels {
			buckets.judgeFailed.Add(1)
			crossed = make([]bool, plan.Levels)
		}
		crossings[index] = crossed
	}
	start := periodOf(point.EventTimeMs)
	identity := point.Identity()

	group.mu.Lock()
	defer group.mu.Unlock()
	switch {
	case start < group.committedBefore:
		return AddReplaySkipped
	case start < group.closedBefore:
		return AddLateAfterClose
	}
	period := group.periods[start]
	if period == nil {
		period = &periodBucket{series: make(map[string]*seriesPeriod)}
		group.periods[start] = period
	}
	series := period.series[identity]
	if series == nil {
		cost := uint64(0)
		if group.series[identity] == 0 {
			cost += uint64(len(identity)) + seriesEntryBytes
		}
		for _, plan := range judged {
			cost += recordBytes(plan.Levels)
		}
		// A series entering the period files one record for each Plan it is
		// judged for, every one of them or none (WithSeriesPlanBound).
		overBound := group.seriesPlanBound != nil && period.seriesPlans+uint64(len(judged)) > group.seriesPlanBound()
		if (group.series[identity] == 0 && group.held+cost > group.share) || overBound {
			if period.refused == nil {
				period.refused = &distinctCount{}
			}
			for _, plan := range judged {
				period.refused.add(identity + "\x00" + plan.Identity.TenantID + "\x00" + plan.Identity.BusinessID + "\x00" +
					plan.Identity.StrategyID)
			}
			if period.partial == "" {
				period.partial = PeriodPartialOverQuota
			}
			return AddOverQuota
		}
		series = &seriesPeriod{metric: point.Metric, labels: slices.Clone(point.Labels),
			plans: make(map[execution.PlanIdentity]*planRecord, len(judged)), seriesPlans: uint64(len(judged))}
		period.series[identity] = series
		period.seriesPlans += series.seriesPlans
		if group.series[identity] == 0 {
			group.held += uint64(len(identity)) + seriesEntryBytes
		}
		group.series[identity]++
	}
	filed, revised := false, false
	for index, plan := range judged {
		current, still := group.plans[plan.Identity]
		if !still {
			continue
		}
		if current.Revision != plan.Revision {
			// Judged by the levels the Plan had before it was held with
			// another revision: not its record, and a period the Hold did
			// not mark - one begun after it - read PARTIAL by it all the same.
			period.markPlan(plan.Identity, PeriodPartialPlanChanged)
			revised = true
			continue
		}
		filed = true
		at := pointAt{value: point.Value, eventMs: point.EventTimeMs, crossed: crossings[index]}
		record := series.plans[plan.Identity]
		if record == nil {
			record = &planRecord{last: at, bytes: recordBytes(plan.Levels)}
			series.plans[plan.Identity] = record
			group.held += record.bytes
		} else if at.eventMs >= record.last.eventMs {
			record.last = at
		}
		if !record.crossing && slices.Contains(at.crossed, true) {
			record.first, record.crossing = at, true
			early := point
			early.Labels = slices.Clone(point.Labels)
			buckets.sendEarly(EarlyPoint{QueryGroup: queryGroup, Plan: plan.Identity, PeriodStart: start, record: record,
				Point: early, Crossed: slices.Clone(at.crossed), Held: plan})
		}
	}
	switch {
	case filed:
		period.latestCreateMs = max(period.latestCreateMs, point.CreateTimeMs)
		return AddAccepted
	case revised:
		return AddPlanRevised
	}
	buckets.notHeld.Add(1)
	return AddNotHeld
}

// Take hands over the group's period starting at periodStart as it closes:
// each Plan's records of its series, by series identity, why the group
// reads it PARTIAL and why a Plan does of its own. The period and every one
// before it are closed from now on - a point of them is late_after_close -
// and what they held of the share is given back; a period before it never
// handed over is counted passed over. The input is kept until the period is
// committed (Commit, or a Hold past it): taken again - a Slot retried after
// its attempt failed - it is the same input, which its callers do not
// change. false when the group is not held or the period was handed over
// and committed; a period with no point is handed over empty.
func (buckets *PeriodBuckets) Take(queryGroup execution.QueryGroupIdentity, periodStart int64) (PeriodInput, bool) {
	return buckets.TakeFor(queryGroup, periodStart, nil)
}

// SlotPlan is a Plan as the Slot that reads a period froze it, for TakeFor to
// compare with what the group's buckets hold of it: its held revision
// (HeldRevision), its query facts - the realtime input it is read from among
// them - and its target. They are what a point of it is filed, read and
// admitted by: a Plan held by any other of them, or not held at all, had its
// points filed by another Plan than the one that reads them.
type SlotPlan struct {
	Identity execution.PlanIdentity
	Revision string
	Facts    execution.QueryPlanFacts
	Target   string
}

// TakeFor is Take for the Slot that froze slotPlans: a Plan the group is not
// held for when the period is handed over reads it PARTIAL
// (PeriodPartialPlanAdded), and one it is held for otherwise than the Slot
// froze it reads it PARTIAL too (PeriodPartialPlanChanged) - whichever of the
// Slot's read and the group's holding again for those Plans comes first
// (realtimeruntime's in-place holding runs beside the Slot). Compared under
// the group's lock with the handing over, and kept with the input: the period
// taken again is read as it was.
func (buckets *PeriodBuckets) TakeFor(queryGroup execution.QueryGroupIdentity, periodStart int64, slotPlans []SlotPlan) (PeriodInput, bool) {
	group := buckets.group(queryGroup)
	if group == nil {
		return PeriodInput{}, false
	}
	group.mu.Lock()
	defer group.mu.Unlock()
	if periodStart < group.closedBefore {
		input, kept := group.taken[periodStart]
		return input, kept
	}
	group.closedBefore = periodStart + int64(execution.RealtimePeriodSeconds)
	input := PeriodInput{Start: periodStart, Records: map[execution.PlanIdentity][]PeriodRecord{}}
	var own map[execution.PlanIdentity]string
	observed := uint64(0)
	for start, period := range group.periods {
		if start > periodStart {
			continue
		}
		if start == periodStart {
			observed = period.seriesPlans
			if period.refused != nil {
				observed += period.refused.estimate()
			}
			input.Partial = period.partial
			input.Records = period.records()
			input.selected = period.selected
			input.LatestCreateTimeMs = period.latestCreateMs
			own = period.planPartial
		} else {
			buckets.passedOver.Add(1)
			for _, series := range period.series {
				buckets.recordsOver.Add(uint64(len(series.plans)))
			}
		}
		for identity, series := range period.series {
			for _, record := range series.plans {
				group.held -= record.bytes
			}
			group.leave(period, identity)
		}
		delete(group.periods, start)
	}
	// What the period handed over filed and refused, nothing for a period
	// no point came to.
	group.observed[group.observedNext] = observed
	group.observedNext = (group.observedNext + 1) % seriesPlansObservedPeriods
	group.observedCount = min(group.observedCount+1, seriesPlansObservedPeriods)
	for plan := range group.plans {
		reason := own[plan]
		if mark, marked := group.planPartial[plan]; reason == "" && marked && periodStart < mark.before {
			reason = mark.reason
		}
		if reason != "" {
			if input.PlanPartial == nil {
				input.PlanPartial = make(map[execution.PlanIdentity]string)
			}
			input.PlanPartial[plan] = reason
		}
	}
	for _, plan := range slotPlans {
		reason := ""
		held, kept := group.plans[plan.Identity]
		switch {
		case !kept:
			reason = PeriodPartialPlanAdded
		case !sameHolding(held, plan):
			reason = PeriodPartialPlanChanged
		}
		if reason == "" || input.PlanPartial[plan.Identity] != "" {
			continue
		}
		if input.PlanPartial == nil {
			input.PlanPartial = make(map[execution.PlanIdentity]string)
		}
		input.PlanPartial[plan.Identity] = reason
	}
	for plan, mark := range group.planPartial {
		if mark.before <= group.closedBefore {
			delete(group.planPartial, plan)
		}
	}
	group.taken[periodStart] = input
	return input, true
}

// sameHolding is whether held is the Plan as the Slot froze it (SlotPlan).
func sameHolding(held HeldPlan, plan SlotPlan) bool {
	if held.Revision != plan.Revision || held.Facts.QueryRevision != plan.Facts.QueryRevision {
		return false
	}
	if (held.Facts.Realtime == nil) != (plan.Facts.Realtime == nil) ||
		(held.Facts.Realtime != nil && *held.Facts.Realtime != *plan.Facts.Realtime) {
		return false
	}
	return SlotPlanTarget(held.Compiled) == plan.Target
}

// SlotPlanTarget is a compiled Plan's target as SlotPlan compares it: its
// target scope encoded, "" for none.
func SlotPlanTarget(compiled *strategy.CompiledPlan) string {
	if compiled == nil || compiled.TargetScope() == nil {
		return ""
	}
	encoded, err := json.Marshal(compiled.TargetScope())
	if err != nil {
		return "unencodable"
	}
	return string(encoded)
}

// Commit says the group's period starting at periodStart, and every one
// before it, was committed: what Take kept of them is let go of.
func (buckets *PeriodBuckets) Commit(queryGroup execution.QueryGroupIdentity, periodStart int64) {
	group := buckets.group(queryGroup)
	if group == nil {
		return
	}
	group.mu.Lock()
	defer group.mu.Unlock()
	group.committedThrough = max(group.committedThrough, periodStart+int64(execution.RealtimePeriodSeconds))
	for start := range group.taken {
		if start <= periodStart {
			delete(group.taken, start)
		}
	}
}

// UncommittedFrom is the start of the group's first period not committed:
// the later of where it was taken over from and past the latest period a
// Slot said committed. False for a group not held.
func (buckets *PeriodBuckets) UncommittedFrom(queryGroup execution.QueryGroupIdentity) (time.Time, bool) {
	group := buckets.group(queryGroup)
	if group == nil {
		return time.Time{}, false
	}
	group.mu.Lock()
	defer group.mu.Unlock()
	return time.Unix(max(group.committedBefore, group.committedThrough), 0), true
}

// Early is the queue of early points (016 section 3.4).
func (buckets *PeriodBuckets) Early() <-chan EarlyPoint { return buckets.early }

// NoteEarly notes on plan's record of the series identity in the group's
// period starting at periodStart the event written early for it, so the
// period hands it over with the record. false, and nothing noted, when the
// period is handed over already, the record is not one of a point that
// crossed, or it has an event noted.
func (buckets *PeriodBuckets) NoteEarly(queryGroup execution.QueryGroupIdentity, plan execution.PlanIdentity,
	periodStart int64, identity string, event EarlyEvent) bool {
	group := buckets.group(queryGroup)
	if group == nil || event.EventID == "" {
		return false
	}
	group.mu.Lock()
	defer group.mu.Unlock()
	// A period handed over is no bucket: Take let it and every one before
	// it go.
	period := group.periods[periodStart]
	if period == nil || period.series[identity] == nil {
		return false
	}
	record := period.series[identity].plans[plan]
	if record == nil || !record.crossing || record.early != nil {
		return false
	}
	record.early = &event
	return true
}

// metricOf is the metric the buckets hold plan of the group for, empty for
// a Plan or a group they do not hold.
func (buckets *PeriodBuckets) metricOf(queryGroup execution.QueryGroupIdentity, plan execution.PlanIdentity) string {
	group := buckets.group(queryGroup)
	if group == nil {
		return ""
	}
	group.mu.Lock()
	defer group.mu.Unlock()
	return group.plans[plan].Metric
}

// heldPlan is the Plan the group's buckets hold plan at, false when they
// hold no such Plan.
func (buckets *PeriodBuckets) heldPlan(queryGroup execution.QueryGroupIdentity, plan execution.PlanIdentity) (HeldPlan, bool) {
	group := buckets.group(queryGroup)
	if group == nil {
		return HeldPlan{}, false
	}
	group.mu.Lock()
	defer group.mu.Unlock()
	held, ok := group.plans[plan]
	return held, ok
}

// seriesPlansObservedPeriods is how many of a group's last periods
// SeriesPlansObserved is the most of (016 B9 section 4).
const seriesPlansObservedPeriods = 10

// SeriesPlansObserved is the most (series, Plan) records the group's last
// periods handed over filed or refused - Σ, the records a Slot would read
// had nothing been refused (016 B9 section 11, 3a): taken in a period, its
// records; refused, every (series, Plan) its points came for, counted once
// however many came, estimated. False for a group that handed over no period
// yet.
func (buckets *PeriodBuckets) SeriesPlansObserved(queryGroup execution.QueryGroupIdentity) (uint64, bool) {
	buckets.mu.Lock()
	group := buckets.groups[queryGroup]
	buckets.mu.Unlock()
	if group == nil {
		return 0, false
	}
	group.mu.Lock()
	defer group.mu.Unlock()
	most := uint64(0)
	for index := range group.observedCount {
		most = max(most, group.observed[index])
	}
	return most, group.observedCount > 0
}

// SeriesPlansObservedByGroup is SeriesPlansObserved of every group that
// handed over a period, the groups that did not left out.
func (buckets *PeriodBuckets) SeriesPlansObservedByGroup() map[execution.QueryGroupIdentity]uint64 {
	buckets.mu.Lock()
	groups := make([]execution.QueryGroupIdentity, 0, len(buckets.groups))
	for group := range buckets.groups {
		groups = append(groups, group)
	}
	buckets.mu.Unlock()
	observed := make(map[execution.QueryGroupIdentity]uint64, len(groups))
	for _, group := range groups {
		if most, known := buckets.SeriesPlansObserved(group); known {
			observed[group] = most
		}
	}
	return observed
}

// HeldBytes is what the group's buckets hold of its share; zero for a
// group not held.
func (buckets *PeriodBuckets) HeldBytes(queryGroup execution.QueryGroupIdentity) uint64 {
	group := buckets.group(queryGroup)
	if group == nil {
		return 0
	}
	group.mu.Lock()
	defer group.mu.Unlock()
	return group.held
}

// Stats is the buckets' counts.
func (buckets *PeriodBuckets) Stats() BucketStats {
	return BucketStats{EarlyDropped: buckets.earlyDropped.Load(), JudgeFailed: buckets.judgeFailed.Load(),
		NotHeld: buckets.notHeld.Load(), PeriodsPassedOver: buckets.passedOver.Load(), RecordsPassedOver: buckets.recordsOver.Load()}
}

func (buckets *PeriodBuckets) group(queryGroup execution.QueryGroupIdentity) *groupBuckets {
	buckets.mu.RLock()
	defer buckets.mu.RUnlock()
	return buckets.groups[queryGroup]
}

// sendEarly hands point to the early queue, or counts it dropped when the
// queue is full: never waiting, as Add does no blocking.
func (buckets *PeriodBuckets) sendEarly(point EarlyPoint) {
	select {
	case buckets.early <- point:
	default:
		buckets.earlyDropped.Add(1)
		if buckets.observeEarly != nil {
			buckets.observeEarly(observability.RealtimeEarlyQueueFull)
		}
	}
}

// openBefore is the periods of the group before periodStart whose State is
// not committed, in order: from the first it was held uncommitted from
// (Hold), or past the latest a Slot said committed (Commit). false when the
// group is not held, or was held with none known committed - any may be
// open.
func (buckets *PeriodBuckets) openBefore(queryGroup execution.QueryGroupIdentity, periodStart int64) ([]int64, bool) {
	group := buckets.group(queryGroup)
	if group == nil {
		return nil, false
	}
	group.mu.Lock()
	from := max(group.committedBefore, group.committedThrough)
	group.mu.Unlock()
	if from <= 0 {
		return nil, false
	}
	var open []int64
	for start := from; start < periodStart; start += int64(execution.RealtimePeriodSeconds) {
		open = append(open, start)
	}
	return open, true
}

// leave takes identity out of period, giving back its entry when it is
// filed in no other open period. Caller holds group.mu.
func (group *groupBuckets) leave(period *periodBucket, identity string) {
	if series := period.series[identity]; series != nil {
		period.seriesPlans -= series.seriesPlans
	}
	delete(period.series, identity)
	if group.series[identity]--; group.series[identity] <= 0 {
		delete(group.series, identity)
		group.held -= uint64(len(identity)) + seriesEntryBytes
	}
}

// records is each Plan's records of the period's series, by series
// identity: the first point to cross a level, else the last.
func (period *periodBucket) records() map[execution.PlanIdentity][]PeriodRecord {
	identities := make([]string, 0, len(period.series))
	for identity := range period.series {
		identities = append(identities, identity)
	}
	sort.Strings(identities)
	records := make(map[execution.PlanIdentity][]PeriodRecord)
	for _, identity := range identities {
		series := period.series[identity]
		for plan, record := range series.plans {
			at := record.last
			if record.crossing {
				at = record.first
			}
			records[plan] = append(records[plan], PeriodRecord{
				Point: realtimeinput.Point{Metric: series.metric, Value: at.value, EventTimeMs: at.eventMs,
					Labels: slices.Clone(series.labels)},
				Crossed: slices.Clone(at.crossed),
				Early:   cloneEarly(record.early),
			})
		}
	}
	return records
}

// cloneEarly is a copy of event, nil for none: a record handed over shares
// nothing with the buckets.
func cloneEarly(event *EarlyEvent) *EarlyEvent {
	if event == nil {
		return nil
	}
	copied := *event
	return &copied
}

// recordBytes is what a Plan's record of a series in a period holds: its
// fixed part and a part for each of the Plan's levels.
func recordBytes(levels int) uint64 {
	return planPeriodBytes + levelPeriodBytes*uint64(levels)
}

// markPlan has plan read PARTIAL, for reason, every period beginning
// before before, keeping the reason of a mark that still covers an open
// period. Caller holds group.mu.
func (group *groupBuckets) markPlan(plan execution.PlanIdentity, before int64, reason string) {
	mark, marked := group.planPartial[plan]
	if marked && mark.before > group.closedBefore {
		mark.before = max(mark.before, before)
	} else {
		mark = planPartialMark{before: before, reason: reason}
	}
	group.planPartial[plan] = mark
}

// markPlan has plan read the period PARTIAL, for reason, keeping a reason
// it already has.
func (period *periodBucket) markPlan(plan execution.PlanIdentity, reason string) {
	if period.planPartial == nil {
		period.planPartial = make(map[execution.PlanIdentity]string)
	}
	if period.planPartial[plan] == "" {
		period.planPartial[plan] = reason
	}
}

// periodOf is the start, in Unix seconds, of the period eventMs falls in.
func periodOf(eventMs int64) int64 {
	seconds := eventMs / 1000
	if eventMs < 0 && eventMs%1000 != 0 {
		seconds--
	}
	period := int64(execution.RealtimePeriodSeconds)
	start := seconds - seconds%period
	if seconds < 0 && seconds%period != 0 {
		start -= period
	}
	return start
}

var _ Buckets = (*PeriodBuckets)(nil)
