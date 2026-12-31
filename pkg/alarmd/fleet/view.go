// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2025 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

// Package fleet aggregates what each replica knows about the objects it owns
// into one answer about the whole deployment.
//
// The aggregation exists to make one failure impossible: a replica that stops
// publishing takes its anomalies with it, the remaining list gets shorter, and
// a naive reading calls that an improvement. Every gap therefore has to be
// counted as unknown, and unknown is never healthy.
package fleet

import (
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	model "github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/strategycache"
)

// Health is the answer to "does someone need to look at this".
type Health string

const (
	// HealthUnknown means the view is incomplete. It is not a degraded state
	// and it is not a healthy one; it means the question cannot be answered.
	HealthUnknown Health = "UNKNOWN"
	// HealthDegraded means the view is complete and contains anomalies.
	HealthDegraded Health = "DEGRADED"
	// HealthHealthy means the view is complete and contains no anomalies.
	HealthHealthy Health = "HEALTHY"
)

// Healths is every Health a view can carry.
var Healths = []Health{HealthHealthy, HealthDegraded, HealthUnknown}

// GapKind classifies why part of the deployment is unaccounted for.
type GapKind string

const (
	// GapDenominatorUnavailable means the expected object set could not be
	// read. Without it there is no way to know what is missing.
	GapDenominatorUnavailable GapKind = "DENOMINATOR_UNAVAILABLE"
	// GapReplicaMissing means a replica that should have published a snapshot
	// did not.
	GapReplicaMissing GapKind = "REPLICA_MISSING"
	// GapSnapshotStale means a snapshot is older than the freshness budget, so
	// the objects it reports may no longer be the objects that exist.
	GapSnapshotStale GapKind = "SNAPSHOT_STALE"
	// GapListTruncated means a replica had more anomalies than it could
	// publish, so the list is bounded rather than complete.
	GapListTruncated GapKind = "LIST_TRUNCATED"
	// GapOwnershipShortfall means the covered objects do not add up to the
	// expected set even though every snapshot looked fresh.
	GapOwnershipShortfall GapKind = "OWNERSHIP_SHORTFALL"
	// GapCoverageInconsistent means more objects were reported as covered than
	// the expected set contains, so the two sides disagree and neither can be
	// trusted as the denominator.
	GapCoverageInconsistent GapKind = "COVERAGE_INCONSISTENT"
	// GapNoReplicas means nothing was expected to publish. A deployment with no
	// ready replica is not a healthy deployment with nothing to do.
	GapNoReplicas GapKind = "NO_REPLICAS"
	// GapUndetermined means a replica owns objects it cannot yet speak for, so
	// their absence from the anomaly list is not evidence that they are well.
	GapUndetermined GapKind = "UNDETERMINED"
)

// SinceSource records where an anomaly's start time came from, because the
// sources do not survive the same events and do not mean the same thing.
//
// A restored object is the reason this has to be carried per anomaly rather
// than stamped on the whole list: an object this process watched go wrong has a
// start time, and an object restored from a persisted cursor has a bound. Both
// render as a timestamp, and nothing else in the row tells them apart.
type SinceSource string

const (
	// SinceBusinessState is derived from persisted business state and
	// therefore survives a restart.
	SinceBusinessState SinceSource = "BUSINESS_STATE"
	// SinceSnapshotContinuity is only as old as the uninterrupted run of
	// snapshots that observed it, and resets when that run breaks.
	SinceSnapshotContinuity SinceSource = "SNAPSHOT_CONTINUITY"
	// SinceRestoredLastFull is the last round the object is known to have
	// completed in full, read back after a restart. It is not when the object
	// started going wrong: that moment is not persisted anywhere. It is the
	// latest moment the object is known to have been fine, so the duration
	// beside it is an upper bound on how long this has been going on.
	SinceRestoredLastFull SinceSource = "RESTORED_LAST_FULL"
	// SinceRestoredAtRestart is this process taking over an object whose
	// persisted state records no full completion to anchor against. The clock
	// starts at the handover, so the duration is a lower bound -- possibly a
	// far lower one -- rather than a measurement.
	SinceRestoredAtRestart SinceSource = "RESTORED_AT_RESTART"
	// SinceRestoredEmptyRun is the first empty Slot of the object's run of
	// empty rounds as its record kept it, read back after a restart. It is a
	// Slot on the source's clock, not a moment this process watched, and it
	// is a lower bound on the run: a record that could not date the run took
	// the earliest empty Slot it could still prove, which is no earlier than
	// the run really began.
	SinceRestoredEmptyRun SinceSource = "RESTORED_EMPTY_RUN"
	// SinceRefusedFuture marks a row whose start time was later than the moment
	// it was read. Nothing can have started after now, so the timestamp was
	// refused and the clock reset to the read.
	//
	// This should never appear. It exists because the previous way of getting it
	// wrong was silent: a future timestamp renders as a negative age, and the
	// list is ordered oldest-first, so it sorted to the end -- where a truncated
	// list drops it first. The rule meant to keep the worst objects visible
	// pushed the mis-stamped ones out of view instead. A row that says it was
	// refused is a bug report; a row that quietly sorts last is not.
	// SinceProcessStart is a run whose first observed round was this process's
	// own first round. The object was already in this state when the replica
	// started, so the duration is how long this process has been watching, not
	// how long the object has been wrong -- a lower bound, and often a very low
	// one. It reads identically to a measured duration, which is why it needs
	// its own name.
	SinceProcessStart  SinceSource = "PROCESS_START"
	SinceRefusedFuture SinceSource = "REFUSED_FUTURE"
)

// The columns the object list can be about. An object is in exactly one, which
// is what lets the healthy count be a subtraction instead of its own walk.
const (
	// ColumnAnomalies is what this deployment's own execution is failing at.
	ColumnAnomalies = "anomalies"
	// ColumnDemoted is what it has stopped asking for because the backend kept
	// answering unavailable. These are held out of the health verdict, which is
	// the whole reason they have to be listable: a mechanism that removes
	// objects from the denominator has to show which ones.
	ColumnDemoted = "demoted"
	// ColumnUndecidable is what completes every round without being able to
	// decide recovery, and where nothing else has gone wrong.
	//
	// Not a milder anomaly -- a different kind of statement. The others say
	// something is failing. This one says the detection window does not hold
	// the points the algorithm needs, so there is no basis on which to decide
	// that anything has gone back to normal. The data that is there is read
	// correctly, an anomalous result is still settled ahead of the
	// completeness gate and still fires, and no amount of capacity changes any
	// of it.
	//
	// It is listable for the same reason demotion is: it takes objects out of
	// the anomaly count, and anything that shrinks that count has to be able
	// to show exactly which objects it took.
	ColumnUndecidable = "undecidable"
	// ColumnByDesign is a round interrupted by a change that was already
	// being made on purpose, where the next round runs under the new state and
	// nobody has to do anything.
	//
	// Narrow deliberately. A column whose meaning is "the rest" becomes the
	// next place things go to stop being looked at, which is the failure the
	// whole split exists to end -- so membership is a declared list with a
	// reason per entry, and anything not on it stays an anomaly. The safe
	// direction here is to leave something in the anomaly column, never to
	// move it out.
	//
	// The contract's own RETRYABLE reason class looks like the obvious basis
	// and is not: it holds REDIS_UNAVAILABLE, PROVIDER_UNAVAILABLE and
	// RESOURCE_HARD_STOP. "Retrying may help" is a different statement from
	// "nothing is wrong", and CONFIG_DRIFT is not even in that class -- it is
	// COVERAGE.
	ColumnByDesign = "by_design"
)

// ObjectColumns is every column the object route will serve.
//
// The columns partition the objects by what happened to them and are what the
// health equation is written on. They are an API of the route, not the page's
// navigation: the page opens objects by check (see check.go), which cuts across
// all four, and a page that navigated by both had two axes over one list --
// which is how an owner filter came to be left on while switching columns and
// emptied a column of 350.
var ObjectColumns = []string{
	ColumnAnomalies,
	ColumnDemoted,
	ColumnUndecidable,
	ColumnByDesign,
}

// knownColumn reports whether the object route will serve this column.
func knownColumn(column string) bool {
	for _, known := range ObjectColumns {
		if column == known {
			return true
		}
	}
	return false
}

// The two ends of the list. Both are legitimate readings of the same
// population, and which one the first page shows decides what an operator sees
// during an incident.
const (
	// OrderOldest keeps the longest-running objects on the first page, which is
	// what a chronic backlog needs and what the list has always done.
	OrderOldest = "oldest"
	// OrderNewest puts what has just started there instead. On a deployment read
	// with 45 of 83 objects less than two hours old, none of them appeared
	// before page three under OrderOldest.
	OrderNewest = "newest"
)

// StrategyRef ties an object back to something an operator recognises.
type StrategyRef struct {
	StrategyID string `json:"strategy_id"`
	BusinessID string `json:"business_id"`
}

// AnswerTruncation is a row's suspected cut: the query's source, the group-by
// dimension whose terms level held the query service's bucket cap, since
// when the answers have said so, and the latest Slot that did.
type AnswerTruncation struct {
	Source    string    `json:"source"`
	Dimension string    `json:"dimension"`
	Since     time.Time `json:"since"`
	LastSlot  int64     `json:"last_slot,omitempty"`
}

// QueryRanges is what an object's latest round's primary queries were sent
// asking for: per physical query, how long a range it asked the provider for
// and how long a range it accepts, in seconds - an event count asks from its
// lead earlier than it accepts. At most MaxQueryRanges in digest order;
// Total counts all of them. Slot is the round's.
type QueryRanges struct {
	Slot   int64            `json:"slot"`
	Total  int              `json:"total"`
	Ranges []QueryRangeFact `json:"ranges"`
}

// QueryRangeFact is one physical query's asked and accepted range lengths.
type QueryRangeFact struct {
	Digest          string `json:"digest"`
	AskedSeconds    int64  `json:"asked_seconds"`
	AcceptedSeconds int64  `json:"accepted_seconds"`
}

// PartialRead is an object's latest completed Slot read in slices some of
// which were answered short of whole: the round is degraded, what they did not
// read not judged, the rest judged as usual.
type PartialRead struct {
	Slot        int64  `json:"slot"`
	Slices      uint64 `json:"slices"`
	ShortSlices uint64 `json:"short_slices"`
}

// QueryPhases is the object's latest completed Slot's physical queries split
// at their answers' first byte: the wait before it (the query service
// computing the query) and the body after (the answer carried, read and
// decoded), summed over the Slot's queries and the longest query's of each,
// in milliseconds - the Slot's own slot_budget_usage, which a Slot that
// completes writes no line of.
type QueryPhases struct {
	Slot          int64  `json:"slot"`
	WaitMillis    uint64 `json:"wait_millis"`
	BodyMillis    uint64 `json:"body_millis"`
	WaitMillisMax uint64 `json:"wait_millis_max"`
	BodyMillisMax uint64 `json:"body_millis_max"`
}

// MaxQueryRanges bounds the physical queries an object keeps a range for.
const MaxQueryRanges = 4

// FailureFromPoolRecord marks a row's failure as the cooldown pool's reason,
// not one this process observed (FailureRef.Source).
const FailureFromPoolRecord = "pool_record"

// FailureRef is why the object's last failing round failed, as the bounded
// classification the pipeline already emits.
//
// The completion kind says a round ended with something unavailable; it does not
// say what. Without this, a page can list a hundred objects sharing one reason
// code and still leave the reader with no idea what to look at.
type FailureRef struct {
	Stage    string `json:"stage"`
	Category string `json:"category"`
	Code     string `json:"code,omitempty"`
	// Source is where the failure was learned when it was not a round of
	// this process's own: FailureFromPoolRecord is the pool's reason as its
	// record kept it, read on the restore and on each probe that failed,
	// for an object this process has not yet seen fail. Empty is a failure
	// this process observed.
	Source string `json:"source,omitempty"`
	// Detail is the one field that says what the backend actually did. The code
	// answers "the query did not come back"; this answers "it returned 503" or
	// "the connection was refused", and those are different people's problems.
	//
	// It was dropped on the way here, which only showed once a column existed
	// whose whole claim is "these are not our fault": the page could report
	// fifty-six objects sharing one code and still not name a symptom anyone
	// could act on, which restates the column's own name.
	//
	// Safe to carry because the emitter already bounds it: at most 96 bytes of
	// [a-z0-9_=.-], so URLs, messages and response bodies are refused upstream
	// rather than trimmed here.
	Detail string `json:"detail,omitempty"`
	// Text is the error's own words for a failure whose emitter reports an
	// error and no detail -- the write of the round's events. Bounded and
	// sanitized the way the row's last error is, and kept apart from Detail
	// because Detail has a grammar (a bounded token the backend answered
	// with) and this does not. It is for the reader; it decides nothing.
	Text string `json:"text,omitempty"`
	// Kind is which kind of output failure this was, as the sink's error
	// says by its type (observability.OutputFailureKinds): the field that
	// decides the reading of an output failure. The client refusing to send
	// is not the broker failing to answer, and on a live deployment the two
	// read identically for an afternoon; they were then told apart by the
	// error's words, which a Redis's EOF could pass as Kafka's. Empty on
	// other stages, and on an output failure whose error stated none (read
	// as unknown).
	Kind string `json:"kind,omitempty"`
	// At is when this failure was observed. The reference is kept until a
	// healthy completion, so on a row whose latest round ended some other
	// way it describes an earlier round; the reading that names the current
	// round's evidence uses this to tell the two apart. Absent on a
	// reference rebuilt from the pool record (FailureFromPoolRecord), which
	// keeps no time.
	At *time.Time `json:"at,omitempty"`
	// Slot is the Slot the failure was observed on, and the first thing the
	// reading compares with the row's RoundSlot: a failure on the latest
	// round's Slot is that round's, whatever the clocks say. Zero when the
	// observation carried no Slot.
	Slot int64 `json:"slot,omitempty"`
	// Timing is the failed query read against its budget, when the attempt
	// measured it. See observability.QueryTiming.
	Timing *observability.QueryTiming `json:"timing,omitempty"`
	// HTTPStatus is the backend's non-success HTTP status, zero where the
	// failure got no HTTP answer. Detail spells it for a person; this is
	// the number readings decide on.
	HTTPStatus int `json:"http_status,omitempty"`
	// Rejection names what the provider said when it refused the query: its
	// class and its own trace id, to find the request by on its side. The
	// words of its answer are not here: this row reaches every reader of the
	// strategy route, and a provider's answer can echo label and dimension
	// values. They stay on the replica that tracks the group (KeptRejection),
	// for a session-gated reader. Absent where the failure got no
	// non-success answer.
	Rejection *RejectionRef `json:"rejection,omitempty"`
}

// RejectionRef is a provider's refusal as a row carries it: bounded words
// only.
type RejectionRef struct {
	Class   string `json:"class"`
	TraceID string `json:"trace_id,omitempty"`
}

// NoDataMemoryRefusal is what the store said when it would not take a Plan's
// absence memory, on the object row that lists it: the store's reason, and
// for a refusal about size which record was measured and the two numbers it
// compared -- a record a little over the bound and one many times it are
// different situations, and a bound that moved under an unchanged record a
// third. Refusals counts the rounds refused since FirstAt; LastAt is the
// latest. Plan is the strategy whose memory it is. On an object row the
// refusal shown is the latest among the object's refused Plans and Plans
// says how many of them are refused; the row's strategies name them all.
type NoDataMemoryRefusal struct {
	// Kind is which upkeep the store refused, WRITE or RENEWAL; Reason is
	// the store's reason code for it.
	Kind   string `json:"kind"`
	Reason string `json:"reason"`
	Record string `json:"record,omitempty"`
	// Groups and Limit are the measurement behind a bound refusal. It used to
	// be a byte count, which a memory held one field per group no longer has.
	Groups   int         `json:"groups,omitempty"`
	Limit    int         `json:"limit,omitempty"`
	FirstAt  time.Time   `json:"first_at"`
	LastAt   time.Time   `json:"last_at"`
	Refusals int         `json:"refusals"`
	Plan     StrategyRef `json:"plan"`
	Plans    int         `json:"plans,omitempty"`
}

// Memory upkeep the store refused, as this row names it. The write is the
// refusal the row was made for: the round's memory was not taken, and the
// store keeps the last one it did. The renewal is the one a memory kept one
// field per group can lose: such a Plan writes nothing while its groups are
// steady, so the renewal on every read is all that keeps its key alive, and
// a renewal the store will not do is a memory on its way to expiring whole
// -- after which every group starts again with no history. Different loss,
// same line: detection that stopped remembering, silently.
const (
	NoDataMemoryRefusalWrite   = "WRITE"
	NoDataMemoryRefusalRenewal = "RENEWAL"
)

// NoDataMemoryRefusalKinds is the closed list, for the page's wording table.
var NoDataMemoryRefusalKinds = []string{NoDataMemoryRefusalWrite, NoDataMemoryRefusalRenewal}

// NoDataMemoryRepresentations is every stored shape a read can name, as the
// emitter defines them; for the page's wording table.
var NoDataMemoryRepresentations = func() []string {
	names := make([]string, 0, len(model.NoDataRepresentations))
	for _, representation := range model.NoDataRepresentations {
		names = append(names, string(representation))
	}
	return names
}()

// StateAdmissionRefusal is a Plan whose runtime state the store refused to
// admit, on the object row, as the refusing round's admission line said it:
// the reason, the rules that refused and the store's sentence with its
// numbers -- the lifetime required against the ceiling, the bytes encoded
// against the limit. A Plan refused at every round ends every round terminal
// and stops detecting, and its row said STATE_BUDGET_EXCEEDED and no more:
// which limit, and by how much, was on a pod log a busy replica rotates in
// minutes. Kept until a later round admits the Plan.
type StateAdmissionRefusal struct {
	Plan   StrategyRef `json:"plan"`
	Reason string      `json:"reason"`
	Rules  []string    `json:"rules,omitempty"`
	Text   string      `json:"text,omitempty"`
	// EvaluationTime is the Slot of the latest refusal; Refusals how many
	// admission calls of the Plan this process has seen refused since
	// FirstAt.
	EvaluationTime int64     `json:"evaluation_time,omitempty"`
	FirstAt        time.Time `json:"first_at"`
	LastAt         time.Time `json:"last_at"`
	Refusals       int       `json:"refusals"`
	// Plans is how many of the object's Plans are refused; the row carries
	// the one refused most recently.
	Plans int `json:"plans,omitempty"`
}

// NoDataMemoryUpkeep is the last this process saw of a Plan's absence memory
// being kept alive, on the object row: which stored shape the last read came
// from, when a renewal last reached the store and whether it renewed, and the
// lifetime a renewal sets. This is the positive evidence. A memory that is
// alive reads exactly like one about to expire, and the write family is
// silent for a steady Plan by design, so neither says whether upkeep works;
// a renewal that reached the store and answered does.
type NoDataMemoryUpkeep struct {
	Plan StrategyRef `json:"plan"`
	// Representation is what the last read said the memory was stored as:
	// NONE or PER_GROUP, as the emitter names them.
	Representation string     `json:"representation,omitempty"`
	LastReadAt     *time.Time `json:"last_read_at,omitempty"`
	// LastAttemptAt is the last renewal that reached the store, whatever it
	// answered; LastRenewedAt the last that set a new lifetime. The store
	// answers "enough life left" to most, which is not a failure. Pointers,
	// so a clock nothing has set is absent rather than the zero time.
	LastAttemptAt *time.Time `json:"last_attempt_at,omitempty"`
	LastRenewedAt *time.Time `json:"last_renewed_at,omitempty"`
	TTLSeconds    int64      `json:"ttl_seconds,omitempty"`
	// Plans is how many of the object's Plans this process has seen memory
	// upkeep for; the row carries the one attempted most recently.
	Plans int `json:"plans,omitempty"`
}

// PlanSeriesMatched is how many PRIMARY series the latest evaluated round
// bound to one Plan, with the Slot it was counted on and when this process
// saw it. Zero is the reading this exists for.
type PlanSeriesMatched struct {
	Plan           StrategyRef `json:"plan"`
	Matched        int         `json:"matched"`
	EvaluationTime int64       `json:"evaluation_time"`
	LastSeenAt     time.Time   `json:"last_seen_at"`
}

// PlanWireFormat is the wire format one Plan's events are published as, as
// the Plan's last evaluation line said it, with when this process last saw
// it. The word is the sink's resolved one -- python_compatible or
// standard_raw_event -- never the historical spelling frozen in the Plan.
type PlanWireFormat struct {
	Plan       StrategyRef `json:"plan"`
	WireFormat string      `json:"wire_format"`
	LastSeenAt time.Time   `json:"last_seen_at"`
}

// NoDataTracking is what one Plan's last deciding no-data round counted, on
// the object row: the horizon it decided against and where that came from,
// the roster it judged, and the three counts the horizon is read from --
// the groups still tracked and reported absent, the absences the round
// stopped, and the groups it met already stopped.
//
// It answers the question a deployment that switched the horizon on has no
// other way to ask: is it doing anything, to which Plans, against which
// number. Before this the answer lived in the persisted memory and in the
// alerts that stopped arriving, and a horizon that reached nothing read
// exactly like one that was never configured.
type NoDataTracking struct {
	Plan StrategyRef `json:"plan"`
	// HorizonSeconds is the Plan's effective horizon as compilation froze it,
	// zero when it has none; HorizonSource says where the tracker reads it
	// as coming from, one of NoDataHorizonSources; HorizonSourceBasis how it
	// read it, one of NoDataHorizonSourceBases -- off the word compilation
	// froze, or by comparing the value with the platform's leaf.
	HorizonSeconds     int64  `json:"horizon_seconds"`
	HorizonSource      string `json:"horizon_source"`
	HorizonSourceBasis string `json:"horizon_source_basis"`
	// RosterSource is the derivation of the expected set, as the round
	// declared it; Expected its size and Present how many arrived.
	RosterSource string `json:"roster_source,omitempty"`
	Expected     uint64 `json:"expected"`
	Present      uint64 `json:"present"`
	// Absent is the groups still tracked and reported absent by that round;
	// ExpiredThisRound the absences it stopped tracking; Suppressed the
	// groups it met already stopped -- what the horizon is holding down.
	Absent           uint64 `json:"absent"`
	ExpiredThisRound uint64 `json:"expired_this_round"`
	Suppressed       uint64 `json:"suppressed"`
	// Dropped is the series the round refused as not matching the item.
	Dropped uint64 `json:"dropped,omitempty"`
	// AbsentAges is Absent by how long each absence has been open, as the
	// round filed them: what the horizon can reach is the last bucket.
	AbsentAges NoDataAbsentAges `json:"absent_ages"`
	// EvaluationTime is the Slot that decided; DecidedAt when this process
	// saw it.
	EvaluationTime int64     `json:"evaluation_time"`
	DecidedAt      time.Time `json:"decided_at"`
	// Emitted is what this replica sent of the Plan's no-data events: the
	// answer to whether the Plan's no-data alert went out and recovered.
	Emitted *NoDataEmitted `json:"emitted,omitempty"`
}

// NoDataEmittedReading is the sentence every Emitted carries, so a count of
// zero is not read as more than it is: a restart or a move of the Query
// Group starts the count again, and older sends are in the alert store.
// Short, because it rides every listed row of the fleet snapshot.
const NoDataEmittedReading = "acknowledged writes on this replica since counting_since, retries included; 0 is none sent here since then, not never"

// NoDataEmitted is what this replica sent of one Plan's no-data events since
// CountingSince, its start: the writes acknowledged by kind, retries
// included, so not a count of alerts; the writes whose acknowledgement is
// unknown, which may have landed; the events known not written; and the
// latest acknowledged event of each kind, with the key the alert store files
// it under. Counted at the write and nowhere earlier: every full round
// decides a NORMAL for every group that reported, and a count of decisions
// says nothing about what reached the store. strategy.get shows the Plan's
// current owner only, so the part sent before a move is not here.
type NoDataEmitted struct {
	Replica       string              `json:"replica"`
	CountingSince time.Time           `json:"counting_since"`
	AbnormalSent  uint64              `json:"abnormal_sent"`
	RecoverySent  uint64              `json:"recovery_sent"`
	AckUnknown    uint64              `json:"ack_unknown"`
	NotWritten    uint64              `json:"not_written"`
	LastAbnormal  *NoDataEmittedEvent `json:"last_abnormal,omitempty"`
	LastRecovery  *NoDataEmittedEvent `json:"last_recovery,omitempty"`
	Reading       string              `json:"reading"`
}

// NoDataEmittedEvent is one acknowledged no-data event and when this replica
// saw its acknowledgement.
type NoDataEmittedEvent struct {
	observability.NoDataEmittedEvent
	SentAt time.Time `json:"sent_at"`
}

// record adds one write's facts, keeping the later event of each kind by
// the Slot that decided it.
func (emitted *NoDataEmitted) record(facts observability.NoDataEmissionFacts, at time.Time) {
	emitted.AbnormalSent += uint64(facts.AbnormalSent)
	emitted.RecoverySent += uint64(facts.RecoverySent)
	emitted.AckUnknown += uint64(facts.AckUnknown)
	emitted.NotWritten += uint64(facts.NotWritten)
	for _, pair := range []struct {
		into **NoDataEmittedEvent
		from *observability.NoDataEmittedEvent
	}{{&emitted.LastAbnormal, facts.LastAbnormal}, {&emitted.LastRecovery, facts.LastRecovery}} {
		if pair.from == nil || (*pair.into != nil && (*pair.into).EvaluationTime > pair.from.EvaluationTime) {
			continue
		}
		*pair.into = &NoDataEmittedEvent{NoDataEmittedEvent: *pair.from, SentAt: at}
	}
}

// NoDataAbsentAges is the age buckets of the absences a round reported: the
// absence began this round, is under an hour old, under a day, a day or
// more. They sum to the row's Absent. A deployment reads its horizon against
// them: a day-long horizon stops what sits in DayOrMore and nothing else,
// and thousands of absences all in the first two buckets are groups that
// report every few rounds and reset their clock -- which no horizon reaches.
type NoDataAbsentAges struct {
	ThisRound uint64 `json:"this_round"`
	UnderHour uint64 `json:"under_hour"`
	UnderDay  uint64 `json:"under_day"`
	DayOrMore uint64 `json:"day_or_more"`
}

func (ages *NoDataAbsentAges) add(other NoDataAbsentAges) {
	ages.ThisRound += other.ThisRound
	ages.UnderHour += other.UnderHour
	ages.UnderDay += other.UnderDay
	ages.DayOrMore += other.DayOrMore
}

// Where a Plan's effective horizon is read as coming from. Compilation
// freezes the source beside the number (contract.NoDataConfigV1
// TrackingHorizonSource), and a line that carries it is read as it says.
// A line that does not -- a Plan compiled before the source was frozen, or
// a Worker from before the line carried it -- is read against the
// platform's own horizon: none when the Plan has no horizon, platform when
// it equals the deployment's, strategy otherwise. Under that fallback a
// strategy that states exactly the platform's value reads as platform --
// the same number, the same behaviour -- until the platform's changes, at
// which point the Plan keeps its own and reads as strategy; a Plan
// inheriting the platform's is recompiled to the new value and goes on
// reading as platform. Unknown is a tracker that was not told the
// platform's horizon, and says so rather than guessing.
//
// That last step -- the inheriting Plan being recompiled -- is not this
// package's to guarantee. It holds because the platform's horizon is part of
// the control leader's candidate-cache round key (controlplane
// NoDataPolicy.key(), read into beginRound): a changed leaf changes the key,
// empties the cache and recompiles every Plan, so a Plan can carry a stale
// inherited value for one compilation round at most. Take the horizon out of
// that key and inherited Plans keep the old value for as long as they live,
// and every one of them reads under the fallback as STRATEGY -- the page
// would say these strategies set their own horizon when none of them did.
// Each row says which way it was read (HorizonSourceBasis), so a reader does
// not take an inferred source for a frozen one, and the fleet counts the
// rows still read by inference: a rollout that has recompiled every Plan
// reads zero there.
const (
	NoDataHorizonNone     = "NONE"
	NoDataHorizonPlatform = "PLATFORM"
	NoDataHorizonStrategy = "STRATEGY"
	NoDataHorizonUnknown  = "UNKNOWN"
)

// NoDataHorizonSources is the closed list, for the page's wording table.
var NoDataHorizonSources = []string{NoDataHorizonNone, NoDataHorizonPlatform, NoDataHorizonStrategy, NoDataHorizonUnknown}

// How a row's horizon source was decided: read off the word compilation
// froze beside the horizon, or inferred by comparing the Plan's value with
// the platform's leaf. Stated on every row rather than implied, so an
// inferred source is not taken for a frozen one.
const (
	NoDataHorizonSourceFrozen   = "FROZEN"
	NoDataHorizonSourceInferred = "INFERRED_BY_VALUE"
)

// NoDataHorizonSourceBases is the closed list, for the page's wording table.
var NoDataHorizonSourceBases = []string{NoDataHorizonSourceFrozen, NoDataHorizonSourceInferred}

