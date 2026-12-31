// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package scheduler

import (
	"context"
	"errors"
	"hash/fnv"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
)

const unavailableThreshold = 3

// QueryCooldownReentryWindow is how soon after leaving the pool an entry
// counts as a re-entry. A pool that is stable has next to none: a Query Group
// leaves on evidence -- a query that answered, or a query that changed -- and
// one that comes straight back is either a backend that answers now and then
// or an exit that had no business happening.
const QueryCooldownReentryWindow = 24 * time.Hour

// The pool events, closed. entered and reentered put a Query Group in the
// pool on this process's own failed queries; restored puts it back from its
// persisted record, after a restart or a change of owner, without counting
// an entry; extended is a failed probe. recovered and query_revision_changed
// take it out, each on its own evidence: a query that answered, and a query
// that is no longer the one that failed.
const (
	QueryCooldownEntered              = "entered"
	QueryCooldownReentered            = "reentered"
	QueryCooldownExtended             = "extended"
	QueryCooldownRestored             = "restored"
	QueryCooldownRecovered            = "recovered"
	QueryCooldownQueryRevisionChanged = "query_revision_changed"
)

// This is per owned Runner, not per frozen Slot. No history or timers; what
// outlives the Runner is its QueryCooldownRecord, when a store is attached.
type queryCooldownState struct {
	failures                   uint32
	lastSlot                   execution.SlotIdentity
	queryRevision              execution.QueryRevision
	scheduleRevision           execution.ScheduleRevision
	segmentStart               execution.EvaluationTime
	until, wakeAt, lastQueryAt time.Time
	// reason is why the latest failed query was unavailable, and targets
	// what that query had asked for (execution.RequestTargetsOf), nil where
	// the failure did not say.
	reason  execution.ReasonCode
	targets *observability.RequestTargetsFacts
	// timeouts is how many of the failures were the backend not answering
	// before the deadline (QUERY_TIMEOUT), and firstTimeoutAt when the first
	// of them was: what a reader of the pool needs to say "in it since T
	// after N timeouts". Both clear with the failures.
	timeouts       uint32
	firstTimeoutAt time.Time
	// cuts is how many of the failures were the backend's own cut
	// (noteRunFacts): what makes a re-entry one the cut caused
	// (reenteredAfterAnAnswer). It clears with the failures.
	cuts uint32
	// excusedUntil is the cooldown end (until) whose deciding round last had
	// its timeout excused for the Runner's own lateness, so each cooldown's
	// end excuses one round at most (queryCooldownExcusesItsOwnDelay).
	excusedUntil time.Time
}

// queryCooldownMemory is what the pool remembers across membership: since
// when the Query Group has been in it and how it got there, and its last
// exit, which is what makes the next entry a re-entry.
type queryCooldownMemory struct {
	enteredAt  time.Time
	source     string
	exitedAt   time.Time
	exitReason string
	reentries  uint32
	// lastProbe is the latest execution the pool let run, kept across the
	// exit it may have caused.
	lastProbe *observability.QueryCooldownProbe
	// runTimes are its latest answered normal run times, oldest first, and
	// ceiling the backend's cut its failures showed, both of the query
	// revision runRevision read in runParts parts, zero for whole
	// (query_cooldown_ceiling.go); probes its latest
	// deciding probes, and answeredInRow how many answered probes in a row
	// were held near the ceiling.
	runRevision   execution.QueryRevision
	runParts      int
	runTimes      []int64
	ceiling       int64
	probes        []observability.QueryCooldownProbe
	answeredInRow uint32
}

