// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

// Package realtimeruntime is a worker's realtime input runtime (016 B6): it holds the period buckets of each realtime
// Query Group the worker owns, as its Runner starts and stops, reads each topic its groups read once, and files every
// point of it, routed and admitted, into the buckets of each group that reads it.
package realtimeruntime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/access"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/admission"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/detect"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/ownership"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeinput"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeperiod"
)

// Lifecycle is the token of one holding of a Query Group: the lifecycle the worker started the group's Runner under
// (016 B6 section 2). Held and Released carry it, so a Released that comes first lets go of the holding it names and of
// no later one.
type Lifecycle uint64

// The results a holding comes to (alarmd_realtime_holds_total). The set is closed.
const (
	// HoldHeld: the group's buckets are held and its topic's reader hands it its points. A Released that lands while
	// its topic's reader is being opened lets go of it at once after: held, then released.
	HoldHeld = "held"
	// HoldNotRealtime: the group's Slot reads no realtime input; nothing of it is held.
	HoldNotRealtime = "not_realtime"
	// HoldProgressUnread: its Progress could not be read; counted on every retry.
	HoldProgressUnread = "progress_unread"
	// HoldPlansUnread: the Plan its next Slot would freeze could not be read; counted on every retry.
	HoldPlansUnread = "plans_unread"
	// HoldPrimeTimedOut: its tenant's CMDB facts were not in hand within the prime's bound; it is held all the same.
	HoldPrimeTimedOut = "prime_timed_out"
	// HoldRefused: the frozen Plan cannot be held - not a realtime Slot the period source would close, or a Plan of it
	// that is not its own - and retrying reads the same Plan.
	HoldRefused = "hold_refused"
	// HoldReaderUnopened: its topic's reader could not be opened; counted on every retry.
	HoldReaderUnopened = "reader_unopened"
	// HoldSuperseded: the holding was let go of before it held, and holds nothing.
	HoldSuperseded = "superseded"
	// HoldReleased: a holding let go of as the worker let go of its group.
	HoldReleased = "released"
	// HoldHeldAgain: the group held again without its holding before let go of. The worker lets go of a group before
	// it holds it again, so this says it did not; the holding before keeps the group's points until the one after is held.
	HoldHeldAgain = "held_again"
	// HoldRevised: a Slot of a held group froze other Plans than it is held for - another revision, Plan set, topic or
	// target - or a group whose holding was refused or read no realtime input froze others than it was refused for, and
	// the group is held again for them; what that holding comes to is counted beside.
	HoldRevised = "revised"
)

// HoldResults is the closed set of holding results.
func HoldResults() []string {
	return []string{HoldHeld, HoldNotRealtime, HoldProgressUnread, HoldPlansUnread, HoldPrimeTimedOut, HoldRefused,
		HoldReaderUnopened, HoldSuperseded, HoldReleased, HoldHeldAgain, HoldRevised}
}

// The results of refreshing a topic's shared reader (alarmd_realtime_partition_refreshes_total). The set is closed.
const (
	// RefreshOK: the topic's partitions listed, any new one read, and each read partition's end confirmed.
	RefreshOK = "ok"
	// RefreshFailed: the cluster's metadata or a partition's newest offset could not be read; a partition whose end is
	// not confirmed within the freshness reads not caught up, and its periods close by the clock.
	RefreshFailed = "failed"
)

// RefreshResults is the closed set of refresh results.
func RefreshResults() []string { return []string{RefreshOK, RefreshFailed} }

// Why a piece of a group split by salt reads more partitions than its own for a window (016 section 4), and what the
// first refresh of one reading its whole topic found, the closed set SaltWidenReasons lists: whole_topic, the process
// knew no P of the topic before - started since, or the topic's first group split by salt - and reads every partition;
// previous_partitions, it knew another P, and reads that P's partitions of the piece beside its own; partitions_mismatch,
// reading the whole topic, its shared reader listed another number of partitions than the piece's P.
const (
	SaltWidenWholeTopic         = "whole_topic"
	SaltWidenPreviousPartitions = "previous_partitions"
	SaltWidenPartitionsMismatch = "partitions_mismatch"
)

// SaltWidenReasons is the closed set of why a piece of a group split by salt reads more than its own partitions.
func SaltWidenReasons() []string {
	return []string{SaltWidenWholeTopic, SaltWidenPreviousPartitions, SaltWidenPartitionsMismatch}
}

// saltWidenWindow is how long past the moment a piece of a group split by salt was put on its topic it reads more than
// its own partitions, the rows its salts were written to before the topic's P was what it is still to read: the larger
// of L and the 61 s a writer takes to move to the new P, its periods up to then committed.
const saltWidenWindow = 61 * time.Second

// saltWiden is a piece's window of reading more than its own partitions: from since, every partition when whole,
// otherwise extra beside its own; ended once its group committed past since and the window. checked is whether the
// partitions its shared reader lists were compared with its P.
type saltWiden struct {
	since   time.Time
	whole   bool
	extra   []int32
	ended   bool
	checked bool
}

// ErrClusterUnconfigured is a group's holding refused for the cluster its channel names: not one the worker is
// configured with, so no reader of it can be opened, and retrying opens none.
var ErrClusterUnconfigured = errors.New("alarmd realtimeruntime: the realtime input cluster is not configured")

// The outcomes of a point for a group that reads its topic beside the buckets' own (realtimeperiod.AddResult)
// (alarmd_realtime_points_total). A point is counted once for each group its topic hands it to: by what the buckets
// made of it when a Plan of the group admitted it, otherwise by why the first Plan referencing its metric did not.
const (
	// PointNotReferenced: no Plan of the group reads the point's metric. A row of a metric no group on its topic reads
	// is not projected, and is counted once a group whatever it would project to: a flat plugin row is one count, not
	// one a host.
	PointNotReferenced = "not_referenced"
	// PointNotOwned: the point's series is another piece's of a split group (016 B9 section 5), a piece this worker
	// does not hold; counted once a split group.
	PointNotOwned = "not_owned"
	// PointSaltInvalid: the point of a group split by salt (016 section 4) has no salt, or one outside 0 to 127: no
	// piece of the split holds it. Counted once a split group.
	PointSaltInvalid = "salt_invalid"
	// PointTargetRejected: the admission chain the point stream runs turns its series away - every filter of it: the
	// group's monitoring target where facts the point has decide it, and its host's status (monitoring disabled).
	PointTargetRejected = "target_rejected"
	// PointConditionRejected: the point's series passes no condition group of the item.
	PointConditionRejected = "condition_rejected"
	// PointDimensionsConflict: two labels of the point are one dimension of the Plan.
	PointDimensionsConflict = "dimensions_conflict"
	// PointScopeRejected: the point's series is outside the space its strategy is scoped to - the space route's
	// filter on its table, as the unified query filters the polled read (016 B15). Judged before the item's
	// conditions, and counted apart from them: the filter is the route's, the conditions the strategy's.
	PointScopeRejected = "scope_rejected"
	// pointScopeLabelMissing is a point scope_rejected for carrying the labels of no group of the filter whole - every
	// group of it lacks at least one of its labels on the point: the stream does not carry what the route filters on,
	// and every such point of the item is turned away. Counted as scope_rejected, and apart by group
	// (ScopeRejected.LabelMissing), the one shape the route cannot be right for.
	pointScopeLabelMissing = "scope_label_missing"
)

// ScopeRejected is a held group's points its space filter turned away since this process held it (016 B15): Points
// all of them, LabelMissing those that carried the labels of no group of the filter whole.
type ScopeRejected struct {
	Points       uint64
	LabelMissing uint64
}

// scopeRejectedCounts is one group's ScopeRejected, counted as points are routed.
type scopeRejectedCounts struct {
	points, labelMissing atomic.Uint64
}

// noteScopeRejected counts a point group's filter turned away.
func (runtime *Runtime) noteScopeRejected(group execution.QueryGroupIdentity, labelMissing bool) {
	counts, found := runtime.scopeRejected.Load(group)
	if !found {
		counts, _ = runtime.scopeRejected.LoadOrStore(group, &scopeRejectedCounts{})
	}
	held := counts.(*scopeRejectedCounts)
	held.points.Add(1)
	if labelMissing {
		held.labelMissing.Add(1)
	}
}

// PointOutcomes is the closed set of point outcomes: the buckets' (realtimeperiod.AddResults) and the runtime's.
func PointOutcomes() []string {
	outcomes := make([]string, 0, len(realtimeperiod.AddResults())+7)
	for _, result := range realtimeperiod.AddResults() {
		outcomes = append(outcomes, string(result))
	}
	return append(outcomes, PointNotReferenced, PointNotOwned, PointSaltInvalid, PointTargetRejected,
		PointConditionRejected, PointDimensionsConflict, PointScopeRejected)
}

// The steps a holding waits at (Waiting.Step).
const (
	StepProgress = "progress"
	StepPlans    = "plans"
	StepPrime    = "prime"
	StepReader   = "reader"
)

// Steps is the closed set of the steps a holding waits at.
func Steps() []string { return []string{StepProgress, StepPlans, StepPrime, StepReader} }

// Waiting is a holding not held yet: the group, the step it waits at, the times it has tried, since when and what
// refused this try - the line (realtime_hold_waiting) that says where a group long not held is stuck and on what,
// written at the first, second, fourth, eighth... try of a step, so its lines are bounded. A prime past its bound
// has no error: its time ran out.
type Waiting struct {
	QueryGroup execution.QueryGroupIdentity
	Step       string
	Attempts   int
	Since      time.Time
	Err        error
}