// NoDataTrackingSummary is the fleet's one line on the tracking horizon: over
// every no-data Plan whose last deciding round this process (or, merged, the
// counted replicas) saw, how many Plans decide against which kind of horizon,
// and the sum of what those last rounds counted. The counts are the latest
// round of each Plan and not a running total, so they say what the horizon
// is holding down now, not what it ever did; the counter family says that.
type NoDataTrackingSummary struct {
	// Plans is the no-data Plans with a deciding round on record; the
	// three by-source counts partition them, with Unknown for a tracker not
	// told the platform's horizon.
	Plans           int `json:"plans"`
	HorizonNone     int `json:"horizon_none"`
	HorizonPlatform int `json:"horizon_platform"`
	HorizonStrategy int `json:"horizon_strategy"`
	HorizonUnknown  int `json:"horizon_unknown,omitempty"`
	// Expected, Absent, ExpiredThisRound and Suppressed are the sums of the
	// same fields over each Plan's last deciding round.
	Expected         uint64           `json:"expected"`
	Absent           uint64           `json:"absent"`
	ExpiredThisRound uint64           `json:"expired_this_round"`
	Suppressed       uint64           `json:"suppressed"`
	AbsentAges       NoDataAbsentAges `json:"absent_ages"`
	// LastDecidedAt is the latest deciding round seen.
	LastDecidedAt time.Time `json:"last_decided_at,omitempty"`
	// AbnormalSent, RecoverySent, AckUnknown and NotWritten are the sums of
	// the Plans' Emitted, and PlansSent how many Plans sent anything: what
	// these replicas sent since each one's start, not ever. PlansSent counts
	// a Plan with at least one acknowledged write, not one whose writes were
	// all unknown or refused.
	AbnormalSent uint64 `json:"abnormal_sent"`
	RecoverySent uint64 `json:"recovery_sent"`
	AckUnknown   uint64 `json:"ack_unknown"`
	NotWritten   uint64 `json:"not_written"`
	PlansSent    int    `json:"plans_sent"`
	// HorizonSourceInferred is how many of the Plans' sources were read by
	// inference rather than off the frozen word: Plans compiled before the
	// source was frozen, or lines from a Worker before it carried the word.
	// Zero once every Plan has been recompiled and every Worker rolled; a
	// count above zero says how much of the by-source partition still rests
	// on the comparison.
	//
	// A pointer, because the count exists for the rollout and a rollout is
	// when a replica from before the count publishes a summary without it:
	// read as zero, that replica's Plans -- every one of them inferred, since
	// its build knew no frozen word -- would be the ones missing from exactly
	// the number that is meant to say how many are left. Absent is therefore
	// read as "all of this replica's Plans", and only a replica that counted
	// says a number.
	HorizonSourceInferred *int `json:"horizon_source_inferred,omitempty"`
}

// add folds one Plan's word, or another replica's whole summary, in.
func (summary *NoDataTrackingSummary) add(other NoDataTrackingSummary) {
	summary.Plans += other.Plans
	summary.HorizonNone += other.HorizonNone
	summary.HorizonPlatform += other.HorizonPlatform
	summary.HorizonStrategy += other.HorizonStrategy
	summary.HorizonUnknown += other.HorizonUnknown
	summary.Expected += other.Expected
	summary.Absent += other.Absent
	summary.ExpiredThisRound += other.ExpiredThisRound
	summary.Suppressed += other.Suppressed
	summary.AbsentAges.add(other.AbsentAges)
	summary.AbnormalSent += other.AbnormalSent
	summary.RecoverySent += other.RecoverySent
	summary.AckUnknown += other.AckUnknown
	summary.NotWritten += other.NotWritten
	summary.PlansSent += other.PlansSent
	if other.LastDecidedAt.After(summary.LastDecidedAt) {
		summary.LastDecidedAt = other.LastDecidedAt
	}
	inferred := other.Plans
	if other.HorizonSourceInferred != nil {
		inferred = *other.HorizonSourceInferred
	}
	total := inferred
	if summary.HorizonSourceInferred != nil {
		total += *summary.HorizonSourceInferred
	}
	summary.HorizonSourceInferred = &total
}

// summaryOf is one Plan's word as a summary of one.
func (tracking NoDataTracking) summaryOf() NoDataTrackingSummary {
	summary := NoDataTrackingSummary{
		Plans: 1, Expected: tracking.Expected, Absent: tracking.Absent,
		ExpiredThisRound: tracking.ExpiredThisRound, Suppressed: tracking.Suppressed, LastDecidedAt: tracking.DecidedAt,
		AbsentAges: tracking.AbsentAges,
	}
	inferred := 0
	if tracking.HorizonSourceBasis != NoDataHorizonSourceFrozen {
		inferred = 1
	}
	summary.HorizonSourceInferred = &inferred
	switch tracking.HorizonSource {
	case NoDataHorizonNone:
		summary.HorizonNone = 1
	case NoDataHorizonPlatform:
		summary.HorizonPlatform = 1
	case NoDataHorizonStrategy:
		summary.HorizonStrategy = 1
	default:
		summary.HorizonUnknown = 1
	}
	return summary
}

// LastError is the last error a round of this object returned.
//
// Text is the error's own words, sanitised and bounded by the same limit the
// control source's failure text is; Type is the Go type that carried it,
// which is what tells a wrapped contract failure from a transport error when
// the words do not. EvaluationTime is the Slot the round was on, and
// Attempts how many rounds in a row have failed on that same Slot -- a round
// that keeps failing on one Slot is stuck, a round that fails on each new
// Slot is unlucky, and the count is the difference.
type LastError struct {
	Text           string    `json:"text"`
	Type           string    `json:"type,omitempty"`
	EvaluationTime int64     `json:"evaluation_time,omitempty"`
	At             time.Time `json:"at"`
	Attempts       int       `json:"attempts"`
	// Operation is the dependency operation the failing round reported,
	// when it reported one: the query, the commit, the state write.
	Operation string `json:"operation,omitempty"`
}

// CoverageRejected is the fleet's copy of the observer's coverage rejection:
// the rule name from observability.CoverageRejectionRules and the series when
// the rule is about one window.
type CoverageRejected struct {
	Rule   string `json:"rule"`
	Series string `json:"series,omitempty"`
}

// HistoryCoverage is how far short of the required detection window this
// object's series were, and for how many consecutive rounds.
//
// It exists to separate two things that report HISTORY_WARMING identically on
// every round and need opposite responses:
//
//   - A window that is filling. A series a round or two old is short by a
//     point or two, and the next few rounds finish it. Nobody needs to do
//     anything.
//   - A window that will never fill. When a series lives for less time than
//     the window spans -- a network device that exists as long as one pod, a
//     container name that is never reused -- most of the window is missing on
//     every round, for ever. An alert on such an object can be raised, because
//     the anomalous branch is decided before the completeness gate; it can
//     never clear on its own, because recovery is decided behind it.
//
// The second is not a defect in this deployment and not a capacity problem.
// It is a strategy whose series identity contains something that churns, and
// what it needs is a change to the strategy, not to alarmd. But a reader
// cannot reach that conclusion from a label both cases share.
// GapGuard is one held gap scope of one of the object's Plans, as the round
// that read it reported it: which scope, whether it is counting up (WARMING)
// or holding a gap (GAPPED), why, and where its count stands. A warming
// scope has a k/N; a gapped one has no count to show, and a page that showed
// k/N against it would read a stalled count where there is none. Rounds is
// how many rounds this process saw the scope held; UnchangedRounds how many
// in a row its count did not move, which for a gapped scope at zero is how
// long the guard has held without the release condition advancing.
type GapGuard struct {
	Plan     StrategyRef `json:"plan"`
	Scope    string      `json:"scope"`
	Status   string      `json:"status"`
	Reason   string      `json:"reason,omitempty"`
	Required uint32      `json:"required"`
	Observed uint32      `json:"observed"`
	// Progress is the emitter's word for where Observed stands against
	// Required -- none, partial, ready -- carried as reported rather than
	// derived again here, so the row and the metric label say the same thing
	// of the same round. A held scope reading ready is a guard whose release
	// condition is met and which has not released: the emitter's third word
	// exists to tell that apart from part way, and a reader deriving two words
	// from the counts would fold it back into them.
	Progress        string    `json:"progress"`
	FirstAt         time.Time `json:"first_at"`
	LastAt          time.Time `json:"last_at"`
	Rounds          int       `json:"rounds"`
	UnchangedRounds int       `json:"unchanged_rounds"`
	// SeriesMatched is how many PRIMARY series the latest evaluated round
	// bound to the guard's Plan, and SeriesMatchedKnown whether a round has
	// said: a guard at 0 of N whose Plan bound no series is not warming, it
	// has nothing to warm on, and the two look the same without this.
	SeriesMatched      int  `json:"series_matched"`
	SeriesMatchedKnown bool `json:"series_matched_known"`
	// Measure says what Observed counts: the points that arrived since the
	// guard's trigger, so it climbs one per round while the window beside it
	// on the row (HistoryCoverage.WorstValid) holds points from either side
	// of the trigger and can stand still as one leaves for each that
	// arrives. Two numbers on one row against the same Required, one moving
	// and one not, read as a contradiction until each says what it counts;
	// a note beside them is copied away and the numbers are not.
	Measure string `json:"observed_measure"`
}

// GuardObservedMeasure is the word GapGuard.Measure carries.
const GuardObservedMeasure = "points_since_trigger"

// CoverageValidMeasure is the word HistoryCoverage.Measure carries.
const CoverageValidMeasure = "points_in_window"

// GapGuardStatuses and GapProgressValues are the closed vocabularies a held
// scope's Status and Progress take, as the emitter defines them; here for the
// page's completeness test, which holds its words to these lists.
var (
	GapGuardStatuses  = []string{string(model.GapStatusGapped), string(model.GapStatusWarming)}
	GapProgressValues = contract.GapScopeProgressValues
)

// GapGuardReasons is every reason a held scope has been seen to carry: the
// contract's own set -- the query-result reasons and HISTORY_WARMING -- and
// the two a query-free completion writes on the marker it leaves
// (execution.ExpiredRangeProjectionV1.CompletionReason), which the contract
// does not list and the metric folds into "other". The page holds its words
// to this list, so a reason reaching the row prints as words and not as its
// code: on a live deployment SNAPSHOT_UNAVAILABLE and EXECUTION_BUDGET_EXHAUSTED
// were both on rows, and neither had words.
var GapGuardReasons = append(contract.GapScopeReasons(),
	contract.ReasonGapSkipped, contract.ReasonSnapshotUnavailable)

// MaxGuardsPerRow bounds how many held scopes a row carries: the worst few,
// gapped before warming, the least advanced first. A Query Group with many
// Plans and levels can hold dozens, and the row is read for whether the
// object is waiting on a guard that is moving, not for the list.
const MaxGuardsPerRow = 4

type HistoryCoverage struct {
	// Levels and Short are the counts from the last round: how many Level
	// windows were summarised, and how many held fewer points than required.
	Levels uint32 `json:"levels"`
	Short  uint32 `json:"short"`
	// Empty is how many of the short windows held no valid position at all.
	// It is the difference between "not alive long enough yet" and "nothing is
	// arriving", which report the same reason and need opposite responses.
	Empty uint32 `json:"empty"`
	// WorstValid and WorstRequired are one window's pair -- the worst one --
	// never a minimum of one field beside a maximum of the other. Measure
	// says what WorstValid counts: the valid points in the window as it
	// stands, either side of any guard's trigger, which is why it can hold
	// still while a guard on the same row counts up (see GapGuard.Measure).
	WorstValid    uint32 `json:"worst_valid"`
	WorstRequired uint32 `json:"worst_required"`
	Measure       string `json:"valid_measure"`
	// ShortRounds is how many consecutive rounds have reported a short window,
	// counted by this process and therefore no older than it.
	//
	// This is the field that makes the distinction possible. One round cannot
	// tell a filling window from a permanently short one; both are short. Only
	// the sequence separates them, and a filling window converges.
	ShortRounds uint32 `json:"short_rounds"`
	// RefusedRounds is how many rounds of that run had their window reading
	// refused by the observer. The run counts are held over such a round,
	// neither extended nor ended, so a run with refusals in it is longer in
	// time than ShortRounds rounds, and this says by how many.
	RefusedRounds uint32 `json:"refused_rounds,omitempty"`
	// Held says this is the last reading of the run, kept on a row whose
	// latest round was refused (CoverageRejected is beside it). The counts
	// are the run's as they stood; the per-round facts are that reading's.
	Held bool `json:"held,omitempty"`
	// EmptyRounds is the same count for windows holding nothing at all. It is
	// tracked separately rather than inferred from ShortRounds: a window can
	// be short for an hour and empty only for the last two rounds, and those
	// last two are the ones that mean the data stopped.
	EmptyRounds uint32 `json:"empty_rounds"`
	// Guarded is how many of these windows reported a completeness that was not
	// computed this round.
	//
	// A Level whose persisted state says WARMING or GAPPED forces that verdict
	// onto every evaluation until the loaded history already forms a full window
	// at the last processed record; a Plan gap record does the same. The counts
	// beside it stay live. So the reason a row shows can be older than the
	// numbers under it, and a window that has already refilled keeps reporting
	// what it said before it did -- Short can be zero on a row whose reason says
	// the window is gapped, which is the page stating two opposite things about
	// one object in one line.
	//
	// This is not a defect in the guard. Releasing it early would let a Level
	// decide recovery off a window that is complete only because the missing
	// positions aged out. It is a defect in reporting the held verdict as though
	// it were this round's finding.
	Guarded uint32 `json:"guarded,omitempty"`
	// Fresh is how many windows this round belonged to a series with no
	// persisted state, and ShortFresh how many of the short ones did.
	//
	// The comment above this type says the second case -- a series whose
	// identity churns -- is a strategy problem rather than an alarmd one, and
	// that a reader cannot reach that conclusion from a label both cases share.
	// This pair is the evidence for it, and it is the first thing published here
	// that carries any trace of series identity. Not the identity itself: only
	// whether this round had ever seen this one before, which is the whole of
	// what the question needs.
	//
	// Kept as two counts against two denominators. ShortFresh belongs to Short
	// and Fresh to Levels, and an object where every window is fresh because it
	// just started is a different statement from one where only the short
	// windows are.
	Fresh      uint32 `json:"fresh,omitempty"`
	ShortFresh uint32 `json:"short_fresh,omitempty"`
	// Unusable is how many windows' latest record the detection could not use
	// (UNAVAILABLE or ERROR), and UnusableReason why, from the first of them.
	// An empty window is made of these: the record arrived and was unusable,
	// every round. So a starved window is not "no data" -- the data is there
	// -- and the reason says whether the strategy names a field the records do
	// not carry, the value has the wrong shape, or an algorithm declined it.
	Unusable       uint32 `json:"unusable,omitempty"`
	UnusableReason string `json:"unusable_reason,omitempty"`
	// UnreadInputs is how many of Unusable had another input of the round
	// that was not read, and UnreadReasons why, every reason, strongest
	// first: the detection had the record and not what it compares it with.
	UnreadInputs  uint32   `json:"unread_inputs,omitempty"`
	UnreadReasons []string `json:"unread_reasons,omitempty"`
	// Resumed and Constrained are the series this round handled without
	// summarising a window for them: Resumed because their State was already
	// applied at this Slot's version, so the round was bookkeeping and not an
	// evaluation; Constrained because their State could not be loaded.
	//
	// They are the denominator Levels lacks. Levels answers "how many windows
	// did this round summarise", and a round that resumed 227 of 249 series
	// reports 22 -- which on the page, without these, is the same shape as an
	// object that has 22. Not omitempty on purpose: a zero here is the
	// statement that every series was evaluated, and it is the reading a
	// reader needs to see before trusting Levels as a size.
	Resumed     uint32 `json:"resumed"`
	Constrained uint32 `json:"constrained"`
	// Superseded is the series the round did not evaluate because their
	// State was a later Slot's: the store went back behind Progress, or a
	// replay crossed a later write. Zero on a healthy object; not omitempty,
	// for the same reason as the two above.
	Superseded uint32 `json:"superseded"`
	// ConstrainedRounds is how many consecutive rounds could load no State
	// for any series, and ResumedRounds the same for rounds that summarised
	// no window because every series was already applied at the Slot's
	// version. The two counts above are this round's and nothing keeps
	// them: a round that could load nothing leaves no trace once the next
	// round replaces it, so a run of them and a single one read the same on
	// the row -- and on a live deployment the only way to see one was to
	// sample the interface at the moment it happened. Counted here for the
	// same reason ShortRounds is: one round cannot tell a blip from a
	// state.
	ConstrainedRounds uint32 `json:"constrained_rounds"`
	ResumedRounds     uint32 `json:"resumed_rounds"`
	// Abnormal is how many Level verdicts in the last round were ABNORMAL and
	// AbnormalOnIncomplete how many of those were reached on a window that was
	// not full. The trigger decides ABNORMAL before it reads completeness, so
	// an alert can open on a window that will never fill -- and then never
	// close. The pair says whether that is happening on this object, which is
	// the difference between "recovery cannot be decided" as a footnote and as
	// an alert somebody is looking at.
	Abnormal             uint32 `json:"abnormal,omitempty"`
	AbnormalOnIncomplete uint32 `json:"abnormal_on_incomplete,omitempty"`
	// FreshRounds is how many consecutive rounds every short window belonged to
	// a series with no loaded history.
	//
	// The predicate is "every one", not "at least one", and it resets on a
	// single short window that had history. That is deliberately the strict
	// direction: this counter is what sends a reader to change a strategy's
	// aggregation dimensions, and the cost of claiming churn that is not there
	// is an operator editing a working strategy. A round where some long-lived
	// series is also short is a round where churn is not the whole story, and
	// this says so by going back to zero.
	//
	// The run is what makes it mean anything. One round of it follows every
	// StateGeneration change -- an edit re-keys every series at once, so they
	// all load nothing and all look new -- and that round is indistinguishable
	// from churn. A run longer than the window is wide is not.
	FreshRounds uint32 `json:"fresh_rounds,omitempty"`
	// HeldFullRounds is how many rounds in a row the windows have been full
	// while a guard still held them. The guard converges on the first full
	// record, so one such round is the guard releasing and two is a guard
	// that should have released. It has its own counter because no other
	// clock on the row can tell the two apart: the reason clock runs on the
	// completion/reason pair, which does not change when a short window
	// fills, so on the round a guard should converge it already reads as
	// many rounds as the window was short for.
	HeldFullRounds uint32 `json:"held_full_rounds,omitempty"`
	// PreviousWorstValid is the worst level's valid count the round before,
	// when there was one (PreviousKnown); NoProgressRounds is how many
	// consecutive rounds that count has not risen. Together they say whether
	// the window is filling -- the one fact that makes "等窗口填满" advice
	// rather than hope.
	PreviousWorstValid uint32 `json:"previous_worst_valid,omitempty"`
	PreviousKnown      bool   `json:"previous_known,omitempty"`
	NoProgressRounds   uint32 `json:"no_progress_rounds,omitempty"`
	// UnchangedRounds is how many consecutive rounds the worst valid count
	// has been exactly the count before -- flat, as against not risen. A
	// falling count is a window being emptied one hole per round; a flat
	// short count is a fixed set of holes sliding through a window that
	// fills as fast as it drains. NoProgressRounds reads the same for both.
	UnchangedRounds uint32 `json:"unchanged_rounds,omitempty"`
	// WorstWindow names the window the worst pair belongs to (series and
	// Level, as WindowRow.Key), and WorstWindowChanged says it is not the
	// window the pair belonged to the round before. The round-over-round
	// counters above compare the worst pair across rounds, and the pair
	// moves between series: on a live object it read 8 of 9, then 6, then
	// 4, over a round with one series, then two, then three -- three
	// windows, read as one losing points. The counters reset when the
	// window changes, and this says when they did.
	WorstWindow        string `json:"worst_window,omitempty"`
	WorstWindowChanged bool   `json:"worst_window_changed,omitempty"`
	// Windows names the worst short windows of the last round, each hole
	// read against the rounds this process remembers for the object: whose
	// minute it is. It is the answer to the question the counts leave open
	// -- which minutes, and did this side ask for them.
	Windows []WindowRow `json:"windows,omitempty"`
	// RoundsRemembered is how many recent rounds the holes were read against,
	// and RoundsKept the most this process keeps for the object: every round
	// from where its windows start, when the worker says where (then the two
	// are equal), else the last RecentRoundsKept. A hole older than the
	// remembered rounds reads NOT_IN_MEMORY, which is a limit of the reader,
	// not a finding about the round.
	RoundsRemembered int `json:"rounds_remembered,omitempty"`
	RoundsKept       int `json:"rounds_kept,omitempty"`
	// RoundsHeldThrough is the latest minute whose round this process let go
	// because its observation memory line refused the rounds more room,
	// while the windows still reach it. A listed hole at or before it that no
	// remembered round covers is HELD_BY_MEMORY_LINE, counted as
	// WindowHoleCounts.HeldByLine; a hole past the listing bound stays
	// NOT_IN_MEMORY, its minute unknown. Absent when none is.
	RoundsHeldThrough *time.Time `json:"rounds_held_through,omitempty"`
	// UnlistedHolesAnswered says every short window the round did not name
	// is short only at minutes whose round answered its query whole, with data
	// or empty, and with no unusable point in any of them: the data's, read
	// the same way a named window's holes are. It is set only when some short windows went
	// unnamed, and only from the worker's union of missing minutes; a round
	// whose union is truncated or absent leaves it false.
	UnlistedHolesAnswered bool `json:"unlisted_holes_answered,omitempty"`
	// UnlistedHolesBeforeThisProcess says the same of the unnamed windows
	// with one difference: some of their minutes are before the first round
	// this process remembers for the object (BEFORE_THIS_PROCESS), and every
	// other minute's round answered whole. Nothing is decided on them yet;
	// they are the reader's own gap, and they close as the window slides.
	UnlistedHolesBeforeThisProcess bool `json:"unlisted_holes_before_this_process,omitempty"`
}

// HoleCause is whose a missing position is, read from the round of that
// minute as this process remembers it. The closed list the page words.
// CauseScope is the part of a round its completion cause was found in.
type CauseScope struct {
	StrategyID string  `json:"strategy_id,omitempty"`
	BusinessID string  `json:"business_id,omitempty"`
	LevelID    *uint32 `json:"level_id,omitempty"`
	Query      string  `json:"query,omitempty"`
}

// CauseOrigin is whose a row's cause reason is. Origin is physical (the
// round met it itself), carried (a stored guard's, repeated on this round)
// or unknown (CauseOriginUnknown); Slot and Cause are where a carried guard
// came from, absent when it was stamped by a build that did not record it.
type CauseOrigin struct {
	Origin string `json:"origin"`
	Slot   int64  `json:"slot,omitempty"`
	Cause  string `json:"cause,omitempty"`
}

// CauseOriginUnknown is the origin of a reason this process holds without
// knowing whose it is: restored from a summary that never recorded it, or
// published by a replica whose build did not. Never read as physical.
const CauseOriginUnknown = "unknown"

// CauseOriginDerived is the origin of a reason that is alarmd's own
// judgement rather than anything a round met or carried: a cause word a
// round is filed under, a check word, an UNKNOWN verdict's reason.
const CauseOriginDerived = "derived"

// unknownCauseOrigin is the origin a reason held without one carries.
func unknownCauseOrigin() *CauseOrigin {
	return &CauseOrigin{Origin: CauseOriginUnknown}
}

// heldCauseOrigin is the origin of a reason held without one - restored, or
// from a replica on an older build: derived for a cause word a round is
// filed under (FiledCauses), which is alarmd's own on every build, and
// unknown for any other reason, which could have been either.
func heldCauseOrigin(reason string) *CauseOrigin {
	if slices.Contains(FiledCauses, reason) {
		return &CauseOrigin{Origin: CauseOriginDerived}
	}
	return unknownCauseOrigin()
}

// settleCauseOrigin gives a row that has a reason and no origin the one a
// held reason has, so an absent origin means only an absent reason.
func settleCauseOrigin(anomaly *Anomaly) {
	if anomaly.CauseReason != "" && anomaly.CauseOrigin == nil {
		anomaly.CauseOrigin = heldCauseOrigin(anomaly.CauseReason)
	}
}

// causeOriginOf is a round's cause origin as a row carries it; nil for a
// round that named no reason.
//
// A round filed under its cause word (roundFiledUnder: GAP_GUARD_WARMING,
// SNAPSHOT_CORRUPT) has alarmd's own classification for a reason: derived,
// and so is a reason the catalogue says alarmd judged (an out-of-hours
// EFFECTIVE_TIME_INACTIVE), unless a stored guard carried it here. A carried
// guard behind it still names where it came from.
func causeOriginOf(reason string, filedUnderCause bool, carried *observability.CarriedReasonFacts) *CauseOrigin {
	if reason == "" {
		return nil
	}
	origin := &CauseOrigin{Origin: observability.ReasonOriginOf(observability.ReasonCode(reason), carried != nil)}
	if filedUnderCause {
		origin.Origin = CauseOriginDerived
	}
	if carried != nil && carried.Known() {
		origin.Slot, origin.Cause = carried.OriginSlot, string(carried.OriginCause)
	}
	return origin
}

// causeScopeOf is a round's cause scope as a row carries it.
func causeScopeOf(facts *observability.CompletionScopeFacts) *CauseScope {
	if facts == nil {
		return nil
	}
	scope := &CauseScope{StrategyID: facts.StrategyID, BusinessID: facts.BusinessID, Query: facts.PhysicalQuery}
	if facts.HasLevel {
		level := facts.LevelID
		scope.LevelID = &level
	}
	return scope
}

type HoleCause string

const (
	// The round of that minute ran, its query answered whole and carried
	// records, and this series was not among them: the data's, as far as the
	// query could see at the time. Late-arriving data reads the same until
	// it arrives.
	HoleAnsweredWithoutSeries HoleCause = "ROUND_ANSWERED_WITHOUT_SERIES"
	// The round ran, the query answered whole and carried no record at all:
	// the whole object had no data that minute, not this series alone.
	HoleAnsweredEmpty HoleCause = "ROUND_ANSWERED_EMPTY"
	// The round's query did not answer whole -- partial, unavailable, another
	// input it needs beside the primary not read, or the Slot skipped without
	// a query -- so the minute was never seen whole. This side's or its
	// dependency's, and the reason names which.
	HoleInputIncomplete HoleCause = "ROUND_INPUT_INCOMPLETE"
	// A record arrived at that minute and the Level could not use it: the
	// strategy's or the detection's, and the row's unusable reason says why.
	HolePointUnusable HoleCause = "POINT_UNUSABLE"
	// The round of that minute is remembered and ran a query, but what its
	// primary answered is not on record: the completion carried no primary
	// fact, or carried a word outside the contract's list. Not knowing what
	// the round said is its own reading, apart from the round saying
	// PARTIAL -- folding the two would make "the dependency did not answer"
	// and "this side did not write it down" one name, the strongest one.
	HolePrimaryUnrecorded HoleCause = "ROUND_PRIMARY_UNRECORDED"
	// No round this process remembers evaluated that minute, and it is not
	// one before the first round this process remembers for the object:
	// older than the rounds kept, or a hole listed beyond the listing bound.
	// A limit of the reader, not a finding.
	HoleNotInMemory HoleCause = "NOT_IN_MEMORY"
	// The minute is before the first round this process remembers for the
	// object: this process started, or took the object over from another
	// replica, after it. The tracker is fed by this replica's own
	// completions, so a new owner remembers nothing of the old one's rounds.
	// A limit of the reader like NOT_IN_MEMORY, apart from it because it
	// ends by itself: once the window slides past that first round every
	// minute in it is one this process saw.
	HoleBeforeThisProcess HoleCause = "BEFORE_THIS_PROCESS"
	// No round this process remembers evaluated that minute because it let
	// that round go: the observation memory line refused the object's rounds
	// more room (RoundsHeldThrough). A limit of the reader like NOT_IN_MEMORY,
	// apart from it because it names why and ends by itself: once the
	// windows start past it, it is no longer read.
	HoleHeldByLine HoleCause = "HELD_BY_MEMORY_LINE"
)

// HoleCauses is the closed list, for the page's completeness check.
var HoleCauses = []HoleCause{HoleAnsweredWithoutSeries, HoleAnsweredEmpty, HoleInputIncomplete, HolePointUnusable,
	HolePrimaryUnrecorded, HoleNotInMemory, HoleBeforeThisProcess, HoleHeldByLine}

// WindowVerdict is what a window's holes say together about whose the
// shortfall is. Decided here from the causes, so the page states a verdict
// the code reached and not a distinction it leaves the reader to draw.
type WindowVerdict string

const (
	// Every hole is a minute the query answered whole without this series:
	// the data was not there when asked for.
	VerdictDataAbsentWhenQueried WindowVerdict = "DATA_ABSENT_WHEN_QUERIED"
	// At least one hole is a minute this side did not see whole. Outranks
	// the rest: a window with one such hole cannot be handed to the data
	// owner as theirs.
	VerdictInputIncomplete WindowVerdict = "INPUT_INCOMPLETE"
	// No incomplete round, and at least one hole is a record the Level
	// could not use.
	VerdictPointsUnusable WindowVerdict = "POINTS_UNUSABLE"
	// Nothing this side did wrong is on record, and at least one hole is a
	// minute this process cannot speak for -- not remembered, or remembered
	// without what the query answered. Also a window with no hole on record:
	// a shortfall nothing explains is not the data's by default.
	VerdictUnknown WindowVerdict = "UNKNOWN"
	// No incomplete round, and at least one hole is a minute the query
	// answered whole with no rows at all. That is a fact about the query --
	// it matched nothing -- and not a series missing its points, so it is
	// never read as sparse data.
	VerdictQueryAnsweredEmpty WindowVerdict = "QUERY_ANSWERED_EMPTY"
)

// WindowVerdicts is the closed list, for the page's completeness check.
var WindowVerdicts = []WindowVerdict{VerdictDataAbsentWhenQueried, VerdictInputIncomplete, VerdictPointsUnusable, VerdictUnknown, VerdictQueryAnsweredEmpty}

// WindowRow is one short window of the last round, by identity, with each
// listed hole read against the object's remembered rounds.
type WindowRow struct {
	// Key is the Plan, series digest and Level joined, the identity a reader
	// follows across rounds; Strategy, Business, Series and Level are the
	// same parts apart. The Plan is in it because Level is an ordinal inside
	// a Plan -- two strategies sharing a Query Group both call theirs Level
	// 1 -- and because the reader of this table goes and changes a strategy,
	// which a series digest and a number do not name.
	Key      string    `json:"key"`
	Strategy string    `json:"strategy_id,omitempty"`
	Business string    `json:"business_id,omitempty"`
	Series   string    `json:"series"`
	Level    uint32    `json:"level"`
	Valid    uint32    `json:"valid"`
	Required uint32    `json:"required"`
	End      time.Time `json:"end"`
	Guarded  bool      `json:"guarded,omitempty"`
	// GuardReason is the reason the guard holding this window was raised
	// with -- per window, which is what "最初触发" on a row of several
	// windows could not be.
	GuardReason string `json:"guard_reason,omitempty"`
	Fresh       bool   `json:"fresh,omitempty"`
	// Holes are the listed empty positions, oldest first, each with whose
	// minute it is. MissingTotal and UnusableTotal count every hole, listed
	// or not.
	Holes         []WindowHole     `json:"holes,omitempty"`
	MissingTotal  uint32           `json:"missing_total"`
	UnusableTotal uint32           `json:"unusable_total"`
	HolesBy       WindowHoleCounts `json:"holes_by"`
	Verdict       WindowVerdict    `json:"verdict"`
}

