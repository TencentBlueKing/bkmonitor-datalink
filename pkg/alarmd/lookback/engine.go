// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2025 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package lookback

import (
	"context"
	"errors"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// RungSteps are the recheck moments after a first read, in the Query Group's
// data steps: rung k at (2^(k+1) - 0.5) steps. Lateness is the data path's
// delay, so the unit is the step the data is bucketed at, not how often the
// strategy is evaluated: a daily strategy over minute data is rechecked
// minutes after its read, not days. Half a step off the whole steps keeps a
// recheck off the next Slot's first read when a Slot runs every step, and
// the doubling reaches an hour of lateness at a minute step in six reads.
// Past 64 steps nothing is rechecked.
var RungSteps = []float64{1.5, 3.5, 7.5, 15.5, 31.5, 63.5}

// RungNames label the rungs by their moment in steps.
var RungNames = []string{"x1.5", "x3.5", "x7.5", "x15.5", "x31.5", "x63.5"}

func rungDelay(rung int, step time.Duration) time.Duration {
	return time.Duration(RungSteps[rung] * float64(step))
}

// rungWindow is how long past its moment a rung may still find a permit:
// half the gap to the next rung, 2^rung steps, so a rung that waits never
// runs into the next one.
func rungWindow(rung int, step time.Duration) time.Duration {
	return time.Duration(1<<rung) * step
}

const (
	// RecheckTimeout is the least a read of a Query Group's query again - a
	// recheck, a directed or an early read - is given; past it the read is
	// given what the query itself has taken (rereadTimeout). It is also how
	// long a read asked to yield may keep its permit, and how far ahead of
	// its candidate readiness an earlier read starts.
	RecheckTimeout = 5 * time.Second
	// restCap is the longest a Query Group rests between two samples,
	// whatever its step: how late a source's data is changes over hours -
	// a pipeline's load, a deployment upstream - so an hour is as rarely as
	// a Query Group whose data is complete at the first read is looked at.
	// It is also the span a process spreads its Query Groups' first samples
	// over. The rungs still reach 63.5 steps.
	restCap = time.Hour
	// cleanSamplesToShallow is how many samples of a Query Group in a row
	// must show nothing changing at its two deepest rungs before it
	// rechecks only as deep as the most any of them needed - at once, so a
	// group whose lateness has passed is back within as many samples,
	// however deep it went. At a true late rate of one sample in four there,
	// eight clean ones in a row happen one time in ten; a single late sample
	// restores the rung at once.
	cleanSamplesToShallow = 8
	// probeEvery: one sample in so many of a Query Group, and its second,
	// is read once more at the deepest rung after the rungs its group reads
	// - the deep recheck - so data later than those rungs is seen however
	// late it is up to the deepest one, and however short the window. A
	// punctual group rechecks a quarter more for it. Not its first: the
	// first samples of every group come due within the hour after a start,
	// and the second, a rest later, no longer come together.
	probeEvery = 4
	// maxRecent bounds the changed rechecks kept whole, maxLatest the Query
	// Groups listed by their latest completion.
	maxRecent = 32
	maxLatest = 32
)

// Sample outcomes, closed: what became of a first read taken as a sample.
// completed is a window whose completion was observed; unobserved one whose
// last rungs were not read (yielded, failed, partial) with no rung compared
// after them, and probe_changed one whose deep recheck found data arriving
// after the rungs its group read: complete somewhere between its last rung
// and the deepest, not measured. Neither of those two is a window that did
// not change: they enter no completion, and count as no clean sample.
const (
	OutcomeCaptured            = "captured"
	OutcomeFirstReadIncomplete = "first_read_incomplete"
	OutcomeOwnerLost           = "owner_lost"
	OutcomeCompleted           = "completed"
	OutcomeUnobserved          = "unobserved"
	OutcomeProbeChanged        = "probe_changed"
	OutcomeFault               = "fault"
)

// SampleOutcomes is every sample outcome.
var SampleOutcomes = []string{OutcomeCaptured, OutcomeFirstReadIncomplete, OutcomeOwnerLost, OutcomeCompleted,
	OutcomeUnobserved, OutcomeProbeChanged, OutcomeFault}

// Deep recheck outcomes, closed: clean found nothing after the rungs its
// group read, changed found data arriving there, unobserved was not read -
// and is tried again at the next sample.
const (
	ProbeClean      = "clean"
	ProbeChanged    = "changed"
	ProbeUnobserved = "unobserved"
)

// ProbeOutcomes is every deep recheck outcome.
var ProbeOutcomes = []string{ProbeClean, ProbeChanged, ProbeUnobserved}

// Empty first reads, closed: a completed sample whose first read was
// complete and held no point either had its data arrive at a later rung or
// stayed empty.
const (
	EmptyArrived     = "arrived"
	EmptyStayedEmpty = "stayed_empty"
)

// EmptyFirstReadOutcomes is every empty first read outcome.
var EmptyFirstReadOutcomes = []string{EmptyArrived, EmptyStayedEmpty}

// Recheck outcomes, closed: what one rung of one sample came to. Only
// "compared" is a window observed; every other outcome is a window not
// observed, never a window that did not change.
const (
	RecheckCompared  = "compared"
	RecheckYielded   = "yielded"
	RecheckFailed    = "recheck_failed"
	RecheckPartial   = "partial"
	RecheckOwnerLost = "owner_lost"
)

// RecheckOutcomes is every recheck outcome.
var RecheckOutcomes = []string{RecheckCompared, RecheckYielded, RecheckFailed, RecheckPartial, RecheckOwnerLost}

// Faults, closed. Normal running never meets one: each is a defect to fix,
// logged through Options.OnFault as well as counted.
const (
	// FaultBucketsExceeded is a read with more buckets than any window has.
	FaultBucketsExceeded = "buckets_exceeded"
	// FaultYieldOverdue is a recheck that still held its permit
	// RecheckTimeout after a waiting formal query asked it to yield. The
	// yield cancels the read, and the read's own deadline is RecheckTimeout
	// from its start, so only a read that honours neither holds on that
	// long: a formal query waits for no lookback read longer than one takes
	// to stop, and this counts the reads that did not stop.
	FaultYieldOverdue = "yield_overdue"
)

// Faults is every fault.
var Faults = []string{FaultBucketsExceeded, FaultYieldOverdue}

// RefusedOther counts a permit refusal whose reason Options.Refusals does
// not name.
const RefusedOther = "other"

// AgeBuckets label when a window's data was complete, as its age past the
// window's end: the delay profile.
var AgeBuckets = []string{"le_60s", "le_120s", "le_300s", "le_600s", "le_1800s", "le_3600s", "gt_3600s"}

func ageBucket(age time.Duration) string {
	for index, bound := range []time.Duration{time.Minute, 2 * time.Minute, 5 * time.Minute, 10 * time.Minute, 30 * time.Minute, time.Hour} {
		if age <= bound {
			return AgeBuckets[index]
		}
	}
	return AgeBuckets[len(AgeBuckets)-1]
}

// Recheck reads a frozen physical query again; see uq.Client.Recheck. The
// slice it reads is carried by ctx (execution.WithInputSlice), the slice the
// read it rechecks was of, the whole Query Group without one.
type Recheck func(ctx context.Context, spec execution.PhysicalQuerySpec, sink execution.ProviderSeriesSink) (execution.ProviderCompletion, error)

// Permit grants a lookback query permit now, or refuses with the reason. A
// granted permit's yield is closed when a formal query has to wait for one:
// the read holding it stops and releases it.
type Permit func() (release func(), yield <-chan struct{}, refused string)

// Options wire an Engine. Owned is how many Query Groups this process owns,
// the denominator of the coverage. Refusals is every reason Permit
// refuses with, counted from the start, any other as RefusedOther. OnFault,
// when set, is told of every fault. UnspreadFirstSamples takes each Query
// Group's first sample at its first read instead of spreading them over
// restCap, and ProbeFirstSamples probes that first sample instead of the
// second; only a test sets either, to pin a mechanism on a group's first
// sample.
//
// Memory is the process's memory line: asked for bytes before a read's
// series table grows, it answers whether they may be taken. A refusal stops
// that read's series sums and nothing else. Nothing is given back: what a
// table took is in the live heap from the next collection on, and a sample
// that ends leaves it there no longer. Nil admits everything.
//
// Supplement runs a supplement of one Slot on the late series a directed
// read kept for it (see directed.go); nil reads no Query Group directed.
type Options struct {
	Now     func() time.Time
	Recheck Recheck
	// LeastForLater is the least a reread of a query is given
	// (uq.Client.LeastForLater); nil gives each what its first reads took.
	LeastForLater func(execution.QueryPlanFacts) time.Duration
	Permit        Permit
	Refusals      []string
	Owns          func(execution.QueryGroupIdentity) bool
	Owned         func() int
	OnFault       func(reason string, queryGroup execution.QueryGroupIdentity)
	Memory        func(bytes uint64) bool
	Supplement    func(context.Context, SupplementJob) SupplementOutcome
	// Respec plans a Slot handed over by the previous owner again, for its
	// reread (handover.go); nil reads none of them. ShapeKnown says whether
	// this process has read the Query Group, so knows the slices a reread
	// of it is read in: a restored Slot waits for it before it is planned,
	// and so does every later Slot of its Query Group. Asked under the
	// engine's lock, it takes none of its own callers'. Nil knows every one.
	Respec               Respec
	ShapeKnown           func(execution.QueryGroupIdentity) bool
	UnspreadFirstSamples bool
	ProbeFirstSamples    bool
	// FreePermits is how many of the process's query permits are free now,
	// which early reads due at once start as many rounds early as they need
	// of; nil reads one.
	FreePermits func() int
	// CurrentReadHold is the group's base hold for candidate h/2 reads.
	// ReadHoldAt is a Slot's effective hold, including a decrease transition.
	// With neither callback, directed reads keep the original frozen hold.
	CurrentReadHold func(execution.QueryGroupIdentity) time.Duration
	// CurrentCandidate is the hold the group's next trial tries, and false
	// when there is none to try: the controller's, which narrows on the
	// trials' own evidence (readhold.Controller.EarlierCandidate). Nil tries
	// half the base hold (execution.LoweredReadHold).
	CurrentCandidate func(execution.QueryGroupIdentity) (time.Duration, bool)
	// EarlierRefused hears a Slot Prepare would have reserved a trial for -
	// the group's rest over, no sample or trial of it in flight - when
	// CurrentCandidate gave it none (readhold.Controller.EarlierRefused).
	// Nil hears nothing.
	EarlierRefused func(execution.QueryGroupIdentity)
	ReadHoldAt     func(execution.QueryGroupIdentity, execution.EvaluationTime) time.Duration
	// Callbacks run outside the engine lock. Only confirmed whole-window
	// arrival raises a hold; a decrease compares an earlier read with the
	// formal first read, never with a later rung.
	OnWholeWindowReadEarly func(ReadHoldEvidence)
	OnEarlierRead          func(EarlierReadEvidence)
	OnReadHoldIgnored      func(ReadHoldEvidence, string)
	// OnEarlierTrialEnd sees every trial end, completed or dropped, with its
	// Query Group: the per-group reading of a deployment whose lookback route
	// is not public.
	OnEarlierTrialEnd func(EarlierTrialEnd)
	// ProbationRounds overrides ProbationRounds when positive; only a test
	// sets it.
	ProbationRounds int
	// EdgeProbeSpan overrides EdgeProbeSpan when positive; only a test sets
	// it.
	EdgeProbeSpan time.Duration
	// LastLowering is the Slot a Query Group's hold was last lowered at,
	// while its last change was a lowering (readhold.Controller.LastLowering).
	// A group this process has not seen a round of resumes the probation of
	// a lowering that recent; nil resumes none.
	LastLowering func(execution.QueryGroupIdentity) (execution.EvaluationTime, bool)
	// LoweringVerified says a Query Group's last lowering was to a hold its
	// shadow probe read clean first (readhold.Controller.LoweringVerified):
	// the probation that follows it is counted apart when it catches a round
	// read early (probation_caught after=verified). Nil verifies none.
	LoweringVerified func(execution.QueryGroupIdentity) bool
	// FloorProbe is the hold a Query Group with no trial to run has its rounds
	// read at as well - the candidate its trials chose, read before the hold
	// moves, or below a search that has run out the midpoint above its floor
	// or the floor itself - the probe's kind (FloorProbeKinds), whether it is
	// near a floor a probe has failed at, which needs EdgeProbeSpan of clean
	// rounds to pass, and false when it has none to probe
	// (readhold.Controller.FloorProbe; floor_probe.go). Nil probes none.
	FloorProbe func(execution.QueryGroupIdentity) (floor time.Duration, kind string, edge, probing bool)
	// OnFloorProbe sees every probe end, outside the engine's lock: one that
	// passed lowers the hold to the hold it read at, one that failed makes it
	// the floor or relearns the floor (readhold.Controller.FloorProbeResult).
	OnFloorProbe func(FloorProbeEnd)
	// FloorProbeResume is how far a probe of the group at floor, of kind, had
	// read in the process that ran it before - a rollout, a takeover - for a
	// probe starting here to go on from (readhold.Controller.
	// FloorProbeResume). Nil resumes none.
	FloorProbeResume func(queryGroup execution.QueryGroupIdentity, kind string, floor time.Duration) (clean int, started execution.EvaluationTime, ok bool)
	// OnFloorProbeProgress sees a running probe's clean rounds every
	// FloorProbeProgressEvery of them, outside the engine's lock, to keep them
	// for the next process (readhold.Controller.FloorProbeProgress).
	OnFloorProbeProgress func(FloorProbeProgress)
	// OnFloorProbeStart sees every probe start, outside the engine's lock.
	OnFloorProbeStart func(FloorProbeStart)
	// OnWindowReadEarly sees every round found read early, a sample's or a
	// probation reread's, with what it decided when its group kept that
	// (read_early_line.go), outside the engine's lock: one line each, not
	// sampled.
	OnWindowReadEarly func(WindowReadEarly)
}

// Query is what the access layer knows about a physical query before it is
// sent: enough to decide whether it is taken as its Query Group's sample.
type Query struct {
	Contract  execution.FrozenExecutionContractRef
	Spec      execution.PhysicalQuerySpec
	Operation execution.Operation
	AttemptNo uint32
	// ReplayShortOfTime marks a replay sent before its deadline for a read
	// that would not fit (execution.QueryExecutionRequest.ReplayShortOfTime):
	// its first read is timed for its Query Group's reading and nothing more
	// (Begin). NormalDeadline is then the query deadline the normal round in
	// its place is cut at - the live one, which it was diverted against: a
	// read longer than that round's whole budget, from ReadyAt to
	// NormalDeadline, is no reading that round could have taken, and is not
	// timed (timedRead).
	ReplayShortOfTime bool
	NormalDeadline    time.Time
	// ReadyAt is when the query was ready to read, its Slot's evaluation
	// time plus its readiness offset; FollowingSlot is the Slot its frozen
	// schedule has next, zero when unknown. Together they say when the
	// Query Group's next Slot reads: FollowingSlot plus the same offset.
	ReadyAt       time.Time
	FollowingSlot execution.EvaluationTime
	// Secondary marks a physical query that is not its Slot's first read. A
	// Slot's first read is the read of its primary window (the h design,
	// section 14), and the access layer marks every other query of the Slot,
	// its dependencies on earlier windows among them. A secondary query is
	// counted among its source's first reads and their bytes, takes no
	// sample and no trial read, and does not move its Query Group's state.
	// A directed Slot still records it: a supplement replays one kept read
	// per physical query, and a Slot whose other queries were not kept
	// cannot be supplemented (it is set aside as multi_query).
	Secondary bool
	// BackendFailing marks a query whose Query Group's queries are failing
	// (execution.BackendFailing): Prepare reserves it no trial, a trial being
	// one more read of the same backend, and counts it backend_failing.
	BackendFailing bool
	// Slice is the part of the Query Group the query reads, the zero slice
	// for all of it: every later read of what it captured reads the same
	// slice (execution.WithInputSlice).
	Slice execution.InputSlice
}

// Engine is the lookback of one process.
type Engine struct {
	options Options
	// firstReadBytes is every formal first read's delivered bytes by
	// source, counted on the query's own goroutine: the map is built once
	// and only its counters change.
	firstReadBytes map[string]*atomic.Uint64
	// probationGroups is the Query Groups in probation, kept beside each
	// group's probation (setProbationLocked) and read without the lock: every
	// series of every Slot reports its decision (NoteSlotDecision), and only
	// a group in probation keeps it.
	probationGroups sync.Map

	mu sync.Mutex
	// stepping holds one pass over the samples (Step) at a time. A pass
	// reads which samples are due under mu and launches them after taking
	// permits outside it; two passes at once would both launch the same due
	// sample, and the read that finished first moves it past its last rung
	// before the other reads it.
	stepping sync.Mutex
	groups   map[execution.QueryGroupIdentity]*group
	counts   counters
	recent   []Recent
	nextID   uint64
	// earlyPending is the directed Slots waiting for their early read,
	// holdMax the longest supplement hold this process has seen, and woken
	// the loop's wake-up when a read ends (early.go).
	earlyPending    []*directedSlot
	earlyWork       earlyHeap
	holdMax         time.Duration
	woken           chan struct{}
	holdEvidence    []ReadHoldEvidence
	ignoredEvidence []ignoredReadHold
	trialEnds       []EarlierTrialEnd
	probeEnds       []FloorProbeEnd
	readEarlyLines  []WindowReadEarly
	probeStarts     []FloorProbeStart
	probeProgress   []FloorProbeProgress
	// plans is the control plane's plan set for this Worker (plan.go).
	plans map[execution.QueryGroupIdentity]Plan
}

// group is one Query Group: how it is rechecked, which it learns from its
// own samples, its sample in flight, if any, when the next may start, and
// its last measurement. A source's label only sums its groups' readings; a
// late group of a source does not make a punctual one of it read deeper.
type group struct {
	source string
	step   time.Duration
	// delayUnit is what the query's delay was rounded up to, and what a
	// suggested delay is rounded to: the data step, or for a query read
	// unaligned - a Plan detected more often than it aggregates - its
	// schedule's step when that is shorter (controlplane queryDelayUnit).
	delayUnit time.Duration
	// depth is how many rungs its sample reads, rest how long it rests
	// between two samples, in its steps, clean its samples in a row that
	// needed less than depth and cleanNeed the most any of them needed.
	// settle is set when a deep recheck found
	// data later than depth: the group reads every rung, and its next
	// completed sample sets depth from where its data stopped, shallower
	// at once if that is shallower.
	depth     int
	rest      float64
	clean     int
	cleanNeed int
	settle    bool
	// sinceProbe is its samples finished since its last deep recheck;
	// probe the sample, if any, whose rungs were read and which waits for
	// its deep recheck. It does not hold the next sample back.
	sinceProbe int
	probe      *sample
	// readEarly is its run of samples whose window was read early, and
	// seriesLate the rung its late series were last seen at, if any.
	readEarly  *readEarlyState
	seriesLate *seriesLateState
	// latePastRound and residualMiss are what its supplemented windows
	// could not recover (noteLateSeriesLocked).
	latePastRound *latePastRoundState
	residualMiss  *residualMissState
	// directed is its Slots read again for their late series while it is
	// series_late, by evaluation time, and supplement what they came to.
	directed   map[execution.EvaluationTime]*directedSlot
	supplement *supplementTally
	// took and holds are its last first reads and supplement holds, which
	// its early reads' lead is the longest of; kept while it is read
	// directed and after, so a group read directed again starts with them.
	took  durations
	holds durations
	// firstReads is its last whole first reads, directed or not, a Slot's
	// one: a Slot read in slices is read from its first slice's start to its
	// last slice's end (sliceRound), how long its round's query takes
	// (QueryDuration). requests is its last whole first-read requests, a
	// slice's each, which one request of its query again is bounded by
	// (rereadBound); read whole, the two are the same readings.
	firstReads durations
	requests   durations
	sliceRound sliceRound
	// firstReadCounted is the latest Slot a sliced first read of it was
	// counted at: the Slot's slices are one first read (Stats.FirstReads).
	firstReadCounted execution.EvaluationTime
	capturing        bool
	// sampled says a sample of it has completed in this process, which then
	// decides it rather than any plan; planKept that a plan was set aside
	// for that, counted once.
	sampled  bool
	planKept bool
	// captured says a sample of it has been taken in this process, whatever
	// it came to: one taken and never completed is a group sampled and not
	// measured (UncoveredUnmeasured).
	captured bool
	prepared *earlierSample
	// floorProbe is its shadow probe of its floor while one runs
	// (floor_probe.go): apart from prepared, which its trials ride on.
	floorProbe *floorProbeState
	sample     *sample
	nextAt     time.Time
	// decided is the latest Slot Prepare reserved a trial for or counted
	// skipped (skipLocked), so a Slot prepared again on a readiness retry -
	// even after a later Slot's first attempt - is counted, and
	// EarlierRefused told of it, once.
	decided execution.EvaluationTime
	// period is the observed time between two of its Slots, lastSlot the
	// latest one seen; a Query Group is sampled at its first reads, so how
	// fresh its measurement can be depends on how often it reads.
	period   time.Duration
	lastSlot execution.EvaluationTime
	// interval is the time between two of its Slots as its frozen schedule
	// has it (Query.FollowingSlot), which its readings age by
	// (readingAgeLocked).
	interval   time.Duration
	measured   bool
	measuredAt time.Time
	// arrival is what Arrival says.
	arrival    Arrival
	completion time.Duration
	// incompleteFirstReads is how many of its first reads were not whole,
	// and completeFirstRead whether one ever was: a group whose every first
	// read so far was incomplete has never been measurable, which is its own
	// finding and not a gap in the coverage (Coverage.NeverCompleteFirstRead).
	incompleteFirstReads uint64
	completeFirstRead    bool
	reading              groupCounts
	// lastHold is the hold its latest round was frozen with, once holdSeen;
	// probation is set while its rounds are read again after the hold was
	// lowered, and probations is those rereads in flight (probation.go): one
	// a slice of a round, each until its rung is read or passed, so no more
	// than the rounds a rung window and the rung after it span times their
	// slices. probationRounds is the outcome so far of each round some of
	// whose slices are still in flight, and probationCounted the latest round
	// counted: a round counts once, when its last slice's reread ends.
	lastHold         int64
	holdSeen         bool
	probation        *probationState
	probations       []*sample
	probationRounds  map[execution.EvaluationTime]string
	probationCounted execution.EvaluationTime
	// decisions is what its rounds decided, kept by Slot while it is in
	// probation until each round's reread ends, maxKeptDecisions at most
	// (NoteSlotDecision): what a round found read early is written with.
	decisions map[execution.EvaluationTime]*SlotDecision
}

type sample struct {
	// slice is the part of the Query Group the sampled read was of.
	slice      execution.InputSlice
	contract   execution.FrozenExecutionContractRef
	id         uint64
	source     string
	queryGroup execution.QueryGroupIdentity
	evaluation execution.EvaluationTime
	spec       execution.PhysicalQuerySpec
	step       time.Duration
	windowEnd  time.Time
	readAt     time.Time
	readyAt    time.Time
	// lookback is how far before its first compared bucket a recheck reads,
	// so that bucket is computed from the data the first read had.
	lookback time.Duration
	// last is the latest read of the kept tail, from keptFrom on: each rung
	// is compared with the read before it.
	last     readSummary
	keptFrom int64
	// rung is the next rung, planned how many are read: the group's depth at
	// capture, one more each time the last planned rung still changed.
	rung    int
	planned int
	// lastChange is the last rung that changed, -1 for none, and
	// lastChangeAge how long after the window's end it read. unread is
	// true while the latest rung was not read - no rung compared since; a
	// rung compared is compared with the last read kept, so it covers the
	// ones not read before it.
	lastChange    int
	lastChangeAge time.Duration
	lastBuckets   []int64
	// changes is its rungs' buckets that changed, by class (Changes), summed
	// over the rungs that did: how its data came, on a round read early.
	changes map[string]int
	unread  bool
	running bool
	dropped bool
	// yieldAt is when a waiting formal query asked the read in flight to
	// yield, zero while none has; overdue is set once the read held its
	// permit past RecheckTimeout after that and was counted as a fault.
	// returned is set the moment the read came back, before it gives its
	// permit back: a yield after that did not stop it.
	yieldAt  time.Time
	overdue  bool
	returned bool
	// probe is set on a sample to be read once more at the deepest rung
	// after its planned ones; probing once its planned rungs are read and
	// its completion taken, and probeChanged when that read changed.
	// settles is set on a sample taken while its group settles.
	probe        bool
	probing      bool
	probeChanged bool
	settles      bool
	// confirmed is a sample one of whose rechecks, after the last that found
	// data arriving, found no more.
	confirmed    bool
	completion   time.Duration
	holdReported bool
	// emptyFirstRead is a first read complete with no point in it.
	emptyFirstRead bool
	// first is the first read's series over the kept tail, which every rung
	// is classified against - nil when the memory line refused it, and once
	// the sample waits for its deep recheck, which classifies nothing;
	// delaySeconds the query's effective time_delay.
	first        map[uint64]seriesSummary
	delaySeconds int64
	// existingChanged is whether the latest rung whose series were compared
	// read a series of the first read with other points or values, or
	// without it; early is the rung that change was first seen at.
	// seriesAdded is whether that rung read a series the first read did not
	// have, first seen at rung seriesAddedRung. seriesUnknown is set once a
	// rung changed and its series could not be compared, one side's table
	// having been refused.
	// existingSteady is how many series of the first read that rung read as
	// they were and with a value, existingArrived how many it read changed
	// and with a value: both more than none is a partial revision, not the
	// window read early.
	existingChanged bool
	existingSteady  int
	existingArrived int
	early           *ReadEarlySample
	seriesAdded     bool
	seriesAddedRung int
	seriesUnknown   bool
	// probation marks a reread of a round of a Query Group in probation,
	// kept apart from its samples; readFailed that a rung of it was read and
	// did not come back whole.
	probation  bool
	readFailed bool
	// roundCounted marks a probation reread of a slice whose round was
	// counted before the slice's formal read completed: its own outcome
	// counts no round again.
	roundCounted bool
}

// Recent is one recheck that found a change, kept whole for a reader.
type Recent struct {
	Source         string                       `json:"source"`
	QueryGroup     execution.QueryGroupIdentity `json:"query_group"`
	EvaluationTime execution.EvaluationTime     `json:"evaluation_time"`
	Rung           string                       `json:"rung"`
	ReadAgeSeconds int64                        `json:"read_age_seconds"`
	Changes        map[string]int               `json:"changes"`
	At             time.Time                    `json:"at"`
}

// New builds an Engine.
func New(options Options) (*Engine, error) {
	if options.Recheck == nil || options.Permit == nil || options.Owns == nil || options.Owned == nil {
		return nil, errors.New("alarmd lookback: recheck, permit, ownership and the owned count are required")
	}
	if options.Now == nil {
		options.Now = time.Now
	}
	engine := &Engine{options: options, groups: map[execution.QueryGroupIdentity]*group{},
		firstReadBytes: map[string]*atomic.Uint64{}, woken: make(chan struct{}, 1)}
	for _, source := range Sources {
		engine.firstReadBytes[source] = &atomic.Uint64{}
	}
	engine.counts = newCounters(Sources, options.Refusals)
	return engine, nil
}

// Begin sees every formal first read before it is sent. It counts it, and
// takes it as its Query Group's sample when the group has none in flight
// and has rested since its last; the Read it returns counts the bytes the
// read delivers either way, and keeps a summary only of a sample. The first
// read of a replay short of time is only timed (timedRead); no other replay,
// retry or probe is seen.
func (engine *Engine) Begin(query Query) *Read {
	if engine != nil && query.Operation == execution.OperationReplay && query.ReplayShortOfTime && query.AttemptNo == 1 &&
		!query.Secondary {
		return engine.timedRead(query)
	}
	if engine == nil || query.Operation != execution.OperationNormal || query.AttemptNo != 1 {
		return nil
	}
	facts := query.Spec.PlanFacts
	source := sourceOf(facts)
	read := &Read{engine: engine, source: source, bytes: engine.firstReadBytes[source]}
	step := time.Duration(facts.StepMillis) * time.Millisecond
	slot := query.Contract.Slot
	now := engine.options.Now()
	lowering := engine.lastLowering(query)
	verified := engine.loweringVerified(query)
	engine.mu.Lock()
	defer engine.mu.Unlock()
	if step <= 0 {
		engine.counts.firstReads[source]++
		return read
	}
	if query.Secondary {
		engine.counts.firstReads[source]++
		if state := engine.groups[slot.QueryGroup]; state != nil && state.seriesLate != nil && engine.options.Supplement != nil {
			read.directed = engine.captureDirectedLocked(state, query, source, step, now)
		}
		return read
	}
	state := engine.groupLocked(query, now)
	if query.Slice.IsZero() || state.firstReadCounted != slot.EvaluationTime {
		engine.counts.firstReads[source]++
	}
	if !query.Slice.IsZero() {
		state.firstReadCounted = slot.EvaluationTime
	}
	read.queryGroup, read.sentAt, read.evaluation, read.slice = slot.QueryGroup, now, slot.EvaluationTime, query.Slice
	if slot.EvaluationTime > state.lastSlot {
		if state.lastSlot > 0 {
			state.period = time.Duration(slot.EvaluationTime-state.lastSlot) * time.Second
		}
		state.lastSlot = slot.EvaluationTime
	}
	state.source, state.step = source, step
	if query.FollowingSlot > slot.EvaluationTime {
		state.interval = time.Duration(query.FollowingSlot-slot.EvaluationTime) * time.Second
	}
	state.delayUnit = delayUnitOf(facts, step, slot.EvaluationTime, query.FollowingSlot)
	if state.seriesLate != nil && engine.options.Supplement != nil {
		read.directed = engine.captureDirectedLocked(state, query, source, step, now)
	}
	engine.noteRoundHoldLocked(state, query, lowering, verified)
	read.probation = state.probation != nil
	engine.attachProbeLocked(state, read, query)
	if read.probation || read.floorProbe != nil {
		engine.trackLocked(read, query, step, now, state.depth)
	}
	// A trial is of this Slot or a later one. One left by an earlier Slot
	// whose formal read never came to take it - the Slot's first attempt
	// failed before its query and the retry is no first read, the Slot was
	// let go, its slice's digest moved, or it was read as a secondary - ends
	// at the next Slot's first read, resting or not: the next Slot's Prepare
	// returns early on no hold, no candidate or a floor probe, and nothing
	// else would end it, where it stands in the way of every later sample. A
	// trial reserved ahead for a later Slot stands, and so does one a formal
	// read has taken, which that read's Complete or Discard ends.
	if trial := state.prepared; trial != nil && !trial.formal && trial.query.Contract.Slot.EvaluationTime < slot.EvaluationTime {
		engine.retireTrialLocked(trial, EarlierOvertaken, OvertakenNextSlot)
		state.prepared = nil
	}
	if state.capturing || state.sample != nil || now.Before(state.nextAt) {
		return read
	}
	if state.prepared != nil {
		// The trial is a read of one slice, the slice the Slot's first
		// attempt prepared it of: another slice's formal read has none of
		// its series to be compared with.
		if state.prepared.query.Contract.Slot != slot || state.prepared.query.Spec.Digest != query.Spec.Digest ||
			state.prepared.query.Slice.Digest() != query.Slice.Digest() {
			return read
		}
		read.earlier = state.prepared
		read.earlier.formal = true
		if !read.earlier.done {
			read.earlier.overtake(OvertakenFormalFirst)
			if read.earlier.cancel != nil {
				read.earlier.cancel()
			}
		}
	}
	state.capturing, state.captured, read.sampled = true, true, true
	if read.summary == nil {
		engine.trackLocked(read, query, step, now, state.depth)
	}
	return read
}

// trackLocked has a first read keep its series sums over the window's tail,
// for its group's sample, its probation reread, or both.
func (engine *Engine) trackLocked(read *Read, query Query, step time.Duration, now time.Time, depth int) {
	read.query, read.step, read.readAt, read.depth = query, step, now, depth
	read.keptFrom = tailFrom(query.Spec.LogicalWindow, step, tailSteps)
	read.summary = newSummarizer(query.Spec.PlanFacts.Normalization.CanonicalValueField).trackSeries(read.keptFrom, engine.options.Memory)
}

// Read is one formal first read. The access layer calls Series for every
// series the provider delivered, before any target filtering - the layer a
// recheck reads at - and Complete once.
type Read struct {
	engine *Engine
	source string
	bytes  *atomic.Uint64
	// queryGroup and sentAt are set on a Slot's first read, which is timed
	// for its Query Group's rereads; evaluation and slice say which Slot,
	// and which slice of it when it is read in slices.
	queryGroup execution.QueryGroupIdentity
	sentAt     time.Time
	evaluation execution.EvaluationTime
	slice      execution.InputSlice
	// The rest is set only on a Query Group's sample.
	query    Query
	step     time.Duration
	readAt   time.Time
	depth    int
	keptFrom int64
	summary  *summarizer
	// directed is this read kept as its Slot's first read for a directed
	// read, on a directed Query Group; nil otherwise.
	directed *directedQuery
	earlier  *earlierSample
	// floorProbe is the probe round reserved for its Slot, compared with it
	// once it completes (completeFloorProbe).
	floorProbe *earlierSample
	// sampled is a read taken as its group's sample, probation one kept as
	// a probation reread; either keeps summary.
	sampled   bool
	probation bool
	// timedOnly is a replay short of time's first read (timedRead): timed
	// for its group's reading, no request reading, count, byte, sample,
	// probe or trial; and only when it took no longer than budget, the whole
	// budget of the normal round in its place.
	timedOnly bool
	budget    time.Duration
}

// timedRead is the Read of a replay short of time's first read (014 next9a,
// the boundary of B' and E): the normal round in its place, sent to replay
// before its deadline because a read would not fit, it is timed from here -
// after its permit - into its Query Group's first-read reading when it reads
// whole, so a group diverted round after round by its reading keeps one. It
// is counted among no first reads and their bytes, takes no sample, probe or
// trial, and moves nothing else of its group: those are a normal round's.
// A read cut short times nothing, as a normal one's; the reading ages as a
// normal one's.
//
// It is timed only up to the whole budget of the normal round in its place,
// from the Slot's readiness to the query deadline that round's read is cut
// at - the live one, less the live reserve, which is also what the round was
// diverted against: no reading of a normal round is longer, and every
// reading the group has is one a normal round could finish. A replay that
// reads whole in longer - a query slower than any normal round of its group
// can wait for, which a replay's longer budget still answers - times nothing.
// Timed, it would divert every normal round after it to a replay that reads
// as long and is timed again, the group never running a normal round, and
// the degraded pool, which only a normal round decides, never deciding: such
// a query is the pool's to judge. A Slot read in slices is judged by its
// round, from its first slice's send: a slice that takes the round past the
// budget takes back the reading the Slot's earlier slices left, and its
// later slices leave none (sliceRound.timedWithin).
//
// The reading ages by the Slot's frozen schedule, as a normal first read's
// does: the interval to its next Slot.
func (engine *Engine) timedRead(query Query) *Read {
	step := time.Duration(query.Spec.PlanFacts.StepMillis) * time.Millisecond
	budget := query.NormalDeadline.Sub(query.ReadyAt)
	if step <= 0 || query.ReadyAt.UnixMilli() <= 0 || budget <= 0 {
		return nil
	}
	now := engine.options.Now()
	engine.mu.Lock()
	defer engine.mu.Unlock()
	state := engine.groupLocked(query, now)
	slot := query.Contract.Slot
	if query.FollowingSlot > slot.EvaluationTime {
		state.interval = time.Duration(query.FollowingSlot-slot.EvaluationTime) * time.Second
	}
	return &Read{engine: engine, queryGroup: slot.QueryGroup, sentAt: now, evaluation: slot.EvaluationTime, slice: query.Slice,
		timedOnly: true, budget: budget}
}

// Series counts one delivered series' bytes, and on a sample adds it to the
// summary.
func (read *Read) Series(dataset *execution.Dataset, bytes uint64) {
	if read == nil {
		return
	}
	if read.bytes != nil {
		read.bytes.Add(bytes)
	}
	if read.summary != nil {
		read.summary.add(dataset)
	}
	if read.directed != nil && dataset != nil && dataset.Len() > 0 {
		record, _ := dataset.Record(0)
		read.directed.first.add(hashString(record.DimensionIdentityDigest()))
	}
}

// Discard takes back what Begin captured of a read that is no read: a slice
// let go past its limit and split (execution.ErrSliceOverflow), whose
// children are read in its place. It is not completed, not counted as a
// first read left incomplete and not reread; a sample it was taken as is let
// go, so a later slice of the Slot can be the sample. The access layer calls
// Discard or Complete, not both.
func (read *Read) Discard() {
	if read == nil {
		return
	}
	engine := read.engine
	engine.mu.Lock()
	defer engine.mu.Unlock()
	if read.directed != nil {
		engine.removeDirectedLocked(read.directed)
	}
	if read.sampled {
		if state := engine.groups[read.query.Contract.Slot.QueryGroup]; state != nil {
			state.capturing = false
		}
	}
	// A trial paired with this slice's formal read is a read of this slice:
	// with the slice gone it has nothing to be compared with, and no later
	// slice of the Slot may take it. The formal read that overtook a trial
	// still running is no read either, so the slice is what ends it.
	if read.earlier != nil {
		engine.discardTrialLocked(read.earlier)
		if state := engine.groups[read.queryGroup]; state != nil && state.prepared == read.earlier {
			state.prepared = nil
		}
	}
	// So does a probe round it took, counted overtaken.
	if round := read.floorProbe; round != nil && round.probe.reserved[round.query.Contract.Slot.EvaluationTime] == round {
		round.overtakenBy = OvertakenSliceDiscarded
		engine.dropProbeRoundLocked(round.probe, round, OvertakenSliceDiscarded)
	}
}

// DiscardSlice takes back everything captured of a slice's read of a Query
// Group's Slot, after the read completed: a slice read ahead of the one its
// Slot was on and let go (the worker's read ahead), read again later. Its
// directed capture goes, and so does a sample taken of it.
func (engine *Engine) DiscardSlice(queryGroup execution.QueryGroupIdentity, evaluation execution.EvaluationTime, slice execution.InputSlice) {
	if engine == nil || slice.IsZero() {
		return
	}
	digest := slice.Digest()
	engine.mu.Lock()
	defer engine.mu.Unlock()
	state := engine.groups[queryGroup]
	if state == nil {
		return
	}
	if slot := state.directed[evaluation]; slot != nil {
		for _, captured := range append([]*directedQuery(nil), slot.queries...) {
			if !captured.slice.IsZero() && captured.slice.Digest() == digest {
				engine.removeDirectedLocked(captured)
			}
		}
	}
	if sample := state.sample; sample != nil && sample.evaluation == evaluation && !sample.slice.IsZero() &&
		sample.slice.Digest() == digest {
		state.sample = nil
	}
	// A trial of the slice ends with it, as in Read.Discard.
	if trial := state.prepared; trial != nil && trial.query.Contract.Slot.EvaluationTime == evaluation &&
		!trial.query.Slice.IsZero() && trial.query.Slice.Digest() == digest {
		engine.discardTrialLocked(trial)
		state.prepared = nil
	}
	if probe := state.floorProbe; probe != nil {
		if round := probe.reserved[evaluation]; round != nil && !round.ahead && !round.query.Slice.IsZero() &&
			round.query.Slice.Digest() == digest {
			round.overtakenBy = OvertakenSliceDiscarded
			engine.dropProbeRoundLocked(probe, round, OvertakenSliceDiscarded)
		}
	}
}

// Complete hands a sample's summary to the engine, never waiting, kept to
// the window's tail. A first read that is not complete is dropped: there is
// nothing a later read could be compared against.
func (read *Read) Complete(completion execution.ProviderCompletion, err error) {
	if read == nil {
		return
	}
	defer read.completeEarlier(completion, err)
	defer read.completeFloorProbe(completion, err)
	if !read.sentAt.IsZero() && err == nil && completion.Completeness == execution.CompletenessFull {
		now := read.engine.options.Now()
		read.engine.mu.Lock()
		if state := read.engine.groups[read.queryGroup]; state != nil &&
			(!read.timedOnly || state.sliceRound.timedWithin(&state.firstReads, read.evaluation, read.slice, read.sentAt, now, read.budget)) {
			if !read.timedOnly {
				state.requests.add(now, now.Sub(read.sentAt))
			}
			if read.slice.IsZero() {
				state.firstReads.add(now, now.Sub(read.sentAt))
			} else {
				state.sliceRound.complete(&state.firstReads, read.evaluation, read.sentAt, now)
			}
		}
		read.engine.mu.Unlock()
	}
	if read.directed != nil {
		now := read.engine.options.Now()
		read.engine.mu.Lock()
		read.engine.completeDirectedLocked(read.directed, completion, err, now)
		read.engine.mu.Unlock()
	}
	if read.summary == nil {
		return
	}
	engine := read.engine
	queryGroup := read.query.Contract.Slot.QueryGroup
	owned := engine.options.Owns(queryGroup)
	lookback, lookbackKnown := queryLookback(read.query.Spec.PlanFacts)
	engine.mu.Lock()
	defer engine.mu.Unlock()
	state := engine.groups[queryGroup]
	whole := err == nil && completion.Completeness == execution.CompletenessFull
	if read.probation && state != nil && whole && !read.summary.faulted && owned {
		// A first read not whole has nothing to compare a reread with, and is
		// no round read clean; the next round is.
		engine.captureProbationLocked(state, read, readLookback(read, lookback, lookbackKnown))
	}
	if !read.sampled {
		return
	}
	if state == nil || !state.capturing {
		engine.counts.samples[key2(read.source, OutcomeOwnerLost)]++
		return
	}
	state.capturing = false
	switch {
	case !whole:
		engine.counts.samples[key2(read.source, OutcomeFirstReadIncomplete)]++
		state.incompleteFirstReads++
		return
	}
	state.completeFirstRead = true
	switch {
	case read.summary.faulted:
		engine.faultLocked(FaultBucketsExceeded, read.source, queryGroup)
		return
	case !owned:
		engine.counts.samples[key2(read.source, OutcomeOwnerLost)]++
		return
	}
	if !lookbackKnown {
		engine.counts.unknownLookback[read.source]++
	}
	lookback = readLookback(read, lookback, lookbackKnown)
	keptFrom := read.keptFrom
	engine.nextID++
	state.sample = &sample{id: engine.nextID, source: read.source, queryGroup: queryGroup,
		contract:   read.query.Contract,
		evaluation: read.query.Contract.Slot.EvaluationTime, spec: read.query.Spec, slice: read.query.Slice, step: read.step,
		windowEnd: time.Unix(read.query.Spec.LogicalWindow.End, 0), readAt: read.readAt, lookback: lookback,
		readyAt: read.query.ReadyAt,
		last:    trimSummary(read.summary.buckets, keptFrom), keptFrom: keptFrom, planned: read.depth, lastChange: -1,
		probe: state.sinceProbe >= probeEvery-1, settles: state.settle, emptyFirstRead: len(read.summary.buckets) == 0,
		first: read.summary.series, delaySeconds: read.query.Spec.PlanFacts.QueryDelaySeconds}
	engine.counts.samples[key2(read.source, OutcomeCaptured)]++
}

// readLookback is how far before its kept tail a reread of read reads.
func readLookback(read *Read, lookback time.Duration, known bool) time.Duration {
	if !known {
		// Read from a step early: the tail's first bucket may still differ
		// where a window reaches further back than that.
		lookback = read.step
	}
	if read.query.Spec.PlanFacts.NotTimeAlign && read.step > 0 {
		// An unaligned query buckets from where its request starts, so a
		// tail read that starts anywhere but a whole number of data steps
		// before the kept tail reads every bucket at another phase than the
		// first read did, and every one of them reads as changed. An aligned
		// query is aligned by the query service and does not need it.
		lookback = (lookback + read.step - 1) / read.step * read.step
	}
	return lookback
}

func (engine *Engine) faultLocked(reason, source string, queryGroup execution.QueryGroupIdentity) {
	if reason == FaultBucketsExceeded {
		engine.counts.samples[key2(source, OutcomeFault)]++
	}
	engine.counts.faults[reason]++
	if engine.options.OnFault != nil {
		engine.options.OnFault(reason, queryGroup)
	}
}

// rereadTimeout bounds one read of a Query Group's query again by what the
// query has taken: the longest of its last whole first reads, never less than
// RecheckTimeout. A fixed bound below any formal budget stopped every reread
// of a query that takes longer than it, so the groups whose data is most
// expensive to read were the ones never measured. The first reads it is
// taken from finished inside their own formal budget, so it is bounded by
// that budget too, and a reread holds only a permit nobody is waiting for and
// gives it back the moment a formal query asks.
//
// A query read in parts since is given what its parts take, which its first
// reads do not say yet (Options.LeastForLater).
func (engine *Engine) rereadTimeout(queryGroup execution.QueryGroupIdentity, facts execution.QueryPlanFacts) time.Duration {
	least := RecheckTimeout
	if engine.options.LeastForLater != nil {
		least = max(least, engine.options.LeastForLater(facts))
	}
	engine.mu.Lock()
	defer engine.mu.Unlock()
	if state := engine.groups[queryGroup]; state != nil {
		return max(least, state.rereadBound())
	}
	return least
}

// RereadBound is the group's own reading of how long its query takes - the
// longest of its last whole first reads, never less than RecheckTimeout -
// and false when this process has no such reading: a group it has not read
// yet, which is every group just taken over. Read-only; a scheduler deciding
// whether a round still has time to run asks it.
func (engine *Engine) RereadBound(queryGroup execution.QueryGroupIdentity) (time.Duration, bool) {
	if engine == nil {
		return 0, false
	}
	engine.mu.Lock()
	defer engine.mu.Unlock()
	state := engine.groups[queryGroup]
	if state == nil || state.requests.longest() <= 0 {
		return 0, false
	}
	return state.rereadBound(), true
}

// QueryDuration is the group's own reading of how long its query takes - the
// longest of its last whole first reads, as measured, of those no older than
// readingsKept of its rounds (readingAgeLocked) - and whether this process
// has measured the group at all: zero with true is a group whose readings
// have all aged, its rounds read otherwise than by a first read this long - a
// group diverted every round takes a reading only from its replays short of
// time that read whole within a normal round's budget (timedRead) - and which
// is then judged by none, not by a reading older still. False is a group this
// process has not measured. RereadBound keeps the reading at RecheckTimeout or
// more, the least a read again is given; a scheduler asking whether a round
// still has time to finish needs what the query takes, and a quick query
// given RecheckTimeout would be judged short of time with seconds to spare.
// Read-only.
func (engine *Engine) QueryDuration(queryGroup execution.QueryGroupIdentity) (time.Duration, bool) {
	if engine == nil {
		return 0, false
	}
	engine.mu.Lock()
	defer engine.mu.Unlock()
	state := engine.groups[queryGroup]
	if state == nil || state.firstReads.count == 0 {
		return 0, false
	}
	return state.firstReads.longestSince(engine.options.Now().Add(-state.readingAgeLocked())), true
}

// Arrival is how long past its window's end a Query Group's data was last
// seen arriving, by its latest sample that says.
type Arrival struct {
	Past time.Duration
	// At is when the sample said it.
	At time.Time
	// Confirmed is a sample whose recheck after that moment found nothing
	// more. Without one the data was still arriving at the last recheck, and
	// Past is only the least it takes: the samples to come read deeper.
	Confirmed bool
}

// Arrival is the group's Arrival, and false before a sample has said.
func (engine *Engine) Arrival(queryGroup execution.QueryGroupIdentity) (Arrival, bool) {
	if engine == nil {
		return Arrival{}, false
	}
	engine.mu.Lock()
	defer engine.mu.Unlock()
	state := engine.groups[queryGroup]
	if state == nil || state.arrival.At.IsZero() {
		return Arrival{}, false
	}
	return state.arrival, true
}

// readingAgeLocked is how old a reading of the group may be and still bound
// it: readingsKept of its rounds, the span its readings cover while it reads
// every round - by its frozen schedule's interval, else the time seen between
// two of its Slots, else its step - so a group read every round keeps every
// reading its ring holds, as before readings aged.
func (state *group) readingAgeLocked() time.Duration {
	round := state.interval
	if round <= 0 {
		round = state.period
	}
	if round <= 0 {
		round = state.step
	}
	return readingsKept * round
}

// Busy is what the lookback has of a Query Group in flight or reserved at
// this moment, read under the engine lock: its capture, its sample and probe
// waiting for a rung, its probation rereads and directed reads, how many of
// all those are being read right now, and a prepared earlier-read trial.
// False when the engine is absent. Read-only.
type Busy struct {
	Capturing        bool
	SamplePending    bool
	ProbePending     bool
	ProbationRereads int
	DirectedPending  int
	ReadsInFlight    int
	TrialPrepared    bool
	// FloorProbeRounds is its shadow probe's rounds reserved and not yet
	// compared.
	FloorProbeRounds int
}

func (engine *Engine) Busy(queryGroup execution.QueryGroupIdentity) (Busy, bool) {
	if engine == nil {
		return Busy{}, false
	}
	engine.mu.Lock()
	defer engine.mu.Unlock()
	state := engine.groups[queryGroup]
	if state == nil {
		return Busy{}, true
	}
	busy := Busy{Capturing: state.capturing}
	count := func(candidate *sample) bool {
		if candidate == nil || candidate.dropped {
			return false
		}
		if candidate.running {
			busy.ReadsInFlight++
		}
		return true
	}
	busy.SamplePending = count(state.sample)
	busy.ProbePending = count(state.probe)
	for _, candidate := range state.probations {
		if count(candidate) {
			busy.ProbationRereads++
		}
	}
	for _, slot := range state.directed {
		if slot == nil || slot.dropped {
			continue
		}
		busy.DirectedPending++
		if slot.running {
			busy.ReadsInFlight++
		}
	}
	if trial := state.prepared; trial != nil && !trial.done {
		busy.TrialPrepared = true
		if trial.running {
			busy.ReadsInFlight++
		}
	}
	if probe := state.floorProbe; probe != nil {
		for _, round := range probe.reserved {
			busy.FloorProbeRounds++
			if round.running {
				busy.ReadsInFlight++
			}
		}
	}
	return busy, true
}

// rereadBound is how long a read of the group's query again may take: the
// longest of its last whole first reads, never less than RecheckTimeout.
// Caller holds the engine lock.
func (state *group) rereadBound() time.Duration {
	return max(RecheckTimeout, state.requests.longest())
}

// sliceRound is the Slot a group's latest sliced first read was of, and
// when its first slice was sent: its slices' reading, one for the Slot, is
// from then to the latest slice's end, so slices read side by side are not
// summed.
type sliceRound struct {
	evaluation execution.EvaluationTime
	begun      time.Time
	// over is set once a replay short of time's slice took the round of the
	// Slot at evaluation past its normal round's budget (timedWithin).
	over bool
}

// complete takes a whole slice's first read of the Slot at evaluation, sent
// at sent and ended now, into readings: the Slot's first slice adds its
// reading, each later slice widens it.
func (round *sliceRound) complete(readings *durations, evaluation execution.EvaluationTime, sent, now time.Time) {
	if round.evaluation != evaluation || readings.count == 0 {
		round.evaluation, round.begun, round.over = evaluation, sent, false
		readings.add(now, now.Sub(sent))
		return
	}
	round.begun = minTime(round.begun, sent)
	readings.widenLatest(now, now.Sub(round.begun))
}

// timedWithin reports whether a replay short of time's whole read of the
// Slot at evaluation, of slice, sent at sent and ended now, leaves a reading
// within budget: its own time, or for a later slice of the Slot the round's
// from its first slice's send. A slice that takes the round past it takes
// back the reading the Slot's earlier slices left, and no later slice of the
// Slot leaves one: the Slot's read is the round's, and a part of it within
// the budget is no reading of what the round took (timedRead).
func (round *sliceRound) timedWithin(readings *durations, evaluation execution.EvaluationTime, slice execution.InputSlice,
	sent, now time.Time, budget time.Duration,
) bool {
	if slice.IsZero() {
		return now.Sub(sent) <= budget
	}
	if round.evaluation == evaluation && round.over {
		return false
	}
	ongoing := round.evaluation == evaluation && readings.count > 0
	span := now.Sub(sent)
	if ongoing {
		span = now.Sub(minTime(round.begun, sent))
	}
	if span <= budget {
		return true
	}
	if ongoing {
		readings.dropLatest()
	}
	round.evaluation, round.over = evaluation, true
	return false
}

func minTime(left, right time.Time) time.Time {
	if right.Before(left) {
		return right
	}
	return left
}

// Why the lookback forgets a Query Group (Forget), closed:
//   - moved: the Assignment gave it to another replica.
//   - lease_lost: its lease ended, other than at a content switch.
//   - content_switch: its lease ended at a content switch, as planned
//     (ownership.LeaseEndedAtContentSwitch).
//   - declined_hung: its execution hung past its deadline and was let go.
//   - shutdown: the process is stopping.
//   - not_owned: the lookback found it no longer this process's as it went to
//     read it.
const (
	ForgottenMoved         = "moved"
	ForgottenLeaseLost     = "lease_lost"
	ForgottenContentSwitch = "content_switch"
	ForgottenDeclinedHung  = "declined_hung"
	ForgottenShutdown      = "shutdown"
	ForgottenNotOwned      = "not_owned"
)

// ForgottenReasons is every reason the lookback forgets a group.
var ForgottenReasons = []string{ForgottenMoved, ForgottenLeaseLost, ForgottenContentSwitch, ForgottenDeclinedHung,
	ForgottenShutdown, ForgottenNotOwned}

// Forget drops a Query Group this process no longer owns, with its samples,
// counted by why (ForgottenReasons) when it had state to drop; a reason not
// named is counted not_owned.
func (engine *Engine) Forget(queryGroup execution.QueryGroupIdentity, reason string) {
	if engine == nil {
		return
	}
	engine.mu.Lock()
	defer engine.mu.Unlock()
	state := engine.groups[queryGroup]
	if state == nil {
		return
	}
	if _, named := engine.counts.forgotten[reason]; !named {
		reason = ForgottenNotOwned
	}
	engine.counts.forgotten[reason]++
	if trial := state.prepared; trial != nil {
		if trial.formal {
			// Taken by a formal read still in flight: that read's Complete
			// or Discard counts it, owner_lost unless it came to an outcome
			// first.
			if trial.outcome == "" {
				trial.outcome = EarlierOwnerLost
			}
			trial.done, trial.summary = true, nil
			if trial.cancel != nil {
				trial.cancel()
			}
		} else {
			engine.retireTrialLocked(trial, EarlierOwnerLost, "")
		}
	}
	for _, candidate := range [...]*sample{state.sample, state.probe} {
		if candidate != nil && !candidate.dropped {
			candidate.dropped = true
			engine.counts.samples[key2(candidate.source, OutcomeOwnerLost)]++
			engine.counts.rechecks[key3(candidate.source, RungNames[candidate.rung], RecheckOwnerLost)]++
		}
	}
	for _, candidate := range state.probations {
		candidate.dropped = true
	}
	for _, slot := range state.directed {
		slot.dropped = true
	}
	engine.endProbeLocked(state, FloorProbeOwnerLost, execution.FrozenExecutionContractRef{Slot: execution.SlotIdentity{QueryGroup: queryGroup}})
	engine.probationGroups.Delete(queryGroup)
	delete(engine.groups, queryGroup)
}

// Run rechecks due samples until ctx ends. One goroutine: a recheck runs on
// its own goroutine only once a permit is held, so the permits bound them.
// Between its steps every tick it wakes for the early reads (early.go) --
// when the next is due, or when a read ends that one may have waited on --
// and touches only them.
func (engine *Engine) Run(ctx context.Context, tick time.Duration) {
	timer := time.NewTimer(tick)
	defer timer.Stop()
	nextStep := time.Now().Add(tick)
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		case <-engine.woken:
		}
		if !time.Now().Before(nextStep) {
			engine.Step(ctx)
			nextStep = time.Now().Add(tick)
		} else {
			engine.StepEarly(ctx)
		}
		wait := time.Until(nextStep)
		if at := engine.NextEarlyWake(); !at.IsZero() {
			wait = min(wait, max(at.Sub(engine.options.Now()), time.Millisecond))
		}
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer.Reset(wait)
	}
}