// HeldLine is a group held: its topic, how many Plans, the period its replay begins at, and how long registering with
// a reader already reading the topic took (zero for the reader it opened).
type HeldLine struct {
	QueryGroup      execution.QueryGroupIdentity
	Cluster, Topic  string
	Plans           int
	UncommittedFrom time.Time
	RegisterWait    time.Duration
}

// Refused is a holding refused, and why: the error, and the refusal detail its group's Slots are read by
// (realtimeperiod.RefusalDetails).
type Refused struct {
	QueryGroup execution.QueryGroupIdentity
	Err        error
	Detail     string
}

// TopicReader is a topic's shared reader (realtimeinput.Reader): Register runs add between two of each partition's
// messages, so a group added there is handed every message from where each partition stood, and none before.
type TopicReader interface {
	Register(add func()) map[int32]realtimeinput.Position
	// Progress is each partition's progress at now, caught up when its high watermark was confirmed within freshness.
	Progress(now time.Time, freshness time.Duration) map[int32]realtimeinput.PartitionProgress
	// RefreshPartitions lists the topic's partitions, reads any new one, and confirms each read partition's end.
	RefreshPartitions() error
	// SetPartitions has the reader read only want's partitions from its next refresh, nil for every one
	// (realtimeinput.Reader.SetPartitions).
	SetPartitions(want map[int32]bool)
	// ListedPartitions is how many partitions the topic listed at the last refresh, zero before one.
	ListedPartitions() int32
	// ForgetDecodeGaps lets go of the partitions' decode gaps that ended at or before before.
	ForgetDecodeGaps(before time.Time)
	// DecodeFailing is how the topic has failed to decode since a message of it last did, and whether that is past the
	// bounds at now (realtimeinput.Reader.DecodeFailing).
	DecodeFailing(now time.Time) (realtimeinput.DecodeFailing, bool)
	Close() error
}

// TopicDecodeFailing is a topic of the runtime whose shared reader has failed to decode every message since one last
// did, past the bounds (realtimeinput.DecodeFailing).
type TopicDecodeFailing struct {
	Cluster string
	Topic   string
	realtimeinput.DecodeFailing
}

// CatchUpReader is a catch-up of a topic's partitions for a group taken over while the topic's shared reader reads
// ahead of it (realtimeinput.NewCatchUp): it reads each partition from the group's start up to where the group
// registered, and lets it go there.
type CatchUpReader interface {
	Progress(now time.Time, freshness time.Duration) map[int32]realtimeinput.PartitionProgress
	// Done is closed once every partition is read or failed; CatchUp is how each was, those done so far.
	Done() <-chan struct{}
	CatchUp() map[int32]realtimeinput.CatchUpResult
	Close() error
}

// OpenCatchUp opens a catch-up of cluster's topic for one group: each partition of stops read from from up to its
// position, each message handed to handle.
type OpenCatchUp func(cluster, topic string, from time.Time, stops map[int32]realtimeinput.Position,
	decode realtimeinput.Decoder, handle func(realtimeinput.Message)) (CatchUpReader, error)

// The results a catch-up comes to (alarmd_realtime_catchups_total). The set is closed.
const (
	// CatchUpDone: every partition read up to where the group registered.
	CatchUpDone = "done"
	// CatchUpFailed: a partition not read up to it - its placing failed, or the client closed it - or the catch-up not
	// opened; what it did not read is a coverage gap of the group.
	CatchUpFailed = "failed"
	// CatchUpReleased: the group let go of before its catch-up was done.
	CatchUpReleased = "released"
)

// CatchUpResults is the closed set of catch-up results.
func CatchUpResults() []string { return []string{CatchUpDone, CatchUpFailed, CatchUpReleased} }

// CoverageGapLine is a coverage gap a group carried in as it was taken over: what its catch-up could not read of a
// partition, the data the topic no longer held or the catch-up failed on (alarmd_realtime_coverage_gaps_total).
type CoverageGapLine struct {
	QueryGroup execution.QueryGroupIdentity
	Partition  int32
	From, To   time.Time
}

// OpenReader opens a reader of cluster's topic, its partitions placed by from as it reads them, handing each message to
// handle from one goroutine per partition.
type OpenReader func(cluster, topic string, from func() time.Time, decode realtimeinput.Decoder, handle func(realtimeinput.Message)) (TopicReader, error)

// Admission is the worker's admission chain (admission.Chain): the CMDB facts a point's series is enriched with and the
// filters its group's target is judged by.
type Admission interface {
	PrimeFor(ctx context.Context, tenant string)
	EnrichFor(tenant string, dimensions map[string]json.RawMessage) admission.Facts
	Admit(plan admission.PlanContext, facts *admission.Facts) (bool, string, string)
}

// Periods is the period source (realtimeperiod.Source), let go of a group as its buckets are.
type Periods interface {
	Release(queryGroup execution.QueryGroupIdentity)
}

// FrozenPlanAt is the Slot of a group evaluated at evaluation as its Runner would freeze it now: its contract and
// frozen Plan.
type FrozenPlanAt func(ctx context.Context, queryGroup execution.QueryGroupIdentity, evaluation execution.EvaluationTime) (
	execution.FrozenExecutionContractRef, access.FrozenPlan, error)

// defaultPrimeTimeout bounds the wait for a tenant's CMDB facts before a group is held.
const defaultPrimeTimeout = 10 * time.Second

// defaultFreshness is how recently a partition's high watermark must have been confirmed for it to read caught up.
const defaultFreshness = 30 * time.Second

// maxCatchUps is how many catch-ups a topic runs at once; more wait their turn.
const maxCatchUps = 2

// defaultRecheckInterval is how long a settled holding goes with no Slot of its group compared with it before the
// runtime reads the Plan its next Slot would freeze and compares that.
const defaultRecheckInterval = time.Minute

// Config is what the runtime holds by.
type Config struct {
	Buckets *realtimeperiod.PeriodBuckets
	Periods Periods
	// NextSlot is the group's Progress' next Slot.
	NextSlot     func(ctx context.Context, queryGroup execution.QueryGroupIdentity) (execution.EvaluationTime, error)
	FrozenPlanAt FrozenPlanAt
	// Detect is the worker's detection, each held Plan's points judged by it (realtimeperiod.DetectJudge).
	Detect     *detect.Evaluator
	Admission  Admission
	OpenReader OpenReader
	// OpenCatchUp opens the catch-up of a group taken over while its topic's reader reads ahead of it.
	OpenCatchUp OpenCatchUp
	// Freshness is how recently a partition's high watermark must have been confirmed for it to read caught up; zero
	// is defaultFreshness. The readers' partitions are refreshed well within it.
	Freshness time.Duration
	// Counts counts a row that projects to no point, beside the readers' own counts; nil is a counts of its own.
	Counts *realtimeinput.Counts
	// Share is the bytes of the group's buckets, from the worker's retained pool.
	Share func(queryGroup execution.QueryGroupIdentity) uint64
	// SeriesPlanBound is how many (series, Plan) records a Slot of the group fits in its share, the bound its buckets
	// are held under beside Share (realtimeperiod.WithSeriesPlanBound, 016 B9 section 3); read before each Hold, so a
	// bound that moves is the group's from its next. Nil holds by Share alone.
	SeriesPlanBound func(queryGroup execution.QueryGroupIdentity) uint64
	// PrimeTimeout bounds the wait for a tenant's CMDB facts; zero is defaultPrimeTimeout.
	PrimeTimeout time.Duration
	// Clusters says whether the worker is configured with a cluster, by the name a channel record gives it; a group
	// whose input is on another is refused (ErrClusterUnconfigured). Nil is every cluster.
	Clusters func(cluster string) bool
	// RefreshInterval is how often Run refreshes each topic's shared reader; zero is a third of Freshness, so a
	// partition's end is confirmed three times within it.
	RefreshInterval time.Duration
	// RecheckInterval is how long a settled holding goes with no Slot compared with it before Run compares the Plan its
	// next Slot would freeze; zero is defaultRecheckInterval.
	RecheckInterval time.Duration
	// Wait waits between a step's tries, attempt counting from one; it returns ctx's error when the holding is let
	// go of. Nil is backoff.
	Wait func(ctx context.Context, attempt int) error
	// Observe hooks; each optional.
	ObserveHold    func(result string)
	ObservePoint   func(outcome string)
	ObserveWaiting func(Waiting)
	ObserveHeld    func(HeldLine)
	ObserveRefused func(Refused)
	ObserveCatchUp func(result string)
	ObserveGap     func(CoverageGapLine)
	ObserveRefresh func(result string)
	// ObserveSaltWiden counts a piece of a group split by salt reading more than its own partitions, by why
	// (SaltWidenReasons).
	ObserveSaltWiden func(reason string)
	// Now is the clock; zero is time.Now.
	Now func() time.Time
}

// Runtime is a worker's realtime input runtime.
type Runtime struct {
	config Config
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	// mu orders a holding's Hold and its publishing to its topic against its Released, and guards groups and topics.
	// A reader's handle never takes it: it reads its topic's groups from their snapshot.
	mu     sync.Mutex
	closed bool
	groups map[execution.QueryGroupIdentity]*holding
	// scopeRejected is each group's points its space filter turned away (noteScopeRejected): *scopeRejectedCounts by
	// group, read by Census for the groups held.
	scopeRejected sync.Map
	topics        map[topicKey]*topic
}

