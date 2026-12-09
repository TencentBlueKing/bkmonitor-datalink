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
	"encoding/json"
	"sort"
	"time"
)

// Capacity is one replica's answer to "how close am I to my limits".
//
// It travels in the replica's snapshot rather than being read back out of the
// time series database. The page then reports occupancy from the same read that
// produces the verdict, with no dependency on collection having happened, and
// it is right on a deployment that was started a minute ago.
type Capacity struct {
	// PermitsHeld and PermitBudget are an instant. They answer "is anything
	// running right now", not "was the budget full", which is what PermitSeconds
	// is for -- a scrape or a page load lands at an arbitrary moment, and a
	// level read at an arbitrary moment says nothing about the interval.
	PermitsHeld  int `json:"permits_held"`
	PermitBudget int `json:"permit_budget"`
	// PermitsPeak is the most permits held at once in the last minute: how
	// close the work came to PermitBudget, which neither the instant nor the
	// mean can say.
	PermitsPeak int `json:"permits_peak"`
	// PermitSeconds is cumulative permit-hold time. Two reads of it divided by
	// the wall time between them give the mean number of permits occupied, which
	// is the number the budget is meant to be compared against.
	PermitSeconds float64 `json:"permit_seconds"`
	// Waiting is callers queued for a permit. Non-zero means the budget is the
	// constraint right now; zero does not mean it has room to spare, because a
	// caller admitted immediately never appears here.
	Waiting     int `json:"waiting"`
	QueueBudget int `json:"queue_budget"`
	// PermitAcquires and PermitWaits are cumulative: callers that asked for a
	// query permit, and those that did not get one immediately.
	//
	// They are here because neither number above can answer whether the budget
	// is the constraint. A caller queueing behind a full budget and then being
	// granted happens inside one read interval, so Waiting is zero at almost
	// every instant anyone looks, and PermitsHeld reports whichever phase of the
	// evaluation cycle the read landed in. A reader with only those two concludes
	// there is headroom on a deployment where most queries wait -- a conclusion
	// drawn from instruments that cannot see the state being ruled out.
	//
	// Counted at one point over one population, so waits over acquires is a
	// share rather than a ratio between two different things.
	PermitAcquires uint64 `json:"permit_acquires"`
	PermitWaits    uint64 `json:"permit_waits"`
	MemoryUsed     uint64 `json:"memory_used_bytes,omitempty"`
	MemoryLimit    uint64 `json:"memory_limit_bytes,omitempty"`
	MemorySource   string `json:"memory_source,omitempty"`
	// MemoryLimitHits and MemoryOOMKills are the container's own account of
	// having reached the memory limit, as opposed to a ratio somebody has to
	// judge. The operator set the limit; these say whether the process ran into
	// it, so "is memory enough" has an answer nobody has to pick a threshold
	// for.
	MemoryLimitHits uint64 `json:"memory_limit_hits,omitempty"`
	MemoryOOMKills  uint64 `json:"memory_oom_kills,omitempty"`
	// MemoryLimitKnown and ThrottledKnown say the counters above were actually
	// read.
	//
	// Without them a zero means two different things -- "this container never
	// reached its limit" and "these files were not readable here" -- and the
	// page would answer the capacity question most confidently in exactly the
	// case where it measured nothing. A deployment outside a container, or on a
	// cgroup layout this build does not handle, would read as comfortably
	// within its limits.
	MemoryLimitKnown bool `json:"memory_limit_known,omitempty"`
	ThrottledKnown   bool `json:"throttled_known,omitempty"`
	// ThrottledSeconds separates "busy" from "not allowed to run". A process
	// sitting at its CPU quota and an idle one being held back are identical in
	// any busy-time measure, and only this tells them apart.
	ThrottledSeconds float64 `json:"throttled_seconds,omitempty"`
	// CPUSeconds is cumulative CPU time this replica consumed. Two reads of it
	// give cores in use, which is the only thing that makes the core count
	// below readable: a limit with no measured load beside it says the same to
	// a container using half a core and one using seven.
	CPUSeconds float64 `json:"cpu_seconds,omitempty"`
	CPUCores   int     `json:"cpu_cores,omitempty"`
	// CPUSource says where the core count came from, the way MemorySource does
	// for memory -- and it matters more, because every ceiling below is derived
	// from it. A process that failed to read the container's quota sizes itself
	// for the host, and then reports a whole table of ceilings that look
	// authoritative and are several times too large. Without this the page has
	// no way to tell that apart from a correctly sized deployment.
	CPUSource string `json:"cpu_source,omitempty"`
	// Budgets are the derived per-Slot ceilings, keyed the way rejections are
	// labelled so a rejection can be read against the limit it hit. They are
	// per-Slot caps rather than a pool, so the honest reading is how close the
	// largest Slot came -- never a utilization ratio.
	Budgets map[string]uint64 `json:"budgets,omitempty"`
	// Rejections counts admission refusals per budget since the process
	// started. Zero across the board is the useful common case: it says no
	// budget is the thing holding this deployment back.
	Rejections map[string]uint64 `json:"rejections,omitempty"`
	// Rotation says whether this replica is still getting round every object it
	// owns, and how long that takes. An object list can say an object is
	// degraded; only this says an object is never reached.
	Rotation *Rotation `json:"rotation,omitempty"`
	// Pulled is how much this replica actually read. Absent on a replica that
	// does not report it.
	Pulled *SeriesPull `json:"pulled,omitempty"`
	// Shape is the scheduler shape this replica runs under and the work it
	// measured beside it. Absent before the first derivation.
	Shape *SchedulerShape `json:"scheduler_shape,omitempty"`
}