// Step is one pass over the samples: a rung whose moment has come is read
// again if a permit is free, and one past its window without a permit is
// counted as yielded, the window as not read there, and the next rung
// planned.
//
// A pass that comes while another is still running does nothing: the one
// running reads every sample due, and the next pass reads what it left.
func (engine *Engine) Step(ctx context.Context) {
	if !engine.stepping.TryLock() {
		return
	}
	defer engine.stepping.Unlock()
	defer engine.publishReadHold()
	now := engine.options.Now()
	engine.mu.Lock()
	// A plan entry that expired with no new set from the control plane -
	// a lost stream, a fallback Leader that plans nothing - ends here.
	engine.expirePlansLocked(now)
	due := make([]*sample, 0)
	var directed []*directedSlot
	for _, state := range engine.groups {
		directed = append(directed, engine.dueDirectedLocked(state, now)...)
		for _, candidate := range append([]*sample{state.sample, state.probe}, state.probations...) {
			if candidate != nil && candidate.running {
				// A read asked to yield that still holds its permit past its
				// own deadline has stopped honouring either.
				if !candidate.yieldAt.IsZero() && !candidate.overdue && now.Sub(candidate.yieldAt) > RecheckTimeout {
					candidate.overdue = true
					engine.faultLocked(FaultYieldOverdue, candidate.source, candidate.queryGroup)
				}
				continue
			}
			if candidate == nil {
				continue
			}
			at := candidate.readAt.Add(rungDelay(candidate.rung, candidate.step))
			switch {
			case now.Before(at):
			case now.After(at.Add(rungWindow(candidate.rung, candidate.step))):
				engine.counts.rechecks[key3(candidate.source, RungNames[candidate.rung], RecheckYielded)]++
				candidate.unread = true
				engine.advanceLocked(state, candidate, now)
			default:
				due = append(due, candidate)
			}
		}
	}
	engine.mu.Unlock()
	// A probation reread goes before the samples: it is the one read of its
	// round, where a sample's rung is one of several.
	sort.Slice(due, func(i, j int) bool {
		if due[i].probation != due[j].probation {
			return due[i].probation
		}
		return due[i].id < due[j].id
	})
	sort.Slice(directed, func(i, j int) bool { return directed[i].id < directed[j].id })
	// A directed read is the Slot's supplement: it goes before the samples,
	// which measure and can wait for their next rung.
	for _, slot := range directed {
		if !engine.options.Owns(slot.queryGroup) {
			engine.Forget(slot.queryGroup, ForgottenNotOwned)
			continue
		}
		release, yield, refused := engine.options.Permit()
		if refused != "" {
			engine.mu.Lock()
			if _, named := engine.counts.refusals[refused]; !named {
				refused = RefusedOther
			}
			engine.counts.refusals[refused]++
			engine.mu.Unlock()
			return
		}
		engine.mu.Lock()
		if slot.dropped {
			engine.mu.Unlock()
			release()
			continue
		}
		slot.running = true
		engine.mu.Unlock()
		go engine.directedRead(ctx, slot, release, yield)
	}
	for _, candidate := range due {
		if !engine.options.Owns(candidate.queryGroup) {
			engine.Forget(candidate.queryGroup, ForgottenNotOwned)
			continue
		}
		release, yield, refused := engine.options.Permit()
		if refused != "" {
			// No room now; the rung keeps its window and is tried again.
			engine.mu.Lock()
			if _, named := engine.counts.refusals[refused]; !named {
				refused = RefusedOther
			}
			engine.counts.refusals[refused]++
			engine.mu.Unlock()
			break
		}
		engine.mu.Lock()
		if candidate.dropped {
			engine.mu.Unlock()
			release()
			continue
		}
		candidate.running = true
		rung, kind := candidate.rung, candidate.lookbackRead()
		engine.mu.Unlock()
		go engine.recheck(ctx, candidate, rung, kind, release, yield)
	}
	engine.StepEarly(ctx)
}