// QueryCooldownRecord is one Query Group's place in the pool as it is kept
// outside the process. Pool membership used to live in the Runner alone, so a
// restart emptied the pool and a change of owner dropped the Query Group from
// it, and both put it back through three more failed queries: in and out with
// no evidence either way. The record carries it across both. OwnerEpoch is
// the owner that wrote it, so an owner that has been replaced cannot write
// over its successor. A record whose Until is zero is not in the pool; it is
// kept for its last exit.
type QueryCooldownRecord struct {
	QueryGroup       execution.QueryGroupIdentity `json:"query_group"`
	OwnerEpoch       uint64                       `json:"owner_epoch"`
	EnteredAt        time.Time                    `json:"entered_at"`
	Until            time.Time                    `json:"until"`
	LastQueryAt      time.Time                    `json:"last_query_at"`
	Failures         uint32                       `json:"failures"`
	QueryRevision    execution.QueryRevision      `json:"query_revision,omitempty"`
	ScheduleRevision execution.ScheduleRevision   `json:"schedule_revision,omitempty"`
	SegmentStart     execution.EvaluationTime     `json:"segment_start,omitempty"`
	ExitedAt         time.Time                    `json:"exited_at"`
	ExitReason       string                       `json:"exit_reason,omitempty"`
	Reentries        uint32                       `json:"reentries,omitempty"`
	Reason           execution.ReasonCode         `json:"reason,omitempty"`
	// RequestTargets is what the latest failed query had asked for: the
	// table, field and space its reason is about, as the pages name them. A
	// record written before it existed has none, and reads as unknown.
	RequestTargets *observability.RequestTargetsFacts `json:"request_targets,omitempty"`
	// Timeouts and FirstTimeoutAt are the failures that were timeouts and
	// when the first of them was. A record written before they existed reads
	// as none, which is what it had.
	Timeouts       uint32    `json:"timeouts,omitempty"`
	FirstTimeoutAt time.Time `json:"first_timeout_at"`
	// Cuts is the failures that were the backend's own cut. A record written
	// before it existed reads as none, and its Query Group is decided as a
	// first entry is.
	Cuts uint32 `json:"cuts,omitempty"`
	// LastProbe is the latest execution the pool let run: what its answer
	// was, what budget it had and how long it took. A record written before
	// it existed has none.
	LastProbe *observability.QueryCooldownProbe `json:"last_probe,omitempty"`
	// RunQueryRevision, RunParts, RunTimesMillis and CeilingMillis are what its normal
	// executions showed of how long its query takes and where its backend
	// cuts it; Probes its latest deciding probes and AnsweredInRow the
	// answered ones in a row held near the ceiling. A record written before
	// they existed has none, and the Query Group leaves on an answer as it
	// did.
	RunQueryRevision execution.QueryRevision            `json:"run_query_revision,omitempty"`
	RunParts         int                                `json:"run_parts,omitempty"`
	RunTimesMillis   []int64                            `json:"run_times_ms,omitempty"`
	CeilingMillis    int64                              `json:"ceiling_ms,omitempty"`
	Probes           []observability.QueryCooldownProbe `json:"probes,omitempty"`
	AnsweredInRow    uint32                             `json:"answered_in_row,omitempty"`
}

// QueryCooldownKey is where a Query Group's record is kept under prefix. The
// store that writes it and the evidence read that shows it both build the key
// here, so the two cannot name different keys.
func QueryCooldownKey(prefix string, queryGroup execution.QueryGroupIdentity) string {
	return prefix + ":" + string(queryGroup)
}

// QueryCooldownStore keeps QueryCooldownRecords. A record that does not
// decode is no record (ErrQueryCooldownUndecodable): the Query Group starts
// outside the pool and is probed as before, never refused. A read that fails
// is read again on the Runner's next round, and the Runner writes nothing
// before a read succeeds. A save the store refuses because a later owner
// wrote the record is that owner's business, and nothing is retried.
type QueryCooldownStore interface {
	LoadQueryCooldown(ctx context.Context, queryGroup execution.QueryGroupIdentity) (QueryCooldownRecord, bool, error)
	SaveQueryCooldown(ctx context.Context, fence execution.OwnerFence, record QueryCooldownRecord) error
}

// ErrQueryCooldownUndecodable is a record that is there and does not decode.
// Reading it again gives the same bytes, so it is no record, and the next
// write may replace it; a read that failed is not that.
var ErrQueryCooldownUndecodable = errors.New("alarmd: query cooldown record does not decode")

// WithQueryCooldownStore keeps this Runner's pool membership in store.
func (runner *Runner) WithQueryCooldownStore(store QueryCooldownStore) *Runner {
	if runner != nil {
		runner.cooldownStore = store
	}
	return runner
}