// holding is one holding of a group: the lifecycle it was held under, how its retries are cancelled, and where it
// was published once held.
type holding struct {
	lifecycle Lifecycle
	ctx       context.Context
	cancel    context.CancelFunc
	topic     *topic
	// What the holding came to, under the runtime's lock: settled once it is held, refused or reads no realtime input;
	// held for the first; mark the Plans it came to that for (holdingMark), what a Slot of its group is compared with;
	// refusal why it was refused, a refusal detail; comparedAt when a Slot or the runtime last compared it; revising
	// while it is held again in place.
	settled    bool
	held       bool
	mark       string
	refusal    string
	comparedAt time.Time
	revising   bool
	// waiting is the step a holding not settled yet is tried again at (Steps), empty before its first retry.
	waiting string
}

// outcome is what a holding came to: its result, the line of a group held, the Plans it came to it for, and why it
// was refused.
type outcome struct {
	result  string
	line    *HeldLine
	mark    string
	refusal string
}

type topicKey struct{ cluster, topic string }

// topic is one topic its groups read, and its shared reader.
type topic struct {
	key  topicKey
	kind string
	// open orders opening its reader, registering a group with it and closing it, one at a time: a group registers
	// with the reader it found open, never with one closed under it.
	open   sync.Mutex
	reader TopicReader
	// shared is reader, read by a group's progress without waiting on open.
	shared atomic.Pointer[sharedReader]
	// groups is the groups the reader hands its messages to, and the metrics they read, replaced whole under the
	// runtime's lock.
	groups atomic.Pointer[readers]
	// running and waiting are the topic's catch-ups: those reading, at most maxCatchUps, and those waiting their turn.
	// Under the runtime's lock.
	running int
	waiting []*catchUp
	// partitions is the P of the last group split by salt put on the topic in this process, zero for none: what a
	// piece put on it next knows the rows of its salts were written by (016 section 4). Under the runtime's lock.
	partitions int32
	// salted and unsalted are the rows its readers handed over with a bk_salt and without, since the process started.
	salted, unsalted atomic.Uint64
	// schemas are the schemas its messages were written by, for its metric fields (MetricFields).
	schemas metricSchemas
}

// metricSchemas is the schemas a host basic topic's messages were written by, over the window now and the one before
// (MetricFieldsWindow): a window ends once MetricFieldsWindow has passed since it began, the one before it then
// forgotten. A window over with no message read begins again instead: a quiet stretch keeps the schemas read last, so
// the first message after it is read beside them, not in their place.
type metricSchemas struct {
	mu                sync.Mutex
	began             time.Time
	current, previous map[*realtimeinput.BasereportSchema]struct{}
}

// saw takes a message's schema, read at now.
func (schemas *metricSchemas) saw(schema *realtimeinput.BasereportSchema, now time.Time) {
	schemas.mu.Lock()
	defer schemas.mu.Unlock()
	schemas.turn(now)
	if schemas.current == nil {
		schemas.current = map[*realtimeinput.BasereportSchema]struct{}{}
	}
	schemas.current[schema] = struct{}{}
}

// turn ends the window now if it is over. Under the lock.
func (schemas *metricSchemas) turn(now time.Time) {
	switch {
	case schemas.began.IsZero():
		schemas.began = now
	case now.Sub(schemas.began) < MetricFieldsWindow:
	case len(schemas.current) == 0:
		schemas.began = now
	default:
		schemas.previous, schemas.current, schemas.began = schemas.current, nil, now
	}
}

// fields is the fields every schema of the two windows reads as a metric, sorted; false before a schema is read.
func (schemas *metricSchemas) fields(now time.Time) ([]string, bool) {
	schemas.mu.Lock()
	defer schemas.mu.Unlock()
	schemas.turn(now)
	var common map[string]int
	read := 0
	for _, window := range []map[*realtimeinput.BasereportSchema]struct{}{schemas.previous, schemas.current} {
		for schema := range window {
			if common == nil {
				common = make(map[string]int, len(schema.MetricFields))
			}
			read++
			for _, field := range schema.MetricFields {
				common[field]++
			}
		}
	}
	if read == 0 {
		return nil, false
	}
	// A schema of both windows is counted twice: a field is every schema's where it is counted as often as they are.
	fields := []string{}
	for field, count := range common {
		if count == read {
			fields = append(fields, field)
		}
	}
	sort.Strings(fields)
	return fields, true
}

// TopicSalt is what the runtime read of a topic, for the Leader to split a group by salt on (016 section 4): the
// partitions its shared reader lists, and the rows handed over with a salt and without, since the process started.
type TopicSalt struct {
	Cluster    string
	Topic      string
	Partitions int32
	Salted     uint64
	Unsalted   uint64
}

// MetricFieldsWindow is the window a host basic topic's metric fields are read over: a field is one while every schema
// seen in the last window and the one before reads it as a metric, so schemas that take turns on a topic leave out
// what any of them cannot give, and a schema put right has a whole window clean before its field is one again. A
// Leader reads the workers' registrations once a source round, a minute.
const MetricFieldsWindow = time.Minute

// MetricFieldsMax is the most metric fields a topic is reported with: more are not reported
// (ownership.RealtimeMetricFieldsTooMany).
const MetricFieldsMax = 512

// TopicMetricFields is what the runtime read of a host basic topic's schemas (MetricFieldsWindow): the fields every one
// reads as a metric, sorted, or why none are reported - Omitted, too many.
type TopicMetricFields struct {
	Cluster string
	Topic   string
	Fields  []string
	Omitted string
}

// MetricFields is, for each host basic topic the runtime has read a message of, the fields its schemas read as a
// metric (TopicMetricFields), by cluster and topic.
func (runtime *Runtime) MetricFields() []TopicMetricFields {
	runtime.mu.Lock()
	reads := make([]*topic, 0, len(runtime.topics))
	for _, read := range runtime.topics {
		if read.kind == contract.RealtimeSourceBasereport {
			reads = append(reads, read)
		}
	}
	runtime.mu.Unlock()
	now := runtime.config.Now()
	var out []TopicMetricFields
	for _, read := range reads {
		fields, known := read.schemas.fields(now)
		if !known {
			continue
		}
		reading := TopicMetricFields{Cluster: read.key.cluster, Topic: read.key.topic, Fields: fields}
		if len(fields) > MetricFieldsMax {
			reading.Fields, reading.Omitted = nil, ownership.RealtimeMetricFieldsTooMany
		}
		out = append(out, reading)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Cluster != out[j].Cluster {
			return out[i].Cluster < out[j].Cluster
		}
		return out[i].Topic < out[j].Topic
	})
	return out
}

// SaltReadings is what the runtime read of each topic it reads, by cluster and topic.
func (runtime *Runtime) SaltReadings() []TopicSalt {
	runtime.mu.Lock()
	reads := make([]*topic, 0, len(runtime.topics))
	for _, read := range runtime.topics {
		reads = append(reads, read)
	}
	runtime.mu.Unlock()
	out := make([]TopicSalt, 0, len(reads))
	for _, read := range reads {
		reading := TopicSalt{Cluster: read.key.cluster, Topic: read.key.topic, Salted: read.salted.Load(),
			Unsalted: read.unsalted.Load()}
		if shared := read.shared.Load(); shared != nil {
			reading.Partitions = shared.ListedPartitions()
		}
		out = append(out, reading)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Cluster != out[j].Cluster {
			return out[i].Cluster < out[j].Cluster
		}
		return out[i].Topic < out[j].Topic
	})
	return out
}

type sharedReader struct{ TopicReader }

// readers is the groups a topic's reader hands its messages to, and every metric one of them reads: a row of a metric
// none reads is counted and goes no further, never projected. dispatch is the groups as its points are handed out: a
// group that is no piece on its own, the pieces of a split group held here together (016 B9 section 5).
type readers struct {
	groups   []*heldGroup
	metrics  map[string]struct{}
	dispatch []dispatched
}

// dispatched is one entry a topic's points are handed to: a group that is no piece, or the pieces of one split group
// held here by index, of count, split by dimension, a point's piece found once for them all.
type dispatched struct {
	group     *heldGroup
	dimension string
	count     int
	pieces    map[int]*heldGroup
}

// decoderOf is how a topic of kind is decoded for the readers on gives at each message: a host basic table's by its
// schema (realtimeinput.DecodeBasereport), for the fields those readers read, which is what most of its wide rows are
// skipped by; every other kind's as inner messages.
func decoderOf(kind string, on func() *readers, seen func(*realtimeinput.BasereportSchema)) realtimeinput.Decoder {
	if kind != contract.RealtimeSourceBasereport {
		return realtimeinput.InnerDecoder
	}
	return realtimeinput.Decoder{Name: realtimeinput.DecoderBasereport, Decode: func(value []byte) ([]realtimeinput.Row, error) {
		readers := on()
		return realtimeinput.DecodeBasereportSeen(value, func(field string) bool {
			if readers == nil {
				return false
			}
			_, referenced := readers.metrics[field]
			return referenced
		}, seen)
	}}
}

// sawSchema is what a decoder of read tells the schema of each message it reads to (metricSchemas).
func (runtime *Runtime) sawSchema(read *topic) func(*realtimeinput.BasereportSchema) {
	return func(schema *realtimeinput.BasereportSchema) { read.schemas.saw(schema, runtime.config.Now()) }
}