// SchedulerShape is one replica's query budget, execution slots and queues as
// it last derived them (config.DeriveSchedulerShape) - the permits and slots
// from the ceiling its memory set, the queues from the work it owns - beside
// the work it measured: the peaks, the hold and the execution length. The
// measurements size nothing but the queues; they are here so a reader sees
// how far the work is from the bounds.
type SchedulerShape struct {
	Replica                string    `json:"replica,omitempty"`
	DerivedAt              time.Time `json:"derived_at"`
	Applied                bool      `json:"applied"`
	ProcessQueryPermits    int       `json:"process_query_permits"`
	RecoveryQueryPermits   int       `json:"recovery_query_permits"`
	ActiveExecutions       int       `json:"active_executions"`
	ReadyQueueCapacity     int       `json:"ready_queue_capacity"`
	RecoveryQueueCapacity  int       `json:"recovery_queue_capacity"`
	ActiveExecutionCeiling int       `json:"active_execution_ceiling"`
	PeakQueriesPerSecond   float64   `json:"peak_queries_per_second"`
	ReplayQueriesPerSecond float64   `json:"replay_queries_per_second"`
	PeakSlotsPerSecond     float64   `json:"peak_slots_per_second"`
	HoldMillis             int64     `json:"hold_ms"`
	ExecutionMillis        int64     `json:"execution_ms"`
	OwnedQueryGroups       int       `json:"owned_query_groups"`
	// PostQueryTailMillis is the measured post-query tail the replica's query
	// deadlines are sized from (its live reserve) - from a Slot's query
	// returning, for a Slot read in slices its last slice returning, to the
	// Slot returning; zero before any.
	PostQueryTailMillis int64 `json:"post_query_tail_ms"`
	// LiveReserveFallbacks counts queries that ran under the frozen reserve
	// because the live one left them no time; TightQueryGroups and
	// TightStrategies are the groups that did so in the last hour, and their
	// strategies. A warning, not a refusal: they keep running.
	LiveReserveFallbacks uint64 `json:"live_reserve_fallbacks"`
	// LiveReserveOverruns counts Slots that returned after their completion
	// deadline: the other direction of the percentile's trade, up to one in
	// a hundred long-query Slots retrying where the fixed reserve absorbed
	// them.
	LiveReserveOverruns uint64        `json:"live_reserve_overruns"`
	TightQueryGroups    []string      `json:"tight_query_groups,omitempty"`
	TightStrategies     []StrategyRef `json:"tight_strategies,omitempty"`
}

// MarshalJSON keeps a measured zero on the wire. throttled_seconds and
// memory_limit_hits are omitted while zero, which is right when nothing was
// read and wrong when the flag beside them says something was: a reader told
// "measured" and handed no value cannot tell "never throttled" from a field
// this build does not send. The outer fields shadow the embedded ones of the
// same name, and decoding needs no counterpart. memory_oom_kills keeps its
// omission: no flag says it was read, and cgroup v1 has no kill count.
func (capacity Capacity) MarshalJSON() ([]byte, error) {
	type wire Capacity
	return json.Marshal(struct {
		wire
		ThrottledSeconds *float64 `json:"throttled_seconds,omitempty"`
		MemoryLimitHits  *uint64  `json:"memory_limit_hits,omitempty"`
	}{
		wire:             wire(capacity),
		ThrottledSeconds: measured(capacity.ThrottledKnown, capacity.ThrottledSeconds),
		MemoryLimitHits:  measured(capacity.MemoryLimitKnown, capacity.MemoryLimitHits),
	})
}