// WindowHole is one empty position and the round of its minute.
type WindowHole struct {
	At    time.Time `json:"at"`
	Cause HoleCause `json:"cause"`
	// Round is the completion kind of the remembered round at that minute
	// and Reason its reason, when one is remembered; Inferred says the
	// round was matched by the object's fixed offset between Slot and
	// record time rather than by a record time it reported -- a round that
	// carried no record reports none.
	Round    string `json:"round,omitempty"`
	Reason   string `json:"reason,omitempty"`
	Inferred bool   `json:"inferred,omitempty"`
	// OutsideEffectiveTime says the window's Level schedule puts the hole's
	// own evaluation time outside its effective time: the Worker asked the
	// schedule for that minute. Reason then reads EFFECTIVE_TIME_INACTIVE
	// whatever the round at that minute did -- answered empty, could not
	// query, was given up or warming -- because out of hours nothing was due
	// to be detected; Round keeps what it did.
	OutsideEffectiveTime bool `json:"outside_effective_time,omitempty"`
}

// WindowHoleCounts is the holes of one window by cause, over every hole:
// the listed ones by their cause, the unlisted as NotInMemory.
type WindowHoleCounts struct {
	AnsweredWithoutSeries uint32 `json:"answered_without_series"`
	AnsweredEmpty         uint32 `json:"answered_empty"`
	InputIncomplete       uint32 `json:"input_incomplete"`
	Unusable              uint32 `json:"unusable"`
	PrimaryUnrecorded     uint32 `json:"primary_unrecorded"`
	NotInMemory           uint32 `json:"not_in_memory"`
	BeforeThisProcess     uint32 `json:"before_this_process"`
	HeldByLine            uint32 `json:"held_by_line"`
}

// verdictOf reads the counts into the one word: this side's incomplete
// rounds first, then unusable records, then the data's only when every hole
// is accounted for as the data's, else unknown. A hole whose round is
// remembered without its primary's answer is unknown, never this side's:
// the strongest word is not the fallback for a word that is missing.
func verdictOf(counts WindowHoleCounts) WindowVerdict {
	switch {
	case counts.InputIncomplete > 0:
		return VerdictInputIncomplete
	case counts.Unusable > 0:
		return VerdictPointsUnusable
	case counts.NotInMemory > 0 || counts.PrimaryUnrecorded > 0 || counts.BeforeThisProcess > 0 || counts.HeldByLine > 0:
		return VerdictUnknown
	case counts.AnsweredEmpty > 0:
		return VerdictQueryAnsweredEmpty
	case counts.AnsweredWithoutSeries > 0:
		return VerdictDataAbsentWhenQueried
	default:
		return VerdictUnknown
	}
}

// WindowFill is what the row can say about a short window whose worst valid
// count has been flat for WindowFillSteadyRounds rounds: how many positions
// it is short by, how long the window is, and -- from the flatness alone --
// the latest the shortfall can last if it is holes sliding through.
//
// The projection rests on one fact and reads no history: a count flat for k
// rounds means no new hole was punched in those k rounds, so the newest hole
// is at least k rounds old and leaves the window within required − k more.
// It is an upper bound, stated as one, and it moves in exactly one
// direction unless a new hole is punched -- at which point the count drops,
// k resets, and the bound moves back by as much. That is the honest shape
// of it: a window longer than the gap between rollouts gets a new hole per
// rollout and the bound recedes each time, and the row shows that happening
// rather than a countdown that quietly restarts.
//
// A count flat for at least as many rounds as the window is long is not
// holes sliding: a hole punched that long ago has left. That is the other
// reading, and it is on the row as Sliding false: the same positions have
// been missing every round for longer than the window, which is the newest
// points not arriving -- data late or sparse -- and no amount of waiting
// fills it.
//
// Beside either reading: an anomaly still fires on a short window -- the
// trigger decides ABNORMAL before it reads completeness -- and only the
// recovery waits for the window to fill. What that costs depends on the
// Plans' wire format, which the row carries beside this: the
// Python-compatible exit publishes anomaly points and nothing else, so on
// such a Plan alarmd's recovery never leaves -- the consumer recovers and
// closes its alerts by the checkpoints the backend's own detection writes,
// which alarmd does not -- and a short window changes nothing downstream.
// Only a standard raw event Plan waits. The page words the cost per row from
// WireFormats; this struct states the mechanism.
type WindowFill struct {
	// Holes is required − valid on the worst window; Required the window's
	// length in positions; PeriodSeconds the object's evaluation period, so
	// SpanSeconds = Required × PeriodSeconds is how long the window is in
	// time. Measure names what the positions are.
	Holes         uint32 `json:"holes"`
	Required      uint32 `json:"required"`
	PeriodSeconds int64  `json:"period_seconds"`
	SpanSeconds   int64  `json:"span_seconds"`
	Measure       string `json:"measure"`
	// UnchangedRounds is how many rounds the count has been flat.
	UnchangedRounds uint32 `json:"unchanged_rounds"`
	// Sliding says the flat run is shorter than the window, so the shortfall
	// can still be holes sliding through; LatestFillBy is then the latest the
	// last of them leaves, from the flatness alone. Absent when not sliding.
	Sliding      bool       `json:"sliding"`
	LatestFillBy *time.Time `json:"latest_fill_by,omitempty"`
	// AnomaliesStillFire is stated rather than left to the reader: the
	// trigger decides ABNORMAL before completeness, so a short window holds
	// up recovery and nothing else.
	AnomaliesStillFire bool `json:"anomalies_still_fire"`
}

// WindowFillSteadyRounds is how many rounds the worst valid count must have
// been flat before the row projects from it: one round says nothing, two is
// a coincidence, three is a run.
const WindowFillSteadyRounds = 3

// WindowFillMinSpan is the shortest window the row bothers to project for:
// a window that fills within the hour fills before anyone reads the row.
const WindowFillMinSpan = time.Hour

// WindowFillOf reads the fill projection off a row, given the object's
// period, or nil when the row has nothing to project from: no coverage,
// nothing short, a count not flat for WindowFillSteadyRounds, no period, or
// a window shorter than WindowFillMinSpan.
func WindowFillOf(anomaly Anomaly, periodSeconds int64, now time.Time) *WindowFill {
	coverage := anomaly.Coverage
	if coverage == nil || coverage.Short == 0 || coverage.WorstValid >= coverage.WorstRequired ||
		coverage.UnchangedRounds < WindowFillSteadyRounds || periodSeconds <= 0 {
		return nil
	}
	span := int64(coverage.WorstRequired) * periodSeconds
	if time.Duration(span)*time.Second < WindowFillMinSpan {
		return nil
	}
	fill := &WindowFill{
		Holes: coverage.WorstRequired - coverage.WorstValid, Required: coverage.WorstRequired,
		PeriodSeconds: periodSeconds, SpanSeconds: span, Measure: coverage.Measure,
		UnchangedRounds: coverage.UnchangedRounds, AnomaliesStillFire: true,
	}
	if coverage.UnchangedRounds < coverage.WorstRequired {
		fill.Sliding = true
		remaining := int64(coverage.WorstRequired-coverage.UnchangedRounds) * periodSeconds
		by := now.Add(time.Duration(remaining) * time.Second)
		fill.LatestFillBy = &by
	}
	return fill
}

// Churning reports series that have never survived long enough to be seen
// twice, for longer than filling a window takes.
//
// This is the case the type comment calls a strategy problem: the aggregation
// dimensions contain something that changes -- a pod, a container, a task id --
// so each series is new, starts from nothing, and is replaced before it can
// fill. No amount of capacity or waiting changes it, and the fix is in the
// strategy.
//
// It is a half of Persistent and is built on it rather than beside it.
// Persistent says the window has been short for longer than filling takes;
// that is true of churn and equally true of a long-lived series whose data has
// holes, and those need opposite responses. This adds which.
//
// Written as Persistent plus a condition, not as a parallel predicate with the
// same clauses copied. Two predicates that are meant to nest but are spelled
// separately drift apart at the first edit to either, and the drift shows up as
// an object reported as churning while the page also says its window is still
// filling -- a reader told to edit a strategy whose series are merely young.
// Persistent's exclusion of empty windows comes along with it, which is correct
// here too: a window with nothing in it is Starved's case and is answered there.
//
// The bound is the window's own requirement for the same reason Persistent uses
// it: a window needing N points is filled by N rounds of data, so a series that
// has never once been seen with history across more than N rounds is not one
// that is merely young.
func (coverage *HistoryCoverage) Churning() bool {
	return coverage.Persistent() && coverage.ShortFresh == coverage.Short &&
		coverage.FreshRounds > coverage.WorstRequired
}

// SparserThanWindow reports a long-lived series that reports less often than
// its window has positions. Points every five minutes under a one minute step
// read like this, and no window of such a series is ever whole.
//
// Read on the evidence that tells a cadence from data that went missing,
// not on the counts alone: every short window's holes are minutes the query
// answered whole without the series (sparseEvidence), and every named short
// window - and the worst one - holds a point in at most half its positions.
// On top of Persistent, like Churning and exclusive with it: none of the
// short windows belongs to a new series, and none holds an unusable record.
// A long-lived series missing a few minutes keeps more than half its window
// and stays SERIES_SPARSE's or SERIES_DATA_MISSING's.
//
// That is a cadence, not a fault. The recovery walk counts a settled hole as a
// minute with no anomaly, as Python's recovery check does, so an alert on such
// a series closes when Python's would; what never comes is NORMAL, which needs
// a whole window. The strategy's window and step set it against how often the
// series reports.
func (coverage *HistoryCoverage) SparserThanWindow() bool {
	if !coverage.Persistent() || coverage.ShortFresh != 0 || coverage.Unusable != 0 ||
		coverage.WorstValid == 0 || coverage.WorstValid*2 > coverage.WorstRequired || !sparseEvidence(coverage) {
		return false
	}
	for _, window := range coverage.Windows {
		if window.Valid == 0 || window.Valid*2 > window.Required {
			return false
		}
	}
	return true
}

// PointEverySteps is how often a series SparserThanWindow reports, in the
// window's own steps: the worst window's positions over its points, rounded
// to the nearest step. Zero for any other coverage. With a one minute step it
// is the minutes between points.
func (coverage *HistoryCoverage) PointEverySteps() uint32 {
	if !coverage.SparserThanWindow() {
		return 0
	}
	return (coverage.WorstRequired + coverage.WorstValid/2) / coverage.WorstValid
}

// Starved reports a window that has held no points at all for longer than
// filling it could take.
//
// This is not a strategy whose series churn. The newest position in a window
// is the record currently being evaluated, so it is valid unless detection
// returned UNAVAILABLE or ERROR for that Level -- a window with nothing in it
// means records are arriving and producing nothing this Level can use, or
// nothing is arriving at all.
//
// It is the terminal state of a series whose data stopped. As the last real
// point slides out, the verdict runs FULL, then GAPPED for as many rounds as
// the window is wide, then WARMING for ever. Both ends of that sequence report
// HISTORY_WARMING, and without this the second one would be filed as a
// strategy working exactly as configured.
func (coverage *HistoryCoverage) Starved() bool {
	return coverage != nil && coverage.Empty > 0 && coverage.WorstRequired > 0 &&
		coverage.EmptyRounds > coverage.WorstRequired
}

// Persistent reports that some window has been short on every round for longer
// than filling one could possibly take.
//
// "Some window", not "the same window", and the difference is not a nicety.
// ShortRounds increments on any round where Short > 0, so a strategy whose
// series churn -- a different one warming every round -- drives it up for ever
// with no single window ever being persistently short. Short and Levels are what
// keep that readable: one short window out of nine hundred is a series inside a
// strategy, and every window short is an object nobody can detect. Both reach
// this predicate, so whatever renders it has to carry the share as well, or the
// two are one sentence.
//
// Which of the two it is, is Churning's question and not this one. This
// predicate deliberately stays true of both: it says the shortfall is not going
// to resolve itself, which is what decides whether anyone has to look, and it
// says nothing about who should.
//
// The threshold is the window's own requirement rather than a number chosen
// here. A window needing N points is full after N rounds of data; still short
// after more than N rounds means the data is not arriving, and no additional
// waiting changes that. Nothing to configure, and nothing that has to be
// retuned when a strategy changes its window.
//
// It assumes one round advances the window by at most one position. Where a
// round covers more, the window fills sooner and this waits longer than it
// needs to -- the error is towards calling a stuck object "still filling",
// which is the direction that does not make a false accusation.
func (coverage *HistoryCoverage) Persistent() bool {
	// Empty windows are excluded and are not a milder case of this. A window
	// with some points is a series being read that has not lived long enough;
	// a window with none is a series producing nothing usable, which is what a
	// dead metric looks like from here. Folding the second into the first put
	// "working as designed, nothing to do" on a metric that had stopped.
	return coverage != nil && coverage.Short > 0 && coverage.WorstRequired > 0 &&
		coverage.Empty == 0 && coverage.ShortRounds > coverage.WorstRequired
}

// Anomaly is one object that is not making progress as expected.
// MemoryGap is the part of an object's short windows this replica cannot
// read: positions before the first round it remembers for the object, after
// it restarted or since the object moved here. Since is that first round;
// Until is when the window will have slid past it - that round plus the
// window's span from where it starts to its newest position, in the
// window's own step - absent when the window did not say where it starts.
// The row's line is unchanged; the gap closes by itself as the window slides.
type MemoryGap struct {
	Since time.Time  `json:"since"`
	Until *time.Time `json:"until,omitempty"`
}

// AwaitingView is how long a Query Group has waited for its Worker's view to
// carry it: since its first round of this wait, how long that is, and the
// bound a wait the design expects stays under. The bound is the deployment's
// own timings (the Leader's lease, the refresh and renewal intervals, the
// reconcile interval), not a setting.
type AwaitingView struct {
	Since         time.Time `json:"since"`
	WaitedSeconds int64     `json:"waited_seconds"`
	BoundSeconds  int64     `json:"bound_seconds"`
}

// newestOwnerPerQueryGroup keeps one pooled row a Query Group: the one its
// newest owner reported (CooldownOwnerEpoch), the first listed of equal
// epochs. Rolling or changing owner, a Query Group is in the old owner's
// snapshot and the new one's for a moment; counted twice it would read as
// two strategies' worth of a pool. It says how many rows it dropped.
func newestOwnerPerQueryGroup(rows []Anomaly) ([]Anomaly, int) {
	at := make(map[string]int, len(rows))
	kept := rows[:0:0]
	for _, row := range rows {
		if index, seen := at[row.QueryGroup]; seen {
			if row.CooldownOwnerEpoch > kept[index].CooldownOwnerEpoch {
				kept[index] = row
			}
			continue
		}
		at[row.QueryGroup] = len(kept)
		kept = append(kept, row)
	}
	return kept, len(rows) - len(kept)
}

type Anomaly struct {
	QueryCooldown *observability.QueryCooldownFacts `json:"query_cooldown,omitempty"`
	// RequestTargets is what the pool's latest failed query had asked for,
	// and CooldownOwnerEpoch the epoch of the owner that reported the pool:
	// of two replicas listing one Query Group in a handover, the row of the
	// newer owner is kept (aggregate). Zero for a row of a build before it,
	// which any epoch outranks.
	RequestTargets     *observability.RequestTargetsFacts `json:"request_targets,omitempty"`
	CooldownOwnerEpoch uint64                             `json:"cooldown_owner_epoch,omitempty"`
	// PoolReason is the reason the pool holds the Query Group under, as its
	// entry, record or probes said it; empty outside the pool.
	PoolReason string `json:"pool_reason,omitempty"`
	QueryGroup string `json:"query_group"`
	Kind       string `json:"kind"`
	ReasonCode string `json:"reason_code,omitempty"`
	// FailedStep is, for a row whose latest round returned an error, the step
	// of Execute it failed in (observability.Observation.SlotStep), and
	// ProgressRefusal the word of a Progress commit the store refused: where
	// the row is stuck when no code says (blockedOf).
	FailedStep      string `json:"failed_step,omitempty"`
	ProgressRefusal string `json:"progress_refusal,omitempty"`
	// Cause separates the conditions that share one completion kind. Without it
	// a page can list hundreds of objects as degraded and give the reader no
	// way to tell which ones anyone can do something about, which is the same
	// as listing none.
	Cause string `json:"cause,omitempty"`
	// CauseReason is one level below Cause and is usually where the answer is.
	// A cause of LEVEL_OUTCOME_UNKNOWN carries a reason of either the coverage
	// class -- the data does not reach this window, nobody here did anything
	// wrong -- or the retryable class, which clears on its own. Neither is what
	// the column heading claims, and the cause alone cannot tell them apart.
	CauseReason string `json:"cause_reason,omitempty"`
	// CauseScope is where the latest round's cause was found: the strategy,
	// and the Level for a Level's outcome or the physical query for the
	// primary input. Nil when the cause named no place.
	CauseScope *CauseScope `json:"cause_scope,omitempty"`
	// CauseOrigin is whose CauseReason is: physical (the round's own),
	// carried (a stored guard's carried onto it; Slot and Cause when the
	// guard recorded them), derived (alarmd's own word: a round filed under
	// its cause, GAP_GUARD_WARMING, SNAPSHOT_CORRUPT or RESOURCE_SHARE_EXCEEDED), or unknown (a row
	// restored from a summary, or published by a build before this field,
	// that never learned it). A
	// LEVEL_OUTCOME_UNKNOWN round still counts as something wrong - the
	// series really was not evaluated - but its QUERY_TIMEOUT may be one an
	// earlier round raised, and the row says so. Present whenever
	// CauseReason is; absent means only that the row has no reason.
	CauseOrigin *CauseOrigin `json:"cause_origin,omitempty"`
	// HeldBy is what held the latest round's Slot, on a row whose latest
	// round gave the Slot up (GAP_SKIPPED): the completion's own word, the
	// vocabulary of run_one_return_total{outcome} plus the readiness
	// deferral. query_cooldown is the one the check reads -- a Slot the
	// cooldown held until it fell past the replay range is the cooldown's
	// consequence, and the cooldown is the failure's, so the row stays on
	// the failure's line instead of moving to "detection abandoned" on every
	// round the object is skipped and back on every round it is probed.
	// Empty on a row whose latest round ran, and on one from a completion
	// that named no holder.
	HeldBy string `json:"held_by,omitempty"`
	// Coverage is how short the detection windows were, when the reason was
	// about the window. It is here because HISTORY_WARMING describes two
	// situations that need opposite responses and reads identically in both:
	// a window a round or two from converging, and a window whose series do
	// not live long enough to ever fill it. Only the shortfall separates them,
	// and it used to be discarded in state/window.go.
	Coverage *HistoryCoverage `json:"coverage,omitempty"`
	// CoverageRejected is on the row when the latest round's coverage facts
	// did not pass the observer's checks. It stands where Coverage would
	// when the run has no reading; beside a held one (Coverage.Held) when it
	// has. It carries the rule they broke
	// and, for a rule about one window, that window's series. Nothing the
	// rule judged untrustworthy comes with it. Without this the row's
	// coverage was simply absent, which reads exactly like every window
	// complete; the server declining a reading has to be said where the
	// reading would have been.
	CoverageRejected *CoverageRejected `json:"coverage_rejected,omitempty"`
	Since            time.Time         `json:"since"`
	SinceFrom        SinceSource       `json:"since_from"`
	// Wake is where the object is in its cycle, from the due index, attached
	// by the publisher. Absent on a replica with no index; Known false when
	// the index has no entry, which means no round has returned since that
	// replica took the object over.
	Wake *WakeFacts `json:"wake,omitempty"`
	// WindowFill is on rows whose worst window has been short by a flat
	// count for WindowFillSteadyRounds rounds and is at least
	// WindowFillMinSpan long: the shortfall, the window, and whether it can
	// still be holes sliding through with the latest they leave, or the same
	// points missing for longer than the window. Read beside CauseReason,
	// which is the word the guard was raised under -- history -- while this
	// is the window now. Attached at publication, from the same index the
	// period comes from.
	WindowFill *WindowFill `json:"window_fill,omitempty"`
	// Skip is the span of Slots never evaluated, on a row of KindSkippedSpan
	// -- and on an object row whose object also holds a record, so the row
	// says what the object lost while under its line. Slots is zero when the
	// count is not knowable (a pruned timeline). Loss says what the record
	// is a record of, decided at read time from the object's column and the
	// record's age; empty on a row with no record.
	Skip *SkippedSpan `json:"skip,omitempty"`
	Loss Loss         `json:"loss,omitempty"`
	// DemotedSince is when the object entered the demoted pool, on a row in
	// it; zero elsewhere, and on rows from a publisher that predates it.
	DemotedSince time.Time `json:"demoted_since,omitempty"`
	// AnswerTruncation is the suspected cut on a KindAnswerTruncated row.
	AnswerTruncation *AnswerTruncation `json:"answer_truncation,omitempty"`
	// SourceUnknownHeld is the held Levels on a KindSourceUnknownHeld row.
	SourceUnknownHeld *SourceUnknownHeld `json:"source_unknown_held,omitempty"`
	// TargetUnresolved is what the target on a KindTargetUnresolved row waits on.
	TargetUnresolved *TargetUnresolved `json:"target_unresolved,omitempty"`
	// NewAlertsBurst is the hour's opens on a KindNewAlertsBurst row.
	NewAlertsBurst *NewAlertsBurst `json:"new_alerts_burst,omitempty"`
	// MemoryGap is a short window reaching back before the first round this
	// replica remembers for the object (BEFORE_THIS_PROCESS holes): since
	// that round, and until the window has slid past it.
	MemoryGap *MemoryGap `json:"memory_gap,omitempty"`
	// Rewarm is a window guard this process raised itself, refilling: the
	// trigger the guard carries and since when (Rewarm). Absent on every
	// other row.
	Rewarm *Rewarm `json:"rewarm,omitempty"`
	// AwaitingView is the wait on a blocked row whose every round so far
	// the view refused only because it had not carried the Query Group yet.
	AwaitingView *AwaitingView `json:"awaiting_view,omitempty"`
	// Internal is the last failure of this deployment's own making in the
	// current run -- a contract or evaluation error -- kept beside the
	// finding the column decided. The line is the column's; this is the
	// second fact, and the row is listed under DEFECT for it as well.
	Internal *FailureRef `json:"internal_failure,omitempty"`
	// Attribution says whether capacity or design could have prevented this.
	// Only the ones where it could decide the verdict; the rest are real work
	// for someone else. Filled in by Attribute rather than by the tracker, so
	// the page and the verdict read one field instead of each deriving it.
	Attribution Attribution `json:"attribution,omitempty"`
	// Finding is what the page renders: which line of the first screen the
	// object is under and which fold, who acts on it, and where the object is
	// in its cycle and how its last round ended. Decided in one place from the
	// evidence, so the page renders and does not infer. Attribution is derived
	// from it, which is what keeps the verdict and the first screen from
	// classifying one object two ways.
	Finding Finding `json:"finding"`
	// Standing is the row in the product vocabulary: the two words a reader
	// sees, decided from the finding and the row's facts by the rules in
	// words.go, with the check as their coordinate. Set when the row is
	// listed, after every fact it reads is on the row.
	Standing *Standing `json:"standing,omitempty"`
	// Unclassified says this object is counted against the deployment because
	// no rule matched, not because a rule said so. A release that adds a
	// vocabulary of failure codes puts every one of them here until somebody
	// classifies them, and that has to be visible rather than absorbed.
	Unclassified bool `json:"unclassified,omitempty"`
	// FailingSince is when the current unbroken sequence of rounds that
	// reached execution and did not finish began; zero while the last
	// conclusive round ended, however it ended. It is not Since: an object
	// can have been degraded for hours and failing to finish for a minute,
	// and Stalled is judged against this clock, not that one, precisely so a
	// long degraded history cannot turn one retrying round into a stall.
	//
	// A zero value is left off the wire by MarshalJSON below rather than by an
	// omitzero tag: the release pipeline builds with Go 1.23, whose encoder
	// does not know that option and would print a zero time on every object
	// whose rounds are ending normally.
	FailingSince time.Time `json:"failing_since"`
	// ReasonSince is when the object's current result and reason first held,
	// and Consecutive how many rounds in a row they have. It is the third of
	// the three clocks a row shows -- what it is doing now, since when it has
	// been anomalous at all, since when it has been saying this -- and the one
	// that says whether a reason is settled or just arrived. Left off the wire
	// while zero, like FailingSince, by MarshalJSON.
	ReasonSince time.Time `json:"reason_since"`
	// ReasonLastAt is the latest round that said the current reason: the
	// other end of ReasonSince's clock, and the end a group's "still
	// happening" is read from. Left off the wire while zero.
	ReasonLastAt time.Time `json:"reason_last_at"`
	// RoundSlot is the Slot of the row's latest round -- the one that most
	// recently ended, however it ended. It is what says whether a failure or
	// an error the row keeps belongs to this round: the two are observed on
	// their way to the round's end, so they are stamped a moment before it,
	// and telling them apart by clock dropped a real failure filed one
	// millisecond before its own Slot completed. Zero on rows from a
	// publisher that predates it, or for a round with no Slot in its trace.
	RoundSlot   int64  `json:"round_slot,omitempty"`
	Consecutive int    `json:"consecutive,omitempty"`
	Replica     string `json:"replica"`
	// Listed is false on a row its replica built on request for an object it
	// tracks and does not list -- a healthy one -- and absent on every listed
	// row: the same shape, so one reader reads both.
	Listed  *bool       `json:"listed,omitempty"`
	Failure *FailureRef `json:"failure,omitempty"`
	// LastError is the last round that returned an error, verbatim: what it
	// said, which Slot it was on, and how many rounds in a row that same Slot
	// has failed. The classification above answers "what kind"; this answers
	// "what exactly", which is what a reader needed a diagnostic window and
	// one more failure to learn. Two objects stuck on a gap-guard conflict
	// were located from raw logs and source while the page said only which
	// two.
	LastError *LastError `json:"last_error,omitempty"`
	// LastHealthyAt is when this process last saw the object complete
	// healthily; zero when it never has, which a restored row is. It
	// survives the run resets everything else about a run goes through,
	// because it is the one positive fact a recovery is judged on: a
	// failure that left the window is not a recovery, a success after the
	// failure is. Left off the wire while zero, by MarshalJSON.
	LastHealthyAt time.Time `json:"last_healthy_at"`
	// Blocked is the row's failure read in the one shape every failure is
	// read in -- step, dependency, class, effect -- decided beside the
	// finding from the same evidence. Absent on a row that records no
	// failure.
	Blocked *Blocked `json:"blocked,omitempty"`
	// Restored is the persisted summary of the last committed round this
	// row was rebuilt from after a restart or a change of owner: the round
	// before this process took over, with its Slot, commit time, ending and
	// reason. Present until this process completes a round of its own, so a
	// reader knows the row's cause is from before the takeover.
	Restored *RestoredRound `json:"restored,omitempty"`
	// Guards is the held gap scopes of the object's Plans as of its latest
	// round, the worst MaxGuardsPerRow of them; GuardsTotal how many there
	// are. Absent when no scope is held. A scope not reported by the round
	// that just completed was released, and is gone.
	Guards []GapGuard `json:"guards,omitempty"`
	// ExecutionEvidence is what the object's latest query-free completion
	// found about an earlier attempt at that Slot, as the emitter read it:
	// STATE_APPLIED / MIXED / NONE_FOUND / UNREADABLE with the Plan counts.
	// Absent when the latest completion carried none. A row whose latest
	// round was GAP_SKIPPED and fully executed is interrupted bookkeeping,
	// not abandoned detection, and checkOf files it so.
	ExecutionEvidence *ExecutionEvidence `json:"execution_evidence,omitempty"`
	GuardsTotal       int                `json:"guards_total,omitempty"`
	// NoDataMemory is on rows of KindNoDataMemoryRefused: the refusal the
	// row lists, whole.
	NoDataMemory *NoDataMemoryRefusal `json:"no_data_memory,omitempty"`
	// RetainedShare is on rows of KindRetainedShareApproaching: the latest
	// completed Slot's retained bytes against the one-object share it was
	// admitted under.
	RetainedShare *RetainedShareFacts `json:"retained_share,omitempty"`
	// ShareRefusal is on a row whose latest round was a Slot finalized as
	// RESOURCE_SHARE_EXCEEDED: the refusal's own bytes against the share.
	ShareRefusal *ShareRefusalFacts `json:"share_refusal,omitempty"`
	// ReadEarly is on rows of KindReadBeforeComplete: the time_delay the
	// object's query runs under, the one that would have read its samples
	// complete, and the samples.
	ReadEarly *ReadEarlyFacts `json:"read_early,omitempty"`
	// HistoryStore is on a row whose history the storage refused to read for
	// its samples: where alarmd's own points in its place are.
	HistoryStore *HistoryStoreFacts `json:"history_store,omitempty"`
	// QueryParts is on the row of an object whose query is read in parts.
	QueryParts *QueryPartsFacts `json:"query_parts,omitempty"`
	// ReadHold is on rows of KindReadHeld: the hold alarmd reads the object
	// with, the arrival age it was measured from, and the time_delay that
	// would need none.
	ReadHold *ReadHoldFacts `json:"read_hold,omitempty"`
	// LatePastRound is on rows of KindLatePastRound and LateSeriesMissed on
	// rows of KindLateSeriesMissed: what the lookback's supplements could not
	// recover, and the evidence.
	LatePastRound    *LatePastRoundFacts    `json:"late_past_round,omitempty"`
	LateSeriesMissed *LateSeriesMissedFacts `json:"late_series_missed,omitempty"`
	// NoDataMemoryUpkeep is on every row of an object whose Plans this
	// process has seen the store keep a memory alive for: the last read's
	// stored shape and the last renewal. Absent until a renewal reached the
	// store or a read said what it read.
	NoDataMemoryUpkeep *NoDataMemoryUpkeep `json:"no_data_memory_upkeep,omitempty"`
	// StateAdmissionRefusal is on every row of an object one of whose Plans
	// this process has seen refused at state admission and not admitted
	// since: the one refused most recently, with the store's sentence.
	StateAdmissionRefusal *StateAdmissionRefusal `json:"state_admission_refusal,omitempty"`
	// PartialRead is on every row of an object whose latest completed Slot
	// read part of its slices short: how many of how many.
	PartialRead *PartialRead `json:"partial_read,omitempty"`
	// WireFormats is on every row of an object whose Plans this process has
	// seen evaluate: the wire format each Plan's events are published as, by
	// Plan, smallest strategy first, from the Plan's own evaluation line.
	// Absent until a Plan evaluates. This is the one place the word is
	// readable without the object catalog: the directory route's
	// effective_output needs the catalog in memory, and a deployment that
	// keeps none had no way to answer which strategies publish which way.
	WireFormats []PlanWireFormat `json:"wire_formats,omitempty"`
	// PlanSeries is how many PRIMARY series the latest evaluated round bound
	// to each of the object's Plans, by Plan, smallest strategy first, from
	// the Plan's own evaluation lines. Absent until a Plan evaluates. This is
	// the per-Plan input evidence the row otherwise lacks: a Plan bound to no
	// series evaluates nothing and advances no guard, and a held guard at 0
	// of N on such a Plan is not warming -- it has nothing to warm on.
	PlanSeries []PlanSeriesMatched `json:"plan_series,omitempty"`
	// NoDataTracking is on every row of an object one of whose Plans this
	// process has seen a no-data round decide: what the last deciding round
	// of each such Plan counted, by Plan, smallest strategy first. Absent
	// until a round decides.
	NoDataTracking []NoDataTracking `json:"no_data_tracking,omitempty"`
	// EmptyEveryRound is on rows of KindEmptyEveryRound: the run of empty
	// completions, whole, with what the row can say about why.
	EmptyEveryRound *EmptyEveryRoundFacts `json:"empty_every_round,omitempty"`
	// IdentityUnmatched is on rows of KindIdentityUnmatched: the rounds, the
	// withheld series by reason, and a few series' identity fields.
	IdentityUnmatched *IdentityUnmatchedFacts `json:"identity_unmatched,omitempty"`
	// Witness is on no-data rows of an object whose primary has an
	// unfiltered witness: how many rounds of the run of empty rounds it
	// answered with data and without. Both above zero is a row that went
	// back and forth between FILTERED_EMPTY and its data line.
	Witness *WitnessFacts `json:"witness,omitempty"`
	// ValueFiltered is on no-data rows of an object whose primary filters
	// its values and has no witness: its empty answer may be data filtered
	// out, and nothing here can tell.
	ValueFiltered bool `json:"value_filtered,omitempty"`
	// ConfigChanged says the object's snapshot, query or schedule revision
	// differs between its last two completed rounds: the configuration it
	// runs under actually changed. It is the one fact that tells a
	// CONFIG_DRIFT this round from a CONFIG_DRIFT a history guard has been
	// carrying since a change rounds ago -- a drift by definition moves a
	// revision, and a carried reason moves none.
	ConfigChanged bool `json:"config_changed,omitempty"`
	// Stalled says the rounds have been failing to finish for longer than the
	// deployment's own budget for terminating an unfinishable Slot. The
	// distinction it draws is the one that decides whether anyone has to act: a
	// degraded round still ends and moves the cursor, while a round that never
	// ends leaves the object replaying the same evaluation forever. Both look
	// identical in a list that only shows how the last round went.
	//
	// Derived when the view is served rather than stored, so it is only as old as
	// the uninterrupted run of snapshots behind FailingSince: it under-reports
	// after a restart rather than over-reports.
	Stalled    bool          `json:"stalled,omitempty"`
	Strategies []StrategyRef `json:"strategies,omitempty"`
	// StrategiesFrom is where Strategies came from when not from the rounds
	// this replica watched - a pooled row's frozen schedule - or why a pooled
	// row's could not be read (strategies_from.go); empty for a row whose
	// strategies are the rounds'. StrategiesTotal is how many strategies the
	// schedule's Plans have, all of them: more than Strategies lists when its
	// list was cut.
	StrategiesFrom  string `json:"strategies_from,omitempty"`
	StrategiesTotal int    `json:"strategies_total,omitempty"`
}