// partitions is the partitions the groups read, for their topic's shared reader (TopicReader.SetPartitions): those of
// each piece of a group split by salt (heldGroup.partitions), and nil - every one - where a group reads them all.
func (on *readers) partitions() map[int32]bool {
	if len(on.groups) == 0 {
		return nil
	}
	want := map[int32]bool{}
	for _, group := range on.groups {
		own := group.partitions()
		if own == nil {
			return nil
		}
		for _, partition := range own {
			want[partition] = true
		}
	}
	return want
}

// partitions is the partitions of its topic a group reads: for a piece of a group split by salt whose topic's
// partitions it knows, those its salts are written to (execution.SaltPartitions), and in its widening window every
// partition, or another P's of its salts beside; nil - every one - for any other.
func (group *heldGroup) partitions() []int32 {
	if group.piece.Dimension != execution.SaltDimension || group.facts.Realtime == nil {
		return nil
	}
	own := execution.SaltPartitions(group.piece.Index, group.piece.Count, int(group.facts.Realtime.Partitions))
	if own == nil {
		return nil
	}
	group.mu.Lock()
	widen := group.widen
	var whole bool
	var extra []int32
	if widen != nil && !widen.ended {
		whole, extra = widen.whole, widen.extra
	}
	group.mu.Unlock()
	if whole {
		return nil
	}
	if len(extra) == 0 {
		return own
	}
	union := append(append([]int32(nil), own...), extra...)
	slices.Sort(union)
	return slices.Compact(union)
}

// widen opens group's window of reading more than its own partitions as it is put on read (016 section 4): a piece of
// a group split by salt reads every partition when the process knows no P of the topic before - the rows of its
// salts may sit in any partition the writer used, and Kafka's partitions are only ever added to - and the previous
// P's partitions of its salts beside its own when it knows another; reading more is read only, never claimed, since a
// piece claims its own salts alone (pieceOf). A piece put on a topic of its own P, or that has a window from its
// holding before, opens none. Called under the runtime's lock.
func (runtime *Runtime) widen(read *topic, group *heldGroup) {
	if group.partitions() == nil || group.widen != nil {
		if p := group.facts.Realtime; group.piece.Dimension == execution.SaltDimension && p != nil && p.Partitions > 0 {
			read.partitions = p.Partitions
		}
		return
	}
	partitions := group.facts.Realtime.Partitions
	previous := read.partitions
	read.partitions = partitions
	switch {
	case previous == 0:
		group.widen = &saltWiden{since: runtime.config.Now(), whole: true}
		runtime.observeSaltWiden(SaltWidenWholeTopic)
	case previous != partitions:
		group.widen = &saltWiden{since: runtime.config.Now(),
			extra: execution.SaltPartitions(group.piece.Index, group.piece.Count, int(previous))}
		runtime.observeSaltWiden(SaltWidenPreviousPartitions)
	}
}

// narrow ends the widening window of each piece on read whose group has committed past the window: every period
// starting before it closed, what the extra partitions held of it read.
func (runtime *Runtime) narrow(read *topic) {
	for _, group := range read.groups.Load().groups {
		group.mu.Lock()
		widen := group.widen
		group.mu.Unlock()
		if widen == nil {
			continue
		}
		from, held := runtime.config.Buckets.UncommittedFrom(group.queryGroup)
		group.mu.Lock()
		if held && !widen.ended && !from.Before(widen.since.Add(saltWidenWindow)) {
			widen.ended = true
		}
		group.mu.Unlock()
	}
}

// checkWholeTopic compares, once a window, the partitions the shared reader lists with the P of each piece reading the
// whole topic for its window, counting partitions_mismatch where they differ: a topic whose partitions were added to
// as the process started.
func (runtime *Runtime) checkWholeTopic(read *topic, shared TopicReader) {
	var listed int
	for _, group := range read.groups.Load().groups {
		group.mu.Lock()
		widen := group.widen
		check := widen != nil && widen.whole && !widen.ended && !widen.checked
		if check {
			widen.checked = true
		}
		group.mu.Unlock()
		if !check {
			continue
		}
		if listed == 0 {
			listed = len(shared.Progress(runtime.config.Now(), runtime.config.Freshness))
		}
		if listed > 0 && int32(listed) != group.facts.Realtime.Partitions {
			runtime.observeSaltWiden(SaltWidenPartitionsMismatch)
		}
	}
}

func (runtime *Runtime) observeSaltWiden(reason string) {
	if runtime.config.ObserveSaltWiden != nil {
		runtime.config.ObserveSaltWiden(reason)
	}
}

// readersOf is the readers of groups: the metrics they read, and the dispatch of their points.
func readersOf(groups []*heldGroup) *readers {
	on := &readers{groups: groups, metrics: map[string]struct{}{}}
	splits := map[string]int{}
	for _, group := range groups {
		for metric := range group.byMetric {
			on.metrics[metric] = struct{}{}
		}
		if group.split == "" {
			on.dispatch = append(on.dispatch, dispatched{group: group})
			continue
		}
		at, seen := splits[group.split]
		if !seen {
			at = len(on.dispatch)
			splits[group.split] = at
			on.dispatch = append(on.dispatch, dispatched{dimension: group.piece.Dimension, count: group.piece.Count,
				pieces: map[int]*heldGroup{}})
		}
		on.dispatch[at].pieces[group.piece.Index] = group
	}
	return on
}

// heldGroup is a group as its points are routed: its Plans by the metric they read. A piece of a split group names the
// split group - its Plans, the same in each piece, and how many pieces - its place in it, and the facts its points'
// series are derived by (016 B9 section 4); a group that is no piece names none.
type heldGroup struct {
	split           string
	piece           execution.ShardRef
	facts           execution.QueryPlanFacts
	queryGroup      execution.QueryGroupIdentity
	uncommittedFrom time.Time
	byMetric        map[string][]*heldPlan
	// catchUp is its catch-up, set before it is published on a topic its reader already reads; nil otherwise.
	catchUp *catchUp
	// carried are the coverage gaps its catch-up left it, and carriedDecode the decode gaps of what its catch-up read,
	// by partition; a refresh lets go of the decode gaps it has committed past.
	mu            sync.Mutex
	carried       map[int32][]realtimeinput.CoverageGap
	carriedDecode map[int32][]realtimeinput.CoverageGap
	// widen is its window of reading more than its own partitions, a piece of a group split by salt; nil for none.
	widen *saltWiden
}

// catchUp is a group's catch-up (016 B6 section 3): from its start, up to where each partition stood as it registered
// with the shared reader. Until each partition is read the group's progress of it is the catch-up's, never caught up,
// so its periods do not close by the watermark of the shared reader, which is ahead.
type catchUp struct {
	group *heldGroup
	from  time.Time
	// ctx is the holding's: a group let go of lets go of its catch-up.
	ctx context.Context

	mu sync.Mutex
	// stops is where each partition stood as the group registered; nil while it registers, when none of the shared
	// reader's progress is the group's yet.
	stops  map[int32]realtimeinput.Position
	reader CatchUpReader
	// ended says its gaps are the group's carried ones, and its reader is let go of.
	ended bool
}

// heldPlan is a Plan as its points are admitted: the facts its dimensions are read by, the item's conditions its
// series is judged by, and the target context the admission chain judges what the point stream can decide of it.
type heldPlan struct {
	identity   execution.PlanIdentity
	facts      execution.QueryPlanFacts
	conditions *admission.RealtimeConditions
	// scope is the item's space filter (contract.RealtimeItemV2.Scope); nil passes every point.
	scope  *admission.RealtimeScope
	target admission.PlanContext
}