// measured is a counter as the wire carries it: present whenever it was read,
// even at zero, and otherwise present only when it is not zero, as before.
func measured[T float64 | uint64](known bool, value T) *T {
	if !known && value == 0 {
		return nil
	}
	return &value
}

// Rotation is one pass of the dispatcher over everything a replica owns.
//
// One generation is one rotation: the walk considers every owned object exactly
// once before it finishes. So "did everything get a turn" has an answer, and
// "how long does a full turn take" is the number an alert on coverage needs --
// the one §11 asked for and nothing measured.
type Rotation struct {
	// Completed counts rotations that reached every owned object. Truncated
	// counts those cut short, usually by a full ready queue. A deployment whose
	// truncated count climbs while completed does not is one that has stopped
	// covering its objects, which no per-object signal reports.
	Completed uint64 `json:"completed"`
	Truncated uint64 `json:"truncated"`
	// Offered and Queued count objects: how many the walk reached, and how many
	// of those got a place. Deferred counts turn-aways instead, and the same
	// object turned away on ten passes counts ten times -- that repetition is
	// the signal, because a deferral is not a failure but a deferral that keeps
	// happening is an object nothing will reach.
	Offered  uint64 `json:"offered"`
	Queued   uint64 `json:"queued"`
	Deferred uint64 `json:"deferred"`
	// DeferredQueueFull and DeferredNotBetter split that total by the branch
	// that produced it. They are different conditions with opposite answers,
	// and the page was telling a reader to grow a queue for a number that is
	// mostly the one more room cannot change.
	//
	// QueueFull is the ready queue having no place. The walk stops there, so
	// every object behind this one goes unoffered on the same pass -- which is
	// also what drives Truncated -- and more room does change it.
	//
	// NotBetter is the recovery queue being full of objects all due sooner than
	// this one. The dispatcher's own comment at that branch calls it "a
	// decision, not a lack of room": the queue is doing its job, and this object
	// is genuinely next in line rather than starved.
	DeferredQueueFull uint64 `json:"deferred_queue_full"`
	DeferredNotBetter uint64 `json:"deferred_not_better"`
	// LastSeconds is how long the most recent completed rotation took. It is an
	// instant, not an average: a rotation either finished or it did not, and
	// averaging the two would describe neither.
	LastSeconds float64 `json:"last_seconds"`
}

// fold adds one replica's rotation into the deployment's.
//
// A named method rather than a run of assignments inside the aggregation loop,
// for the reason the worker's coverage handoff is a named function: this is a
// hand-written field-by-field copy, and a count added to the struct and
// forgotten here arrives on the page as a zero -- indistinguishable from a
// deployment where it never happened. Named, it can be executed on its own and
// checked field by field without anyone writing the list a second time.
//
// Counts add. LastSeconds does not: it is one rotation's duration, and summing
// two replicas' would report a rotation neither of them ran.
func (rotation *Rotation) fold(other Rotation) {
	if rotation == nil {
		return
	}
	rotation.Completed += other.Completed
	rotation.Truncated += other.Truncated
	rotation.Offered += other.Offered
	rotation.Queued += other.Queued
	rotation.Deferred += other.Deferred
	rotation.DeferredQueueFull += other.DeferredQueueFull
	rotation.DeferredNotBetter += other.DeferredNotBetter
	if other.LastSeconds > rotation.LastSeconds {
		rotation.LastSeconds = other.LastSeconds
	}
}