// MarshalJSON leaves failing_since off the wire while it is zero. The outer
// field shadows the embedded one of the same name, so a nil pointer is
// omitted and a set one carries the time; nothing else about the encoding
// changes, and decoding needs no counterpart because a missing field decodes
// to the zero time.
func (anomaly Anomaly) MarshalJSON() ([]byte, error) {
	type wire Anomaly
	encoded := struct {
		wire
		FailingSince  *time.Time `json:"failing_since,omitempty"`
		ReasonSince   *time.Time `json:"reason_since,omitempty"`
		ReasonLastAt  *time.Time `json:"reason_last_at,omitempty"`
		LastHealthyAt *time.Time `json:"last_healthy_at,omitempty"`
	}{wire: wire(anomaly)}
	if !anomaly.FailingSince.IsZero() {
		encoded.FailingSince = &anomaly.FailingSince
	}
	if !anomaly.ReasonSince.IsZero() {
		encoded.ReasonSince = &anomaly.ReasonSince
	}
	if !anomaly.ReasonLastAt.IsZero() {
		encoded.ReasonLastAt = &anomaly.ReasonLastAt
	}
	if !anomaly.LastHealthyAt.IsZero() {
		encoded.LastHealthyAt = &anomaly.LastHealthyAt
	}
	return json.Marshal(encoded)
}

// Snapshot is one replica's contribution. Owned is the number of objects the
// replica holds, which is what makes the coverage arithmetic possible: the
// anomaly list alone cannot distinguish "nothing wrong" from "nothing seen".
//
// Determined completes that arithmetic. Owning an object is not the same as
// being able to speak for it: a replica that just restarted owns everything and
// knows nothing, and an empty anomaly list from it is indistinguishable from a
// healthy one unless the two counts are reported separately.
type Snapshot struct {
	Replica string    `json:"replica"`
	TakenAt time.Time `json:"taken_at"`
	Owned   int       `json:"owned"`
	// OwnedObjects is which objects, not how many. Owned stays authoritative
	// for the count: the list is bounded like the anomaly list, so a replica
	// holding more than the budget publishes a short list beside a full count
	// rather than a smaller count.
	OwnedObjects []string `json:"owned_objects,omitempty"`
	// OwnedInKey says a summarized publish wrote the snapshot without its
	// owned list, which is in the replica's owned key whole: the store's
	// load reads it from there, and hands on the snapshot with the list and
	// without this.
	OwnedInKey bool `json:"owned_in_key,omitempty"`
	// LookbackLate is the Query Groups this replica's lookback reads directed
	// on its own evidence, by the rung their late series were last seen at.
	// It is not part of the snapshot's body: the store writes it to a key of
	// its own beside it, for the control plane's lookback planning to read
	// without loading every snapshot (RedisStore.LoadLookbackLate).
	LookbackLate map[string]int `json:"-"`
	// SeriesPlans is what this replica observed of each realtime Query Group
	// it holds, the numbers the Leader splits a group by (016 B9 section 11,
	// 3b). Like LookbackLate it is not part of the snapshot's body: the store
	// writes it to a key of its own beside it, with the snapshot's life
	// (RedisStore.LoadSeriesPlans).
	SeriesPlans map[string]SeriesPlanReading `json:"-"`
	// LookbackUncovered is the owned objects the late-data lookback has no
	// fresh measurement of, the largest first, at most MaxLookbackUncovered,
	// each with why: what the coverage gauge counts, named. Bounded, it rides
	// in the summary's head, for the deployment's health to read.
	LookbackUncovered []LookbackUncoveredFacts `json:"lookback_uncovered,omitempty"`
	// ReadinessSlack is the held objects whose normal Slots read their data
	// with the most slack past 2 s over the last hour, at most
	// MaxReadinessSlack (Tracker.ReadinessSlack). Bounded, it rides in the
	// summary's head, for the deployment's health to read.
	ReadinessSlack []ReadinessSlackFacts `json:"readiness_slack,omitempty"`
	// FallbackWrites is the latest pages this replica's rounds wrote whole
	// because renewals did not keep them alive, at most
	// MaxFallbackWritesKept, and FallbackWritesEvicted the older ones pushed
	// out (Tracker.FallbackWrites). Bounded, they ride in the summary's head,
	// for the deployment's health to read.
	FallbackWrites        []FallbackWriteFacts `json:"fallback_writes,omitempty"`
	FallbackWritesEvicted uint64               `json:"fallback_writes_evicted,omitempty"`
	// CrossPieceSplits is the splits this replica's pieces 0 wrote the watermark of, each its latest, those standing
	// first, at most MaxCrossPieceSplitsKept, and CrossPieceSplitsEvicted those pushed out (Tracker.CrossPieceSplits).
	// Bounded, they ride in the summary's head, for the deployment's health to read.
	CrossPieceSplits        []CrossPieceSplitFacts   `json:"cross_piece_splits,omitempty"`
	CrossPieceSplitsEvicted uint64                   `json:"cross_piece_splits_evicted,omitempty"`
	ReadHolds               map[string]ReadHoldFacts `json:"read_holds,omitempty"`
	// ReadHoldsCut says ReadHolds was cut to its budget, so a group it does
	// not list may hold one (ReadHoldFacts).
	ReadHoldsCut bool `json:"read_holds_cut,omitempty"`
	// StartedAt is when this replica's process started.
	//
	// It is the ceiling on every duration this replica reports. A run this
	// process watched begin cannot predate the process, so after a rollout every
	// "wrong for N minutes" on the page is really "this process has been
	// watching for N minutes" -- and the page had no way to say so, because
	// nothing published the one number that bounds them all.
	//
	// Read three times in one investigation before anyone noticed: 55 pooled
	// objects all reporting the same duration, 83 anomalies all reporting the
	// same duration, and a scheduled comparison that turned out to be measuring
	// a rollout. The per-row provenance says which durations are bounds; this
	// says what they are bounded by.
	StartedAt time.Time `json:"started_at,omitempty"`
	// Build is the version, commit and schema this replica's process was built
	// from -- the same three facts as its build_info series. On the snapshot
	// because the page reads the replicas' combined numbers, and the first
	// question about any number that looks wrong after a release is which
	// build produced it. Absent on a build before this field existed, which the
	// aggregate keeps apart from any version.
	Build      *BuildFacts `json:"build,omitempty"`
	Determined int         `json:"determined"`
	// AwaitingFirstRound are the owned objects Determined does not count
	// because their first round has not come yet: their period is longer
	// than the restart grace and their next due time is ahead within one
	// period (see AwaitingFirstRound).
	// A day-long or sixty-hour strategy has nothing to say for up to that
	// long after every restart or handover; counted as unknown it held the
	// whole deployment at UNKNOWN for as long. Bounded; the total counts all.
	AwaitingFirstRound      []FirstRoundWait `json:"awaiting_first_round,omitempty"`
	AwaitingFirstRoundTotal int              `json:"awaiting_first_round_total,omitempty"`
	// Undetermined names the owned objects with no conclusion that are not
	// awaiting their first round (UndeterminedObject), longest owned first
	// and bounded; the total counts them all. Omitted when there are none.
	Undetermined      []UndeterminedObject `json:"undetermined,omitempty"`
	UndeterminedTotal int                  `json:"undetermined_total,omitempty"`
	Anomalies         []Anomaly            `json:"anomalies"`
	TotalAnomalies    int                  `json:"total_anomalies"`
	// Demoted are the objects held back because their backend kept answering
	// unavailable. They are published apart from Anomalies, not folded into
	// them, because they answer a different question: Anomalies is what this
	// deployment is failing at, Demoted is what it has stopped asking for.
	Demoted      []Anomaly `json:"demoted"`
	TotalDemoted int       `json:"total_demoted"`
	// Undecidable are the objects whose rounds end without a basis to decide
	// recovery, with nothing else wrong. Beside the anomalies rather than in
	// them, because the statement is different in kind: not "this is failing"
	// but "there is nothing here to decide recovery on".
	//
	// A replica running an older build sends neither field. Its objects of
	// this kind stay in Anomalies, which is what they did before this column
	// existed -- the aggregate keeps adding up and the deployment reads
	// slightly worse than it is until every replica is on the new build.
	Undecidable      []Anomaly `json:"undecidable,omitempty"`
	TotalUndecidable int       `json:"total_undecidable,omitempty"`
	// Transitional are rounds interrupted by a change already being made on
	// purpose. Same rolling-upgrade terms as the column above: an older
	// replica sends neither field and its objects of this kind stay in
	// Anomalies, which is what they did before this column existed.
	ByDesign      []Anomaly `json:"by_design,omitempty"`
	TotalByDesign int       `json:"total_by_design,omitempty"`
	// DemotionEntries and DemotionExits are cumulative since this replica
	// started. The pair is the check on the pool: demotion removes objects from
	// the health denominator, so a pool with entries and no exits is a mechanism
	// that only hides, and its occupancy alone cannot show that.
	DemotionEntries    int `json:"demotion_entries"`
	DemotionExtensions int `json:"demotion_extensions"`
	DemotionExits      int `json:"demotion_exits"`
	// DemotionRestored, DemotionHandovers and DemotionReentries close the
	// pool's arithmetic across restarts and owners: objects restored into the
	// pool from their record are not entries, objects handed to another
	// replica while in it are not exits, and a re-entry is an entry within
	// the re-entry window of an exit. Absent (zero) on a build before them.
	DemotionRestored  int `json:"demotion_restored,omitempty"`
	DemotionHandovers int `json:"demotion_handovers,omitempty"`
	DemotionReentries int `json:"demotion_reentries,omitempty"`
	// LastDemotionExit is when this replica last saw an object leave the pool.
	// Zero means it has not seen one, which is not the same as "none left
	// recently" and must not be rendered as a duration.
	LastDemotionExit time.Time `json:"last_demotion_exit,omitempty"`
	// PrunedSkips are the objects that have a span of Slots nothing ever
	// evaluated. Published as their own list because they belong to no column:
	// the object is not failing now and is not being held back, and every signal
	// about its current round says so correctly. What happened is in its past
	// and is permanent.
	PrunedSkips map[string]PrunedSkip `json:"pruned_skips,omitempty"`
	// GapSkips are the objects that skipped a run of Slots past the replay
	// window, retained for the same reason.
	GapSkips map[string]SkippedSpan `json:"gap_skips,omitempty"`
	// NoData is the objects whose query is returning no records, in two kinds
	// the rows carry: KindNoData, records returned once and none for a run
	// of rounds since, and KindEmptyEveryRound, never any in this process and
	// none for an hour. In no column -- their rounds complete -- and listed
	// so the data side's line can name the first and the strategy's line the
	// second.
	NoData []Anomaly `json:"no_data,omitempty"`
	// NoDataMemory is the objects one of whose Plans the store refused an
	// absence memory for. In no column -- the rounds complete -- and listed
	// so the line that says detection stopped silently can name them.
	NoDataMemory []Anomaly `json:"no_data_memory,omitempty"`
	// RetainedShare is the objects whose latest completed Slot held at least
	// RetainedShareApproachPercent of the one-object share of the retained
	// pool. In no column -- the rounds complete -- and listed because the
	// refusal at the share stops the strategy whole, and this is the only
	// place it can be seen coming.
	RetainedShare []Anomaly `json:"retained_share,omitempty"`
	// ReadEarly is the objects the late-data lookback found read before
	// their data was complete in two of their latest three samples. In no
	// column -- the rounds complete -- and listed because their results are
	// read from data that was not all there, which only the strategy's
	// time_delay changes.
	ReadEarly []Anomaly `json:"read_early,omitempty"`
	// ReadHeld is the objects whose reads alarmd holds for them, from a
	// measured arrival age past what their time_delay waits. In no column --
	// the rounds complete and read the data whole -- and listed because the
	// time_delay that would need no hold is the strategy owner's to set.
	ReadHeld []Anomaly `json:"read_held,omitempty"`
	// OverdueEpisodes is this replica's latest objects found overdue and
	// overdue no more since it started, at most MaxOverdueEpisodes. Not in
	// the summary: read only by a reader that reads snapshots, a diagnosis.
	OverdueEpisodes []OverdueEpisode `json:"overdue_episodes,omitempty"`
	// EvaluatingStrategies is the strategies this replica has seen evaluate
	// on the objects it holds, and EvaluatingStrategiesKnown that it says
	// which. Read only into the replica's summary, its running strategies,
	// by the publish that makes it, and so not written: an entry per
	// strategy rewritten on every publish, which no reader of the stored
	// snapshot needs. A snapshot read back says nothing of them, and a
	// summary a reader makes from one counts none.
	EvaluatingStrategies      []StrategyRef `json:"-"`
	EvaluatingStrategiesKnown bool          `json:"-"`
	// LateSeries is the objects whose late series the lookback's supplements
	// could not recover, of KindLatePastRound and KindLateSeriesMissed. In no
	// column -- the rounds complete -- and listed because those series were
	// decided without data that came too late for them.
	LateSeries []Anomaly `json:"late_series,omitempty"`
	// Capacity is how close this replica is to its own limits. Absent on a
	// replica that does not report it, which is why the aggregate counts the
	// replicas it actually heard from rather than assuming every one answered.
	Capacity *Capacity `json:"capacity,omitempty"`
	// Flow is the replica's counters for the overview's stages (FlowFacts):
	// fixed size, so the summary carries it. Absent on a build before it.
	Flow *FlowFacts `json:"flow,omitempty"`
	// Overdue counts the objects this replica should have picked up and has not.
	// Absent means the replica has nothing holding wake times, which is a
	// different answer from "nothing is overdue" and must not be shown as one.
	Overdue *OverdueFacts `json:"overdue,omitempty"`
	// Schedule is where this replica's owned objects are in their cycles and
	// how its rounds have been finishing. Absent for the same reason Overdue
	// can be: no due index, no census.
	Schedule *ScheduleCensus `json:"schedule,omitempty"`
	// Due names the objects Schedule counts as late, overdue and never
	// evaluated (DueClasses). Absent with Schedule: no due index, no names.
	Due *DueClasses `json:"due,omitempty"`
	// Suppression is present only on a build whose dispatcher actually holds
	// objects back. Absent, the overdue count above is structurally zero and
	// must not be read as "nothing is overdue".
	//
	// Pointer and omitempty are both load-bearing, and the guard for that is
	// TestSnapshotOmitsDispatchOnAReplicaThatDoesNotSuppress rather than a note
	// here: it asserts on the encoded form, which is where the page reads this.
	Dispatch *DispatchSuppression `json:"dispatch,omitempty"`
	// TrackerDropped is what this replica's table lost because it was full,
	// omitted while it has lost nothing.
	TrackerDropped *TrackerDropped `json:"tracker_dropped,omitempty"`
	// EffectiveTimeUnread is the effective-time dependencies this replica
	// could not read and no longer trusts, so the Plans naming them resolve
	// EFFECTIVE_TIME_UNKNOWN; at most strategycache.MaxEffectiveTimeUnread,
	// with the total.
	EffectiveTimeUnread      []strategycache.EffectiveTimeUnread `json:"effective_time_unread,omitempty"`
	EffectiveTimeUnreadTotal int                                 `json:"effective_time_unread_total,omitempty"`
	// AddressDiffers is this replica's latest records whose address is not
	// their host's (AddressDiffersSamples); omitted when it has none.
	AddressDiffers []AddressDiffersSample `json:"address_differs,omitempty"`
	// AppliedActivationRecordRevision is the Activation this replica executes
	// by, as its record revision. Zero means the replica did not report it,
	// which the aggregate keeps apart from any lag.
	AppliedActivationRecordRevision uint64 `json:"applied_activation_record_revision,omitempty"`
	// OutputUnwritten is the events this replica decided and cannot write, by
	// cause (output_unwritten.go); absent when everything goes out.
	OutputUnwritten []OutputUnwrittenFacts `json:"output_unwritten,omitempty"`
	// PublishesStandard is whether this replica evaluated a strategy whose
	// alerts are published as the standard raw event (Tracker.PublishesStandard).
	PublishesStandard bool `json:"publishes_standard,omitempty"`
	// ActiveCopy is the state of this replica's own copy of the link's
	// active alerts, which gates RECOVERY envelopes and judges no-data ends.
	ActiveCopy *ActiveCopyFacts `json:"active_copy,omitempty"`
	// ControlSource is the state of this replica's control source refresh:
	// its role in it, the state the refresh is in, and how long since any
	// process last refreshed the source successfully. Absent on a build
	// before this fact existed, which is a different answer from a source
	// that is fine.
	ControlSource *ControlSourceFacts `json:"control_source,omitempty"`
	// PlatformSettings is the state of this replica's copy of the platform's
	// settings it evaluates by. Absent on a build before it existed.
	PlatformSettings *PlatformSettingsFacts `json:"platform_settings,omitempty"`
	// MetricsUnexported says this replica serves /metrics nowhere: its
	// public surface is restricted and it has no internal listener.
	MetricsUnexported bool `json:"metrics_unexported,omitempty"`
	// TargetsUnresolved is this replica's strategies whose targets wait on a
	// CMDB cache, by source and tenant (Tracker.TargetsUnresolved). Bounded,
	// it rides in the summary's head, for the standing to count them.
	TargetsUnresolved []TargetUnresolvedFacts `json:"targets_unresolved,omitempty"`
	// CLIUnavailable says this replica is configured for a restricted public
	// surface and its CLI did not come up, so the surface stayed open.
	CLIUnavailable bool `json:"cli_unavailable,omitempty"`
	// Activation is the standing of bringing the fleet's activation to the
	// current publication, as the control leader reports it. Absent on every
	// replica that has not attempted it, which is every follower, and on a
	// build before this fact existed.
	Activation *ActivationFacts `json:"activation,omitempty"`
	// ActivationHeader is the control leader's account of an activation
	// header found missing with its body present and not written back yet.
	// Absent while the header is there, on every follower, and on a build
	// before this fact existed.
	ActivationHeader *ActivationHeaderFacts `json:"activation_header,omitempty"`
	// Rebalance is the control leader's last rebalance planning round: how
	// the ready replicas hold the assigned objects and what the round would
	// move. Absent on every follower and on a build before this fact existed.
	Rebalance *RebalanceFacts `json:"rebalance,omitempty"`
	// AssignmentScope is the control leader's last reconcile round's census
	// of the content scope on the Assignment records. Absent on every
	// follower and on a build before this fact existed.
	AssignmentScope *AssignmentScopeFacts `json:"assignment_scope,omitempty"`
	// AssignmentSweep is the control leader's last sweep of the Assignment
	// records for retired Query Groups. Absent on every follower and on a
	// leader that has not swept.
	AssignmentSweep *AssignmentSweepFacts `json:"assignment_sweep,omitempty"`
	// LeaderRound is the control leader's last reconcile round, stage by
	// stage. Absent on every follower and on a build before it.
	LeaderRound *LeaderRoundFacts `json:"leader_round,omitempty"`
	// ViewStream is this replica's account of the view stream: the Leader's
	// ledger when it leads, Leading false otherwise. Absent on a build before
	// the stream existed.
	ViewStream *ViewStreamFacts `json:"view_stream,omitempty"`
	// Recovered is the problems whose listed objects completed healthily
	// within RecoveredRetention, by line and fold: the positive evidence a
	// RECOVERED reading is made of. Absent on a build before it existed.
	Recovered []RecoveredProblem `json:"recovered,omitempty"`
	// BookkeepingAbandoned is this replica's running count of Slots that an
	// earlier attempt fully executed and a query-free completion then closed:
	// detection done, alert sent, the Progress write lost. A record keeps
	// one span per object, so the records cannot count these over time; a
	// run of them is what a control-plane store failing writes looks like,
	// and the trend has to be readable. Absent before the fact existed.
	BookkeepingAbandoned *BookkeepingFacts `json:"bookkeeping_abandoned,omitempty"`
	// NoDataTracking is this replica's account of what its no-data Plans'
	// last deciding rounds counted, over every tracked object and not only
	// the listed ones. Absent before the fact existed or while no Plan has
	// decided.
	NoDataTracking *NoDataTrackingSummary `json:"no_data_tracking,omitempty"`
	// Source is what the control leader's last refresh round found at the
	// strategy source: how many strategies it listed, how many were accepted,
	// and what kept the rest out. Absent on every follower and on a build
	// before this fact existed.
	Source *SourceFacts `json:"source,omitempty"`
	// Dependencies is every external system this replica resolved, with what
	// it has seen of each. Absent on a build before this fact existed.
	Dependencies []Endpoint `json:"dependencies,omitempty"`
	// Readiness is this replica's own readiness, bit by bit, as its readiness
	// endpoint answers it. Absent on a build before this fact existed.
	Readiness *ReadinessFacts `json:"readiness,omitempty"`
	// Declines is the Query Groups this replica declines while an execution
	// of each that hung here has not returned, with the execution slots it
	// has. Absent while it declines none.
	Declines *DeclineFacts `json:"declines,omitempty"`
	// OutputProtocol is the wire format choice this process runs with, as it
	// read it from its configuration. Absent on a build before this fact
	// existed, which the aggregate keeps apart from any choice.
	OutputProtocol *OutputProtocolFacts `json:"output_protocol,omitempty"`
	// Tracing is the span export this process runs with, as it built it: on
	// with the collector's host and sampling, or off and why. Absent on a
	// build before this fact existed.
	Tracing *TracingFacts `json:"tracing,omitempty"`
	// Retention is the retention lengths this process runs with and their
	// inputs, the same facts as the runtime profile's retention section. On
	// the snapshot because a deployment read only through its pages had no
	// other way to them: the profile is on the CLI channel, and the startup
	// line carrying it is gone from the log within minutes. Absent on a
	// build before this fact existed.
	Retention *observability.RuntimeRetentionFacts `json:"retention,omitempty"`
	// RoundMemory is what this replica's tracker keeps to read window holes
	// by, and the object keeping the most. The counts are metrics too; the
	// object is named only here, because a label per object is not a metric
	// anyone can bound. Absent on a build before this fact existed.
	RoundMemory *RoundMemorySummary `json:"round_memory,omitempty"`
	// RetainedHolders is what held this replica's retained pool as it
	// published, Slot by Slot. The usage is a metric too; the Slots holding
	// it are named only here, for the same reason. Absent on a build before
	// this fact existed.
	RetainedHolders *RetainedHolderFacts `json:"retained_holders,omitempty"`
	// RealtimeWorker is this worker's realtime input as it published (016 B8
	// section 5): its holdings, its readers' lag and the standings they keep.
	// Absent on a worker reading no realtime input, or a build before it.
	RealtimeWorker *RealtimeWorkerFacts `json:"realtime_worker,omitempty"`
}

// OutputProtocolFacts is one process's output protocol choice: the word in
// force -- auto, legacy or native, from controlplane.OutputProtocolChoices --
// and whether the deployment spelled it or the process fell back to the
// default. On the snapshot because the question "what protocol is this
// deployment running" had, on a live deployment, no answer but the operator's
// own values file on a machine the reader could not reach: the process knew,
// and nothing published it.
//
// This is what the process was told, per replica; what any strategy publishes
// as is decided once by the control leader when it builds the Plan and frozen
// there, and read per strategy from the directory. Two replicas disagreeing
// here is a rollout, or a values file that changed under one; neither is
// folded into one deployment-level word.
type OutputProtocolFacts struct {
	Configured string `json:"configured"`
	// Explicit is whether the configuration named the word, as against the
	// process defaulting to it. Two deployments both running auto are not the
	// same when one chose it and the other never chose.
	Explicit bool `json:"explicit"`
}

// OutputProtocolGroup is one distinct choice and the counted replicas
// running it, grouped the way builds are and for the same reason: a
// deployment agreeing with itself shows one line, a rollout two. A replica
// that reported no choice is its own group with an empty Configured, never
// folded into a word it may not be running.
type OutputProtocolGroup struct {
	Protocol OutputProtocolFacts `json:"protocol"`
	Replicas []string            `json:"replicas"`
}

// RetentionGroup is one distinct set of retention facts and the counted
// replicas running with it. Retention is nil for the replicas that published
// none, never filled in with another group's lengths.
type RetentionGroup struct {
	Retention *observability.RuntimeRetentionFacts `json:"retention"`
	Replicas  []string                             `json:"replicas"`
}

// ReadinessFacts is one replica's readiness as its process reports it: the
// state word, the one bit the probe answers on, and the bits that bit is made
// of. The same facts the process serves on its readiness endpoint, on the
// snapshot, so the question "is every replica ready, and which bit is the one
// that is not" is answered from the fleet and not by asking each process --
// which, on a live deployment, was the only way to read four of the six.
//
// Field names are the readiness endpoint's, so a reader who knows one knows
// the other.
type ReadinessFacts struct {
	State string `json:"state"`
	Ready bool   `json:"ready"`
	// Reasons is what the process says stands between it and ready, bounded
	// by the process; empty when ready.
	Reasons           []string `json:"reasons,omitempty"`
	ConfigLoaded      bool     `json:"config_loaded"`
	SchemaReady       bool     `json:"schema_ready"`
	AssignmentReady   bool     `json:"assignment_ready"`
	RuntimeStateReady bool     `json:"runtime_state_ready"`
	OutputSinkReady   bool     `json:"output_sink_ready"`
	SnapshotReady     bool     `json:"snapshot_ready"`
	// Draining is a replica on its way out: not ready by choice, and not a
	// fault.
	Draining bool `json:"draining"`
}

// DeclineFacts is the Query Groups a replica declines: an execution of each
// ran a minute past its own deadline before it began its commit (gap marks,
// output, State, no-data memory or Progress) without returning - a call that
// does not answer its cancellation, a code defect - and the replica let the
// Query Group go and will not run it again until that execution returns.
// Each holds one of the replica's Fanout execution slots meanwhile, so at
// Total == Fanout the replica executes nothing while it reads ready (a
// declined Query Group counts as accounted for). Total is all of them;
// QueryGroups the first MaxDeclineSamples by name, with the stage each hung
// in and since when.
type DeclineFacts struct {
	Fanout      int                  `json:"fanout"`
	Total       int                  `json:"total"`
	QueryGroups []DeclinedQueryGroup `json:"query_groups,omitempty"`
}

// DeclinedQueryGroup is one Query Group a replica declines.
type DeclinedQueryGroup struct {
	QueryGroup string    `json:"query_group"`
	Stage      string    `json:"stage"`
	Since      time.Time `json:"since"`
}

// MaxDeclineSamples bounds DeclineFacts.QueryGroups.
const MaxDeclineSamples = 8

// copyReadiness is the facts as their own value, so a row cannot alias the
// snapshot's.
func copyReadiness(facts *ReadinessFacts) *ReadinessFacts {
	if facts == nil {
		return nil
	}
	copied := *facts
	copied.Reasons = append([]string(nil), facts.Reasons...)
	return &copied
}