// restoreQueryCooldown reads the persisted record on the Runner's first
// round that holds the Query Group: a Query Group in the pool comes back in it
// with the time it entered, and one that left keeps its last exit. A read
// that fails is made again on the next round, and until one succeeds nothing
// is written (saveQueryCooldown): the memory a failed read leaves is empty,
// and a write from it would replace the record under this owner's epoch -
// the entry time today, the re-entries zero, an entry counted that was not
// one - where the pool's identity is meant to survive restarts and owner
// changes. A record that does not decode is read as none, as before.
func (runner *Runner) restoreQueryCooldown(ctx context.Context, fence execution.OwnerFence) {
	runner.cooldownFence = fence
	if runner.cooldownLoaded {
		return
	}
	if runner.cooldownStore == nil {
		runner.cooldownLoaded = true
		return
	}
	record, found, err := runner.cooldownStore.LoadQueryCooldown(ctx, runner.queryGroup)
	if err != nil && !errors.Is(err, ErrQueryCooldownUndecodable) {
		return
	}
	runner.cooldownLoaded = true
	if err != nil || !found {
		return
	}
	memory := &runner.cooldownMemory
	memory.exitedAt, memory.exitReason, memory.reentries = record.ExitedAt, record.ExitReason, record.Reentries
	memory.lastProbe = record.LastProbe
	memory.runRevision, memory.runParts = record.RunQueryRevision, record.RunParts
	memory.runTimes, memory.ceiling = record.RunTimesMillis, record.CeilingMillis
	if !isBackendCut(memory.ceiling, memory.runTimes) {
		// Kept by a version that read an error or an outage as a cut.
		memory.ceiling = 0
	}
	memory.probes, memory.answeredInRow = record.Probes, record.AnsweredInRow
	if record.Until.IsZero() {
		return
	}
	runner.queryCooldown = queryCooldownState{failures: record.Failures, queryRevision: record.QueryRevision,
		scheduleRevision: record.ScheduleRevision, segmentStart: record.SegmentStart,
		until: record.Until, lastQueryAt: record.LastQueryAt, reason: record.Reason, targets: record.RequestTargets,
		timeouts: record.Timeouts, firstTimeoutAt: record.FirstTimeoutAt, cuts: record.Cuts}
	memory.enteredAt, memory.source = record.EnteredAt, QueryCooldownRestored
	runner.emitQueryCooldown(ctx, QueryCooldownRestored)
}

// saveQueryCooldown writes the pool state as it is now. Only on a change of
// it -- an entry, an extension, an exit, a probe brought forward -- so its
// cost is the pool's transitions, not its rounds.
func (runner *Runner) saveQueryCooldown(ctx context.Context) {
	if runner.cooldownStore == nil || runner.cooldownFence.OwnerEpoch == 0 || !runner.cooldownLoaded {
		return
	}
	state, memory := runner.queryCooldown, runner.cooldownMemory
	_ = runner.cooldownStore.SaveQueryCooldown(ctx, runner.cooldownFence, QueryCooldownRecord{
		QueryGroup: runner.queryGroup, OwnerEpoch: runner.cooldownFence.OwnerEpoch,
		EnteredAt: memory.enteredAt, Until: state.until, LastQueryAt: state.lastQueryAt, Failures: state.failures,
		QueryRevision: state.queryRevision, ScheduleRevision: state.scheduleRevision, SegmentStart: state.segmentStart,
		ExitedAt: memory.exitedAt, ExitReason: memory.exitReason, Reentries: memory.reentries, Reason: state.reason,
		RequestTargets: state.targets,
		Timeouts:       state.timeouts, FirstTimeoutAt: state.firstTimeoutAt, Cuts: state.cuts, LastProbe: memory.lastProbe,
		RunQueryRevision: memory.runRevision, RunParts: memory.runParts, RunTimesMillis: append([]int64(nil), memory.runTimes...),
		CeilingMillis: memory.ceiling, Probes: append([]observability.QueryCooldownProbe(nil), memory.probes...),
		AnsweredInRow: memory.answeredInRow,
	})
}

func (runner *Runner) clearQueryCooldown(ctx context.Context, event string) {
	if !runner.queryCooldown.until.IsZero() {
		runner.queryCooldown.until = time.Time{}
		runner.cooldownMemory.exitedAt, runner.cooldownMemory.exitReason = runner.now(), event
		runner.emitQueryCooldown(ctx, event)
		runner.queryCooldown = queryCooldownState{}
		runner.cooldownMemory.enteredAt, runner.cooldownMemory.source = time.Time{}, ""
		runner.saveQueryCooldown(ctx)
		return
	}
	runner.queryCooldown = queryCooldownState{}
}

type queryCooldownHeldKey struct{}

// withQueryCooldownHeld tells the Slot source that this Query Group's
// queries are held by the degraded pool now. A Slot due before its takeover
// is then not replayed past the distance rule: the replay's query would be
// held like every other, the Slot would be classified again each time the
// Runner woke and never run, and the pool's Slots are given up on for
// distance by design, takeover or not.
func withQueryCooldownHeld(ctx context.Context, held bool) context.Context {
	if !held {
		return ctx
	}
	return context.WithValue(ctx, queryCooldownHeldKey{}, true)
}