// New is a runtime holding nothing.
func New(config Config) (*Runtime, error) {
	if config.Buckets == nil || config.Periods == nil || config.NextSlot == nil || config.FrozenPlanAt == nil ||
		config.Detect == nil || config.Admission == nil || config.OpenReader == nil || config.OpenCatchUp == nil ||
		config.Share == nil {
		return nil, errors.New("alarmd realtimeruntime: needs its buckets, periods, progress, frozen Plans, detection, " +
			"admission, readers, catch-ups and share")
	}
	if config.Freshness <= 0 {
		config.Freshness = defaultFreshness
	}
	if config.Counts == nil {
		config.Counts = realtimeinput.NewCounts()
	}
	if config.PrimeTimeout <= 0 {
		config.PrimeTimeout = defaultPrimeTimeout
	}
	if config.Wait == nil {
		config.Wait = backoff
	}
	if config.Now == nil {
		config.Now = time.Now
	}
	if config.RefreshInterval <= 0 {
		config.RefreshInterval = config.Freshness / 3
	}
	if config.RecheckInterval <= 0 {
		config.RecheckInterval = defaultRecheckInterval
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Runtime{config: config, ctx: ctx, cancel: cancel, groups: map[execution.QueryGroupIdentity]*holding{},
		topics: map[topicKey]*topic{}}, nil
}

// Held holds queryGroup as the worker starts its Runner under lifecycle, in a goroutine of its own: its buckets from the
// period its Progress' next Slot reads, and its topic read for it. A holding of the group before it is superseded.
func (runtime *Runtime) Held(queryGroup execution.QueryGroupIdentity, lifecycle Lifecycle) {
	runtime.mu.Lock()
	if runtime.closed {
		runtime.mu.Unlock()
		return
	}
	previous := runtime.groups[queryGroup]
	runtime.startLocked(queryGroup, lifecycle, previous, false)
	runtime.mu.Unlock()
	if previous != nil {
		runtime.observeHold(HoldHeldAgain)
	}
}

// startLocked holds queryGroup under lifecycle in a goroutine of its own, in place of previous; revised counts it
// there, before what it comes to. Called under the runtime's lock, so a Released after it lets go of this holding,
// and one before it is never undone by it.
func (runtime *Runtime) startLocked(queryGroup execution.QueryGroupIdentity, lifecycle Lifecycle, previous *holding,
	revised bool) {
	ctx, cancel := context.WithCancel(runtime.ctx)
	current := &holding{lifecycle: lifecycle, ctx: ctx, cancel: cancel}
	if previous != nil {
		// Held again without being let go of: the holding before stops, but its place on its topic is this one's - it
		// keeps the group's points until this one is held and takes it, or lets go of it should this one not be held.
		// A point dropped meanwhile would be a series short in a period handed over whole.
		previous.cancel()
		current.topic = previous.topic
	}
	runtime.groups[queryGroup] = current
	runtime.wg.Add(1)
	go func() {
		defer runtime.wg.Done()
		if revised {
			runtime.observeHold(HoldRevised)
		}
		// Not cancelled as the holding is held: its catch-up reads under it until the group is let go of
		// (Released), or the runtime closes.
		runtime.hold(ctx, queryGroup, current)
	}()
}

// Released lets go of queryGroup's holding under lifecycle, as the worker lets go of the group: its retries cancelled,
// its topic no longer handing it points, its buckets and its periods let go of. A Released for another lifecycle than
// the group's current one lets go of nothing. A topic no group reads any more is let go of with it, its reader closed
// in the background.
func (runtime *Runtime) Released(queryGroup execution.QueryGroupIdentity, lifecycle Lifecycle) {
	runtime.mu.Lock()
	current := runtime.groups[queryGroup]
	if current == nil || current.lifecycle != lifecycle {
		runtime.mu.Unlock()
		return
	}
	delete(runtime.groups, queryGroup)
	current.cancel()
	var unread *topic
	if current.topic != nil {
		unread = runtime.unpublish(current.topic, queryGroup)
	}
	// Under the lock: a group held again after this cannot have its new buckets let go of here.
	runtime.config.Buckets.Release(queryGroup)
	runtime.config.Periods.Release(queryGroup)
	runtime.mu.Unlock()
	runtime.observeHold(HoldReleased)
	if unread != nil {
		go runtime.closeReader(unread)
	}
}

// SlotFrozen compares a realtime Slot's frozen Plan with what its group's settled holding came to, and holds the group
// again when it is not the same (realtimeperiod.Holdings): on the topic it is held on, in place - its buckets held for
// the Plans the Slot froze and its routing replaced, no registering again and no catch-up, for it has been handed
// every point all along - and otherwise anew, as Held does. A group whose catch-up still reads is held again once it
// is done: the catch-up routes by the Plans it was registered for. It reads no store.
//
// Only a Slot of the lifecycle the group is held under is compared, by the lifecycle its ctx carries
// (WithLifecycle): a Slot of a Runner let go of - still running as its lease was lost, the group since taken again -
// froze its Plan before, and comparing it would hold the group back again for that Plan, and the next Slot forward
// again, each time reading the open periods plan_changed. A Slot carrying no lifecycle is not compared.
func (runtime *Runtime) SlotFrozen(ctx context.Context, queryGroup execution.QueryGroupIdentity,
	contractRef execution.FrozenExecutionContractRef, frozen access.FrozenPlan) {
	if lifecycle, ok := LifecycleOf(ctx); ok {
		runtime.compare(queryGroup, lifecycle, contractRef, frozen)
	}
}

// compare compares a Slot's frozen Plan with queryGroup's settled holding under lifecycle, as SlotFrozen says.
func (runtime *Runtime) compare(queryGroup execution.QueryGroupIdentity, lifecycle Lifecycle,
	contractRef execution.FrozenExecutionContractRef, frozen access.FrozenPlan) {
	mark := holdingMark(contractRef, frozen)
	input, err := realtimeperiod.SlotInputOf(contractRef, frozen)
	inPlace := err == nil && realtimeperiod.ReadsRealtime(frozen)
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	current := runtime.groups[queryGroup]
	if runtime.closed || current == nil || current.lifecycle != lifecycle || !current.settled || current.revising {
		return
	}
	current.comparedAt = runtime.config.Now()
	if current.mark == mark {
		return
	}
	read := current.topic
	if inPlace && current.held && read != nil && read.key == (topicKey{cluster: input.Input.Cluster, topic: input.Input.Topic}) {
		if read.group(queryGroup).catchingUp() {
			return
		}
		current.revising = true
		runtime.wg.Add(1)
		go func() {
			defer runtime.wg.Done()
			runtime.observeHold(HoldRevised)
			runtime.revise(queryGroup, current, frozen, input, mark)
		}()
		return
	}
	runtime.startLocked(queryGroup, current.lifecycle, current, true)
}

type lifecycleKey struct{}

// WithLifecycle is ctx carrying the lifecycle of the Runner a Slot runs under: what the Slot's frozen Plan is compared
// with is that lifecycle's holding of its group, and no later one's.
func WithLifecycle(ctx context.Context, lifecycle Lifecycle) context.Context {
	return context.WithValue(ctx, lifecycleKey{}, lifecycle)
}

// LifecycleOf is the lifecycle ctx carries (WithLifecycle); false when it carries none.
func LifecycleOf(ctx context.Context) (Lifecycle, bool) {
	lifecycle, ok := ctx.Value(lifecycleKey{}).(Lifecycle)
	return lifecycle, ok
}

// Refusal is why queryGroup's settled holding was refused, a refusal detail (realtimeperiod.Holdings); false while it
// was not, or is not settled yet.
func (runtime *Runtime) Refusal(queryGroup execution.QueryGroupIdentity) (string, bool) {
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	current := runtime.groups[queryGroup]
	if current == nil || !current.settled || current.refusal == "" {
		return "", false
	}
	return current.refusal, true
}

// Census is the runtime's holdings at one time (016 B8 section 5): how many are held, how many are not settled yet -
// by the step each is tried again at, Starting for those not tried again yet - how many read no realtime input, and
// the refused ones by group with their detail.
type Census struct {
	Held        int
	Starting    int
	Waiting     map[string]int
	NotRealtime int
	Refused     map[execution.QueryGroupIdentity]string
	// ScopeRejected is, for each group held whose space filter has turned a point away, how many (016 B15).
	ScopeRejected map[execution.QueryGroupIdentity]ScopeRejected
}

// Census counts the runtime's holdings now.
func (runtime *Runtime) Census() Census {
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	census := Census{Waiting: map[string]int{}, Refused: map[execution.QueryGroupIdentity]string{}}
	for queryGroup, current := range runtime.groups {
		switch {
		case current.settled && current.held:
			census.Held++
			if counts, found := runtime.scopeRejected.Load(queryGroup); found {
				held := counts.(*scopeRejectedCounts)
				if census.ScopeRejected == nil {
					census.ScopeRejected = map[execution.QueryGroupIdentity]ScopeRejected{}
				}
				census.ScopeRejected[queryGroup] = ScopeRejected{Points: held.points.Load(), LabelMissing: held.labelMissing.Load()}
			}
		case current.settled && current.refusal != "":
			census.Refused[queryGroup] = current.refusal
		case current.settled:
			census.NotRealtime++
		case current.waiting != "":
			census.Waiting[current.waiting]++
		default:
			census.Starting++
		}
	}
	return census
}

// Recheck compares, for each settled holding no Slot compared with within RecheckInterval - its group running none -
// the Plan its next Slot would freeze, as SlotFrozen does. Those two reads are the only store reads a holding is
// compared by; a group whose Slots run is compared by them and reads nothing here.
func (runtime *Runtime) Recheck(ctx context.Context) {
	now := runtime.config.Now()
	due := map[execution.QueryGroupIdentity]Lifecycle{}
	runtime.mu.Lock()
	for queryGroup, current := range runtime.groups {
		if current.settled && !current.revising && now.Sub(current.comparedAt) >= runtime.config.RecheckInterval {
			due[queryGroup] = current.lifecycle
		}
	}
	runtime.mu.Unlock()
	for queryGroup, lifecycle := range due {
		next, err := runtime.config.NextSlot(ctx, queryGroup)
		if err != nil {
			runtime.observeHold(HoldProgressUnread)
			continue
		}
		contractRef, frozen, err := runtime.config.FrozenPlanAt(ctx, queryGroup, next)
		if err != nil {
			runtime.observeHold(HoldPlansUnread)
			continue
		}
		runtime.compare(queryGroup, lifecycle, contractRef, frozen)
	}
}

// Refresh refreshes each topic's shared reader once, outside the runtime's lock, and counts how each went.
func (runtime *Runtime) Refresh() {
	runtime.mu.Lock()
	reads := make([]*topic, 0, len(runtime.topics))
	for _, read := range runtime.topics {
		reads = append(reads, read)
	}
	runtime.mu.Unlock()
	for _, read := range reads {
		shared := read.shared.Load()
		if shared == nil {
			continue
		}
		result := RefreshOK
		runtime.narrow(read)
		shared.SetPartitions(read.groups.Load().partitions())
		if err := shared.RefreshPartitions(); err != nil {
			result = RefreshFailed
		}
		runtime.checkWholeTopic(read, shared)
		runtime.forgetDecodeGaps(read, shared)
		if runtime.config.ObserveRefresh != nil {
			runtime.config.ObserveRefresh(result)
		}
	}
}

// DecodeFailing is the runtime's topics failing to decode now, by cluster and topic: what the worker reports, so the
// Leader polls their items (016 section 5.6).
func (runtime *Runtime) DecodeFailing() []TopicDecodeFailing {
	runtime.mu.Lock()
	reads := make([]*topic, 0, len(runtime.topics))
	for _, read := range runtime.topics {
		reads = append(reads, read)
	}
	runtime.mu.Unlock()
	now := runtime.config.Now()
	var out []TopicDecodeFailing
	for _, read := range reads {
		shared := read.shared.Load()
		if shared == nil {
			continue
		}
		if failing, past := shared.DecodeFailing(now); past {
			out = append(out, TopicDecodeFailing{Cluster: read.key.cluster, Topic: read.key.topic, DecodeFailing: failing})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Cluster != out[j].Cluster {
			return out[i].Cluster < out[j].Cluster
		}
		return out[i].Topic < out[j].Topic
	})
	return out
}

// forgetDecodeGaps lets the shared reader of read go of its decode gaps that ended at or before the first period not
// committed of the groups reading it, the earliest of them, and each group go of its carried ones that ended at or before
// its own: none can be within a period still to be read. A group the buckets do not hold - let go of there as it is let
// go of here, the groups read before - counts from the period its holding read from, and keeps its carried gaps.
func (runtime *Runtime) forgetDecodeGaps(read *topic, shared TopicReader) {
	var earliest time.Time
	for _, group := range read.groups.Load().groups {
		from, held := runtime.config.Buckets.UncommittedFrom(group.queryGroup)
		if !held {
			from = group.uncommittedFrom
		}
		if earliest.IsZero() || from.Before(earliest) {
			earliest = from
		}
		if !held {
			continue
		}
		group.mu.Lock()
		for partition, gaps := range group.carriedDecode {
			if gaps = realtimeinput.ForgetGaps(gaps, from); len(gaps) == 0 {
				delete(group.carriedDecode, partition)
			} else {
				group.carriedDecode[partition] = gaps
			}
		}
		group.mu.Unlock()
	}
	if !earliest.IsZero() {
		shared.ForgetDecodeGaps(earliest)
	}
}

// copiedGaps is a copy of gaps, by partition; nil for none.
func copiedGaps(gaps map[int32][]realtimeinput.CoverageGap) map[int32][]realtimeinput.CoverageGap {
	if len(gaps) == 0 {
		return nil
	}
	out := make(map[int32][]realtimeinput.CoverageGap, len(gaps))
	for partition, list := range gaps {
		out[partition] = append([]realtimeinput.CoverageGap(nil), list...)
	}
	return out
}

// Run refreshes the readers every RefreshInterval and compares the holdings no Slot compared with, a quarter of
// RecheckInterval apart so none goes much past it, until ctx is done or the runtime closes.
func (runtime *Runtime) Run(ctx context.Context) {
	refresh := time.NewTicker(runtime.config.RefreshInterval)
	defer refresh.Stop()
	recheck := time.NewTicker(max(runtime.config.RecheckInterval/4, time.Millisecond))
	defer recheck.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-runtime.ctx.Done():
			return
		case <-refresh.C:
			runtime.Refresh()
		case <-recheck.C:
			runtime.Recheck(ctx)
		}
	}
}