// RebalanceFacts is one rebalance planning round on the control leader, as
// the scheduler computed it. The fleet reads it for one fact: whether the
// scheduler's own tolerance says the split is uneven, which is PlannedMoves
// above zero. The page had the counts -- two replicas holding 2370 and 0 --
// and no sentence, because no number on it was the scheduler's judgement of
// those counts.
//
// MostOwnedBy and LeastOwnedBy are the pair the round would move between,
// named only when it would move something.
type RebalanceFacts struct {
	PlannedAt    time.Time `json:"planned_at"`
	ReadyWorkers int       `json:"ready_workers"`
	Assigned     int       `json:"assigned"`
	Target       int       `json:"target"`
	MostOwned    int       `json:"most_owned"`
	LeastOwned   int       `json:"least_owned"`
	MostOwnedBy  string    `json:"most_owned_by,omitempty"`
	LeastOwnedBy string    `json:"least_owned_by,omitempty"`
	Batch        int       `json:"batch"`
	PlannedMoves int       `json:"planned_moves"`
	// StopSpreadPercent is the scheduler's tolerance: no move is planned
	// while the most and least loaded ready replica are within this share of
	// the even target. Carried so the recovery criterion is the scheduler's
	// number and not one the page keeps.
	StopSpreadPercent int `json:"stop_spread_percent"`
	// PublishedMoves is how many of the planned moves this round wrote as
	// Assignments; Conflicts how many the store refused because the record
	// had moved under the round. Paused says the round wrote none because
	// the ready set changed within the stabilisation window, and
	// PausedForSeconds how much of that window was left.
	PublishedMoves   int     `json:"published_moves"`
	Conflicts        int     `json:"conflicts,omitempty"`
	Paused           bool    `json:"paused,omitempty"`
	PausedForSeconds float64 `json:"paused_for_seconds,omitempty"`
	// Replaced is how many Query Groups the round moved off holders that are
	// alive and READY but no longer eligible (a rollout that changed the
	// capability digest), Deferred how many more it left where they were for
	// a later round because the round's handover batch was spent, and
	// Unplaceable how many no ready worker could take this round, each kept
	// as it was. The batch is shared: the count correction above plans within
	// what Replaced left of Batch.
	Replaced    int `json:"replaced,omitempty"`
	Deferred    int `json:"replacements_deferred,omitempty"`
	Unplaceable int `json:"unplaceable,omitempty"`
	// DeclinedEverywhere is the part of Unplaceable whose every eligible
	// worker declines it (an execution of it hung on each in turn), and the
	// first few by name with their hops and each decliner's hang stage.
	DeclinedEverywhere       int                                      `json:"declined_everywhere,omitempty"`
	DeclinedEverywhereSample []observability.DeclinedEverywhereSample `json:"declined_everywhere_sample,omitempty"`
	// CapabilityHeld is how many Query Groups no ready worker took because
	// each lacks a capability they need - not counted in Unplaceable - and
	// the first few with the capabilities they wait for (016 B9 section 11,
	// 3e).
	CapabilityHeld       int                                  `json:"capability_held,omitempty"`
	CapabilityHeldSample []observability.CapabilityHeldSample `json:"capability_held_sample,omitempty"`
	// Refused is the candidates the count correction looked at and did not
	// move, by reason (scheduler.RebalanceRefusedReasons): why a round past
	// the stop spread planned no move.
	Refused map[string]int `json:"refused,omitempty"`
	// Bytes is the same round's byte-constraint planning (decision-020
	// section 5.7): each judged Worker's sum of its Query Groups' per-Slot
	// retained-byte peaks, who was over the share, and what moved for it.
	Bytes *ByteConstraintFacts `json:"bytes,omitempty"`
	// ShardAware is the same round's split gate (decision-020 section
	// 4.7.7): the ready workers that do not declare the split contract, by
	// id, and how many splits were held for it. Across a roll the list
	// goes 0 -> n -> 0; after it, empty for good, and a rollback puts the
	// rolled-back replica back on it.
	ShardAware *ShardAwareFacts `json:"shard_aware,omitempty"`
	// RealtimeInput is the same round's realtime input gate (016 B7): open
	// while every ready worker declares realtime-input.v1, the ready workers
	// that do not by id. While one does not every REAL_TIME item is read
	// polled, detected as ever, and counted
	// alarmd_catalog_noted_objects{reason="REALTIME_INPUT_HELD"}; with none
	// ready the gate reads closed too, and an item read in process stays so.
	RealtimeInput *RealtimeInputFacts `json:"realtime_input,omitempty"`
	// SaltPieces is the same round's salt pieces gate (016 section 4): open
	// while every ready worker declares salt-pieces.v1, the ready workers
	// that do not by id. The source round, which splits a realtime group by
	// salt, reads the same gate on its own read of the ready set, so the
	// two may be a round apart; turning salt on for a table waits on it
	// (rollout order, step 5).
	SaltPieces *SaltPiecesFacts `json:"salt_pieces,omitempty"`
	// SegmentSkip is the Leader's segment skip word for the page (014 B3
	// stage 3), as the round's log line carries it.
	SegmentSkip *observability.SegmentSkipFacts `json:"segment_skip,omitempty"`
}

// RealtimeInputFacts is the Leader's realtime input gate for the page.
type RealtimeInputFacts struct {
	Admitted bool     `json:"admitted"`
	Ready    int      `json:"ready"`
	Unaware  []string `json:"unaware,omitempty"`
	// DecodeFailing are the topics the Leader holds to polling as failing
	// to decode, or has let back after their hold to be read in process
	// again (016 section 5.6, REALTIME_DECODE_FAILING), by cluster and topic.
	DecodeFailing []RealtimeDecodeFailingFacts `json:"decode_failing,omitempty"`
}

// SaltPiecesFacts is the Leader's salt pieces gate for the page.
type SaltPiecesFacts struct {
	Admitted bool     `json:"admitted"`
	Ready    int      `json:"ready"`
	Unaware  []string `json:"unaware,omitempty"`
}

// RealtimeDecodeFailingFacts is a topic held to polling as failing to
// decode: the reason and the workers of its latest reports, since when it
// has failed, when its hold began and ends, the hold, how many times it
// was let back and failed again, and while let back, since when.
type RealtimeDecodeFailingFacts struct {
	Cluster     string     `json:"cluster"`
	Topic       string     `json:"topic"`
	Reason      string     `json:"reason,omitempty"`
	Workers     []string   `json:"workers,omitempty"`
	Since       time.Time  `json:"since"`
	HeldAt      time.Time  `json:"held_at"`
	Until       time.Time  `json:"until"`
	HoldSeconds float64    `json:"hold_seconds"`
	Retries     int        `json:"retries"`
	LetBackAt   *time.Time `json:"let_back_at,omitempty"`
}

// ShardAwareFacts is the Leader's split gate for the page.
type ShardAwareFacts struct {
	Ready      int      `json:"ready"`
	Unaware    []string `json:"unaware,omitempty"`
	SplitsHeld int      `json:"splits_held"`
}

// ByteConstraintFacts is the Leader's byte-constraint round for the page:
// retained bytes are a capacity constraint on placement, judged only where
// the numbers are known. PoolUnknown Workers registered no pool and Unread
// Query Groups have no reported peak; both are said rather than read as
// "no pressure".
type ByteConstraintFacts struct {
	SharePercent int      `json:"share_percent"`
	Judged       int      `json:"judged"`
	PoolUnknown  []string `json:"pool_unknown,omitempty"`
	Unread       int      `json:"unread"`
	Unsettled    []string `json:"unsettled,omitempty"`
	// UnreadEstimate is what each unread Query Group on a destination was
	// counted at this round; zero when no peak was read.
	UnreadEstimate uint64           `json:"unread_estimate_bytes"`
	Sums           []ByteSumSample  `json:"sums,omitempty"`
	Overloaded     []string         `json:"overloaded,omitempty"`
	Unplaceable    []string         `json:"unplaceable,omitempty"`
	PlannedMoves   int              `json:"planned_moves"`
	PublishedMoves int              `json:"published_moves"`
	Conflicts      int              `json:"conflicts"`
	Paused         bool             `json:"paused"`
	Moves          []ByteMoveSample `json:"moves,omitempty"`
	// ReadPeaks is the distribution of the peaks read this round, which the
	// estimate for an unread Query Group is its ninetieth percentile of.
	ReadPeaks *BytePeakDistribution `json:"read_peaks,omitempty"`
	// Judgement is what the round judged each Worker by (014 C1 section 8):
	// occupancy, its concurrent occupancy as the Sums break it down, or
	// peak_sum, the sum of its Query Groups' peaks - and then NotReporting
	// names the ready Workers whose missing high-water made it so. AllOver
	// is every judged Worker over the line, a move made only where the
	// destination ends below the source; Held is the term's first hour
	// (TermAgeSeconds), no byte move made. OverShare names the Query Groups
	// past every other Worker's share: theirs to split, not to move.
	Judgement      string   `json:"judgement"`
	NotReporting   []string `json:"not_reporting,omitempty"`
	AllOver        bool     `json:"all_over,omitempty"`
	Held           bool     `json:"held,omitempty"`
	TermAgeSeconds int64    `json:"term_age_seconds"`
	OverShare      []string `json:"over_share,omitempty"`
	// CutUnread is how many pieces of a re-split were counted at the
	// estimate for want of their sources' readings, CutUnreadSample up to
	// five of them.
	CutUnread       int      `json:"cut_unread,omitempty"`
	CutUnreadSample []string `json:"cut_unread_sample,omitempty"`
}

// ByteSumSample is one judged Worker's sum of peaks before the round's moves.
type ByteSumSample struct {
	WorkerID     string `json:"worker_id"`
	PeakSumBytes uint64 `json:"retained_bytes_peak_sum"`
	// Unread is how many of the Worker's Query Groups have no peak read, and
	// UnreadSample a few of them by id, lowest first: which ones keep the
	// Worker from being a destination.
	Unread       int      `json:"unread,omitempty"`
	UnreadSample []string `json:"unread_sample,omitempty"`
	// Occupancy is the Worker's concurrent occupancy as the round judged it,
	// under occupancy: nil under peak_sum.
	Occupancy *ByteOccupancy `json:"occupancy,omitempty"`
}

// ByteOccupancy is what a Worker's occupancy was made of: Bytes = HighBytes
// + LongPeriodBytes + ArrivingBytes - LeavingBytes. HighBytes is the
// retained high-water the Worker reported over WindowSeconds;
// LongPeriodBytes the peaks of its Query Groups whose period the window may
// not have seen; ArrivingBytes the Query Groups landing on it (Arriving,
// Waiting of them past the hour and not yet reported by it, a few named in
// WaitingSample); LeavingBytes
// the ones gone from it that its window still holds.
type ByteOccupancy struct {
	Bytes           uint64 `json:"bytes"`
	HighBytes       uint64 `json:"high_bytes"`
	WindowSeconds   int64  `json:"window_seconds"`
	LongPeriodBytes uint64 `json:"long_period_bytes"`
	ArrivingBytes   uint64 `json:"arriving_bytes"`
	Arriving        int    `json:"arriving"`
	Waiting         int    `json:"waiting,omitempty"`
	LeavingBytes    uint64 `json:"leaving_bytes"`
	Leaving         int    `json:"leaving"`
	// WaitingSample names up to five of the Waiting, lowest first.
	WaitingSample []string `json:"waiting_sample,omitempty"`
}

// BytePeakDistribution is the peaks read in the round the estimate for an
// unread Query Group was taken from.
type BytePeakDistribution struct {
	Count uint64 `json:"count"`
	P50   uint64 `json:"p50_bytes"`
	P90   uint64 `json:"p90_bytes"`
	P99   uint64 `json:"p99_bytes"`
	Max   uint64 `json:"max_bytes"`
}

// ByteMoveSample is one byte-constraint move with the peak it was judged by.
type ByteMoveSample struct {
	QueryGroup string `json:"query_group"`
	From       string `json:"from"`
	To         string `json:"to"`
	Bytes      uint64 `json:"bytes"`
}

// Skewed is the one reading the fleet takes: the scheduler would move
// something, so by its own tolerance the split is uneven.
func (facts *RebalanceFacts) Skewed() bool {
	return facts != nil && facts.PlannedMoves > 0
}

// ActivationFacts is what the control leader says about the activation --
// the content the fleet executes -- against the publication the source last
// produced. Behind is Published != Applied: the fleet is executing content
// that is not the current publication. BehindBeyondBound is the one fact the
// verdict reads: it has been so for longer than the staleness the design
// accepts for the source itself.
//
// The source's own clock cannot see this. A source that publishes every
// round while the activation fails to follow it reads fresh there; on a
// running deployment that hid a fleet executing a half-day-old publication
// behind a verdict that named nothing.
type ActivationFacts struct {
	Applied        string `json:"applied"`
	AppliedEpoch   uint64 `json:"applied_epoch,omitempty"`
	Published      string `json:"published"`
	PublishedEpoch uint64 `json:"published_epoch,omitempty"`
	// Behind is Published != Applied after the last attempt.
	Behind            bool `json:"behind"`
	BehindBeyondBound bool `json:"behind_beyond_bound"`
	// FailingBeyondBound is the activation round having failed for longer
	// than the same bound, whether or not a newer publication waits. A round
	// that fails with nothing newer published leaves the fleet on the
	// current publication, so Behind stays false, yet nothing the activation
	// names is renewed while it fails, and when those keys expire the fleet
	// stops detecting.
	FailingBeyondBound bool `json:"failing_beyond_bound"`
	// ConsecutiveFailures is how many attempts in a row have failed; zero
	// after a success.
	ConsecutiveFailures int `json:"consecutive_failures"`
	// LastSuccessAgeSeconds is how long since this process last brought the
	// activation to the publication; absent until it has once.
	// FailingSecondsThisProcess is how long the current run of failures has
	// lasted; absent while succeeding. Both this process only: a leader
	// change resets them, which is why the row says which replica speaks.
	LastSuccessAgeSeconds     *float64 `json:"last_success_age_seconds,omitempty"`
	FailingSecondsThisProcess *float64 `json:"failing_seconds_this_process,omitempty"`
	// FailureStage and FailureClass are the bounded classification of the
	// last failed attempt -- the same words as the activation_failed log
	// line -- and LastFailure its text, bounded. Empty after a success.
	FailureStage string `json:"failure_stage,omitempty"`
	FailureClass string `json:"failure_class,omitempty"`
	LastFailure  string `json:"last_failure,omitempty"`
	// BlockedQueryGroups is how many Query Groups the last cutover held back:
	// each keeps what it ran and the rest of the publication went ahead.
	// BlockedReasons says why as reason=count pairs, sorted; BlockedSamples
	// which, as query_group:reason, at most eight; BlockedKeys their timeline
	// keys in the same order, the keys to delete for the next cutover to open
	// them again. Strings so the facts stay comparable.
	BlockedQueryGroups int    `json:"blocked_query_groups,omitempty"`
	BlockedReasons     string `json:"blocked_reasons,omitempty"`
	BlockedSamples     string `json:"blocked_samples,omitempty"`
	BlockedKeys        string `json:"blocked_keys,omitempty"`
	// SkippedTimelines is how many Query Groups the leader's last read of
	// the activation left out because their timelines did not decode; the
	// rest of the activation loaded and was cut over. SkippedNamed says
	// which and why, as query_group:reason in Query Group order, at most
	// 64: undecodable ones are rebuilt and rewritten, newer_format ones,
	// written by another schema, are left alone.
	SkippedTimelines int    `json:"skipped_timelines,omitempty"`
	SkippedNamed     string `json:"skipped_named,omitempty"`
	// UnrepairedBeyondBound is how many of the named Query Groups whose
	// timeline is absent or undecodable have stayed unread for longer than
	// controlplane.SourceStalenessBound: their repair keeps failing. Such a
	// Query Group keeps its place in the activation and executes none of its
	// Plans, which a rebuild that went on without it no longer refuses.
	// UnrepairedNamed lists them as query_group:reason, and
	// UnrepairedSeconds is the oldest one's age. A newer-format timeline is
	// left alone by design and never counted.
	UnrepairedBeyondBound int      `json:"unrepaired_beyond_bound,omitempty"`
	UnrepairedNamed       string   `json:"unrepaired_named,omitempty"`
	UnrepairedSeconds     *float64 `json:"unrepaired_seconds,omitempty"`
}

// ActivationHeaderFacts is a missing activation header as the control leader
// saw it: for how long, and how its last attempt to write the header back
// ended ("" before any attempt).
type ActivationHeaderFacts struct {
	MissingSeconds float64 `json:"missing_seconds"`
	LastRebuild    string  `json:"last_rebuild,omitempty"`
}

// Reason is the classification as one word, for grouping: the same word the
// activation_failed log line carries as reason_code, from the same function,
// so the line and the page cannot name a failure differently. "unclassified"
// when the failure carried none.
func (facts ActivationFacts) Reason() string {
	if facts.FailureStage == "" && facts.FailureClass == "" {
		return "unclassified"
	}
	return string(observability.ActivationFailureReason(
		observability.ActivationFailureStage(facts.FailureStage), observability.ActivationFailureClass(facts.FailureClass)))
}

// PlatformSettingsFacts is what a replica says about its copy of the
// platform's settings. Mode is not_configured, never_loaded, authoritative
// or stale. StaleBeyondBound is the one fact the verdict reads: the copy
// had a publication and has been without one for longer than the bound, so
// it evaluates by settings the platform may since have changed. A copy that
// never loaded, or was never given a source, is not stale.
type PlatformSettingsFacts struct {
	Mode             string `json:"mode"`
	StaleBeyondBound bool   `json:"stale_beyond_bound"`
	// AuthoritativeAgeSeconds is how long ago the last publication was read.
	// Absent until there has been one.
	AuthoritativeAgeSeconds *float64 `json:"authoritative_age_seconds,omitempty"`
	// LastUnavailable is why the last read yielded no publication, kept
	// beside the mode because a decode error names the field and the value
	// and nothing else does.
	LastUnavailable string `json:"last_unavailable,omitempty"`
	// NoDataTrackingHorizonSeconds is the platform no-data horizon this
	// replica's copy resolves - the one every Plan that states none has
	// frozen - and NoDataTrackingHorizonSource the layer it came from:
	// DEFAULT, VALUES or DYNAMIC.
	NoDataTrackingHorizonSeconds int64  `json:"no_data_tracking_horizon_seconds,omitempty"`
	NoDataTrackingHorizonSource  string `json:"no_data_tracking_horizon_source,omitempty"`
	// Fields is every setting's effective value as this copy resolves it and
	// the layer it came from - DYNAMIC (the platform's publication), VALUES
	// (the deployment's own layer) or DEFAULT (the code default) - a boolean
	// as Enabled and a list as how many Entries it has.
	Fields []PlatformSettingField `json:"fields,omitempty"`
}

// PlatformSettingField is one setting of the platform's settings as a
// replica's copy resolves it.
type PlatformSettingField struct {
	Field   string `json:"field"`
	Source  string `json:"source"`
	Enabled *bool  `json:"enabled,omitempty"`
	Entries *int   `json:"entries,omitempty"`
	// Value is a field's effective value where it is one short word: the
	// default language alarmd writes its alert texts in.
	Value string `json:"value,omitempty"`
}

// PlatformSettingFieldsFacts is the platform's settings as the deployment
// resolves them: the first counted replica that reports them speaks for it,
// named, as for the no-data horizon. Every replica resolves them from the
// same layers; Differing names the first one whose copy resolved other
// values, which a replica that has not read the latest publication yet does.
type PlatformSettingFieldsFacts struct {
	Replica   string                 `json:"replica"`
	Fields    []PlatformSettingField `json:"fields"`
	Differing string                 `json:"differing,omitempty"`
}

// NoDataHorizonFacts is the platform no-data horizon as the deployment
// resolves it, and the replica that said so.
type NoDataHorizonFacts struct {
	Seconds int64  `json:"seconds"`
	Source  string `json:"source"`
	Replica string `json:"replica"`
}

// ControlSourceFacts is what a replica says about the control plane's
// strategy source refresh. Role is leader, follower or unacquired; Mode is
// healthy, degraded_last_good or never_succeeded. StaleBeyondBound is the
// one fact the verdict reads: no round has succeeded for longer than the
// staleness the design accepts, measured from the persisted time of the
// last success, or, where no success was ever recorded, from how long this
// process has been failing -- a source broken from the first minute has no
// persisted success to measure from, and it is the case that most needs
// the verdict. LeaderAbsentBeyondBound is the other: this process could not
// acquire the lease and does not know who holds it, for longer than the
// bound, which is a deployment nobody may be refreshing.
type ControlSourceFacts struct {
	Role                    string `json:"role"`
	Mode                    string `json:"mode"`
	StaleBeyondBound        bool   `json:"stale_beyond_bound"`
	LeaderAbsentBeyondBound bool   `json:"leader_absent_beyond_bound"`
	// LastSuccessAgeSeconds is how long since the last successful refresh
	// round under this store, by any process. Absent until one is known.
	LastSuccessAgeSeconds *float64 `json:"last_success_age_seconds,omitempty"`
	// DegradedSecondsThisProcess is how long this process has been failing
	// its rounds. This process only: a restart resets it, which is why the
	// verdict does not read it where a persisted success exists.
	DegradedSecondsThisProcess *float64 `json:"degraded_seconds_this_process,omitempty"`
	// LastFailureExit and LastFailure are where the last failed round
	// stopped and what it said. The log line of that round says the same,
	// once per limiter window; this is the copy that does not scroll away.
	LastFailureExit string `json:"last_failure_exit,omitempty"`
	LastFailure     string `json:"last_failure,omitempty"`
}

// ActiveCopyFacts is what a replica says about its own copy of the link's
// active alerts (activecopy): how the gate's and the no-data end's lookups
// were answered, the refresh passes' requests and results, what it holds,
// and whether the link answered that it cannot search - filtered close
// unsupported, which degrades the verdict (DegradationActiveCopyUnsupported).
// Configured is whether the deployment names the link's control plane: a
// replica without one holds every RECOVERY it did not send the ABNORMAL of.
type ActiveCopyFacts struct {
	Configured  bool              `json:"configured"`
	Known       int               `json:"known"`
	Queued      int               `json:"queued"`
	Unsupported bool              `json:"unsupported"`
	Answers     map[string]uint64 `json:"answers,omitempty"`
	Outcomes    map[string]uint64 `json:"outcomes,omitempty"`
	// TargetScopeClose is the superseded-identity close (the field keeps the
	// target-scope name its readers know), which judges from this copy.
	// Absent on a replica that does not run it.
	TargetScopeClose *TargetScopeCloseFacts `json:"target_scope_close,omitempty"`
	// RecoveriesHeld is the recoveries this replica holds for want of the
	// link's answer; absent on a replica without a copy.
	RecoveriesHeld *RecoveriesHeldFacts `json:"recoveries_held,omitempty"`
}

// RecoveriesHeldFacts is the recoveries a replica's gate holds until the link
// says whether their alert is open. Held for one round is how the gate works;
// Again counts those held longer, LinkActive the ones of them whose alert the
// link's search found active: alerts that should have recovered. Samples
// names the longest held, at most eight.
type RecoveriesHeldFacts struct {
	Held          int                    `json:"held"`
	Again         int                    `json:"again"`
	LinkActive    int                    `json:"link_active"`
	OldestSeconds int64                  `json:"oldest_seconds"`
	Samples       []RecoveriesHeldSample `json:"samples,omitempty"`
}

// RecoveriesHeldStanding is how long a recovery is held before the replica says so: a search refused or failed for
// some passes, as after a start, is over well before.
const RecoveriesHeldStanding = 10 * time.Minute

// recoveriesHeldDegradations is the standing of a replica that holds recoveries past their round.
func recoveriesHeldDegradations(replica string, facts *ActiveCopyFacts) []Degradation {
	if facts == nil || facts.RecoveriesHeld == nil {
		return nil
	}
	held := facts.RecoveriesHeld
	if held.Again == 0 || held.OldestSeconds < int64(RecoveriesHeldStanding/time.Second) {
		return nil
	}
	oldest := float64(held.OldestSeconds)
	named := make([]string, 0, len(held.Samples))
	for _, sample := range held.Samples {
		named = append(named, fmt.Sprintf("strategy %s, alert %s since %s, %d rounds", sample.StrategyID, sample.Fingerprint,
			sample.Since.UTC().Format(time.RFC3339), sample.Rounds))
	}
	text := fmt.Sprintf("%d recoveries held for the link's answer past the round it takes, the oldest for %s; the link has %d of their alerts "+
		"active and has not said of the others, which may have none: %s",
		held.Again, ageWords(oldest), held.LinkActive, strings.Join(named, "; "))
	if more := held.Again - len(held.Samples); more > 0 {
		text += fmt.Sprintf("; and %d more", more)
	}
	return []Degradation{{Kind: DegradationRecoveriesHeld, Replica: replica, Text: text, AgeSeconds: &oldest}}
}

// RecoveriesHeldSample is one recovery held past its round.
type RecoveriesHeldSample struct {
	TenantID    string    `json:"tenant_id"`
	StrategyID  string    `json:"strategy_id"`
	Fingerprint string    `json:"fingerprint"`
	Since       time.Time `json:"since"`
	Rounds      int       `json:"rounds"`
	LinkActive  bool      `json:"link_active"`
}

// TargetScopeCloseFacts is what the superseded-identity close decided and holds:
// the outcome totals (every outcome present, zeros included), how many
// fingerprints wait for a second Slot and how many are confirmed, and up
// to eight strategies with at most three fingerprint prefixes per list.
type TargetScopeCloseFacts struct {
	Pending    int                        `json:"pending"`
	Confirmed  int                        `json:"confirmed"`
	MaxEntries int                        `json:"max_entries"`
	Outcomes   map[string]uint64          `json:"outcomes"`
	Strategies []TargetScopeCloseStrategy `json:"strategies,omitempty"`
}

// TargetScopeCloseStrategy is one strategy's reading.
type TargetScopeCloseStrategy struct {
	TenantID      string            `json:"tenant_id"`
	StrategyID    string            `json:"strategy_id"`
	Pending       int               `json:"pending"`
	Confirmed     int               `json:"confirmed"`
	Outcomes      map[string]uint64 `json:"outcomes,omitempty"`
	PendingSample []string          `json:"pending_sample,omitempty"`
	DecidedSample []string          `json:"decided_sample,omitempty"`
}

// DegradationKind names a replica-level condition that degrades the verdict
// without being an anomaly on any one object. Closed set.
type DegradationKind string