// queryCooldownHeld reports what withQueryCooldownHeld said; false when
// nothing did.
func queryCooldownHeld(ctx context.Context) bool {
	held, _ := ctx.Value(queryCooldownHeldKey{}).(bool)
	return held
}

type queryCooldownPooledKey struct{}

// withQueryCooldownPooled tells the Slot source that the degraded pool has
// this Query Group, its hold running or run out and its probe still to come
// (queryCooldownPooled), and what the pool's held_by says of it; nil, that it
// has not. The hold alone does not say it: at the instant the cooldown ends
// the hold is over, and the Slots given up then - the run the hold kept,
// closed at once - are the pool's gap as much as any given up while it held.
// The facts are the pool's word for an expiry the source reports
// (expiryHeldBy) and for nothing else it reports: a span the timeline pruned,
// or a read that failed, keeps what the round before it did.
func withQueryCooldownPooled(ctx context.Context, pool *observability.HeldByFacts) context.Context {
	if pool == nil {
		return ctx
	}
	return context.WithValue(ctx, queryCooldownPooledKey{}, *pool)
}

// queryCooldownPooledIn reports whether withQueryCooldownPooled said the pool
// has the Query Group; false when nothing did.
func queryCooldownPooledIn(ctx context.Context) bool {
	_, pooled := ctx.Value(queryCooldownPooledKey{}).(observability.HeldByFacts)
	return pooled
}

// expiryHeldBy is what an expiry the source reports was held by: the pool's
// facts while the pool has the Query Group, what the round before this one
// did otherwise.
func expiryHeldBy(ctx context.Context) *observability.HeldByFacts {
	if pool, pooled := ctx.Value(queryCooldownPooledKey{}).(observability.HeldByFacts); pooled {
		return &pool
	}
	return HeldByFromContext(ctx)
}

// queryCooldownPooled reports whether the pool has this Query Group: held
// now, or its hold run out and its probe still to decide.
func (runner *Runner) queryCooldownPooled() bool {
	return !runner.queryCooldown.until.IsZero()
}

// heldByQueryCooldown is what kept a pooled Query Group's Slots from running,
// as rememberHeldBy words it, with the pool's facts: a Slot the pool gives up
// says so whatever the round before it did.
func (runner *Runner) heldByQueryCooldown() observability.HeldByFacts {
	facts := observability.HeldByFacts{Decision: "query_cooldown", AtUnixMilli: runner.now().UnixMilli(),
		QueryCooldownFailures: runner.queryCooldown.failures}
	if until := runner.queryCooldown.until; !until.IsZero() {
		facts.QueryCooldownUntilMilli = until.UnixMilli()
	}
	return facts
}

// heldPastDistance says whether a Slot the source gave up alone - for its
// distance, or a wait that outlasts it - is one the pool's hold keeps
// instead: while the hold runs such a Slot is not given up one grid point at a
// time. The source builds no range then (ProductionSlotSource.Next), and what
// the hold keeps is closed in one run when the cooldown ends. A Slot at its
// recovery bound - its age, which is the bound - is let go by the bound
// itself (deferUnavailableQuery), and a range by being one; the reason is not
// read, since the pool names every expiry its own (pooledExpiry).
func heldPastDistance(slot FrozenSlot) bool {
	return slot.ExpiredRange == nil && slot.Recovery.Disposition == ReplayExpired
}

// pooledExpiry names an expiry decided while the degraded pool has the Query
// Group the pool's (ReplayExpiredByQueryCooldown), whatever decided it: the
// distance, the age or the wait stay on the facts beside it. Outside the pool
// the expiry keeps its own reason.
func pooledExpiry(ctx context.Context, facts SlotRecoveryFacts) SlotRecoveryFacts {
	if queryCooldownPooledIn(ctx) && facts.Disposition == ReplayExpired {
		facts.Reason = ReplayExpiredByQueryCooldown
	}
	return facts
}

// queryCooldownHolds reports whether the pool holds this Query Group's
// queries now: the cooldown has not run out. The Slot's own
// checks (deferUnavailableQuery) can still let one through -- an expired
// range, a Slot past its maintenance bound -- and none of them is a replay.
func (runner *Runner) queryCooldownHolds() bool {
	state := runner.queryCooldown
	return !state.until.IsZero() && runner.now().Before(state.until)
}

// queryCooldownProbes reports whether a Slot that runs now probes the Query
// Group's cooldown: the pool still has the Query Group, and its hold has run
// out, so what runs decides whether it leaves (queryCooldownDecidedBy).
func (runner *Runner) queryCooldownProbes() bool {
	state := runner.queryCooldown
	return !state.until.IsZero() && !runner.now().Before(state.until)
}