// advanceLocked moves a sample to its next rung, and finishes it after its
// last planned one - or, when it was probing, after its deep recheck.
func (engine *Engine) advanceLocked(state *group, candidate *sample, now time.Time) {
	candidate.rung++
	if candidate.rung < candidate.planned {
		return
	}
	if candidate.probation {
		engine.finishProbationLocked(state, candidate)
		return
	}
	if candidate.probing {
		engine.probedLocked(state, candidate, now)
		return
	}
	engine.finishLocked(state, candidate, now)
}

// finishLocked takes a sample whose planned rungs were read, what it teaches
// its Query Group, and when the group's next sample may start.
//
// A sample every rung of which was read after its last change is complete:
// the window was complete at that change, or at the first read if none. The
// group then needs one rung past its last change, a guard showing nothing
// more arrived: more at once when a sample needed more, fewer only after
// cleanSamplesToShallow samples in a row needed fewer, and then the most any
// of them needed - or at once, to what it needed, when the group settles
// after a deep recheck. It rests only its
// new deepest rung's length when it just deepened - lateness it had not
// shown, to be learned quickly - and otherwise twice its last rest, up to
// restCap, however late its data is, as long as it is late as before: a
// group is rechecked as deep as its lateness goes and, once that holds,
// about as rarely as a punctual one.
//
// A sample whose last rungs were not read is not complete: what it read is
// a lower bound. It still deepens a group whose change it did read, and
// changes nothing else.
//
// A complete sample taken to be probed waits for its deep recheck before it
// is counted; its group rests from now, and its next sample does not wait.
func (engine *Engine) finishLocked(state *group, candidate *sample, now time.Time) {
	state.sample = nil
	need := min(max(candidate.lastChange+2, 1), len(RungSteps))
	deepened := need > state.depth
	if deepened {
		state.depth, state.clean, state.cleanNeed, state.rest = need, 0, 0, RungSteps[need-1]
	}
	outcome := OutcomeCompleted
	if candidate.unread {
		outcome = OutcomeUnobserved
	}
	if outcome == OutcomeCompleted {
		candidate.completion = candidate.readAt.Sub(candidate.windowEnd)
		if candidate.lastChange >= 0 {
			candidate.completion = candidate.lastChangeAge
		}
		candidate.completion = max(candidate.completion, 0)
		candidate.confirmed = candidate.lastChange+1 < candidate.planned
		if candidate.settles {
			state.settle = false
		}
		if !deepened {
			switch {
			case candidate.settles:
				state.depth, state.clean, state.cleanNeed = need, 0, 0
			case need < state.depth:
				state.clean, state.cleanNeed = state.clean+1, max(state.cleanNeed, need)
				if state.clean >= cleanSamplesToShallow {
					state.depth, state.clean, state.cleanNeed = state.cleanNeed, 0, 0
				}
			default:
				state.clean, state.cleanNeed = 0, 0
			}
			state.rest = min(state.rest*2, float64(restCap)/float64(state.step))
		}
	}
	state.nextAt = now.Add(time.Duration(min(state.rest*float64(state.step), float64(restCap)) * restSpread(candidate.queryGroup)))
	if outcome == OutcomeCompleted {
		engine.recordReadHoldLocked(candidate)
	}
	if outcome == OutcomeCompleted && candidate.probe && candidate.planned < len(RungSteps) && state.probe == nil {
		// Its rungs have classed it already, and a clean deep recheck cannot
		// add to that - a series that changes changes its buckets - so the
		// first read's series are not kept through the wait.
		candidate.probing, candidate.rung, candidate.planned = true, len(RungSteps)-1, len(RungSteps)
		candidate.first = nil
		state.probe, state.sinceProbe = candidate, 0
		return
	}
	state.sinceProbe++
	engine.recordLocked(state, candidate, outcome, now)
}