const (
	// DegradationActiveCopyUnsupported: the link answered that it cannot
	// search (501, or 404/405 from a link older than the routes). While it
	// lasts the replica's copy is not refreshed - every RECOVERY it did not
	// send the ABNORMAL of is held, counted link_unsupported - and the copy
	// asks again on a bounded backoff; it clears on the next answered search.
	DegradationActiveCopyUnsupported DegradationKind = "ACTIVE_COPY_UNSUPPORTED"
	// DegradationControlSourceStale: no refresh round of the control plane's
	// strategy source has succeeded for longer than the staleness bound. The
	// deployment executes the last good catalog and every strategy saved
	// since is not in it; nothing on the object list shows that, because the
	// objects it does list keep running as before. On a running deployment
	// this went unseen for three releases behind a HEALTHY verdict.
	DegradationControlSourceStale DegradationKind = "CONTROL_SOURCE_STALE"
	// DegradationControlLeaderAbsent: a replica has been unable to acquire
	// the control leader lease, and unable to learn who holds it, for longer
	// than the staleness bound. A deployment in which nobody refreshes reads
	// on every refresh counter exactly like one in which somebody else does.
	DegradationControlLeaderAbsent DegradationKind = "CONTROL_LEADER_ABSENT"
	// DegradationPlatformSettingsStale: the replica's copy of the platform's
	// settings has been without the platform's publication for longer than
	// the staleness bound. Every evaluation meanwhile applies host states, a
	// computing-platform switch or a disk filter the platform may have
	// changed, and nothing on the object list shows that.
	DegradationPlatformSettingsStale DegradationKind = "PLATFORM_SETTINGS_STALE"
	// DegradationActivationBehind: the control leader has been unable to
	// bring the activation to the current publication for longer than the
	// staleness bound, so the fleet executes content that is no longer what
	// the source published -- every strategy change since is not in it. The
	// source clock cannot see this: the source published every round. On a
	// running deployment this went unseen for half a day, with the failure
	// text sitting on every snapshot and nothing reading it.
	DegradationActivationBehind DegradationKind = "ACTIVATION_BEHIND"
	// DegradationSourceBlocked: the strategy source lists strategies and the
	// control leader's round accepted none of them, so the deployment detects
	// nothing while the source refreshes on time and every clock above reads
	// fine. The object list is empty and cannot show it. On a new deployment
	// this read HEALTHY with expected 0 for as long as anybody looked: the
	// platform was writing 81 strategies and the round withheld all 81 for
	// want of the identity fields the contract requires.
	DegradationSourceBlocked DegradationKind = "SOURCE_BLOCKED"
	// DegradationOutputNotReady: the replica could not open its output sink
	// and is up, not ready and assigned nothing, retrying on its own. Before
	// the sink was opened lazily the process exited instead, the rollout
	// stalled on a crash loop, and the only diagnosis was the log of a
	// container that kept restarting. Now the replica says so on its own
	// output_kafka endpoint entry every snapshot; this is the line that reads
	// it, since a replica holding nothing has no object row to be seen on.
	DegradationOutputNotReady DegradationKind = "OUTPUT_NOT_READY"
	// DegradationOutputUnwritten: the output is open and events this replica
	// decided have not been written for OutputUnwrittenStanding, whatever the
	// cause - a broker down, an account or a topic refused, a disk full. Each
	// object's row says its own round failed; this says that alerts are not
	// going out, since when, and whose.
	DegradationOutputUnwritten DegradationKind = "OUTPUT_UNWRITTEN"
	// DegradationOutputBrokerTooOld: strategies are to be published as the
	// standard raw event and the brokers cannot carry it: every alert of
	// theirs is lost, while the compatible ones go out and the replica reads
	// ready. Said before the first is.
	DegradationOutputBrokerTooOld DegradationKind = "OUTPUT_BROKER_TOO_OLD"
	// DegradationViewPublishFailing: the Leader has been failing to publish
	// its desired set past the bound. Workers that hold a view keep
	// executing from it; a Worker that restarts meanwhile has none and
	// executes nothing.
	DegradationViewPublishFailing DegradationKind = "VIEW_PUBLISH_FAILING"
	// DegradationActivationBlocked: the last cutover held one or more Query
	// Groups back - a precondition only a write outside the cutover could
	// break failed on each - and they run what they ran before it. The rest
	// of the publication is active. Deleting the held-back Query Group's
	// timeline key, which the next cutover opens again as for a new Query
	// Group, or finding what wrote the timeline, is what clears it.
	DegradationActivationBlocked DegradationKind = "ACTIVATION_BLOCKED"
	// DegradationViewStreamNoSessions: the Leader has had Workers expected
	// and none holding a stream past the bound: its view reaches nobody.
	// Read before deciding whether a Leader should give way; it does not
	// today (N2 design, section 2c).
	DegradationViewStreamNoSessions DegradationKind = "VIEW_STREAM_NO_SESSIONS"
	// DegradationMetricsUnexported: the replica holds a CLI admin key, so its
	// public listener no longer serves /metrics, and it has no internal
	// listener to serve them on. Detection is unaffected; every alert rule
	// the host writes against the process's own metrics reads nothing.
	DegradationMetricsUnexported DegradationKind = "METRICS_INTERNAL_LISTEN_MISSING"
	// DegradationCLIAuthUnavailable: the replica holds a CLI admin key and its
	// CLI did not come up, so no session can be had through it. Its public
	// surface stays unrestricted rather than leave no way in, and the
	// coordinates that surface carries are public until the CLI is repaired.
	DegradationCLIAuthUnavailable DegradationKind = "CLI_AUTH_UNAVAILABLE"
	// DegradationActivationHeaderMissing: the activation body is there and its
	// header is not, and the control leader has not written it back. Every
	// reader still executes what the body names, so nothing else fails; but
	// every guarded write compares against the header, so no strategy change
	// is activated and nothing the activation names is renewed, and when
	// those objects expire the fleet executes nothing. The text is the last
	// rebuild's outcome.
	DegradationActivationHeaderMissing DegradationKind = "ACTIVATION_HEADER_MISSING"
	// DegradationActivationFailing: the control leader's activation round has
	// been failing for longer than the staleness bound while the fleet is not
	// behind - no newer publication waits, so ACTIVATION_BEHIND does not
	// read it. Every round fails before anything the activation names is
	// renewed, so the fleet executes as before until those keys expire, and
	// then executes nothing. The bound is minutes and the catalog's life is
	// hours, so this is said while there is time to act. The stage is the
	// failed round's, the text its reason and failure.
	DegradationActivationFailing DegradationKind = "ACTIVATION_FAILING"
	// DegradationActivationTimelineUnrepaired: a Query Group of the
	// activation whose timeline is absent or does not decode has stayed
	// unread for longer than the staleness bound: its repair keeps failing.
	// The rebuild of the activation goes on without it, so ACTIVATION_FAILING
	// no longer says so; the Query Group keeps its place and executes none of
	// its Plans until the timeline is back. The text names them.
	DegradationActivationTimelineUnrepaired DegradationKind = "ACTIVATION_TIMELINE_UNREPAIRED"
	// DegradationRealtimeLagging: a worker's realtime input readers have
	// been behind past the clock's limit a period closes by
	// (realtimeperiod.ClockLag) RealtimeStandingReports reports in a row.
	// While it lasts every period of the groups it holds closes by the clock
	// and is read PARTIAL; the text says how far behind and which partitions
	// are furthest (016 B8 section 5).
	DegradationRealtimeLagging DegradationKind = "REALTIME_LAGGING"
	// DegradationRealtimeHoldRefused: groups of a worker's realtime input
	// have been refused RealtimeStandingReports reports in a row or more, so
	// their Slots are read unavailable by the refusal's detail - the input
	// not configured, its cluster not configured, the frozen Plan not held.
	// The text names them and why.
	DegradationRealtimeHoldRefused DegradationKind = "REALTIME_HOLD_REFUSED"
	// DegradationRealtimeStalled: the stream of a worker's realtime input
	// falls short of its groups' periods now - the input stalled whole or in
	// part (016 B13). Each such period is judged on the aggregation link, or,
	// the link not answering, read PARTIAL. The text names the topics, how
	// many groups, since when, and how many periods were judged and not.
	DegradationRealtimeStalled DegradationKind = "REALTIME_STALLED"
	// DegradationRealtimeIdentityMismatch: a worker confirmed tables whose
	// series the stream and the aggregation link name differently - a label
	// one side holds the other does not (016 B14). The polled and the
	// realtime read of the table would open an alert of one series under two
	// identities, and a stall read on the aggregation link delivers a series
	// twice. The text names the tables, the side and the labels.
	DegradationRealtimeIdentityMismatch DegradationKind = "REALTIME_IDENTITY_MISMATCH"
	// DegradationCMDBIndexUnusable: a tenant's CMDB host index is empty, past
	// its bound or never loaded, and something needed it: targets on hosts
	// and topology admit nothing, no-data on hosts is not judged, and series
	// are admitted without their host's state.
	DegradationCMDBIndexUnusable DegradationKind = "CMDB_INDEX_UNUSABLE"
	// DegradationTargetGroupsUnread: the refreshes of the dynamic groups
	// targets name have failed for CMDBReadStanding: the groups held are
	// served past them, and past their bound the targets do not resolve.
	DegradationTargetGroupsUnread DegradationKind = "TARGET_GROUPS_UNREAD"
	// DegradationRecoveriesHeld: the replica has held recoveries for
	// RecoveriesHeldStanding and more than the one round it takes to ask the
	// link: alerts that should have recovered and are still open. No object
	// shows it, as each of its rounds completes, and before it did a gate that
	// never let some go was found by reading its code.
	DegradationRecoveriesHeld DegradationKind = "RECOVERIES_HELD"
)

// DegradationKinds is the closed set, for the page's wording table and the
// check that folds them.
var DegradationKinds = []DegradationKind{
	DegradationActivationBehind, DegradationControlSourceStale, DegradationControlLeaderAbsent,
	DegradationActiveCopyUnsupported, DegradationPlatformSettingsStale, DegradationSourceBlocked,
	DegradationOutputNotReady, DegradationOutputUnwritten, DegradationOutputBrokerTooOld, DegradationViewPublishFailing, DegradationViewStreamNoSessions, DegradationActivationBlocked,
	DegradationMetricsUnexported, DegradationCLIAuthUnavailable, DegradationActivationHeaderMissing,
	DegradationActivationFailing, DegradationActivationTimelineUnrepaired, DegradationRealtimeLagging,
	DegradationRealtimeHoldRefused, DegradationRealtimeStalled, DegradationRealtimeIdentityMismatch,
	DegradationCMDBIndexUnusable, DegradationTargetGroupsUnread, DegradationRecoveriesHeld,
}

// endpointByRole is the entry under role in a replica's list, or nil.
// viewStreamPreferred is whether a snapshot's account of the view stream
// displaces the one the view holds: a Leader's over a non-Leader's, and
// among equals the newer.
func viewStreamPreferred(held, candidate *ViewStreamFacts) bool {
	if held == nil {
		return true
	}
	if candidate.Leading != held.Leading {
		return candidate.Leading
	}
	return candidate.At.After(held.At)
}

func endpointByRole(endpoints []Endpoint, role string) *Endpoint {
	for index := range endpoints {
		if endpoints[index].Role == role {
			return &endpoints[index]
		}
	}
	return nil
}

// Degradation is one replica-level reason the deployment is degraded.
type Degradation struct {
	Kind    DegradationKind `json:"kind"`
	Replica string          `json:"replica"`
	// Stage and Text are what the replica's own facts say about the failure
	// behind the standing, where it has them: for a stale control source,
	// where the last refresh round stopped and what it said. A standing read
	// as its kind alone sent a reader to the previous incident's cause; the
	// round that fails at catalogue validation is a different failure from
	// the one that failed at activation, and the facts say which.
	Stage string `json:"stage,omitempty"`
	Text  string `json:"text,omitempty"`
	// AgeSeconds and Attempts are on the standings whose facts say how long
	// they have held and how many times the replica has tried: for an output
	// that is not ready, since the process started -- a sink once open stays
	// open, so not ready is not ready since start -- and the attempts the
	// sink has made. Absent where the standing has no such facts.
	AgeSeconds *float64 `json:"age_seconds,omitempty"`
	Attempts   *int     `json:"attempts,omitempty"`
}

// Truncated reports whether the replica had more anomalies than it published.
func (s Snapshot) Truncated() bool {
	return s.TotalAnomalies > len(s.Anomalies)
}

// Gap is one reason the view is incomplete.
type Gap struct {
	Kind    GapKind `json:"kind"`
	Replica string  `json:"replica,omitempty"`
	Detail  string  `json:"detail,omitempty"`
}

// Expectation is the denominator. Known is false when the control plane object
// could not be read, which is different from an empty deployment.
type Expectation struct {
	QueryGroups int
	Known       bool
	// IDs is the catalogue's own object set, not just its size. Carrying it
	// costs one already-loaded slice and is what turns "the two sides disagree
	// by twelve" into "these twelve objects, and here is which kind of
	// disagreement they are". Without it the gap can only name its own two
	// hypotheses, which it did on a running deployment for over a day.
	//
	// Empty is allowed and means the caller could count the set but not carry
	// it; the arithmetic below then falls back to comparing sizes, which is
	// what it did before.
	IDs []string
	// ActivationRecordRevision is the record revision of the Activation the
	// control plane has published, the version every replica is expected to
	// have applied. Zero means it could not be read, and no replica is then
	// called lagging.
	ActivationRecordRevision uint64
}

// Disagreement names which kind of coverage disagreement a deployment has,
// computed from the sets rather than from their sizes.
//
// The two kinds need opposite responses -- one is ownership to clean up, the
// other is this view double counting -- and a difference of counts cannot tell
// them apart. Saying so was honest and useless: it left a reader with "do not
// trust this" and no way to find out.
// The three lists are samples, not the whole set. Each is one object identity
// per entry and the sets are sized by the installation, so on a deployment with
// tens of thousands of objects a rendezvous going wrong would put every one of
// them in a response that is polled every few seconds. The counts beside them
// are the full figures, which is what a reader acts on; the identities are
// there so the reader has somewhere to start looking.
type Disagreement struct {
	// HeldBySeveral are objects more than one replica claims. Covered is a sum,
	// so each of these inflates it by one without any object being left over.
	HeldBySeveral []string `json:"held_by_several,omitempty"`
	// HeldNotExpected are objects some replica holds that the catalogue does
	// not list: ownership that outlived the object.
	HeldNotExpected []string `json:"held_not_expected,omitempty"`
	// ExpectedNotHeld are catalogue objects no replica claims.
	ExpectedNotHeld []string `json:"expected_not_held,omitempty"`
	// The full sizes, which the lists above may not reach. A reader deciding
	// what to do needs the count; the identities only say where to start.
	HeldBySeveralTotal   int `json:"held_by_several_total"`
	HeldNotExpectedTotal int `json:"held_not_expected_total"`
	ExpectedNotHeldTotal int `json:"expected_not_held_total"`
	// Comparable is false when some replica could not publish its object set,
	// so the three lists above are not the whole story. A zero from an
	// incomparable read means "not established", not "none".
	Comparable bool `json:"comparable"`
	// setsWhole is whether every counted replica's owned set was read whole,
	// which is all HeldBySeveral needs: the catalogue is for the other two
	// lists (handoverOf).
	setsWhole bool
}

// ReplicaView is one replica's own numbers, kept beside the deployment totals
// rather than only summed into them.
//
// The totals answer "is this deployment well". They cannot answer "is one
// replica carrying the problem", and that is usually the next question: a
// deployment reporting seventy anomalies looks the same whether they are spread
// evenly or all on one replica, and those need different actions. Summing first
// and offering no way back down is what made every investigation start by
// reading the object list one row at a time.
type ReplicaView struct {
	Replica string `json:"replica"`
	Owned   int    `json:"owned"`
	// Determined, Anomalies, Demoted and Undecidable partition Owned the same
	// way the deployment columns partition Expected, so a replica row adds up
	// on its own and a reader can see which replica breaks the sum.
	Determined  int `json:"determined"`
	Anomalies   int `json:"anomalies"`
	Demoted     int `json:"demoted"`
	Undecidable int `json:"undecidable"`
	ByDesign    int `json:"by_design"`
	Healthy     int `json:"healthy"`
	Unknown     int `json:"unknown"`
	// AgeSeconds is how old this replica's snapshot was at the moment of the
	// read. A replica publishing late is reporting about a past it has not
	// updated, and that is invisible in any of the numbers above.
	AgeSeconds float64 `json:"age_seconds"`
	// UptimeSeconds is how long this replica's process has been running, and it
	// is what every duration this replica reports is bounded by. Zero means the
	// replica did not publish it, which is not the same as "just started".
	UptimeSeconds float64 `json:"uptime_seconds,omitempty"`
	// StartedAt is when the process started, as the replica published it;
	// zero when it did not. A retained record made within minutes of it is
	// the restart's catch-up, a mechanism with a name, and the records are
	// read against it.
	StartedAt time.Time `json:"started_at,omitempty"`
	// The same three-way split the verdict is decided on, per replica.
	//
	// Anomalies alone cannot answer "which replica is unwell". A live read had
	// 33 against 53, which reads as one replica being sixty percent worse, while
	// the split that actually decides the verdict was 5 against 8 -- most of the
	// difference was external work that is not either replica's doing. The
	// deployment total cannot show that and neither can the anomaly count.
	Ours         int `json:"ours"`
	External     int `json:"external"`
	Unattributed int `json:"unattributed"`
	// Truncated says this replica published a shorter list than it had, so its
	// own counts are floors.
	Truncated bool `json:"truncated"`
	// Capacity is this replica's own occupancy. Present only where the replica
	// reports it; absent is different from zero and stays absent.
	Capacity *Capacity `json:"capacity,omitempty"`
	// Flow is this replica's stage counters as it published them.
	Flow *FlowFacts `json:"flow,omitempty"`
	// AckedVersion is the Activation record revision this replica reported
	// executing by, absent when it reported none. Lag is the difference
	// between it and the deployment's PublishedVersion, two persisted
	// versions; it is never derived from when the report was made.
	AckedVersion *uint64 `json:"acked_version,omitempty"`
	// Build is what this replica reported running. Absent when it reported
	// none, which the page says rather than filling in.
	Build *BuildFacts `json:"build,omitempty"`
	// Dependencies is what this replica has seen of each external system: its
	// own connection record and, for the output it opens, whether it is open.
	// The deployment-level list is one replica's -- the newest snapshot's --
	// and a question about one replica cannot be answered from it: on a live
	// deployment the question "is every replica's output open" had to be put
	// to each process's readiness endpoint, because the one list shown was
	// the replica that happened to publish last. Absent when the replica
	// published none (an older build). On the verdict route only; the list
	// route drops it with the other rows it is not about.
	Dependencies []Endpoint `json:"dependencies,omitempty"`
	// Readiness is this replica's own, bit by bit, as its readiness endpoint
	// answers. Absent when it published none (an older build), which is not
	// "not ready": the count beside the rows leaves it out.
	Readiness *ReadinessFacts `json:"readiness,omitempty"`
	// Declines is this replica's own, as it published them (Snapshot).
	Declines *DeclineFacts `json:"declines,omitempty"`
	// OutputProtocol is the choice this replica runs with, as it published
	// it. Absent when it published none (an older build), which the page says
	// rather than filling in.
	OutputProtocol *OutputProtocolFacts `json:"output_protocol,omitempty"`
	// Tracing is the span export this replica runs, as it published it.
	// Absent when it published none (an older build).
	Tracing *TracingFacts `json:"tracing,omitempty"`
	// RoundMemory is this replica's, as it published it: the rounds and
	// bytes its tracker keeps and the object keeping the most. Absent when it
	// published none (an older build).
	RoundMemory *RoundMemorySummary `json:"round_memory,omitempty"`
	// RetainedHolders is this replica's, as it published it: the Slots
	// holding the most of its retained pool, the one holding the longest,
	// and the pool's figure beside theirs. Absent when it published none (an
	// older build).
	RetainedHolders *RetainedHolderFacts `json:"retained_holders,omitempty"`
	// RealtimeWorker is this replica's realtime input, as it published it.
	// Absent on a worker reading none, or an older build.
	RealtimeWorker *RealtimeWorkerFacts `json:"realtime_worker,omitempty"`
}

// copyRoundMemory copies a published round memory summary, the largest
// object's strategies and window start with it; nil stays nil, and no
// strategies stay an empty list rather than becoming null.
func copyRoundMemory(summary *RoundMemorySummary) *RoundMemorySummary {
	if summary == nil {
		return nil
	}
	copied := *summary
	if summary.Largest != nil {
		largest := *summary.Largest
		largest.Strategies = append([]StrategyRef{}, summary.Largest.Strategies...)
		if summary.Largest.WindowStart != nil {
			start := *summary.Largest.WindowStart
			largest.WindowStart = &start
		}
		copied.Largest = &largest
	}
	return &copied
}

// BuildFacts is one process's build: the three labels of its build_info
// series, as fields.
type BuildFacts struct {
	Version       string `json:"version"`
	Commit        string `json:"commit"`
	SchemaVersion string `json:"schema_version"`
}

// BuildGroup is one distinct build and the counted replicas running it.
//
// The deployment's numbers are the replicas' numbers added up, and adding up
// two builds gives a number neither build produced. Ceph's `ceph versions`
// answers the same question the same way -- by build, listing who runs each
// -- so a reader sees one line when the deployment agrees with itself and two
// when a rollout is in progress or stuck. A replica that reported no build is
// its own group with an empty Build, never folded into a version it may not
// be running.
type BuildGroup struct {
	Build    BuildFacts `json:"build"`
	Replicas []string   `json:"replicas"`
}

// WorkerAcknowledgement partitions the replicas the view counted by whether
// they have applied the Activation the control plane published: Ready is the
// counted replicas and equals Acked + Lagging + Unknown. Unknown is a replica
// that reported no version, or a deployment whose published version could
// not be read; it is never folded into either side.
type WorkerAcknowledgement struct {
	Ready   int `json:"ready"`
	Acked   int `json:"acked"`
	Lagging int `json:"lagging"`
	Unknown int `json:"unknown"`
}

// View is the aggregated answer returned to callers.
type View struct {
	// ownerOf is which counted replica listed each object as owned, for a
	// reader asking about one object by name. Built from the same owned sets
	// the coverage comparison reads; an object no complete set lists is not
	// in it, which the strategy standing reports as such rather than as
	// nobody's.
	ownerOf map[string]string
	// takenAt is when each replica's snapshot was taken: how old the owner
	// ownerOf names may be.
	takenAt map[string]time.Time
	// expectation is the already-read authoritative active set. It is kept
	// off the wire and shared read-only, so detail can distinguish a quiet
	// active object from an absent one without another control-plane read.
	expectation Expectation
	// expectedReplicas is how many replicas the view was read from the
	// registry as expecting, whether or not each was counted.
	expectedReplicas int
	Health           Health `json:"health"`
	Expected         *int   `json:"expected"`
	Covered          int    `json:"covered"`
	// Determined is the subset of Covered whose owning replica has actually
	// observed a conclusive round. Covered minus Determined is counted into
	// Unknown, not into health.
	Determined int   `json:"determined"`
	Unknown    int   `json:"unknown"`
	Gaps       []Gap `json:"gaps,omitempty"`
	// AwaitingFirstRound is the undetermined objects that are only waiting for
	// their first round (see Snapshot.AwaitingFirstRound), by period. They are
	// not in Unknown and do not make the verdict UNKNOWN; they are said here
	// instead, so a reader sees how many and until when.
	AwaitingFirstRound *FirstRoundWaits `json:"awaiting_first_round,omitempty"`
	// Undetermined is which objects Unknown counts, across the replicas,
	// longest owned first and bounded; UndeterminedTotal counts them all.
	Undetermined      []UndeterminedObject `json:"undetermined_objects,omitempty"`
	UndeterminedTotal int                  `json:"undetermined_objects_total,omitempty"`
	// Degradations are replica-level conditions that make the verdict
	// DEGRADED on their own, beside the anomalies: what is wrong is a replica's
	// standing, not any object it evaluates.
	Degradations []Degradation `json:"degradations,omitempty"`
	// AnomaliesTotal is how many anomalies the replicas actually had, which is
	// larger than the returned list whenever a snapshot was truncated. Reporting
	// the returned length as the total would understate an incident by exactly
	// the amount that made it worth reporting.
	AnomaliesTotal int `json:"anomalies_total"`
	// Capacity answers "how close is this deployment to its limits" from the
	// same read that produced the verdict, so the two cannot disagree and the
	// answer does not wait on collection.
	Capacity *CapacityView `json:"capacity,omitempty"`
	// Overdue counts objects nothing came back for, across the deployment. The
	// objects themselves are in the anomaly list; this survives that list being
	// paged or truncated, because "how many objects are not being evaluated" is
	// the one number that must not depend on how much of the list fitted.
	Overdue *OverdueFacts `json:"overdue,omitempty"`
	// Schedule is the deployment's census: how many objects are waiting,
	// late, overdue or never yet evaluated, and how many rounds finished on
	// time in the last hour and the last six. It is the sentence "is the
	// deployment keeping up", and it is absent when no replica has an index.
	Schedule *ScheduleCensus `json:"schedule,omitempty"`
	// Due is the replicas' named due classes merged, for the strategy board
	// (DueView). Kept in memory only, never in the health answer: the lists
	// are the size of what is wrong and the health answer is read on every page.
	Due *DueView `json:"-"`
	// Suppression says whether anything in this deployment can be parked at
	// all. See DispatchSuppression: its absence, not its value, is the answer.
	Dispatch *DispatchSuppression `json:"dispatch,omitempty"`
	// TrackerDropped is what the replicas' tables lost because they were
	// full: the counts summed, and the latest objects named with their
	// replica. Nil while none has lost anything.
	TrackerDropped *TrackerDropped `json:"tracker_dropped,omitempty"`
	// EffectiveTimeUnread is every replica's unread effective-time
	// dependencies, each once (aggregateEffectiveTimeUnread).
	EffectiveTimeUnread      []strategycache.EffectiveTimeUnread `json:"effective_time_unread,omitempty"`
	EffectiveTimeUnreadTotal int                                 `json:"effective_time_unread_total,omitempty"`
	// AddressDiffers is every replica's latest records whose address is not
	// their host's, newest first and bounded.
	AddressDiffers []AddressDiffersSample `json:"address_differs_samples,omitempty"`
	// LookbackUncovered is every replica's owned objects its lookback has no
	// fresh measurement of, the largest first and bounded
	// (aggregateLookbackUncovered).
	LookbackUncovered []LookbackUncoveredFacts `json:"lookback_uncovered,omitempty"`
	// ReadinessSlack is every replica's objects with the most slack past 2 s,
	// ordered and bounded alike (aggregateReadinessSlack).
	ReadinessSlack []ReadinessSlackFacts `json:"readiness_slack,omitempty"`
	// FallbackWrites is every replica's latest fallback_write pages, the
	// latest first and bounded, and FallbackWritesEvicted what the replicas
	// pushed out and the bound left out (aggregateFallbackWrites).
	FallbackWrites        []FallbackWriteFacts `json:"fallback_writes,omitempty"`
	FallbackWritesEvicted uint64               `json:"fallback_writes_evicted,omitempty"`
	// CrossPieceSplits is every replica's splits' watermarks, one row a split - the latest written, its piece 0 may
	// have moved - those standing first and bounded, and CrossPieceSplitsEvicted what the replicas pushed out and the
	// bound left out (aggregateCrossPieceSplits).
	CrossPieceSplits        []CrossPieceSplitFacts `json:"cross_piece_splits,omitempty"`
	CrossPieceSplitsEvicted uint64                 `json:"cross_piece_splits_evicted,omitempty"`
	Anomalies               []Anomaly              `json:"anomalies"`
	// Healthy is Determined minus the listed columns. It is computed here
	// rather than left to the page because it is the column a reader trusts
	// most, and a page that derives it by subtraction can be made to show a
	// healthy count that nothing produced.
	Healthy int `json:"healthy"`
	// Undecidable are the objects that complete every round without a basis to
	// decide recovery, and where nothing else is wrong. They are a normal
	// condition, not a milder fault, and they are out of the anomaly count for
	// that reason -- listed here because anything that shrinks that count has
	// to show which objects it took out of it.
	Undecidable      []Anomaly `json:"undecidable"`
	UndecidableTotal int       `json:"undecidable_total"`
	// Transitional are rounds interrupted by a change already being made. Out
	// of the anomaly count because nobody acts on them, and listed here for
	// the same reason every other such column is: whatever makes that count
	// smaller has to show which objects it took.
	ByDesign      []Anomaly `json:"by_design"`
	ByDesignTotal int       `json:"by_design_total"`
	// Demoted are objects whose backend kept answering unavailable. They are
	// out of the health verdict on purpose -- that is what demotion is for --
	// which is exactly why the flow numbers below travel with them.
	Demoted      []Anomaly `json:"demoted"`
	DemotedTotal int       `json:"demoted_total"`
	// DemotionEntries, DemotionExits and LastDemotionExit are summed over the
	// counted replicas. Exits is the one that matters: demotion takes objects
	// out of the denominator, so a pool that fills and never drains is a
	// mechanism for making a deployment look well, and only this number says so.
	// PrunedSkips are objects with a span of Slots nothing ever evaluated,
	// keyed by Query Group. In no column and in no total: the objects are
	// running now and every signal about their current round says so, which is
	// exactly why this needs somewhere of its own to be said.
	PrunedSkips map[string]PrunedSkip  `json:"pruned_skips,omitempty"`
	GapSkips    map[string]SkippedSpan `json:"gap_skips,omitempty"`
	NoData      []Anomaly              `json:"no_data,omitempty"`
	// EmptyEveryRoundTotal is how many distinct objects in NoData are of
	// KindEmptyEveryRound on EMPTY_EVERY_ROUND's line: the first screen's one
	// number for the strategies whose every round is empty. A run the target
	// emptied (cause OUTSIDE_TARGET) is on EMPTY_AFTER_TARGET's line and not
	// in this number. Counted here rather than left to the page,
	// so the number beside the line and the rows under it cannot disagree.
	EmptyEveryRoundTotal int `json:"empty_every_round_total"`
	// NoDataMemory is the objects whose absence memory the store refuses,
	// from every counted replica. In no column and in no total, like NoData.
	NoDataMemory []Anomaly `json:"no_data_memory,omitempty"`
	// RetainedShare is the objects nearing the one-object share of the
	// retained pool, from every counted replica. In no column and in no
	// total, like NoData.
	RetainedShare []Anomaly `json:"retained_share,omitempty"`
	// ReadEarly is the objects read before their data was complete, from
	// every counted replica. In no column and in no total, like NoData.
	ReadEarly []Anomaly `json:"read_early,omitempty"`
	// ReadHeld is the objects whose reads alarmd holds for them, from every
	// counted replica. In no column and in no total, like NoData.
	ReadHeld []Anomaly `json:"read_held,omitempty"`
	// OverdueEpisodes is the counted replicas' latest overdue episodes, the
	// latest-cleared first, at most MaxOverdueEpisodes.
	OverdueEpisodes []OverdueEpisode `json:"overdue_episodes,omitempty"`
	// LateSeries is the objects whose late series were not recovered, from
	// every counted replica, the same way.
	LateSeries []Anomaly `json:"late_series,omitempty"`
	// Recovered is the problems whose objects completed healthily within the
	// retention, merged over the counted replicas by line and fold. In no
	// column and in no total, like the skips: the objects are running now.
	Recovered []RecoveredProblem `json:"recovered,omitempty"`
	// BookkeepingAbandoned sums the replicas' running counts: Slots fully
	// executed and then closed without their Progress, distinct objects as
	// each replica counted them (an object that moved counts on both), and
	// the latest. Absent when no replica reports the fact.
	BookkeepingAbandoned *BookkeepingFacts `json:"bookkeeping_abandoned,omitempty"`
	// NoDataTracking sums the replicas' accounts of what their no-data Plans
	// last counted: the first screen's one line on whether the tracking
	// horizon is doing anything. Absent when no replica reports the fact.
	NoDataTracking     *NoDataTrackingSummary `json:"no_data_tracking,omitempty"`
	DemotionEntries    int                    `json:"demotion_entries"`
	DemotionExtensions int                    `json:"demotion_extensions"`
	DemotionExits      int                    `json:"demotion_exits"`
	DemotionRestored   int                    `json:"demotion_restored"`
	DemotionHandovers  int                    `json:"demotion_handovers"`
	DemotionReentries  int                    `json:"demotion_reentries"`
	LastDemotionExit   time.Time              `json:"last_demotion_exit,omitempty"`
	// DemotedDue counts pooled objects whose own cooldown window has already
	// elapsed at the moment of this read: they are due to be tried again and are
	// still in the pool.
	//
	// It is derived from each object's own deadline rather than from a threshold
	// chosen here, which is why it can be reported before anyone has decided
	// what number is too many. A pool where this keeps climbing is one whose way
	// out has stopped working, and that is the failure demotion can cause and
	// occupancy cannot show.
	//
	// No alert threshold is set on any of this, and that is a decision rather
	// than an omission. Drawing the line needs a deployment's own numbers, and
	// the four published here are what it needs: entries and exits give the
	// balance, extensions separate a pool being retried from one nobody is
	// touching, and this one says how many are already overdue for that retry.
	// Anyone can draw the line from two reads of these; nobody can draw a
	// defensible one today, and a number invented now would be obeyed later as
	// though it had been measured.
	DemotedDue int `json:"demoted_due"`
	// DemotedDueOldestSeconds is how long the most overdue of them has been
	// waiting past its own deadline.
	//
	// The count alone cannot be read. Objects fall due continuously, so a steady
	// handful of them is what a working retry path looks like from the outside,
	// and so is a path that stopped days ago -- the two differ only in how long
	// any one object has been sitting there. A reader asking "是不是出口坏了"
	// gets no answer from the count and a decisive one from this.
	//
	// Still no threshold, for the reason above: what counts as too long is the
	// deployment's own number. What changes is that the question is now
	// answerable from one read instead of two.
	DemotedDueOldestSeconds int `json:"demoted_due_oldest_seconds,omitempty"`
	// Coverage says which kind of disagreement the counts have, when the sets
	// were available to compare. Absent when no replica published its set.
	Coverage *Disagreement `json:"coverage,omitempty"`
	Replicas []string      `json:"replicas"`
	// PerReplica is the same deployment broken back down. It is not derived by
	// the page: the page can only divide totals, which cannot recover which
	// replica an anomaly came from.
	PerReplica []ReplicaView `json:"per_replica"`
	readHolds  map[string]ReadHoldFacts
	// readHoldsWhole is the replicas whose read hold list was not cut, and
	// readHoldAmbiguous the objects more than one replica claimed: what
	// readHoldOf tells "holds nothing" from "not known" by.
	readHoldsWhole    map[string]bool
	readHoldAmbiguous map[string]bool
	// realtimeOffChannel is what the workers read say of the realtime Query
	// Groups judged off their channels, nil where none has a realtime input.
	realtimeOffChannel *realtimeOffChannelReading
	// PublishedVersion is the Activation record revision the control plane
	// published, the version the replicas' acked_version columns are read
	// against; absent when it could not be read.
	PublishedVersion uint64                `json:"published_version,omitempty"`
	Workers          WorkerAcknowledgement `json:"workers"`
	// Builds is the distinct builds the counted replicas run, most replicas
	// first. One entry is a deployment that agrees with itself; more is a
	// rollout, finished or not, and every total above is then a mix.
	Builds []BuildGroup `json:"builds"`
	// OutputProtocols is the distinct output protocol choices the counted
	// replicas run with, grouped like Builds: one entry is a deployment that
	// agrees with itself, more is a rollout or a values file that changed
	// under some of them. A replica that published no choice is its own
	// group with an empty word. What a given strategy publishes as is not
	// here -- it is frozen per Plan and read from the directory.
	OutputProtocols []OutputProtocolGroup `json:"output_protocols"`
	// Tracings is the distinct span exports the counted replicas run, grouped
	// like Builds; a replica that published none is its own group.
	Tracings []TracingGroup `json:"tracings"`
	// Retentions is the distinct retention facts the counted replicas run
	// with, grouped like Builds: one entry is a deployment that agrees with
	// itself, more is a rollout or a values file that changed under some of
	// them. A replica that published none is its own group without facts.
	Retentions []RetentionGroup `json:"retentions"`
	// Activation is the control leader's standing on bringing the fleet's
	// activation to the current publication, and ActivationReplica which
	// replica said so. Absent when no counted replica has attempted it.
	Activation        *ActivationFacts `json:"activation,omitempty"`
	ActivationReplica string           `json:"activation_replica,omitempty"`
	// NoDataHorizon is the platform no-data horizon and the layer it came
	// from, as a counted replica resolves it. Absent when no replica reports
	// one.
	NoDataHorizon *NoDataHorizonFacts `json:"no_data_horizon,omitempty"`
	// PlatformSettingFields is every platform setting's effective value and
	// layer as a counted replica resolves it. Absent when no replica reports
	// them.
	PlatformSettingFields *PlatformSettingFieldsFacts `json:"platform_setting_fields,omitempty"`
	// Rebalance is the newest rebalance planning round any counted replica
	// published, and RebalanceReplica which one. Newest rather than "the one
	// that has it": a replica that stopped being the leader keeps its last
	// plan, and after a leader change two replicas carry one each.
	Rebalance        *RebalanceFacts `json:"rebalance,omitempty"`
	RebalanceReplica string          `json:"rebalance_replica,omitempty"`
	// AssignmentScope is the newest content-scope census any counted replica
	// published, and AssignmentScopeReplica which one; newest for the same
	// reason Rebalance is.
	AssignmentScope        *AssignmentScopeFacts `json:"assignment_scope,omitempty"`
	AssignmentScopeReplica string                `json:"assignment_scope_replica,omitempty"`
	// AssignmentSweep is the newest sweep any counted replica published, and
	// AssignmentSweepReplica which one.
	AssignmentSweep        *AssignmentSweepFacts `json:"assignment_sweep,omitempty"`
	AssignmentSweepReplica string                `json:"assignment_sweep_replica,omitempty"`
	// LeaderRound is the newest leader round any counted replica published,
	// and LeaderRoundReplica which one.
	LeaderRound        *LeaderRoundFacts `json:"leader_round,omitempty"`
	LeaderRoundReplica string            `json:"leader_round_replica,omitempty"`
	// ViewStream is the Leader's account of the view stream -- the newest
	// snapshot that says it leads; failing any, the newest that says it does
	// not, so the page can say "no Leader is serving the stream" -- and
	// ViewStreamReplica which replica.
	ViewStream        *ViewStreamFacts `json:"view_stream,omitempty"`
	ViewStreamReplica string           `json:"view_stream_replica,omitempty"`
	// Source is the newest source round any counted replica published, and
	// SourceReplica which one. Newest for the same reason Rebalance is: a
	// replica that stopped being the leader keeps its last round.
	Source        *SourceFacts `json:"source,omitempty"`
	SourceReplica string       `json:"source_replica,omitempty"`
	// SourceStanding is Source read against what the deployment executes,
	// with the two sentences for the first screen. Nil without a round.
	SourceStanding *SourceStanding `json:"source_standing,omitempty"`
	// ControlFacts says where the Control Leader's facts above came from: its
	// record of this term, the replicas' snapshots, the previous term's
	// record, or none (with the gap). Nil where no control record is wired.
	ControlFacts *ControlFactsStanding `json:"control_facts,omitempty"`
	// Dependencies is what one counted replica resolved its external systems
	// to, and DependenciesReplica which one: the newest snapshot's. Every
	// replica renders the same coordinates; what differs is what each has
	// seen of them, and the one shown is the one that published last.
	// DependenciesReplicas is how many counted replicas published a list, so
	// the one shown is read as one of that many and not as the deployment's;
	// each replica's own is on its PerReplica row.
	Dependencies         []Endpoint `json:"dependencies,omitempty"`
	DependenciesReplica  string     `json:"dependencies_replica,omitempty"`
	DependenciesReplicas int        `json:"dependencies_replicas,omitempty"`
	// ReplicasNotReady counts the counted replicas whose own readiness says
	// not ready: up and publishing, and answering the probe with no. Which
	// bit is on each replica's row. A replica that published no readiness is
	// not counted -- an older build is not a replica that is not ready.
	ReplicasNotReady int `json:"replicas_not_ready"`
}