func (runner *Runner) deferUnavailableQuery(ctx context.Context, slot FrozenSlot) bool {
	state := &runner.queryCooldown
	switch {
	case state.failures > 0 && state.queryRevision != slot.Contract.QueryRevision:
		// The query that failed is not the one that will run: the failures
		// were about something else.
		runner.clearQueryCooldown(ctx, QueryCooldownQueryRevisionChanged)
	case state.failures > 0 && (state.scheduleRevision != slot.Contract.ScheduleRevision ||
		state.segmentStart != slot.Contract.ScheduleSegmentStart):
		// The same query under another schedule or Segment -- another
		// strategy joined the Query Group, or a new build cut its content.
		// That is no evidence about the backend: the Query Group stays in the
		// pool and is probed once, now, and the probe decides.
		state.scheduleRevision, state.segmentStart = slot.Contract.ScheduleRevision, slot.Contract.ScheduleSegmentStart
		if !state.until.IsZero() {
			if runner.now().Before(state.until) {
				state.until = runner.now()
			}
			runner.saveQueryCooldown(ctx)
		}
	}
	if state.until.IsZero() || !runner.now().Before(state.until) ||
		slot.ExpiredRange != nil || (slot.Recovery.Disposition == ReplayExpired && !heldPastDistance(slot)) ||
		runner.attempt != nil || runner.shareExceeded(slot) {
		return false
	}
	// Unknown deadlines fail open to execution; never invent a maintenance bound.
	if slot.RecoveryUntilUnixMilli <= runner.now().UnixMilli() {
		return false
	}
	// The hold's end or the recovery bound, whichever comes first, and not the
	// Slot's own recheck: that is the next grid point plus the read hold, and
	// waking there gave up one Slot of the held run a grid point, every pooled
	// Query Group in the same second. Nothing the hold keeps changes before
	// the earlier of the two.
	state.wakeAt = state.until
	if deadline := time.UnixMilli(slot.RecoveryUntilUnixMilli); deadline.Before(state.wakeAt) {
		state.wakeAt = deadline
	}
	return true
}

// queryCooldownDecidedBy reports whether an execution of operation, run while
// the Query Group is in the pool, may decide whether it stays: a normal one
// always may, any other only for the reasons below (queryCooldownDecision
// then asks whether what it got is evidence). A normal execution runs at its
// Slot's own second, under its frozen deadline, and queues for its permit with every other Query Group due
// then, so an answer to it is one the Query Group's normal rounds get. The
// first execution after the cooldown runs out is usually the held Slot's
// replay instead: it starts when the cooldown ends, away from the burst its
// normal rounds queue in, and a backend that answered it in 22 s was let out
// to time out on the next normal round, with 13 s left, and come back. The
// replay still runs, for its Slot's data, under a replay's budget; its answer
// neither takes the Query Group out nor keeps it in.
//
// Except where the pool holds the Query Group for a reason no time range
// changes (queryCooldownTimeIndependent): the backend refusing the table the
// query names says the same of a replay as of an on-time round, whatever the
// budget. There whatever runs first decides - at the cooldown's end, the
// first held Slot's replay. Refused again, the
// cooldown is extended and the Slots still held stay held, given up for
// distance and age as the pool always gave them up, instead of each sending
// a query that could only be refused: on one production deployment those
// replays were about 230 queries a minute, 6% of all it sent. Answered, the
// Query Group leaves and the held Slots after it replay as they always did.
// With no held Slot at the cooldown's end the normal round decides, as it
// does for every other reason.
func (runner *Runner) queryCooldownDecidedBy(operation execution.Operation) bool {
	state := runner.queryCooldown
	if state.until.IsZero() {
		return false
	}
	return operation == execution.OperationNormal || queryCooldownTimeIndependent(state.reason)
}

// queryCooldownDecision is whether an execution of operation that came back
// with result decides the pool, and the result the pool reads it as. One the
// pool's reason does not let it decide on decides nothing, before anything
// the pool keeps for its normal round is spent on it: the one excuse a
// cooldown's end gives a timeout the Runner made late itself, and the reading
// of a late timeout as the backend's.
func (runner *Runner) queryCooldownDecision(operation execution.Operation, result execution.SlotExecutionResult,
	busyUntil time.Time) (bool, execution.SlotExecutionResult) {
	if !runner.queryCooldownDecidedBy(operation) || !queryCooldownTimeIndependentEvidence(operation, result) ||
		runner.queryCooldownExcusesItsOwnDelay(result, busyUntil) {
		return false, result
	}
	if runner.queryCooldownCountsALateTimeout(result) {
		result.QueryAvailability = execution.QueryAvailabilityUnavailable
		result.QueryUnavailableReason = execution.ReasonCode(contract.ReasonQueryTimeout)
	}
	return true, result
}