// revise holds queryGroup again in place for the Plans a Slot froze, on the topic current is held on: its buckets held
// for them from the period the Slot reads, and its routing replaced, the coverage gaps it carries kept. What it comes
// to settles current as a holding does.
func (runtime *Runtime) revise(queryGroup execution.QueryGroupIdentity, current *holding, frozen access.FrozenPlan,
	input realtimeperiod.SlotInput, mark string) {
	done := runtime.reviseSteps(queryGroup, current, frozen, input)
	done.mark = mark
	runtime.settle(queryGroup, current, done)
	runtime.observeHold(done.result)
	if done.line != nil && runtime.config.ObserveHeld != nil {
		runtime.config.ObserveHeld(*done.line)
	}
}

// seriesPlanBound is the bound queryGroup's buckets are held under beside its share (Config.SeriesPlanBound), none
// without one.
func (runtime *Runtime) seriesPlanBound(queryGroup execution.QueryGroupIdentity) []realtimeperiod.HoldOption {
	if runtime.config.SeriesPlanBound == nil {
		return nil
	}
	return []realtimeperiod.HoldOption{realtimeperiod.WithSeriesPlanBound(func() uint64 {
		return runtime.config.SeriesPlanBound(queryGroup)
	})}
}

func (runtime *Runtime) reviseSteps(queryGroup execution.QueryGroupIdentity, current *holding, frozen access.FrozenPlan,
	input realtimeperiod.SlotInput) outcome {
	plans, group, err := runtime.heldPlans(queryGroup, current.lifecycle, frozen, input)
	if err != nil {
		return runtime.refuse(queryGroup, err)
	}
	runtime.prime(current.ctx, queryGroup, frozen)
	share, bound := runtime.config.Share(queryGroup), runtime.seriesPlanBound(queryGroup)
	// Under the lock Released takes, as a holding's Hold is: a Released after this lets go of what it holds, and one
	// before it holds nothing.
	held, err := func() (*topic, error) {
		runtime.mu.Lock()
		defer runtime.mu.Unlock()
		read := current.topic
		if runtime.closed || runtime.groups[queryGroup] != current || read == nil || runtime.topics[read.key] != read {
			return nil, nil
		}
		// From the period the Slot reads, never before the one the group was held from: the Slot is its Progress' next
		// or one after it.
		before := read.group(queryGroup)
		if err := runtime.config.Buckets.Hold(queryGroup, plans, share, group.uncommittedFrom, bound...); err != nil {
			return nil, err
		}
		if before != nil {
			before.mu.Lock()
			group.carried, group.carriedDecode = copiedGaps(before.carried), copiedGaps(before.carriedDecode)
			group.widen = before.widen
			before.mu.Unlock()
		}
		read.put(queryGroup, group)
		return read, nil
	}()
	switch {
	case err != nil:
		return runtime.refuse(queryGroup, err)
	case held == nil:
		return outcome{result: HoldSuperseded}
	}
	return outcome{result: HoldHeld, line: &HeldLine{QueryGroup: queryGroup, Cluster: held.key.cluster, Topic: held.key.topic,
		Plans: len(plans), UncommittedFrom: group.uncommittedFrom}}
}

// holdingMark is what a holding is compared by, of the Plan a Slot freezes: whether it reads realtime input, and each
// Plan's held revision, query facts - its realtime input's cluster and topic among them - and target. Another of any
// of them is what the group is held again for: the revision is what its buckets' records are judged by, and the facts
// and target what its points are read, routed and admitted by. A realtime Query Group's Plans are each due at every
// Slot of it - one period, one alignment - so the Plans a Slot freezes are all of the group's.
func holdingMark(contractRef execution.FrozenExecutionContractRef, frozen access.FrozenPlan) string {
	if !realtimeperiod.ReadsRealtime(frozen) {
		return HoldNotRealtime
	}
	var mark strings.Builder
	input, inputErr := realtimeperiod.SlotInputOf(contractRef, frozen)
	for _, due := range frozen.DuePlans {
		revision, err := realtimeperiod.HeldRevision(due.CompiledPlan)
		if err != nil {
			revision = "unrevisioned"
		}
		var target []byte
		if due.CompiledPlan != nil {
			if scope := due.CompiledPlan.TargetScope(); scope != nil {
				target, _ = json.Marshal(scope)
			}
		}
		var facts execution.QueryRevision
		if inputErr == nil {
			facts = input.Facts[due.Identity].QueryRevision
		}
		fmt.Fprintf(&mark, "\x00%+v\x00%s\x00%s\x00%s", due.Identity, revision, facts, target)
	}
	return mark.String()
}

// unpublish takes queryGroup off read's groups, and when no group reads the topic any more takes the topic off the
// runtime and returns it, its reader to close (closeReader); nil when the topic is still read or no longer the
// runtime's. Called under the runtime's lock, so the next group to read the topic finds it read or gone, never
// closing under it.
func (runtime *Runtime) unpublish(read *topic, queryGroup execution.QueryGroupIdentity) *topic {
	read.put(queryGroup, nil)
	if len(read.groups.Load().groups) != 0 || runtime.topics[read.key] != read {
		return nil
	}
	delete(runtime.topics, read.key)
	if runtime.closed {
		return nil
	}
	runtime.wg.Add(1)
	return read
}

// closeReader closes the reader of a topic unpublish let go of: in the background, for a reader's close waits for its
// partitions, and the worker letting go of a group does not wait for it.
func (runtime *Runtime) closeReader(read *topic) {
	defer runtime.wg.Done()
	read.open.Lock()
	defer read.open.Unlock()
	if read.reader != nil {
		read.shared.Store(nil)
		_ = read.reader.Close()
		read.reader = nil
	}
}

// Close stops the runtime as the worker stops: its readers closed first, so nothing is filed after, then its holdings'
// retries cancelled.
func (runtime *Runtime) Close() error {
	runtime.mu.Lock()
	runtime.closed = true
	topics := make([]*topic, 0, len(runtime.topics))
	for _, read := range runtime.topics {
		topics = append(topics, read)
	}
	runtime.topics = map[topicKey]*topic{}
	runtime.mu.Unlock()
	var errs []error
	for _, read := range topics {
		read.open.Lock()
		if read.reader != nil {
			read.shared.Store(nil)
			errs = append(errs, read.reader.Close())
			read.reader = nil
		}
		read.open.Unlock()
	}
	// Catch-ups are readers too: closed before the holdings are let go of, nothing filed after.
	for _, read := range topics {
		for _, group := range read.groups.Load().groups {
			if group.catchUp != nil {
				group.catchUp.close()
			}
		}
	}
	runtime.cancel()
	runtime.wg.Wait()
	return errors.Join(errs...)
}