// Aggregate folds the published snapshots into one view.
//
// expectation is read from the control plane rather than derived from any
// replica's own state: on a deployment with several replicas only the control
// leader knows the whole active set, and the others see an empty one. Deriving
// the denominator locally would make three replicas out of four report full
// coverage of nothing.
func Aggregate(expectation Expectation, snapshots []Snapshot, expectedReplicas []string, now time.Time, freshness time.Duration) View {
	return aggregate(expectation, snapshots, expectedReplicas, now, freshness, nil)
}

// headFacts is what a view of replicas' heads -- their snapshots without
// rows, from their summaries -- takes from the summaries where Aggregate
// reads rows: whether each replica cut its anomaly list, and the coverage
// its owned sets give. rowsDecided is instead a view of snapshots whose rows
// were each decided as its replica published it (decidedAsPublished), which
// Aggregate leaves as they are.
type headFacts struct {
	cut         map[string]bool
	coverage    func(counted []string) *Disagreement
	rowsDecided bool
	control     controlRead
}

func aggregate(expectation Expectation, snapshots []Snapshot, expectedReplicas []string, now time.Time, freshness time.Duration,
	heads *headFacts) View {
	view := View{expectation: expectation, Health: HealthHealthy, Anomalies: []Anomaly{}, Demoted: []Anomaly{},
		Undecidable: []Anomaly{}, ByDesign: []Anomaly{},
		Replicas: []string{}, PerReplica: []ReplicaView{}, Builds: []BuildGroup{}}
	ownedByReplica := make([]string, 0, len(expectedReplicas))
	// embeddedLeaderFacts: some snapshot carried what only a Control Leader
	// fills, so the view has the Leader's facts without the control record.
	embeddedLeaderFacts := false
	// The snapshots this view is willing to speak for. Every other number below
	// is built from these and not from the argument, because the argument
	// contains snapshots that were rejected: one too old to describe the
	// deployment now, and one from a replica that is no longer part of it and
	// whose key has simply not expired yet.
	counted := make([]Snapshot, 0, len(expectedReplicas))
	ownedSets := make([][]string, 0, len(expectedReplicas))
	setsComplete := true
	readHoldAmbiguous := map[string]bool{}
	view.readHoldAmbiguous = readHoldAmbiguous
	publishStandard := map[string]bool{}
	var dependenciesTakenAt time.Time

	byReplica := make(map[string]Snapshot, len(snapshots))
	for _, snapshot := range snapshots {
		byReplica[snapshot.Replica] = snapshot
	}
	view.PublishedVersion = expectation.ActivationRecordRevision

	// No replica means no evidence. Reporting healthy here would turn the whole
	// deployment being gone into the quietest possible answer.
	if len(expectedReplicas) == 0 {
		view.Gaps = append(view.Gaps, Gap{Kind: GapNoReplicas})
	}
	view.expectedReplicas = len(expectedReplicas)

	for _, replica := range expectedReplicas {
		snapshot, published := byReplica[replica]
		if !published {
			view.Gaps = append(view.Gaps, Gap{Kind: GapReplicaMissing, Replica: replica})
			continue
		}
		if freshness > 0 && now.Sub(snapshot.TakenAt) > freshness {
			view.Gaps = append(view.Gaps, Gap{Kind: GapSnapshotStale, Replica: replica})
			continue
		}
		view.Replicas = append(view.Replicas, replica)
		counted = append(counted, snapshot)
		truncated := snapshot.Truncated()
		if heads != nil && heads.cut != nil {
			truncated = heads.cut[replica]
		}
		ownedByReplica = append(ownedByReplica, fmt.Sprintf("%s %d", shortReplicaName(replica), snapshot.Owned))
		view.Covered += snapshot.Owned
		ownedSets = append(ownedSets, snapshot.OwnedObjects)
		if len(snapshot.OwnedObjects) < snapshot.Owned {
			// A replica that published a short set cannot be compared, and a
			// zero from an incomparable read is not "none".
			setsComplete = false
		} else {
			if view.ownerOf == nil {
				view.ownerOf = make(map[string]string, snapshot.Owned)
			}
			for _, object := range snapshot.OwnedObjects {
				if previous, claimed := view.ownerOf[object]; claimed && previous != replica {
					readHoldAmbiguous[object] = true
				}
				view.ownerOf[object] = replica
				delete(view.readHolds, object)
			}
		}
		view.Determined += snapshot.Determined
		if !snapshot.ReadHoldsCut {
			if view.readHoldsWhole == nil {
				view.readHoldsWhole = map[string]bool{}
			}
			view.readHoldsWhole[replica] = true
		}
		for qg, reading := range snapshot.ReadHolds {
			if view.ownerOf[qg] == replica && !readHoldAmbiguous[qg] {
				if view.readHolds == nil {
					view.readHolds = make(map[string]ReadHoldFacts)
				}
				view.readHolds[qg] = reading
			}
		}
		view.AwaitingFirstRound = view.AwaitingFirstRound.add(snapshot)
		view.AnomaliesTotal += snapshot.TotalAnomalies
		view.Anomalies = append(view.Anomalies, snapshot.Anomalies...)
		view.DemotedTotal += snapshot.TotalDemoted
		view.Demoted = append(view.Demoted, snapshot.Demoted...)
		view.UndecidableTotal += snapshot.TotalUndecidable
		view.Undecidable = append(view.Undecidable, snapshot.Undecidable...)
		view.ByDesignTotal += snapshot.TotalByDesign
		view.ByDesign = append(view.ByDesign, snapshot.ByDesign...)
		view.DemotionEntries += snapshot.DemotionEntries
		view.DemotionExtensions += snapshot.DemotionExtensions
		view.DemotionExits += snapshot.DemotionExits
		view.DemotionRestored += snapshot.DemotionRestored
		view.DemotionHandovers += snapshot.DemotionHandovers
		view.DemotionReentries += snapshot.DemotionReentries
		for queryGroup, skip := range snapshot.PrunedSkips {
			if view.PrunedSkips == nil {
				view.PrunedSkips = make(map[string]PrunedSkip, len(snapshot.PrunedSkips))
			}
			// Keyed by object, so two replicas that both saw the same object
			// skipped report it once. The later one wins: the span a reader
			// needs to see is the most recent loss, not the first.
			if existing, seen := view.PrunedSkips[queryGroup]; !seen || skip.At.After(existing.At) {
				view.PrunedSkips[queryGroup] = skip
			}
		}
		for queryGroup, skip := range snapshot.GapSkips {
			if view.GapSkips == nil {
				view.GapSkips = make(map[string]SkippedSpan, len(snapshot.GapSkips))
			}
			if existing, seen := view.GapSkips[queryGroup]; !seen || skip.At.After(existing.At) {
				view.GapSkips[queryGroup] = skip
			}
		}
		view.NoData = append(view.NoData, snapshot.NoData...)
		view.NoDataMemory = append(view.NoDataMemory, snapshot.NoDataMemory...)
		view.RetainedShare = append(view.RetainedShare, snapshot.RetainedShare...)
		view.ReadEarly = append(view.ReadEarly, snapshot.ReadEarly...)
		view.ReadHeld = append(view.ReadHeld, snapshot.ReadHeld...)
		view.OverdueEpisodes = latestOverdueEpisodes(append(view.OverdueEpisodes, snapshot.OverdueEpisodes...))
		view.LateSeries = append(view.LateSeries, snapshot.LateSeries...)
		mergeRecovered(&view, snapshot.Recovered)
		if facts := snapshot.BookkeepingAbandoned; facts != nil && facts.Slots > 0 {
			if view.BookkeepingAbandoned == nil {
				view.BookkeepingAbandoned = &BookkeepingFacts{}
			}
			view.BookkeepingAbandoned.Slots += facts.Slots
			view.BookkeepingAbandoned.Objects += facts.Objects
			if facts.LastAt.After(view.BookkeepingAbandoned.LastAt) {
				view.BookkeepingAbandoned.LastAt = facts.LastAt
			}
		}
		if summary := snapshot.NoDataTracking; summary != nil && summary.Plans > 0 {
			if view.NoDataTracking == nil {
				view.NoDataTracking = &NoDataTrackingSummary{}
			}
			view.NoDataTracking.add(*summary)
		}
		if snapshot.LastDemotionExit.After(view.LastDemotionExit) {
			view.LastDemotionExit = snapshot.LastDemotionExit
		}
		if truncated {
			view.Gaps = append(view.Gaps, Gap{Kind: GapListTruncated, Replica: replica})
		}
		if snapshot.ActiveCopy != nil && snapshot.ActiveCopy.Unsupported {
			view.Degradations = append(view.Degradations, Degradation{Kind: DegradationActiveCopyUnsupported, Replica: replica})
		}
		view.Degradations = append(view.Degradations, recoveriesHeldDegradations(replica, snapshot.ActiveCopy)...)
		if snapshot.PlatformSettings != nil && snapshot.PlatformSettings.StaleBeyondBound {
			view.Degradations = append(view.Degradations, Degradation{Kind: DegradationPlatformSettingsStale, Replica: replica})
		}
		if snapshot.MetricsUnexported {
			view.Degradations = append(view.Degradations, Degradation{Kind: DegradationMetricsUnexported, Replica: replica})
		}
		if snapshot.CLIUnavailable {
			view.Degradations = append(view.Degradations, Degradation{Kind: DegradationCLIAuthUnavailable, Replica: replica})
		}
		view.Degradations = append(view.Degradations, outputUnwrittenDegradations(replica, snapshot.OutputUnwritten, now)...)
		if snapshot.PublishesStandard {
			publishStandard[replica] = true
		}
		view.Degradations = append(view.Degradations, realtimeDegradations(replica, snapshot.RealtimeWorker)...)
		view.Degradations = append(view.Degradations, cmdbDegradations(replica, snapshot)...)
		// The horizon every replica resolves from the same layers; the first
		// counted replica that reports one speaks for the deployment, and
		// its name travels with it so a disagreement can be traced.
		if facts := snapshot.PlatformSettings; facts != nil && facts.NoDataTrackingHorizonSeconds > 0 && view.NoDataHorizon == nil {
			view.NoDataHorizon = &NoDataHorizonFacts{Seconds: facts.NoDataTrackingHorizonSeconds,
				Source: facts.NoDataTrackingHorizonSource, Replica: replica}
		}
		if facts := snapshot.PlatformSettings; facts != nil && len(facts.Fields) > 0 {
			switch {
			case view.PlatformSettingFields == nil:
				view.PlatformSettingFields = &PlatformSettingFieldsFacts{Replica: replica, Fields: facts.Fields}
			case view.PlatformSettingFields.Differing == "" && !samePlatformSettingFields(view.PlatformSettingFields.Fields, facts.Fields):
				view.PlatformSettingFields.Differing = replica
			}
		}
		if heads == nil || heads.control.current == nil {
			embedded := controlFactsOf(snapshot)
			mergeControlFacts(&view, embedded)
			embeddedLeaderFacts = embeddedLeaderFacts || carriesLeaderControlFacts(embedded)
		}
		if len(snapshot.Dependencies) > 0 {
			view.DependenciesReplicas++
			if view.Dependencies == nil || snapshot.TakenAt.After(dependenciesTakenAt) {
				view.Dependencies = append([]Endpoint(nil), snapshot.Dependencies...)
				view.DependenciesReplica, dependenciesTakenAt = replica, snapshot.TakenAt
			}
		}
		// Every replica's own output entry, not only the newest list's: a
		// replica that cannot open its output is up, ready for nothing and
		// assigned nothing, and the one place it says so is this entry on its
		// own snapshot. An entry without the readiness fact is an older
		// build's, and says nothing either way.
		if output := endpointByRole(snapshot.Dependencies, EndpointOutputKafka); output != nil &&
			output.Ready != nil && !*output.Ready {
			degradation := Degradation{Kind: DegradationOutputNotReady, Replica: replica, Stage: "output", Text: output.LastFailure}
			if output.Attempts != nil {
				attempts := *output.Attempts
				degradation.Attempts = &attempts
			}
			if !snapshot.StartedAt.IsZero() {
				age := now.Sub(snapshot.StartedAt).Seconds()
				degradation.AgeSeconds = &age
			}
			view.Degradations = append(view.Degradations, degradation)
		}
		if view.takenAt == nil {
			view.takenAt = map[string]time.Time{}
		}
		view.takenAt[replica] = snapshot.TakenAt
		perReplica := ReplicaView{
			Replica: replica, Owned: snapshot.Owned, Determined: snapshot.Determined,
			Anomalies: snapshot.TotalAnomalies, Demoted: snapshot.TotalDemoted,
			Undecidable: snapshot.TotalUndecidable, ByDesign: snapshot.TotalByDesign,
			AgeSeconds: now.Sub(snapshot.TakenAt).Seconds(),
			// Left at zero when the replica did not publish a start time, which
			// an older build will not. Zero has to read as "not reported" rather
			// than "started just now", so the page checks before using it.
			UptimeSeconds: uptimeSeconds(snapshot.StartedAt, now), StartedAt: snapshot.StartedAt,
			Truncated: truncated, Capacity: snapshot.Capacity, Flow: snapshot.Flow,
			Build: snapshot.Build,
		}
		// This replica's own record of its dependencies, copied so a later
		// read cannot alias the snapshot's slice.
		if len(snapshot.Dependencies) > 0 {
			perReplica.Dependencies = append([]Endpoint(nil), snapshot.Dependencies...)
		}
		// And its own readiness, the same way. Counted as not ready only on
		// its own word: a snapshot without the fact is an older build's.
		perReplica.Readiness = copyReadiness(snapshot.Readiness)
		if snapshot.Readiness != nil && !snapshot.Readiness.Ready {
			view.ReplicasNotReady++
		}
		// And its declines, the same way.
		if snapshot.Declines != nil {
			declines := *snapshot.Declines
			declines.QueryGroups = append([]DeclinedQueryGroup(nil), snapshot.Declines.QueryGroups...)
			perReplica.Declines = &declines
		}
		// And the protocol choice it runs with, as its own value and grouped
		// with the replicas that agree; a snapshot without it is an older
		// build's and groups with the others that said nothing.
		if snapshot.OutputProtocol != nil {
			facts := *snapshot.OutputProtocol
			perReplica.OutputProtocol = &facts
		}
		perReplica.Tracing = CopyTracingFacts(snapshot.Tracing)
		// And what its tracker keeps, copied so a later read cannot alias
		// the snapshot's.
		perReplica.RoundMemory = copyRoundMemory(snapshot.RoundMemory)
		perReplica.RetainedHolders = CopyRetainedHolderFacts(snapshot.RetainedHolders)
		perReplica.RealtimeWorker = CopyRealtimeWorkerFacts(snapshot.RealtimeWorker)
		view.OutputProtocols = addToOutputProtocolGroup(view.OutputProtocols, snapshot.OutputProtocol, replica)
		view.Tracings = addToTracingGroup(view.Tracings, snapshot.Tracing, replica)
		view.Retentions = addToRetentionGroup(view.Retentions, snapshot.Retention, replica)
		view.Builds = addToBuildGroup(view.Builds, snapshot.Build, replica)
		view.Workers.Ready++
		switch {
		case snapshot.AppliedActivationRecordRevision == 0 || expectation.ActivationRecordRevision == 0:
			view.Workers.Unknown++
		case snapshot.AppliedActivationRecordRevision >= expectation.ActivationRecordRevision:
			// Ahead of the published version can only be a read of the two
			// facts straddling an activation; the replica is not behind.
			view.Workers.Acked++
		default:
			view.Workers.Lagging++
		}
		if snapshot.AppliedActivationRecordRevision != 0 {
			acked := snapshot.AppliedActivationRecordRevision
			perReplica.AckedVersion = &acked
		}
		// Same subtraction as the deployment view, for the same reason: a
		// healthy count built by its own walk drifts from the lists beside it.
		perReplica.Unknown = snapshot.Owned - snapshot.Determined
		if perReplica.Unknown < 0 {
			perReplica.Unknown = 0
		}
		perReplica.Healthy = snapshot.Determined - snapshot.TotalAnomalies -
			snapshot.TotalDemoted - snapshot.TotalUndecidable - snapshot.TotalByDesign
		if perReplica.Healthy < 0 {
			perReplica.Healthy = 0
		}
		view.PerReplica = append(view.PerReplica, perReplica)
	}
	view.realtimeOffChannel = realtimeOffChannelReadingOf(counted, view.ownerOf, readHoldAmbiguous)
	// Determined is what the replicas can speak for, and every object they can
	// speak for is in exactly one of the four. Subtracting rather than counting
	// healthy objects directly is deliberate: a healthy count built by its own
	// walk can drift from the lists beside it, and the drift shows up as a
	// column that adds up to slightly more than the deployment has.
	view.Healthy = view.Determined - view.AnomaliesTotal - view.DemotedTotal -
		view.UndecidableTotal - view.ByDesignTotal
	if view.Healthy < 0 {
		// The three columns claim more objects than the replicas said they can
		// speak for. Something is being counted twice, so no column can be
		// trusted -- including the healthy one.
		//
		// The difference goes to UNKNOWN and nowhere else, and this looks like
		// needless caution until you ask where else it could go. Letting the
		// healthy column absorb it just makes that number smaller, and a smaller
		// healthy count is the one reading nobody investigates: it looks like
		// the deployment having a bad day, which is exactly what a page full of
		// anomalies has already told them. A double count that lands there is
		// never found. Every other column is looked at by someone who wants it
		// explained, so an error that lands in one of those surfaces on its own.
		//
		// So this is not "be conservative when unsure". It is: the arithmetic
		// broke, and the only honest place to put a broken number is the column
		// that means "do not trust this view".
		view.Gaps = append(view.Gaps, Gap{Kind: GapCoverageInconsistent,
			Detail: fmt.Sprintf("%d anomalies and %d demoted against %d determined; the columns claim more "+
				"objects than the replicas can speak for, so none of them adds up",
				view.AnomaliesTotal, view.DemotedTotal, view.Determined)})
		view.Healthy = 0
	}

	// Built from the same snapshots as the verdict, for the same reason the
	// verdict refuses them: a stale snapshot's occupancy is what the process was
	// doing when it last published, and the page presents capacity as "right
	// now". Reading the whole argument here meant a deployment whose replicas had
	// all gone quiet showed UNKNOWN with no live replica beside memory and permit
	// figures from before it went quiet -- the one moment those numbers are read
	// hardest, and the one moment they are not about the present.
	aggregateCapacity(&view, counted)
	// Same snapshots, same reason: a stale replica's idea of what it has not
	// picked up describes a moment that has passed.
	aggregateOverdue(&view, counted)
	aggregateSchedule(&view, counted)
	aggregateDue(&view, counted)
	aggregateDispatchSuppression(&view, counted)
	aggregateAddressDiffers(&view, counted)
	aggregateLookbackUncovered(&view, counted)
	aggregateReadinessSlack(&view, counted)
	aggregateFallbackWrites(&view, counted)
	aggregateCrossPieceSplits(&view, counted)
	aggregateTrackerDropped(&view, counted)
	aggregateEffectiveTimeUnread(&view, counted)
	aggregateUndetermined(&view, counted)

	// Owning an object is not knowing about it. A replica that has just restarted
	// owns everything and has observed nothing, so its empty anomaly list is not
	// evidence of health -- and neither is the list of an object whose every
	// round is inconclusive, nor of one the tracker dropped at its bound.
	switch {
	case view.Determined > view.Covered:
		view.Gaps = append(view.Gaps, Gap{Kind: GapCoverageInconsistent,
			Detail: "more objects reported as determined than owned"})
	case view.Covered > view.Determined+view.AwaitingFirstRound.count():
		view.Unknown += view.Covered - view.Determined - view.AwaitingFirstRound.count()
		view.Gaps = append(view.Gaps, Gap{Kind: GapUndetermined})
	}

	if heads != nil && heads.coverage != nil {
		view.Coverage = heads.coverage(view.Replicas)
	} else {
		view.Coverage = compareCoverage(ownedSets, expectation, setsComplete)
	}
	if !expectation.Known {
		view.Gaps = append(view.Gaps, Gap{Kind: GapDenominatorUnavailable})
	} else {
		expected := expectation.QueryGroups
		view.Expected = &expected
		switch {
		case view.Covered > expected:
			// Counting is not set arithmetic: more covered than expected means
			// the two sides disagree about which objects exist, and a shortfall
			// could still be hiding inside that difference.
			//
			// It says both numbers because this gap alone holds the verdict at
			// UNKNOWN. Naming only the condition leaves a reader with "do not
			// trust this" and nothing to act on -- they cannot tell twelve
			// objects left over from a catalogue that shrank from a deployment
			// owning hundreds it should not, and those call for opposite
			// responses. The sibling branch above already explains itself; this
			// one did not, which is the whole difference.
			// The per-replica split travels with the totals because Covered is
			// a sum, and a sum cannot tell two replicas owning distinct shares
			// from two replicas both holding the same objects through a
			// rendezvous change. Those are different problems -- one is stale
			// ownership to clean up, the other is this view double counting --
			// and stating only the difference asserts the first.
			view.Gaps = append(view.Gaps, Gap{Kind: GapCoverageInconsistent,
				Detail: coverageDetail(view.Coverage, view.Covered, expected, ownedByReplica)})
		case expected > view.Covered:
			// Added rather than assigned: objects nobody owns and objects owned
			// by a replica that cannot speak for them are both unknown, and they
			// are different objects.
			view.Unknown += expected - view.Covered
			view.Gaps = append(view.Gaps, Gap{Kind: GapOwnershipShortfall})
		}
	}

	// A Query Group a handover's two owners both list is one Query Group:
	// the newer owner's row stays, and the total counts it once.
	var twice int
	view.Demoted, twice = newestOwnerPerQueryGroup(view.Demoted)
	view.DemotedTotal = max(view.DemotedTotal-twice, len(view.Demoted))
	sortAnomalies(view.Anomalies)
	sortAnomalies(view.Demoted)
	sortAnomalies(view.Undecidable)
	sortAnomalies(view.ByDesign)
	for _, demoted := range view.Demoted {
		if demoted.QueryCooldown != nil && !demoted.QueryCooldown.Until.IsZero() &&
			demoted.QueryCooldown.Until.Before(now) {
			view.DemotedDue++
			// How long the worst one has waited, not how many are waiting.
			// Objects fall due continuously, so a steady count is what both a
			// working retry path and a stopped one look like.
			if overdue := int(now.Sub(demoted.QueryCooldown.Until).Seconds()); overdue > view.DemotedDueOldestSeconds {
				view.DemotedDueOldestSeconds = overdue
			}
		}
	}

	// Every column, not only the one the verdict is decided on.
	//
	// Attribution was filled for the anomaly list alone, and the objects route
	// serves whichever column was asked for through the same field. The other
	// three arrived with the field empty -- and both readers of it, the summary
	// counts here and the page's own cell, treated empty as OURS. A live
	// deployment therefore labelled all 58 demoted objects and all 18
	// undecidable ones "alarmd 自己该负责的", directly under a paragraph saying
	// that column is held out of the health verdict. The page contradicted
	// itself on the one question it exists to answer.
	//
	// Filling the field is the fix rather than teaching the two readers to skip
	// these columns: the question "would capacity or a different design have
	// prevented this" is a real question about a demoted object, and the column
	// it sits in does not answer it. What the column decides is whether the
	// object bears on the verdict; who could have prevented it is decided here.
	// Each replica lists its own share of a strategy's hour of new alerts;
	// the line is about the strategy's sum.
	view.NoData = FoldNewAlertsBursts(view.NoData)
	if heads == nil || !heads.rowsDecided {
		Attribute(view.Anomalies, now)
		Attribute(view.Demoted, now)
		Attribute(view.Undecidable, now)
		Attribute(view.ByDesign, now)
		Attribute(view.NoData, now)
		Attribute(view.NoDataMemory, now)
		Attribute(view.RetainedShare, now)
		Attribute(view.ReadEarly, now)
		Attribute(view.ReadHeld, now)
		Attribute(view.LateSeries, now)
	}
	view.EmptyEveryRoundTotal = countEmptyEveryRound(view.NoData)
	if heads != nil && heads.control.wired {
		view.ControlFacts = settleControlFacts(&view, heads.control, embeddedLeaderFacts)
	}
	// Decided on the newest source round rather than inside the replica loop:
	// a source is one thing, and after a leader change two replicas carry a
	// round each, of which only the newest says what the source is now. And
	// decided against what the deployment executes: a source accepting
	// nothing degrades the verdict only when nothing runs because of it. A
	// deployment running its last accepted configuration is detecting; what
	// it has is a cache that cannot update the run, which the standing says
	// and the badge does not.
	view.SourceStanding = sourceStandingOf(view.Source, executingObjects(&view))
	if view.SourceStanding != nil && view.SourceStanding.Kind == SourceBlocked {
		view.Degradations = append(view.Degradations, Degradation{Kind: DegradationSourceBlocked,
			Replica: view.SourceReplica, Stage: "catalog", Text: sourceBlockedText(view.Source)})
	}
	view.Degradations = append(view.Degradations, brokerTooOldDegradations(&view, publishStandard)...)
	Settle(&view)
	sortBuildGroups(view.Builds)
	sortOutputProtocolGroups(view.OutputProtocols)
	sortTracingGroups(view.Tracings)
	sortRetentionGroups(view.Retentions)
	return view
}