// probedLocked takes a sample's deep recheck. Clean, the sample is complete
// as its rungs read it. Changed, its data arrived after them: the sample is
// counted as probe_changed, with no completion, and its group reads every
// rung from its next sample on and settles from what that one reads. Not
// read, the sample is complete as its rungs read it, and the next sample is
// probed instead.
func (engine *Engine) probedLocked(state *group, candidate *sample, now time.Time) {
	state.probe = nil
	switch {
	case candidate.unread:
		engine.counts.probes[key2(candidate.source, ProbeUnobserved)]++
		state.sinceProbe = max(state.sinceProbe, probeEvery-1)
		engine.recordLocked(state, candidate, OutcomeCompleted, now)
	case candidate.probeChanged:
		engine.counts.probes[key2(candidate.source, ProbeChanged)]++
		state.arrival = Arrival{Past: candidate.completion, At: now}
		deepest := len(RungSteps)
		state.depth, state.clean, state.rest, state.settle = deepest, 0, RungSteps[deepest-1], true
		engine.recordLocked(state, candidate, OutcomeProbeChanged, now)
	default:
		engine.counts.probes[key2(candidate.source, ProbeClean)]++
		candidate.confirmed = true
		engine.recordLocked(state, candidate, OutcomeCompleted, now)
	}
}