// hold holds queryGroup for current, and counts what it came to once it is settled.
func (runtime *Runtime) hold(ctx context.Context, queryGroup execution.QueryGroupIdentity, current *holding) {
	done := runtime.holdSteps(ctx, queryGroup, current)
	runtime.settle(queryGroup, current, done)
	runtime.observeHold(done.result)
	if done.line != nil && runtime.config.ObserveHeld != nil {
		runtime.config.ObserveHeld(*done.line)
	}
}

// settle keeps what current came to, when it is still the group's holding - no later holding took its place, and no
// Released let go of it - for its group's Slots to be compared with and asked of. A holding refused or reading no
// realtime input lets go of what it holds: its place on a topic, the one a holding before it had, and the buckets and
// periods it inherited, so its group's Slots read why rather than a period whose points stopped being filed, handed
// over whole. A holding let go of first holds nothing a later one does not.
func (runtime *Runtime) settle(queryGroup execution.QueryGroupIdentity, current *holding, done outcome) {
	runtime.mu.Lock()
	var unread *topic
	if runtime.groups[queryGroup] == current {
		current.revising, current.waiting = false, ""
		if done.result != HoldHeld && current.topic != nil {
			unread = runtime.unpublish(current.topic, queryGroup)
			current.topic = nil
		}
		switch done.result {
		case HoldHeld:
			current.settled, current.held, current.mark, current.refusal = true, true, done.mark, ""
			current.comparedAt = runtime.config.Now()
		case HoldRefused, HoldNotRealtime:
			runtime.config.Buckets.Release(queryGroup)
			runtime.config.Periods.Release(queryGroup)
			current.settled, current.held, current.mark, current.refusal = true, false, done.mark, done.refusal
			current.comparedAt = runtime.config.Now()
		}
	}
	runtime.mu.Unlock()
	if unread != nil {
		go runtime.closeReader(unread)
	}
}

// holdSteps reads where queryGroup's Progress stands and the Plan the Slot there would freeze, primes its tenants,
// holds its buckets and registers it with its topic's reader, each step tried again until it is read or the holding
// is let go of; what it came to, and the line of a group held.
func (runtime *Runtime) holdSteps(ctx context.Context, queryGroup execution.QueryGroupIdentity, current *holding) outcome {
	tries := map[string]*stepTries{}
	retry := func(step, result string, err error) bool {
		attempt := tries[step]
		if attempt == nil {
			attempt = &stepTries{since: runtime.config.Now()}
			tries[step] = attempt
		}
		attempt.n++
		runtime.mu.Lock()
		current.waiting = step
		runtime.mu.Unlock()
		runtime.observeHold(result)
		if attempt.n&(attempt.n-1) == 0 && runtime.config.ObserveWaiting != nil {
			runtime.config.ObserveWaiting(Waiting{QueryGroup: queryGroup, Step: step, Attempts: attempt.n, Since: attempt.since, Err: err})
		}
		return runtime.config.Wait(ctx, attempt.n) == nil
	}
	var (
		contractRef execution.FrozenExecutionContractRef
		frozen      access.FrozenPlan
	)
	for {
		next, err := runtime.config.NextSlot(ctx, queryGroup)
		if err != nil {
			if !retry(StepProgress, HoldProgressUnread, err) {
				return outcome{result: HoldSuperseded}
			}
			continue
		}
		contractRef, frozen, err = runtime.config.FrozenPlanAt(ctx, queryGroup, next)
		if err != nil {
			if !retry(StepPlans, HoldPlansUnread, err) {
				return outcome{result: HoldSuperseded}
			}
			continue
		}
		break
	}
	mark := holdingMark(contractRef, frozen)
	done := runtime.holdFrozen(ctx, queryGroup, current, contractRef, frozen, retry)
	done.mark = mark
	return done
}

// holdFrozen holds queryGroup for the Plan frozen, as holdSteps read it.
func (runtime *Runtime) holdFrozen(ctx context.Context, queryGroup execution.QueryGroupIdentity, current *holding,
	contractRef execution.FrozenExecutionContractRef, frozen access.FrozenPlan, retry func(step, result string, err error) bool) outcome {
	if !realtimeperiod.ReadsRealtime(frozen) {
		return outcome{result: HoldNotRealtime}
	}
	input, err := realtimeperiod.SlotInputOf(contractRef, frozen)
	if err != nil {
		return runtime.refuse(queryGroup, err)
	}
	if runtime.config.Clusters != nil && !runtime.config.Clusters(input.Input.Cluster) {
		return runtime.refuse(queryGroup, fmt.Errorf("%w: %q", ErrClusterUnconfigured, input.Input.Cluster))
	}
	plans, group, err := runtime.heldPlans(queryGroup, current.lifecycle, frozen, input)
	if err != nil {
		return runtime.refuse(queryGroup, err)
	}
	runtime.prime(ctx, queryGroup, frozen)
	// Read before the lock: a share that takes a lock of its own does not take it under the runtime's.
	share, bound := runtime.config.Share(queryGroup), runtime.seriesPlanBound(queryGroup)
	// The one check of the holding being let go of between reading its Plan and holding it: under the lock its
	// Released takes, so a Released after this lets go of what it holds, and one before it holds nothing.
	runtime.mu.Lock()
	if runtime.groups[queryGroup] != current {
		runtime.mu.Unlock()
		return outcome{result: HoldSuperseded}
	}
	err = runtime.config.Buckets.Hold(queryGroup, plans, share, group.uncommittedFrom, bound...)
	runtime.mu.Unlock()
	if err != nil {
		return runtime.refuse(queryGroup, err)
	}
	key := topicKey{cluster: input.Input.Cluster, topic: input.Input.Topic}
	for {
		registered, wait, err := runtime.register(ctx, queryGroup, current, key, input.Input.SourceKind, group)
		if err != nil {
			if !retry(StepReader, HoldReaderUnopened, err) {
				return outcome{result: HoldSuperseded}
			}
			continue
		}
		if !registered {
			return outcome{result: HoldSuperseded}
		}
		return outcome{result: HoldHeld, line: &HeldLine{QueryGroup: queryGroup, Cluster: key.cluster, Topic: key.topic,
			Plans: len(plans), UncommittedFrom: group.uncommittedFrom, RegisterWait: wait}}
	}
}

// stepTries is how many times a step was tried, and since when.
type stepTries struct {
	n     int
	since time.Time
}

// heldPlans is each Plan of frozen as its buckets hold it and as its points are routed.
func (runtime *Runtime) heldPlans(queryGroup execution.QueryGroupIdentity, lifecycle Lifecycle, frozen access.FrozenPlan,
	input realtimeperiod.SlotInput) ([]realtimeperiod.HeldPlan, *heldGroup, error) {
	plans := make([]realtimeperiod.HeldPlan, 0, len(frozen.DuePlans))
	group := &heldGroup{queryGroup: queryGroup, uncommittedFrom: time.Unix(input.PeriodStart, 0),
		byMetric: map[string][]*heldPlan{}}
	for _, due := range frozen.DuePlans {
		compiled := due.CompiledPlan
		item := compiled.Realtime()
		if item == nil {
			return nil, nil, fmt.Errorf("realtime Plan %+v is frozen without its realtime part", due.Identity)
		}
		facts, found := input.Facts[due.Identity]
		if !found {
			return nil, nil, fmt.Errorf("realtime Plan %+v reads no realtime requirement", due.Identity)
		}
		revision, err := realtimeperiod.HeldRevision(compiled)
		if err != nil {
			return nil, nil, err
		}
		prepared, err := runtime.config.Detect.PreparePlan(compiled)
		if err != nil {
			return nil, nil, fmt.Errorf("realtime Plan %+v: %w", due.Identity, err)
		}
		conditions, err := admission.NewRealtimeConditions(item.Conditions)
		if err != nil {
			return nil, nil, fmt.Errorf("realtime Plan %+v: %w", due.Identity, err)
		}
		scope, err := admission.NewRealtimeScope(item.Scope)
		if err != nil {
			return nil, nil, fmt.Errorf("realtime Plan %+v: %w", due.Identity, err)
		}
		plans = append(plans, realtimeperiod.HeldPlan{Holding: uint64(lifecycle), Identity: due.Identity, Revision: revision, Metric: item.Metric,
			Levels: compiled.Levels().Len(), Judge: realtimeperiod.DetectJudge{Evaluator: runtime.config.Detect, Prepared: prepared},
			Compiled: compiled, Facts: facts})
		group.byMetric[item.Field()] = append(group.byMetric[item.Field()], &heldPlan{identity: due.Identity, facts: facts,
			conditions: conditions, scope: scope, target: targetContext(due)})
	}
	if len(frozen.DuePlans) > 0 {
		// The Plans of a piece are its split group's, each frozen with the piece's ShardRef, and read by its facts.
		first := frozen.DuePlans[0]
		if (first.Shard.Dimension == execution.SeriesHashDimension || first.Shard.Dimension == execution.SaltDimension) &&
			first.Shard.Count > 1 {
			group.piece, group.facts = first.Shard, input.Facts[first.Identity]
			group.split = splitOf(frozen.DuePlans, first.Shard)
		}
	}
	return plans, group, nil
}