// CapacityView is the deployment's capacity as the page receives it.
//
// Occupancy is summed because the permits are per replica and the work is
// spread over them; the ceilings are reported as one value because every
// replica derives them from the same container shape, and a replica that
// disagrees is reported rather than averaged away.
//
// A summed value and the ceiling it is read against say which they are in
// their names - _total and _per_replica - because the object is read raw as
// well as through the page: one reader divided the summed memory by one
// replica's limit and reported a deployment at a quarter of its memory as
// nearly full. MemoryUsedShareMax is that ratio done per replica.
type CapacityView struct {
	Replicas     int `json:"replicas"`
	PermitsHeld  int `json:"permits_held_total"`
	PermitBudget int `json:"permit_budget_per_replica"`
	// PermitsPeak is the replicas' last-minute peaks added up. Each replica's
	// peak may fall in a different second, so the sum is at most what the
	// deployment held at once, never less; it is read against
	// permit_budget_total.
	PermitsPeak   int     `json:"permits_peak_total"`
	PermitSeconds float64 `json:"permit_seconds"`
	Waiting       int     `json:"waiting_total"`
	QueueBudget   int     `json:"queue_budget_per_replica"`
	// PermitAcquires and PermitWaits are the only pair here that can answer
	// whether the permit budget is the constraint. PermitsHeld and Waiting are
	// instants, and a caller queueing behind a full budget and then being
	// granted begins and ends between two reads -- so Waiting is zero at almost
	// every moment anyone looks, and a page ruling out saturation from it is
	// ruling it out with an instrument that cannot see it.
	PermitAcquires   uint64            `json:"permit_acquires"`
	PermitWaits      uint64            `json:"permit_waits"`
	MemoryUsed       uint64            `json:"memory_used_bytes_total,omitempty"`
	MemoryLimit      uint64            `json:"memory_limit_bytes_per_replica,omitempty"`
	MemorySource     string            `json:"memory_source,omitempty"`
	MemoryLimitHits  uint64            `json:"memory_limit_hits,omitempty"`
	MemoryOOMKills   uint64            `json:"memory_oom_kills,omitempty"`
	MemoryLimitKnown bool              `json:"memory_limit_known,omitempty"`
	ThrottledKnown   bool              `json:"throttled_known,omitempty"`
	ThrottledSeconds float64           `json:"throttled_seconds,omitempty"`
	CPUSeconds       float64           `json:"cpu_seconds_total,omitempty"`
	CPUCores         int               `json:"cpu_cores_per_replica,omitempty"`
	CPUSource        string            `json:"cpu_source,omitempty"`
	Budgets          map[string]uint64 `json:"budgets,omitempty"`
	Rejections       map[string]uint64 `json:"rejections,omitempty"`
	// Rotation is summed across replicas for the counts and reported as the
	// slowest for the duration: a deployment covers its objects only as fast as
	// its slowest replica gets round its own share.
	Rotation *Rotation `json:"rotation,omitempty"`
	// Pulled adds up across replicas: the work is split between them, so what
	// the deployment read is what its replicas read.
	Pulled *SeriesPull `json:"pulled,omitempty"`
	// PermitBudgetTotal and QueueBudgetTotal add up the replicas' budgets in
	// force: each replica sizes its own from the work it owns, so they differ
	// by design and are summed, not held to one value. Shapes is each
	// replica's derivation, in replica order.
	PermitBudgetTotal int              `json:"permit_budget_total"`
	QueueBudgetTotal  int              `json:"queue_budget_total"`
	Shapes            []SchedulerShape `json:"scheduler_shapes,omitempty"`
	// Disagreement names ceilings the replicas do not agree on. Two replicas
	// running different limits is a real condition -- a half-finished rollout --
	// and averaging it would hide exactly the thing worth seeing.
	Disagreement []string `json:"disagreement,omitempty"`

	// MemoryUsedShareMax is the largest share of its own memory limit any
	// replica that knows its limit is using, and MemoryUsedShareMaxReplica
	// which replica. Absent when no replica knows its limit.
	MemoryUsedShareMax        float64 `json:"memory_used_share_max,omitempty"`
	MemoryUsedShareMaxReplica string  `json:"memory_used_share_max_replica,omitempty"`
}

// MarshalJSON keeps a measured zero on the wire, for the same reason as
// Capacity's: the deployment's throttled_known and memory_limit_known each
// hold only when every replica measured, and then the summed count is a
// reading even when it is zero.
func (capacity CapacityView) MarshalJSON() ([]byte, error) {
	type wire CapacityView
	return json.Marshal(struct {
		wire
		ThrottledSeconds *float64 `json:"throttled_seconds,omitempty"`
		MemoryLimitHits  *uint64  `json:"memory_limit_hits,omitempty"`
	}{
		wire:             wire(capacity),
		ThrottledSeconds: measured(capacity.ThrottledKnown, capacity.ThrottledSeconds),
		MemoryLimitHits:  measured(capacity.MemoryLimitKnown, capacity.MemoryLimitHits),
	})
}