// queryCooldownTimeIndependentEvidence reports whether an execution that
// decides only because its pool's reason takes no time range showed something
// that reason lets it decide on: an answer, or the same kind of refusal. A
// timeout, an unavailable backend or a result that proved nothing depend on
// the time and the budget the execution had - a replay's is not a normal
// round's - and say nothing about whether the table routes; the execution
// then decides nothing, spends nothing the pool keeps for its normal round,
// and the next normal round decides. A normal round always decides on what
// it got.
func queryCooldownTimeIndependentEvidence(operation execution.Operation, result execution.SlotExecutionResult) bool {
	if operation == execution.OperationNormal {
		return true
	}
	switch result.QueryAvailability {
	case execution.QueryAvailabilityAvailable:
		return true
	case execution.QueryAvailabilityUnavailable:
		return queryCooldownTimeIndependent(result.QueryUnavailableReason)
	}
	return false
}

// queryCooldownTimeIndependent reports a pool reason that no time range
// changes: the query's routing refused in its space, or its storage not
// reading the windows its detection asks for. Both stay until somebody
// changes the strategy or the space (contract.ReasonQueryTargetMissing,
// contract.ReasonDetectIntervalStorageNotSliding).
func queryCooldownTimeIndependent(reason execution.ReasonCode) bool {
	return reason == execution.ReasonCode(contract.ReasonQueryTargetMissing) ||
		reason == execution.ReasonCode(contract.ReasonDetectIntervalStorageNotSliding)
}

// queryCooldownExcusesItsOwnDelay reports whether a deciding round's timeout
// is set aside because the round started late on the pool's own account: the
// Runner was still running its previous execution - at a cooldown's end, the
// held Slot's replay - when the round's query became ready, so the query had
// that much less of its budget than a normal round outside the pool gets.
// Waiting for a permit or for dispatch is not excused; every normal round
// waits so. The round then decides nothing, and the next one does. Only one
// round is excused for each cooldown's end: a Runner kept busy round after
// round by its own retries against a backend that does not answer would
// otherwise have every timeout excused, run every Slot, and never be held
// again. An answer and a failure that is not a timeout are never excused.
func (runner *Runner) queryCooldownExcusesItsOwnDelay(result execution.SlotExecutionResult, busyUntil time.Time) bool {
	state := &runner.queryCooldown
	if state.until.IsZero() || state.excusedUntil.Equal(state.until) || !queryTimedOut(result) || !startedLateBehindItself(result, busyUntil) {
		return false
	}
	state.excusedUntil = state.until
	return true
}

// queryCooldownCountsALateTimeout reports whether a deciding round's timeout
// counts against the backend although the round was sent late. The worker
// does not count a late query's timeout against the backend, so that a burst
// of this process's own load does not put healthy Query Groups in the pool,
// and reports it as proving nothing. A Query Group already in the pool is
// decided by its normal round late as it is - normal rounds outside the
// pool queue for their permits too - and reading the late timeout as
// nothing kept it from being decided at all: each such round pushed the next
// probe a period on, where the next held Slots' replays or the same burst
// made it late again; the cooldown never grew, nothing came out, and every
// cycle paid the replays against a backend that did not answer them. Only
// lateness the Runner's own previous execution caused is excused, once per
// cooldown's end (queryCooldownExcusesItsOwnDelay), before this applies.
func (runner *Runner) queryCooldownCountsALateTimeout(result execution.SlotExecutionResult) bool {
	return result.QueryAvailability == execution.QueryAvailabilityUnknown &&
		result.QueryUnknownReason == execution.ReasonCode(contract.ReasonQueryTimeout)
}

// queryTimedOut reports a round whose primary query timed out, whether the
// worker counted the timeout against the backend (unavailable) or not
// (unknown, a query sent late). An answer and a failure that is not a
// timeout are neither.
func queryTimedOut(result execution.SlotExecutionResult) bool {
	timeout := execution.ReasonCode(contract.ReasonQueryTimeout)
	return (result.QueryAvailability == execution.QueryAvailabilityUnavailable && result.QueryUnavailableReason == timeout) ||
		(result.QueryAvailability == execution.QueryAvailabilityUnknown && result.QueryUnknownReason == timeout)
}