// splitOf names the split group of a piece's Plans: the Plans, in order, its dimension and how many pieces - the
// pieces of one split hold the same Plans, and a split by another dimension or into another count is another.
func splitOf(plans []execution.DuePlan, piece execution.ShardRef) string {
	names := make([]string, 0, len(plans))
	for _, due := range plans {
		names = append(names, due.Identity.TenantID+"/"+due.Identity.BusinessID+"/"+due.Identity.StrategyID)
	}
	sort.Strings(names)
	return strings.Join(names, ";") + "#" + piece.Dimension + "/" + strconv.Itoa(piece.Count)
}

// targetContext is what the admission chain judges a point of due by: its identity and its monitoring target where
// the point stream can decide it - a scope of static conditions. A scope with a dynamic group, and a target plan,
// match the members the Slot reads and the point stream does not: they are judged as the Slot delivers the period,
// and not here.
func targetContext(due execution.DuePlan) admission.PlanContext {
	plan := admission.PlanContext{TenantID: due.Identity.TenantID, BusinessID: due.Identity.BusinessID,
		StrategyID: due.Identity.StrategyID}
	if scope := due.CompiledPlan.TargetScope(); scope != nil && !namesDynamicGroup(scope) {
		plan.TargetScope = admission.TargetScopeFromContract(scope)
	}
	return plan
}

func namesDynamicGroup(scope *contract.TargetScopeV2) bool {
	for _, group := range scope.Groups {
		for _, condition := range group.Conditions {
			if condition.Field == contract.TargetScopeDynamicGroup {
				return true
			}
		}
	}
	return false
}

// prime waits, within the prime's bound, for the CMDB facts of each tenant frozen's Plans are of, as a Slot does
// before it enriches them; a tenant not primed in time is held all the same. A holding let go of meanwhile stops
// waiting at once, and its Hold finds it let go of.
func (runtime *Runtime) prime(ctx context.Context, queryGroup execution.QueryGroupIdentity, frozen access.FrozenPlan) {
	primed := map[string]bool{}
	for _, due := range frozen.DuePlans {
		tenant := due.Identity.TenantID
		if primed[tenant] {
			continue
		}
		primed[tenant] = true
		since := runtime.config.Now()
		bounded, cancel := context.WithTimeout(ctx, runtime.config.PrimeTimeout)
		runtime.config.Admission.PrimeFor(bounded, tenant)
		timedOut := errors.Is(bounded.Err(), context.DeadlineExceeded) && ctx.Err() == nil
		cancel()
		if timedOut {
			runtime.observeHold(HoldPrimeTimedOut)
			if runtime.config.ObserveWaiting != nil {
				runtime.config.ObserveWaiting(Waiting{QueryGroup: queryGroup, Step: StepPrime, Attempts: 1, Since: since})
			}
		}
	}
}

// register publishes group to its topic's reader: the reader opened for it when none reads the topic, registered with
// the one reading it otherwise, how long that took beside. false when the holding was let go of before it published.
// A topic let go of under it, its last group gone, is found or opened again.
func (runtime *Runtime) register(ctx context.Context, queryGroup execution.QueryGroupIdentity, current *holding,
	key topicKey, kind string, group *heldGroup) (bool, time.Duration, error) {
	for {
		runtime.mu.Lock()
		if runtime.closed || runtime.groups[queryGroup] != current {
			runtime.mu.Unlock()
			return false, 0, nil
		}
		read := runtime.topics[key]
		if read == nil {
			read = &topic{key: key, kind: kind}
			read.groups.Store(&readers{})
			runtime.topics[key] = read
		}
		runtime.mu.Unlock()
		read.open.Lock()
		// A catch-up hung on the group by a round whose topic went from under it was of that topic's reader.
		group.catchUp = nil
		outcome := ""
		var unread *topic
		publish := func() {
			runtime.mu.Lock()
			defer runtime.mu.Unlock()
			switch {
			case runtime.closed || runtime.groups[queryGroup] != current:
				outcome = "superseded"
			case runtime.topics[key] != read:
				outcome = "gone"
			default:
				// In place of the group's entry, a holding before this one's on the same topic; one on another
				// topic, its input moved, is let go of.
				if before := current.topic; before != nil && before != read {
					unread = runtime.unpublish(before, queryGroup)
				}
				runtime.widen(read, group)
				read.put(queryGroup, group)
				current.topic = read
				outcome = "published"
			}
		}
		var wait time.Duration
		var caught *catchUp
		if read.reader != nil {
			// The reader reads ahead of the group: its catch-up is hung on it before it is published, so its progress
			// is not the shared reader's for a moment between the two.
			caught = &catchUp{group: group, from: group.uncommittedFrom.Add(-realtimeperiod.Lateness), ctx: ctx}
			group.catchUp = caught
			started := runtime.config.Now()
			stops := read.reader.Register(publish)
			wait = runtime.config.Now().Sub(started)
			if own := group.partitions(); own != nil {
				// A piece of a group split by salt catches up on the partitions it reads, and on no other.
				kept := make(map[int32]realtimeinput.Position, len(own))
				for _, partition := range own {
					if stop, given := stops[partition]; given {
						kept[partition] = stop
					}
				}
				stops = kept
			}
			caught.mu.Lock()
			caught.stops = stops
			if len(stops) == 0 {
				// No partition placed yet: each is placed by from, which answers with the group, and read for it.
				caught.ended = true
			}
			caught.mu.Unlock()
		} else {
			publish()
			if outcome == "published" {
				reader, err := runtime.config.OpenReader(key.cluster, key.topic, read.from, decoderOf(read.kind, read.groups.Load, runtime.sawSchema(read)),
					func(message realtimeinput.Message) { runtime.handle(read, message) })
				if err != nil {
					// Its reader never opened, so there is nothing to close: the topic is let go of with the group,
					// the only one on it, and the next try opens it anew. A holding after this one that took the
					// group's place on it loses nothing: a topic with no reader hands over no point, and that holding
					// publishes again, or opens the topic anew, before it is held.
					runtime.mu.Lock()
					read.put(queryGroup, nil)
					if len(read.groups.Load().groups) == 0 && runtime.topics[key] == read {
						delete(runtime.topics, key)
					}
					current.topic = nil
					runtime.mu.Unlock()
					read.open.Unlock()
					if unread != nil {
						go runtime.closeReader(unread)
					}
					return false, 0, err
				}
				read.reader = reader
				read.shared.Store(&sharedReader{reader})
			}
		}
		read.open.Unlock()
		if unread != nil {
			go runtime.closeReader(unread)
		}
		if outcome == "published" && caught != nil && !caught.ended {
			runtime.startCatchUp(read, caught)
		}
		switch outcome {
		case "published":
			return true, wait, nil
		case "gone":
			continue
		default:
			return false, 0, nil
		}
	}
}

// put replaces queryGroup's entry among the topic's groups with group, or removes it for nil. Called under the
// runtime's lock.
func (read *topic) put(queryGroup execution.QueryGroupIdentity, group *heldGroup) {
	before := read.groups.Load().groups
	groups := make([]*heldGroup, 0, len(before)+1)
	for _, held := range before {
		if held.queryGroup != queryGroup {
			groups = append(groups, held)
		}
	}
	if group != nil {
		groups = append(groups, group)
	}
	read.groups.Store(readersOf(groups))
}

// group is queryGroup's entry among the topic's groups; nil when it is not on the topic.
func (read *topic) group(queryGroup execution.QueryGroupIdentity) *heldGroup {
	for _, group := range read.groups.Load().groups {
		if group.queryGroup == queryGroup {
			return group
		}
	}
	return nil
}

// catchingUp says group's catch-up is reading, or waiting its turn to; false for a group with none, or nil.
func (group *heldGroup) catchingUp() bool {
	if group == nil || group.catchUp == nil {
		return false
	}
	group.catchUp.mu.Lock()
	defer group.catchUp.mu.Unlock()
	return !group.catchUp.ended
}

// from is where the topic's partitions are placed: the earliest period a group reading it has not committed, less the
// lateness its points may arrive within (016 section 4).
func (read *topic) from() time.Time {
	var earliest time.Time
	for _, group := range read.groups.Load().groups {
		if earliest.IsZero() || group.uncommittedFrom.Before(earliest) {
			earliest = group.uncommittedFrom
		}
	}
	if earliest.IsZero() {
		earliest = time.Now()
	}
	return earliest.Add(-realtimeperiod.Lateness)
}

// refuse says why queryGroup's holding is refused, and is what it came to: refused, by the detail its Slots are read
// by.
func (runtime *Runtime) refuse(queryGroup execution.QueryGroupIdentity, err error) outcome {
	detail := realtimeperiod.RealtimeHoldRefusedDetail
	if errors.Is(err, ErrClusterUnconfigured) {
		detail = realtimeperiod.RealtimeClusterUnconfiguredDetail
	}
	if runtime.config.ObserveRefused != nil {
		runtime.config.ObserveRefused(Refused{QueryGroup: queryGroup, Err: err, Detail: detail})
	}
	return outcome{result: HoldRefused, refusal: detail}
}

func (runtime *Runtime) observeHold(result string) {
	if runtime.config.ObserveHold != nil {
		runtime.config.ObserveHold(result)
	}
}

// backoff waits a second for the first try and twice as long for each after, up to half a minute.
func backoff(ctx context.Context, attempt int) error {
	wait := time.Second << min(max(attempt-1, 0), 5)
	wait = min(wait, 30*time.Second)
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