// settleControlFacts picks the view's control facts, in order: the current
// term's record; the facts the replicas' snapshots carry, already merged;
// the previous term's record, while a new Leader has not written; and only
// when none of them is there, the gap. So an ordinary takeover, which leaves
// the old Leader's snapshot or record readable, never makes the view UNKNOWN.
func settleControlFacts(view *View, read controlRead, embeddedLeaderFacts bool) *ControlFactsStanding {
	switch {
	case read.current != nil:
		mergeControlFacts(view, *read.current)
		return &ControlFactsStanding{Source: ControlFactsFromRecord, Replica: read.current.Replica,
			LeaderClass: read.current.CandidacyClass, Handback: read.current.Handback}
	case embeddedLeaderFacts:
		return &ControlFactsStanding{Source: ControlFactsFromEmbedded, Unavailable: read.unavailable()}
	case read.previous != nil:
		mergeControlFacts(view, *read.previous)
		return &ControlFactsStanding{Source: ControlFactsFromPreviousTerm, Replica: read.previous.Replica,
			Unavailable: read.unavailable(), LeaderClass: read.previous.CandidacyClass, Handback: read.previous.Handback}
	}
	if read.err != nil {
		view.Gaps = append(view.Gaps, Gap{Kind: GapControlFactsUnavailable, Detail: gapDetail(read.err)})
	}
	return &ControlFactsStanding{Source: ControlFactsFromNone, Unavailable: read.unavailable()}
}

// executingObjects is how many objects the deployment runs, for the source
// standing: the catalogue's count when it is known, or what the replicas
// own, whichever is more -- an object owned but not in the catalogue is
// still being run, and one in the catalogue nobody owns yet is still going
// to be.
func executingObjects(view *View) int {
	executing := view.Covered
	if view.Expected != nil && *view.Expected > executing {
		executing = *view.Expected
	}
	return executing
}

// sourceBlockedText is the one sentence a blocked source's degradation
// carries: how many the source listed, and what kept them out, largest
// group first. The dispositions and reasons are the control plane's own
// words, so the reader can find them in its log and in the withheld
// metrics without translation.
func sourceBlockedText(source *SourceFacts) string {
	text := fmt.Sprintf("source lists %d strategies, 0 accepted", source.Listed)
	for index, group := range source.Withheld {
		if index == 0 {
			text += ": "
		} else {
			text += ", "
		}
		text += fmt.Sprintf("%d %s/%s", group.Count, group.Disposition, group.Reason)
	}
	return text
}

// addToBuildGroup files a counted replica under the build it reported. A nil
// build is filed under the empty BuildFacts, so replicas on a build that did
// not publish one are counted together and apart from every version.
func addToBuildGroup(groups []BuildGroup, build *BuildFacts, replica string) []BuildGroup {
	facts := BuildFacts{}
	if build != nil {
		facts = *build
	}
	for index := range groups {
		if groups[index].Build == facts {
			groups[index].Replicas = append(groups[index].Replicas, replica)
			return groups
		}
	}
	return append(groups, BuildGroup{Build: facts, Replicas: []string{replica}})
}

// addToRetentionGroup files a replica under the retention facts it
// published, or under the group without facts when it published none.
func addToRetentionGroup(groups []RetentionGroup, retention *observability.RuntimeRetentionFacts, replica string) []RetentionGroup {
	for index := range groups {
		same := groups[index].Retention == nil && retention == nil
		if groups[index].Retention != nil && retention != nil {
			same = *groups[index].Retention == *retention
		}
		if same {
			groups[index].Replicas = append(groups[index].Replicas, replica)
			return groups
		}
	}
	var facts *observability.RuntimeRetentionFacts
	if retention != nil {
		copied := *retention
		facts = &copied
	}
	return append(groups, RetentionGroup{Retention: facts, Replicas: []string{replica}})
}

// sortRetentionGroups puts the facts most replicas run with first, then the
// longer catalog retention and object limit, and last the group whose first
// replica name sorts first, so two reads of an evenly split deployment list
// the same way whatever order the snapshots arrived in: two groups can
// derive the same lengths from different inputs.
func sortRetentionGroups(groups []RetentionGroup) {
	sort.SliceStable(groups, func(i, j int) bool {
		if len(groups[i].Replicas) != len(groups[j].Replicas) {
			return len(groups[i].Replicas) > len(groups[j].Replicas)
		}
		left, right := groups[i].Retention, groups[j].Retention
		if (left == nil) != (right == nil) {
			return left != nil
		}
		if left != nil && left.CatalogSeconds != right.CatalogSeconds {
			return left.CatalogSeconds > right.CatalogSeconds
		}
		if left != nil && left.ObjectLimitSeconds != right.ObjectLimitSeconds {
			return left.ObjectLimitSeconds > right.ObjectLimitSeconds
		}
		return slices.Min(groups[i].Replicas) < slices.Min(groups[j].Replicas)
	})
}

// addToOutputProtocolGroup files a replica under the choice it published, or
// under the empty one when it published none.
func addToOutputProtocolGroup(groups []OutputProtocolGroup, protocol *OutputProtocolFacts, replica string) []OutputProtocolGroup {
	facts := OutputProtocolFacts{}
	if protocol != nil {
		facts = *protocol
	}
	for index := range groups {
		if groups[index].Protocol == facts {
			groups[index].Replicas = append(groups[index].Replicas, replica)
			return groups
		}
	}
	return append(groups, OutputProtocolGroup{Protocol: facts, Replicas: []string{replica}})
}

// sortOutputProtocolGroups puts the choice most replicas run first, then
// orders by word so two reads of an evenly split deployment list the same way.
func sortOutputProtocolGroups(groups []OutputProtocolGroup) {
	sort.SliceStable(groups, func(i, j int) bool {
		if len(groups[i].Replicas) != len(groups[j].Replicas) {
			return len(groups[i].Replicas) > len(groups[j].Replicas)
		}
		if groups[i].Protocol.Configured != groups[j].Protocol.Configured {
			return groups[i].Protocol.Configured < groups[j].Protocol.Configured
		}
		return groups[i].Protocol.Explicit && !groups[j].Protocol.Explicit
	})
}

// sortBuildGroups puts the build most replicas run first, then orders by
// version so two reads of an evenly split deployment list the same way.
func sortBuildGroups(groups []BuildGroup) {
	sort.SliceStable(groups, func(i, j int) bool {
		if len(groups[i].Replicas) != len(groups[j].Replicas) {
			return len(groups[i].Replicas) > len(groups[j].Replicas)
		}
		if groups[i].Build.Version != groups[j].Build.Version {
			return groups[i].Build.Version > groups[j].Build.Version
		}
		return groups[i].Build.Commit < groups[j].Build.Commit
	})
}

// Settle sets the verdict, and the per-replica breakdown of what it is about,
// from the anomalies as currently attributed.
//
// It is a function rather than inline code because it runs twice: once when the
// view is built, and again once the caller has marked which objects are stalled
// -- and a stalled object is ours whatever its last reason code said. Two
// copies of this rule would be two verdicts that agree until they do not.
//
// Only the objects this deployment could have prevented decide the verdict. The
// rest stay in the list, counted and visible, because they are real work; they
// are just not this deployment's work, and a verdict that cannot come back
// while they exist tells nobody anything.
func Settle(view *View) {
	byReplica, total := map[string]AttributionTally{}, AttributionTally{}
	for _, anomaly := range view.Anomalies {
		tally := byReplica[anomaly.Replica]
		tally.add(anomaly.Attribution)
		byReplica[anomaly.Replica] = tally
		total.add(anomaly.Attribution)
	}
	settleFrom(view, byReplica, total)
}

// add counts one row under its attribution.
func (tally *AttributionTally) add(attribution Attribution) {
	switch attribution {
	case AttributionOurs:
		tally.Ours++
	case AttributionExternal:
		tally.External++
	case AttributionUnknown:
		tally.Unknown++
	default:
		tally.Other++
	}
}

// settleFrom is Settle from the anomaly rows' attributions counted by
// replica and in all: what a view whose rows stayed with the replicas reads
// from their parts.
func settleFrom(view *View, byReplica map[string]AttributionTally, total AttributionTally) {
	// The per-replica split is refreshed in the same pass that decides the
	// verdict, because they are two readings of one classification: computed
	// separately they can disagree, and the disagreement would be invisible --
	// a deployment reported DEGRADED with every replica showing zero of the
	// thing that made it so.
	for index := range view.PerReplica {
		replica := &view.PerReplica[index]
		tally := byReplica[replica.Replica]
		// Ours is named rather than left as the default, and an empty
		// attribution lands with AttributionUnknown as unattributed.
		//
		// An unset field is not a verdict. It used to fall through to Ours,
		// which is the difference between "nobody classified this" and "this
		// is the deployment's fault" -- and the second is what decides the
		// badge at the top of the page.
		replica.Ours, replica.External, replica.Unattributed = tally.Ours, tally.External, tally.Unknown+tally.Other
	}

	// Order matters: an incomplete view cannot be called healthy, and it cannot
	// be called degraded either, because the anomalies it does show are not the
	// whole story.
	switch {
	case len(view.Gaps) > 0:
		view.Health = HealthUnknown
	// A replica's standing degrades the verdict the way its objects do, and
	// before the object list is consulted: a copy of the open alert set that
	// has been on its own past its bound is a fault the object list cannot
	// show, because every alert it keeps open looks like one still due.
	case len(view.Degradations) > 0:
		view.Health = HealthDegraded
	case total.Ours > 0:
		view.Health = HealthDegraded
	// An object whose cause was never recorded is missing evidence about a real
	// anomaly. This package already refuses to call a view with missing evidence
	// either healthy or degraded, and that rule does not stop applying because
	// the evidence is missing per object rather than per replica.
	//
	// It clears itself: each of these has a cause again as soon as it completes
	// one more round, and one that never completes another is marked stalled,
	// which is ours. So a rollout reads UNKNOWN for a minute or two instead of
	// reading DEGRADED, and neither reads as well.
	case total.Unknown > 0:
		view.Health = HealthUnknown
	default:
		view.Health = HealthHealthy
	}
}

// compareCoverage works out which kind of disagreement the counts have.
//
// Nil when nothing can be compared -- no replica published a set, or the
// catalogue did not carry one. Nil is the honest answer there: the previous
// behaviour was to state both hypotheses and let the reader pick, which on a
// running deployment meant a gap that said the same ambiguous thing for over a
// day while nobody could act on it.
func compareCoverage(ownedSets [][]string, expectation Expectation, setsComplete bool) *Disagreement {
	held := make(map[string]int)
	for _, set := range ownedSets {
		// Counted per replica, not per row, so one replica listing an object
		// twice cannot look like two replicas holding it.
		seen := make(map[string]struct{}, len(set))
		for _, object := range set {
			if _, repeat := seen[object]; repeat {
				continue
			}
			seen[object] = struct{}{}
			held[object]++
		}
	}
	if len(held) == 0 {
		return nil
	}
	result := &Disagreement{Comparable: setsComplete && expectation.Known && len(expectation.IDs) > 0, setsWhole: setsComplete}
	for object, holders := range held {
		if holders > 1 {
			result.HeldBySeveral = append(result.HeldBySeveral, object)
		}
	}
	if len(expectation.IDs) > 0 {
		expected := make(map[string]struct{}, len(expectation.IDs))
		for _, object := range expectation.IDs {
			expected[object] = struct{}{}
		}
		for object := range held {
			if _, listed := expected[object]; !listed {
				result.HeldNotExpected = append(result.HeldNotExpected, object)
			}
		}
		for object := range expected {
			if _, owned := held[object]; !owned {
				result.ExpectedNotHeld = append(result.ExpectedNotHeld, object)
			}
		}
	}
	sort.Strings(result.HeldBySeveral)
	sort.Strings(result.HeldNotExpected)
	sort.Strings(result.ExpectedNotHeld)
	// Counted before the cut, so the numbers are the real ones however many
	// identities travel. Sorted first, so the sample is the same objects on
	// every read rather than whichever the map happened to yield.
	result.HeldBySeveralTotal = len(result.HeldBySeveral)
	result.HeldNotExpectedTotal = len(result.HeldNotExpected)
	result.ExpectedNotHeldTotal = len(result.ExpectedNotHeld)
	result.HeldBySeveral = firstN(result.HeldBySeveral, MaxCoverageSample)
	result.HeldNotExpected = firstN(result.HeldNotExpected, MaxCoverageSample)
	result.ExpectedNotHeld = firstN(result.ExpectedNotHeld, MaxCoverageSample)
	return result
}

// MaxCoverageSample bounds how many object identities a coverage disagreement
// carries. The page shows six; the rest is headroom for someone reading the
// JSON, not a second copy of the catalogue.
const MaxCoverageSample = 32

func firstN(values []string, limit int) []string {
	if len(values) <= limit {
		return values
	}
	return values[:limit]
}

// coverageDetail states what the disagreement is, falling back to naming the
// two possibilities only when the sets were not available to tell them apart.
func coverageDetail(coverage *Disagreement, covered, expected int, ownedByReplica []string) string {
	head := fmt.Sprintf("%d owned (%s) against %d expected, %d more",
		covered, strings.Join(ownedByReplica, ", "), expected, covered-expected)
	if coverage == nil || !coverage.Comparable {
		return head + "; Covered is a sum, so replicas holding the same object during a rendezvous " +
			"change look the same as objects left over, and this read could not compare the sets to say which"
	}
	// The totals, not the lengths of the lists beside them. Those lists are a
	// bounded sample now, so reading their length would report the size of the
	// sample as the size of the problem -- and it would do it only once the
	// problem grew past the bound, which is when the number matters most.
	return fmt.Sprintf("%s: %d held by more than one replica (Covered double counts these), "+
		"%d held but no longer in the catalogue (ownership to release), %d in the catalogue that nobody holds",
		head, coverage.HeldBySeveralTotal, coverage.HeldNotExpectedTotal, coverage.ExpectedNotHeldTotal)
}

// uptimeSeconds turns a published start time into an age, refusing the two
// values that are not one.
//
// A zero start time is a replica that did not publish one; a start time in the
// future is a clock disagreement. Both would render as a very small uptime,
// which is the reading that matters most here -- a small uptime is what tells
// the page every duration below it is capped. Getting that wrong invents a
// restart that did not happen.
func uptimeSeconds(startedAt time.Time, now time.Time) float64 {
	if startedAt.IsZero() || startedAt.After(now) {
		return 0
	}
	return now.Sub(startedAt).Seconds()
}

// sortAnomalies orders a column oldest-first. Both columns use it, because a
// reader comparing them is comparing two lists and an ordering that differs
// between them turns "which has been wrong longer" into a question about the
// page.
func sortAnomalies(anomalies []Anomaly) {
	sort.Slice(anomalies, func(left, right int) bool {
		if anomalies[left].Since.Equal(anomalies[right].Since) {
			return anomalies[left].QueryGroup < anomalies[right].QueryGroup
		}
		return anomalies[left].Since.Before(anomalies[right].Since)
	})
}

// SortAnomaliesNewestFirst is the other end of the same list.
//
// Oldest-first exists so an object that has been wrong for days cannot be
// pushed off the end by a burst of new ones. It has the symmetric failure: a
// burst of new ones lands past the end instead. Neither ordering is wrong and
// neither answers both questions, so the reader picks -- rather than the page
// picking and then asserting in its own wording that its choice is the batch
// worth reading.
//
// The tiebreak is reversed too. Reversing only the timestamp would leave
// same-instant objects in the same relative order in both directions, which
// reads as an ordering that did not fully apply.
func SortAnomaliesNewestFirst(anomalies []Anomaly) {
	sort.Slice(anomalies, func(left, right int) bool {
		if anomalies[left].Since.Equal(anomalies[right].Since) {
			return anomalies[left].QueryGroup > anomalies[right].QueryGroup
		}
		return anomalies[left].Since.After(anomalies[right].Since)
	})
}

// shortReplicaName keeps the part of a Pod name that differs between replicas.
// The full name repeats the deployment on every entry, which pushes the numbers
// this detail exists for off the end of whatever is reading it.
func shortReplicaName(replica string) string {
	if index := strings.LastIndex(replica, "-"); index >= 0 && index+1 < len(replica) {
		return replica[index+1:]
	}
	return replica
}

// PrunedSkip is a span of Slots one object never had evaluated, because its
// Progress cursor pointed into a part of the Schedule timeline that had been
// pruned and was moved to the earliest Slot the timeline still holds.
//
// It is the most complete form of "detection did not happen" this deployment
// produces. A degraded round was attempted and failed; a demoted object is
// being held back and will be retried; an overdue object is late. This is
// none of those: the Slots in the span were never evaluated, will not be
// revisited, and the object went straight back to running normally -- so every
// signal that describes the current round reports it as healthy, correctly.
//
// It had no way to reach this page at all. The event is not a round, so it
// carries no completion and no outcome, and the tracker dropped it before
// looking. The one thing on the deployment that cannot be recovered was the one
// thing with nothing on screen.
type PrunedSkip struct {
	// From is the cursor that was skipped from and To where it landed. How many
	// Slots lie between them is not knowable: the segments that would have
	// counted them are the segments that were pruned. The span in time is what
	// can be told, and it is told rather than a count being invented.
	From int64 `json:"from"`
	To   int64 `json:"to"`
	// At is when this replica applied the skip, so a reader can tell one that
	// happened during the last rollout from one happening now.
	At time.Time `json:"at"`
	// DiscardedSlot is the Slot that was in flight when the skip was applied and
	// was discarded with the span, or zero. It is the one Slot in the span that
	// can be named, and it was being worked on when it was dropped.
	DiscardedSlot int64 `json:"discarded_slot,omitempty"`
	// Replica is the replica that applied the skip, so the record can be folded
	// with the rest of that replica's lines.
	Replica string `json:"replica,omitempty"`
	// Strategies and IntervalSeconds, as on SkippedSpan.
	Strategies      []StrategyRef `json:"strategies,omitempty"`
	IntervalSeconds int64         `json:"interval_seconds,omitempty"`
	// Reason is the word the skip was recorded under: SCHEDULE_PRUNED,
	// SCHEDULE_REPAIRED for a span lost with a timeline that would not decode
	// and was rewritten, or SCHEDULE_REOPENED for one lost with a timeline
	// whose key was gone and was opened again. Empty from a publisher older
	// than the field, which recorded every skip as pruned (Code).
	Reason string `json:"reason,omitempty"`
	// RewrittenAt is when the Control Leader rewrote or reopened the
	// timeline a SCHEDULE_REPAIRED or SCHEDULE_REOPENED skip landed in; nil
	// for every other skip.
	RewrittenAt *time.Time `json:"rewritten_at,omitempty"`
}

// Code is the word the span is filed under: its Reason, SCHEDULE_PRUNED when
// it carries none.
func (skip PrunedSkip) Code() string {
	if skip.Reason == "" {
		return "SCHEDULE_PRUNED"
	}
	return skip.Reason
}

// SkippedSpan is a run of Slots one object skipped because they had fallen
// past the replay window: this deployment giving up on work it could not
// catch up. Unlike a pruned span the Slots are countable -- each skip is a
// completion of its own -- so the count is given.
// SkipKindExpiredReplay is a span of Slots that came after their recovery
// bound and were finalized without a query (SkippedSpan.Kind).
const SkipKindExpiredReplay = "expired_replay"

type SkippedSpan struct {
	FirstSlot int64 `json:"first_slot"`
	LastSlot  int64 `json:"last_slot"`
	Slots     int   `json:"slots"`
	// At is when the last skip in the run happened.
	At      time.Time `json:"at"`
	Replica string    `json:"replica,omitempty"`
	// Strategies is what the object evaluates, as the publisher knew it. A
	// retained record without them rendered as a row with an empty strategy
	// column, and a row nobody can trace to a strategy is a row nobody can
	// act on.
	Strategies []StrategyRef `json:"strategies,omitempty"`
	// Reason and ReasonCategory are the last failure observed on the skipped
	// Slot before it was given up, when there was one: a permit deadline
	// missed, a budget rejection. Empty when the skip followed no failure of
	// that Slot's (the Slot fell past the replay bound with nothing tried).
	Reason         string `json:"reason,omitempty"`
	ReasonCategory string `json:"reason_category,omitempty"`
	// Kind is how the span's Slots were given up: SkipKindExpiredReplay for
	// Slots that came after their recovery bound, empty for gap skips past
	// the replay's reach (and for a span from a publisher older than this
	// field). Its own field because Reason means something else on each: the
	// failure before the skip on a gap skip's span, which can itself read
	// SNAPSHOT_UNAVAILABLE.
	Kind string `json:"kind,omitempty"`
	// IntervalSeconds is the object's evaluation period, from the due index
	// as the publisher knew it; zero when the index had no entry. A loss in
	// progress on a ten-second object is the scheduler's replay bound, a
	// mechanism with a name; the row says the period so a reader does not
	// have to look the strategy up to know which conversation this is.
	IntervalSeconds int64 `json:"interval_seconds,omitempty"`
	// Evidence is what the query-free completions of this span found about
	// earlier attempts at the same Slots: how many Slots an earlier attempt
	// had fully executed (events sent, state written) before failing to write
	// the Progress, how many partly, how many nobody could say, and the last
	// Slot's reading whole. Absent on a span from a build before the fact
	// existed. A span every Slot of which was fully executed is not a gap in
	// detection at all -- it is bookkeeping that was interrupted -- and is
	// filed as such.
	Evidence *SkipEvidence `json:"evidence,omitempty"`
	// HeldBy is what the skipped Slot's previous round decided, as the
	// completion that gave the Slot up reported it: query_cooldown is a
	// Slot the cooldown held until it fell past the replay range, which is
	// the cooldown's consequence whether or not the object is still in the
	// pool when the record is read. Empty on a record from a build before
	// the field, or a skip nothing held. It is the record's own fact, so
	// the loss is decided from it rather than from where the object sits
	// now: an object whose cooldown ended thirty seconds ago carried a
	// cooldown's skip that read as detection lost to capacity.
	HeldBy string `json:"held_by,omitempty"`
	// HeldByFailure is, on a record a query cooldown held, the failure the
	// cooldown was for, in a row's bounded fields: what decides the line the
	// record is the consequence of (cooldownLine) once the object has left
	// the pool. Absent on every other record, and on one from a build
	// before the field.
	HeldByFailure *FailureRef `json:"held_by_failure,omitempty"`
	// FirstSeenAt is when this replica first saw a round of this object in
	// this process -- when it actually started working it, which after a
	// rollout is a lease expiry, a catalog load and a reconcile round later
	// than the process start. The restart's catch-up is judged from here as
	// well as from the process start; zero on a record from a build before
	// the field.
	FirstSeenAt time.Time `json:"first_seen_at,omitempty"`
	// RestartOffsetSeconds and TakeoverOffsetSeconds are how long after the
	// replica's process start, and after it first saw the object, this
	// record was made: filled when the record is read, so a reader can see
	// which anchor the restart grace was judged against and by how much.
	// Absent when the anchor is unknown.
	RestartOffsetSeconds  *float64 `json:"restart_offset_seconds,omitempty"`
	TakeoverOffsetSeconds *float64 `json:"takeover_offset_seconds,omitempty"`
	// RecentWindowSeconds is how long this record is read as still
	// happening (RecentWindow of its object's period), filled when it is
	// read.
	RecentWindowSeconds int64 `json:"recent_window_seconds,omitempty"`
	// RewrittenAt is when the Control Leader rewrote the timeline whose loss
	// this span is (a SCHEDULE_REPAIRED record); nil on every other span.
	RewrittenAt *time.Time `json:"rewritten_at,omitempty"`
	// FirstAt is when the span's first Slot was given up; zero on a record
	// from a build before the field.
	FirstAt time.Time `json:"first_at,omitempty"`
	// DependencyReason is the last of this deployment's own store failures
	// (StoreOutageCodes) the same object's rounds reported, failed or
	// retrying, from SkipDependencyWindow before FirstAt up to the span's
	// last skip, and DependencyAt when it was reported: the store outage the
	// span's Slots were given up in. The Slots given up in an outage are
	// usually not the ones that failed - the Slot at the head retries and
	// the ones behind it fall past the replay bound - which is why Reason,
	// the Slot's own last query failure, does not carry it; the two stand
	// side by side. Empty when no such failure was seen in that window, on
	// a record from a build before the field, and for a failure seen before
	// this replica's process started: the failure is kept in memory only.
	DependencyReason string     `json:"dependency_reason,omitempty"`
	DependencyAt     *time.Time `json:"dependency_at,omitempty"`
	// DependencyFrom is where the store failure was seen (DependencyFrom*),
	// and DependencyCalls the reasons the replica's own store calls failed
	// with around the span, by the closed set of package redisfailure.
	DependencyFrom  string         `json:"dependency_from,omitempty"`
	DependencyCalls map[string]int `json:"dependency_calls,omitempty"`
	// callsBefore are the reasons of the runs the span met before the one
	// that began at callsRunFrom; never published.
	callsBefore  map[string]int
	callsRunFrom time.Time
}

// ExecutionEvidence is one completion's reading of an earlier attempt, as
// the emitter reported it and as execution.ReadEvidence names it.
type ExecutionEvidence struct {
	Kind         string `json:"kind"`
	Reading      string `json:"reading"`
	PlansApplied int    `json:"plans_applied"`
	PlansTotal   int    `json:"plans_total"`
}

// ExecutionEvidenceReadings is every reading a completion's evidence can take,
// as the emitter names them; for the page's wording table.
var ExecutionEvidenceReadings = model.ExecutionEvidenceReadings

// BookkeepingFacts is the running count of interrupted bookkeeping: Slots an
// earlier attempt fully executed that a query-free completion then closed,
// the distinct objects it happened to, and when it last did.
type BookkeepingFacts struct {
	Slots   int       `json:"slots"`
	Objects int       `json:"objects"`
	LastAt  time.Time `json:"last_at"`
}

// SkipEvidence is a span's execution evidence, folded from one reading per
// GAP_SKIPPED Slot. Each Slot's reading is the emitter's --
// execution.ReadEvidence over the completion's evidence -- so the row, the
// gap fold and the counter say the same thing of the same Slot; only the
// count over the span is this package's.
type SkipEvidence struct {
	// SlotsApplied, SlotsPartial and SlotsUnreadable partition the span's
	// Slots that carried evidence: fully executed, partly executed, and read
	// failures. Slots with NONE_FOUND or no evidence are the remainder.
	SlotsApplied    int `json:"slots_applied"`
	SlotsPartial    int `json:"slots_partial"`
	SlotsUnreadable int `json:"slots_unreadable"`
	// Reading, PlansApplied and PlansTotal are the last Slot's, as the
	// emitter read them: STATE_APPLIED, MIXED, NONE_FOUND, UNREADABLE or
	// ABSENT, and the counts behind the first two.
	Reading      string `json:"reading"`
	PlansApplied int    `json:"plans_applied,omitempty"`
	PlansTotal   int    `json:"plans_total,omitempty"`
}

// FullyApplied reports whether every Slot of the span was found fully
// executed by an earlier attempt: the span is interrupted bookkeeping, not
// abandoned detection. One Slot short of that and some Plan really was not
// evaluated, and the span still owes it a gap.
func (skip SkippedSpan) FullyApplied() bool {
	return skip.Evidence != nil && skip.Slots > 0 && skip.Evidence.SlotsApplied == skip.Slots
}

// Spanning is how long the skipped span covers. It is a duration rather than a
// Slot count on purpose -- see PrunedSkip.From.
func (skip PrunedSkip) Spanning() time.Duration {
	if skip.To <= skip.From {
		return 0
	}
	return time.Duration(skip.To-skip.From) * time.Second
}

// samePlatformSettingFields is whether two replicas resolved every setting
// to the same value from the same layer.
func samePlatformSettingFields(a, b []PlatformSettingField) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Field != b[i].Field || a[i].Source != b[i].Source || !sameIntPtr(a[i].Entries, b[i].Entries) ||
			(a[i].Enabled == nil) != (b[i].Enabled == nil) || (a[i].Enabled != nil && *a[i].Enabled != *b[i].Enabled) {
			return false
		}
	}
	return true
}

func sameIntPtr(a, b *int) bool {
	return (a == nil) == (b == nil) && (a == nil || *a == *b)
}

// OwnerOf is the replica whose latest snapshot lists the object as owned,
// with that snapshot's time: best effort -- for up to one publication after
// the object moves it names the old owner.
func (view *View) OwnerOf(queryGroup string) (string, time.Time, bool) {
	if view == nil {
		return "", time.Time{}, false
	}
	replica, owned := view.ownerOf[queryGroup]
	if !owned {
		return "", time.Time{}, false
	}
	return replica, view.takenAt[replica], true
}

// SeriesPlanReading is one realtime Query Group's numbers on the replica that
// holds it (016 B9 section 11, 3b): Observed, the most (series, Plan) records
// its last periods filed and refused (realtimeperiod.SeriesPlansObserved);
// Bound, the most one Slot of it holds within its share
// (worker.SeriesPlanBound).
type SeriesPlanReading struct {
	Observed uint64 `json:"observed"`
	Bound    uint64 `json:"bound"`
}