// recordLocked counts a finished sample by its outcome, and a completed one
// by its completion, as its group's latest measurement.
func (engine *Engine) recordLocked(state *group, candidate *sample, outcome string, now time.Time) {
	engine.counts.samples[key2(candidate.source, outcome)]++
	if outcome != OutcomeCompleted {
		return
	}
	completion := candidate.completion
	state.measured, state.measuredAt, state.completion = true, now, completion
	state.arrival = Arrival{Past: completion, At: now, Confirmed: candidate.confirmed}
	engine.noteClassLocked(state, candidate, now)
	engine.counts.completion[key2(candidate.source, ageBucket(completion))]++
	engine.counts.maxCompletion[candidate.source] = max(engine.counts.maxCompletion[candidate.source], completion)
	if candidate.emptyFirstRead {
		if candidate.lastChange >= 0 {
			engine.counts.emptyFirstReads[key2(candidate.source, EmptyArrived)]++
			engine.counts.emptyCompletion[key2(candidate.source, ageBucket(completion))]++
		} else {
			engine.counts.emptyFirstReads[key2(candidate.source, EmptyStayedEmpty)]++
		}
	}
}

// spreadFraction places a Query Group in [0, 1) by a hash of its identity.
func spreadFraction(queryGroup execution.QueryGroupIdentity) float64 {
	return float64(mix(hashString(string(queryGroup)))%1024) / 1024
}