// startedLateBehindItself reports a round whose query became ready while the
// Runner was still running its previous execution (busyUntil).
func startedLateBehindItself(result execution.SlotExecutionResult, busyUntil time.Time) bool {
	clock := result.PrimaryQueryClock
	return clock != nil && clock.ReadyAtUnixMilli > 0 && !busyUntil.IsZero() && busyUntil.UnixMilli() > clock.ReadyAtUnixMilli
}

func (runner *Runner) recordQueryAvailability(ctx context.Context, slot FrozenSlot, operation execution.Operation,
	result execution.SlotExecutionResult, intervalSeconds int64, decides bool) {
	if !result.Completed || slot.ExpiredRange != nil || slot.Recovery.Disposition == ReplayExpired ||
		result.QueryFreeCause == execution.CauseResourceShareExceeded {
		// A Slot finalized for its share sent no query: nothing about the
		// backend to learn from it.
		return
	}
	state := &runner.queryCooldown
	if !state.until.IsZero() && !decides {
		// A replay or retry the pool let run: its answer is its Slot's, not
		// the pool's (queryCooldownDecidedBy).
		return
	}
	runner.noteRunParts(result)
	if decides {
		runner.cooldownMemory.lastProbe = queryCooldownProbe(runner.now(), operation, result)
		if result.QueryAvailability != execution.QueryAvailabilityAvailable {
			// Only an answer is decided against the ceiling; a probe that
			// did not answer stays by its failure, and breaks the run.
			runner.noteProbe(*runner.cooldownMemory.lastProbe)
			runner.cooldownMemory.answeredInRow = 0
		}
	}
	if result.QueryAvailability == execution.QueryAvailabilityUnknown {
		// A probe that proved nothing either way. The Query Group stays in
		// the pool, and the next probe waits a period instead of every Slot
		// after this one running as if the pool had let it go.
		if !state.until.IsZero() && !runner.now().Before(state.until) && intervalSeconds > 0 &&
			intervalSeconds <= int64((24*time.Hour)/time.Second) {
			state.until = runner.now().Add(time.Duration(intervalSeconds) * time.Second)
			runner.saveQueryCooldown(ctx)
		}
		return
	}
	if result.QueryAvailability == execution.QueryAvailabilityAvailable {
		state.lastQueryAt = runner.now()
		// Decided before this run is kept, so an answer past the ceiling is
		// named for what it did to it.
		letOut := !decides || runner.queryCooldownLetsOut(ctx, runner.cooldownMemory.lastProbe, intervalSeconds)
		runner.noteRunFacts(slot, operation, result)
		if letOut {
			runner.clearQueryCooldown(ctx, QueryCooldownRecovered)
		}
		return
	}
	cut := runner.noteRunFacts(slot, operation, result)
	if result.QueryAvailability != execution.QueryAvailabilityUnavailable || state.lastSlot == slot.Contract.Slot {
		return
	}
	state.lastSlot = slot.Contract.Slot
	state.queryRevision = slot.Contract.QueryRevision
	state.scheduleRevision = slot.Contract.ScheduleRevision
	state.segmentStart = slot.Contract.ScheduleSegmentStart
	state.lastQueryAt = runner.now()
	state.reason, state.targets = result.QueryUnavailableReason, result.QueryUnavailableTargets
	if state.failures < 32 {
		state.failures++
	}
	if state.reason == execution.ReasonCode(contract.ReasonQueryTimeout) {
		if state.timeouts == 0 {
			state.firstTimeoutAt = runner.now()
		}
		if state.timeouts < 32 {
			state.timeouts++
		}
	}
	if cut && state.cuts < 32 {
		state.cuts++
	}
	// A missing or extreme interval is not permission to guess a cooldown.
	if state.failures < unavailableThreshold || intervalSeconds <= 0 ||
		intervalSeconds > int64((24*time.Hour)/time.Second) {
		return
	}
	event := QueryCooldownExtended
	if state.until.IsZero() {
		memory := &runner.cooldownMemory
		event, memory.enteredAt, memory.source = QueryCooldownEntered, runner.now(), "probe"
		if !memory.exitedAt.IsZero() && runner.now().Sub(memory.exitedAt) < QueryCooldownReentryWindow {
			event = QueryCooldownReentered
			memory.reentries++
		}
	}
	state.until = runner.now().Add(queryCooldownDelay(runner.queryGroup, time.Duration(intervalSeconds)*time.Second, state.failures))
	runner.emitQueryCooldown(ctx, event)
	runner.saveQueryCooldown(ctx)
}