func aggregateCapacity(view *View, snapshots []Snapshot) {
	capacity := CapacityView{Budgets: map[string]uint64{}, Rejections: map[string]uint64{}}
	disagreed := map[string]struct{}{}
	for _, snapshot := range snapshots {
		facts := snapshot.Capacity
		if facts == nil {
			continue
		}
		capacity.Replicas++
		capacity.PermitsHeld += facts.PermitsHeld
		capacity.PermitsPeak += facts.PermitsPeak
		capacity.PermitSeconds += facts.PermitSeconds
		capacity.Waiting += facts.Waiting
		capacity.PermitAcquires += facts.PermitAcquires
		capacity.PermitWaits += facts.PermitWaits
		capacity.MemoryUsed += facts.MemoryUsed
		capacity.ThrottledSeconds += facts.ThrottledSeconds
		capacity.CPUSeconds += facts.CPUSeconds
		// Summed, like the throttling: reaching the limit is something each
		// container does on its own, and a deployment where one replica keeps
		// hitting it is a deployment hitting it. Averaging would divide one
		// replica's trouble by the replicas that are fine.
		capacity.MemoryLimitHits += facts.MemoryLimitHits
		capacity.MemoryOOMKills += facts.MemoryOOMKills
		// Ceilings are per replica and expected to be identical. The first one
		// seen sets the value; a later one that differs is named rather than
		// silently overwritten.
		setCeiling := func(name string, current *int, seen int) {
			if capacity.Replicas == 1 {
				*current = seen
				return
			}
			if *current != seen {
				disagreed[name] = struct{}{}
			}
		}
		// The permit budget is each replica's share of its own memory and the
		// queue budget follows the work it owns, so replicas can differ:
		// summed, and the largest kept under the per-replica names for the
		// readers that still use them.
		capacity.PermitBudgetTotal += facts.PermitBudget
		capacity.QueueBudgetTotal += facts.QueueBudget
		capacity.PermitBudget, capacity.QueueBudget = max(capacity.PermitBudget, facts.PermitBudget), max(capacity.QueueBudget, facts.QueueBudget)
		if facts.Shape != nil {
			shape := *facts.Shape
			shape.Replica = snapshot.Replica
			capacity.Shapes = append(capacity.Shapes, shape)
		}
		setCeiling("cpu_cores_per_replica", &capacity.CPUCores, facts.CPUCores)
		// Two replicas at one share name the one whose name sorts first, so
		// the replica named does not follow the order the replicas were read.
		if facts.MemoryLimitKnown && facts.MemoryLimit > 0 {
			share := float64(facts.MemoryUsed) / float64(facts.MemoryLimit)
			if share > capacity.MemoryUsedShareMax || (share == capacity.MemoryUsedShareMax &&
				(capacity.MemoryUsedShareMaxReplica == "" || snapshot.Replica < capacity.MemoryUsedShareMaxReplica)) {
				capacity.MemoryUsedShareMax, capacity.MemoryUsedShareMaxReplica = share, snapshot.Replica
			}
		}
		if capacity.Replicas == 1 {
			capacity.MemoryLimit, capacity.MemorySource = facts.MemoryLimit, facts.MemorySource
			capacity.CPUSource = facts.CPUSource
			capacity.MemoryLimitKnown, capacity.ThrottledKnown = facts.MemoryLimitKnown, facts.ThrottledKnown
		} else {
			// Every replica has to have measured, because the counts are summed:
			// a replica that read nothing contributes a silent zero, and calling
			// the total "measured" would let one unreadable container make the
			// deployment look like it never reached its limits.
			capacity.MemoryLimitKnown = capacity.MemoryLimitKnown && facts.MemoryLimitKnown
			capacity.ThrottledKnown = capacity.ThrottledKnown && facts.ThrottledKnown
			if capacity.MemoryLimit != facts.MemoryLimit {
				disagreed["memory_limit_bytes_per_replica"] = struct{}{}
			}
			// Named even when the core counts agree. Two replicas that arrived
			// at the same number by different routes -- one reading the quota,
			// one falling back to the host it happens to share a size with --
			// are one node reschedule away from disagreeing, and only the
			// source says so.
			if capacity.CPUSource != facts.CPUSource {
				disagreed["cpu_source"] = struct{}{}
			}
		}
		for budget, ceiling := range facts.Budgets {
			if existing, seen := capacity.Budgets[budget]; seen && existing != ceiling {
				disagreed[budget] = struct{}{}
				continue
			}
			capacity.Budgets[budget] = ceiling
		}
		for budget, count := range facts.Rejections {
			capacity.Rejections[budget] += count
		}
		if facts.Pulled != nil {
			if capacity.Pulled == nil {
				capacity.Pulled = &SeriesPull{}
			}
			capacity.Pulled.Series += facts.Pulled.Series
			capacity.Pulled.Records += facts.Pulled.Records
		}
		if facts.Rotation != nil {
			if capacity.Rotation == nil {
				capacity.Rotation = &Rotation{}
			}
			capacity.Rotation.fold(*facts.Rotation)
		}
	}
	if capacity.Replicas == 0 {
		return
	}
	for name := range disagreed {
		capacity.Disagreement = append(capacity.Disagreement, name)
	}
	sort.Strings(capacity.Disagreement)
	view.Capacity = &capacity
}