// restSpread is how much of its rest a Query Group rests: from three
// quarters to a quarter past, by the same hash. Every group rests as long
// on average, and groups whose Slots read at one moment - which all Query
// Groups of one period do - are not all sampled, and so all rechecked, at
// one moment again.
func restSpread(queryGroup execution.QueryGroupIdentity) float64 {
	return 0.75 + 0.5*spreadFraction(queryGroup)
}

// recheckFrom is where a rung of a sample reads from: the query's own
// lookback before the kept tail, so the tail's first bucket is computed from
// the data the first read had - never before the window, where the first
// read did not read either.
func recheckFrom(candidate *sample) int64 {
	return max(candidate.spec.LogicalWindow.Start, candidate.keptFrom-int64(candidate.lookback/time.Second))
}

// lookbackRead is the kind of read the sample's next rung is, read under the
// lock: its probation round's reread, its deep recheck, or a rung of its
// recheck. A probation reread is never probing (advanceLocked).
func (candidate *sample) lookbackRead() execution.LookbackRead {
	switch {
	case candidate.probation:
		return execution.LookbackReadProbation
	case candidate.probing:
		return execution.LookbackReadDeepRecheck
	}
	return execution.LookbackReadRecheck
}

// rung is the sample's rung as it was launched, and kind the read it is
// (lookbackRead), read under the lock: the sample is not read outside it
// while the reread runs.
func (engine *Engine) recheck(ctx context.Context, candidate *sample, at int, kind execution.LookbackRead, release func(), yield <-chan struct{}) {
	defer engine.publishReadHold()
	readCtx, cancel := context.WithTimeout(execution.WithLookbackRead(ctx, kind), engine.rereadTimeout(candidate.queryGroup, candidate.spec.PlanFacts))
	// The watcher waits for the read to come back, not for the read's
	// context: a read that honours neither the yield nor its deadline is
	// still holding its permit after its context ended, and a yield that
	// comes then is the one yield_overdue is for.
	watched, back := make(chan struct{}), make(chan struct{})
	if yield != nil {
		go func() {
			defer close(watched)
			select {
			case <-yield:
				engine.mu.Lock()
				if !candidate.returned {
					candidate.yieldAt = engine.options.Now()
				}
				engine.mu.Unlock()
				cancel()
			case <-back:
			}
		}()
	} else {
		close(watched)
	}
	sink := &recheckSink{summary: newSummarizer(candidate.spec.PlanFacts.Normalization.CanonicalValueField)}
	if candidate.first != nil {
		sink.summary.trackSeries(candidate.keptFrom, engine.options.Memory)
	}
	started := engine.options.Now()
	completion, err := engine.options.Recheck(execution.WithInputSlice(readCtx, candidate.slice),
		tailSpec(candidate.spec, recheckFrom(candidate)), sink)
	engine.mu.Lock()
	candidate.returned = true
	engine.mu.Unlock()
	release()
	released := engine.options.Now()
	// Only after the permit is back: a yield that came while it was being
	// given back finds the watcher still waiting, and returned, not the
	// order two ready channels happen to be picked in, is what leaves it
	// untimed.
	close(back)
	cancel()
	engine.releasedAfterYield(candidate, released, watched)
	rung := RungNames[at]
	if (err != nil || completion.Completeness != execution.CompletenessFull) && closed(yield) {
		// Stopped for a formal query, not a read that failed: the rung keeps
		// its window and is tried again, counted once by what it comes to.
		engine.mu.Lock()
		candidate.running = false
		if !candidate.dropped {
			engine.counts.preempted[key2(candidate.source, rung)]++
		}
		engine.mu.Unlock()
		return
	}
	outcome := RecheckCompared
	switch {
	case err != nil || completion.Completeness == execution.CompletenessUnavailable:
		outcome = RecheckFailed
	case completion.Completeness != execution.CompletenessFull:
		outcome = RecheckPartial
	case sink.summary.faulted:
		outcome = RecheckFailed
	}
	var changes map[string]int
	var read readSummary
	var series seriesChange
	var buckets []int64
	seriesUnknown, seriesCompared := false, false
	if outcome == RecheckCompared {
		read = trimSummary(sink.summary.buckets, candidate.keptFrom)
		changes = compareSummaries(candidate.last, read)
		switch {
		case candidate.first != nil && sink.summary.series != nil:
			series, seriesCompared = compareSeries(candidate.first, sink.summary.series), true
		case len(changes) > 0 && !candidate.probing:
			seriesUnknown = true
		}
		if len(changes) > 0 {
			buckets = changedBuckets(candidate.last, read, maxEvidenceBuckets)
		}
	}
	age := started.Sub(candidate.windowEnd)
	engine.mu.Lock()
	defer engine.mu.Unlock()
	candidate.running = false
	if candidate.dropped {
		return
	}
	engine.counts.recheckBytes[candidate.source] += sink.bytes
	if sink.summary.faulted {
		engine.faultLocked(FaultBucketsExceeded, candidate.source, candidate.queryGroup)
	}
	candidate.seriesUnknown = candidate.seriesUnknown || seriesUnknown
	if len(changes) > 0 {
		if candidate.changes == nil {
			candidate.changes = map[string]int{}
		}
		for class, count := range changes {
			candidate.changes[class] += count
		}
	}
	engine.counts.rechecks[key3(candidate.source, rung, outcome)]++
	if state := engine.groups[candidate.queryGroup]; state != nil && outcome == RecheckCompared {
		hold := groupHoldClass(candidate.contract.ReadHoldMillis)
		state.reading.compared[hold][candidate.rung]++
		if len(changes) > 0 {
			state.reading.changed[hold][candidate.rung]++
		}
	}
	// A rung compared covers any rung before it that was not read: it is
	// compared with the last read kept, not with the rung it follows.
	candidate.unread = outcome != RecheckCompared
	candidate.readFailed = candidate.readFailed || outcome == RecheckFailed || outcome == RecheckPartial
	// The series stand as this rung read them against the first read, not as
	// any rung once did: a value that changed and came back was judged as it
	// stands, and a series that came and went was not late. The rung a
	// change was first seen at is kept while the change holds.
	if seriesCompared {
		candidate.existingSteady, candidate.existingArrived = series.existingSteady, series.existingArrived
		switch {
		case series.existingChanged > 0 && !candidate.existingChanged:
			candidate.existingChanged = true
			candidate.early = &ReadEarlySample{Rung: rung, ChangedAgeSeconds: int64(age / time.Second), Buckets: buckets}
		case series.existingChanged == 0 && candidate.existingChanged:
			candidate.existingChanged, candidate.early = false, nil
		}
		switch {
		case series.added > 0 && !candidate.seriesAdded:
			candidate.seriesAdded, candidate.seriesAddedRung = true, candidate.rung
		case series.added == 0:
			candidate.seriesAdded = false
		}
	}
	if candidate.emptyFirstRead && len(changes) > 0 && candidate.early == nil {
		// Nothing was there to change: the rung the data first came at.
		candidate.early = &ReadEarlySample{Rung: rung, ChangedAgeSeconds: int64(age / time.Second), Buckets: buckets}
	}
	if len(changes) > 0 {
		engine.counts.changed[key2(candidate.source, rung)]++
		for class, n := range changes {
			engine.counts.changes[key3(candidate.source, rung, class)] += uint64(n)
		}
		candidate.last = read
		if candidate.probing {
			candidate.probeChanged = true
		} else {
			candidate.lastChange, candidate.lastChangeAge = candidate.rung, age
			candidate.lastBuckets = buckets
			if candidate.rung == candidate.planned-1 && candidate.planned < len(RungSteps) {
				// Still arriving at the last planned rung: follow it one further.
				candidate.planned++
			}
		}
		engine.remember(Recent{Source: candidate.source, QueryGroup: candidate.queryGroup, EvaluationTime: candidate.evaluation,
			Rung: rung, ReadAgeSeconds: int64(age / time.Second), Changes: changes, At: started})
	}
	if state := engine.groups[candidate.queryGroup]; state != nil && (state.sample == candidate || state.probe == candidate || candidate.probation) {
		engine.advanceLocked(state, candidate, engine.options.Now())
	}
}