func queryCooldownDelay(qg execution.QueryGroupIdentity, period time.Duration, failures uint32) time.Duration {
	base := 2 * period
	capDelay := 5 * time.Minute
	if base > capDelay {
		capDelay = base
	}
	delay := base
	for i := uint32(unavailableThreshold); i < failures && delay < capDelay; i++ {
		if delay > capDelay/2 {
			delay = capDelay
		} else {
			delay *= 2
		}
	}
	// Spread a synchronized population over at least its natural period.
	// A small percentage jitter would recreate the same permit-pool burst.
	spread := delay / 2
	if spread < period {
		spread = period
	}
	hash := fnv.New64a()
	_, _ = hash.Write([]byte(qg))
	_, _ = hash.Write([]byte{byte(failures)})
	return delay - time.Duration(hash.Sum64()%uint64(spread))
}

func (runner *Runner) emitQueryCooldown(ctx context.Context, event string) {
	if runner.flights.observer == nil {
		return
	}
	defer func() { _ = recover() }()
	state, memory := runner.queryCooldown, runner.cooldownMemory
	result, reason := queryCooldownOutcome(event, state.reason)
	runner.flights.observer.Observe(ctx, observability.Observation{
		Component: observability.ComponentScheduler, Stage: observability.StageQueryCooldown,
		Result: result, ReasonCode: reason,
		// The owner's epoch, so a reader of two replicas' pools during a
		// handover keeps the newer owner's word on the Query Group.
		Trace: observability.TraceFields{QueryGroupKey: string(runner.queryGroup), OwnerEpoch: runner.cooldownFence.OwnerEpoch},
		// What the failed query had asked for, under the same keys as the
		// query and Slot lines.
		RequestTargets: state.targets,
		QueryCooldown: &observability.QueryCooldownFacts{Event: event, Until: state.until,
			LastQueryAt: state.lastQueryAt, Failures: state.failures, Timeouts: state.timeouts, FirstTimeoutAt: state.firstTimeoutAt, Cuts: state.cuts,
			EnteredAt: memory.enteredAt, Source: memory.source,
			ScheduleRevision: string(state.scheduleRevision), SegmentStart: int64(state.segmentStart),
			LastExitAt: memory.exitedAt, LastExitReason: memory.exitReason, Reentries: memory.reentries,
			LastProbe: memory.lastProbe, CeilingMillis: memory.ceiling, RunSpreadMillis: runSpread(memory.runTimes),
			Probes: append([]observability.QueryCooldownProbe(nil), memory.probes...)},
	})
}

// queryCooldownOutcome is the result and reason a cooldown transition carries
// on its line. The transition used to carry neither: the line's result read
// _other and its reason reason_not_reported, while the event word sat in the
// facts. Entering or extending the cooldown is the Query Group degraded by
// its query being unavailable, under the reason that query failed with;
// leaving it on a query that answered is normal dispatch resumed, and the
// reason it resumed from travels with it; leaving it because the
// configuration changed or the policy was switched off is neither, and
// carries no reason. A failure whose reason was not recorded - a record kept
// before records carried one - says so, rather than taking the backend's
// word for a failure that may have been the strategy's.
func queryCooldownOutcome(event string, failed execution.ReasonCode) (observability.Result, observability.ReasonCode) {
	if failed == "" {
		failed = execution.ReasonQueryReasonUnrecorded
	}
	switch event {
	case QueryCooldownEntered, QueryCooldownReentered, QueryCooldownExtended, QueryCooldownRestored:
		return observability.ResultDegraded, observability.ReasonCode(failed)
	case QueryCooldownRecovered:
		return observability.ResultResumed, observability.ReasonCode(failed)
	default:
		return observability.ResultSuccess, observability.ReasonNone
	}
}

// queryCooldownProbe is what one execution the pool let run proved and had.
func queryCooldownProbe(at time.Time, operation execution.Operation, result execution.SlotExecutionResult) *observability.QueryCooldownProbe {
	probe := &observability.QueryCooldownProbe{At: at, Operation: string(operation), Outcome: observability.QueryCooldownProbeUnknown}
	switch result.QueryAvailability {
	case execution.QueryAvailabilityAvailable:
		probe.Outcome = observability.QueryCooldownProbeAnswered
	case execution.QueryAvailabilityUnavailable:
		probe.Outcome = observability.QueryCooldownProbeUnavailable
	}
	if clock := result.PrimaryQueryClock; clock != nil {
		probe.Measured, probe.BudgetMillis, probe.ElapsedMillis = true, clock.BudgetMillis, clock.ElapsedMillis
	}
	return probe
}