// releasedAfterYield counts how long a read asked to yield took to give its
// permit back, once its watcher is done. A yield is noted only while the
// read has not come back (sample.returned), so one that came after it did
// not stop it and is not counted. The read is clear of its yield for its
// next rung.
func (engine *Engine) releasedAfterYield(candidate *sample, released time.Time, watched <-chan struct{}) {
	<-watched
	engine.mu.Lock()
	defer engine.mu.Unlock()
	yieldAt, overdue := candidate.yieldAt, candidate.overdue
	candidate.yieldAt, candidate.overdue, candidate.returned = time.Time{}, false, false
	if yieldAt.IsZero() {
		return
	}
	took := released.Sub(yieldAt)
	engine.counts.yieldReleases[candidate.source]++
	engine.counts.yieldReleaseSeconds[candidate.source] += took.Seconds()
	engine.counts.yieldReleaseMax[candidate.source] = max(engine.counts.yieldReleaseMax[candidate.source], took)
	if took > RecheckTimeout && !overdue {
		engine.faultLocked(FaultYieldOverdue, candidate.source, candidate.queryGroup)
	}
}

// closed reports whether a yield has been closed; a nil one never is.
func closed(yield <-chan struct{}) bool {
	if yield == nil {
		return false
	}
	select {
	case <-yield:
		return true
	default:
		return false
	}
}

func (engine *Engine) remember(recent Recent) {
	engine.recent = append(engine.recent, recent)
	if len(engine.recent) > maxRecent {
		engine.recent = append([]Recent(nil), engine.recent[len(engine.recent)-maxRecent:]...)
	}
}

// recheckSink sums a recheck the way a first read was summed, and counts
// the bytes it delivered as a first read's are counted.
type recheckSink struct {
	summary *summarizer
	bytes   uint64
}

func (sink *recheckSink) ConsumeProviderSeries(_ context.Context, batch execution.ProviderSeriesBatch) error {
	sink.bytes += batch.Delivery.Bytes
	sink.summary.add(batch.Dataset)
	return nil
}

// delayUnitOf is the unit a Query Group's delay is rounded to. An aligned
// query rounds to its data step. An unaligned one is a Plan detected every
// schedule step over windows a data step long, and rounds to the schedule's
// step when that is the shorter, which the next Slot of its frozen schedule
// says without another read.
func delayUnitOf(facts execution.QueryPlanFacts, step time.Duration, slot, following execution.EvaluationTime) time.Duration {
	if !facts.NotTimeAlign || following <= slot {
		return step
	}
	return min(step, time.Duration(following-slot)*time.Second)
}
