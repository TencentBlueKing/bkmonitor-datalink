// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing Monitor) available.
// Copyright (C) 2017-2025 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.

// Package ownership owns the phase-two worker registry, Assignment facts and
// Redis-backed fencing leases. It deliberately carries no query, algorithm or
// Runtime State semantics.
package ownership

import (
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

var (
	ErrNotDesired         = errors.New("alarmd ownership: worker is not the desired owner")
	ErrLeaseBusy          = errors.New("alarmd ownership: lease is held by another owner")
	ErrStaleFence         = errors.New("alarmd ownership: owner fence is stale")
	ErrAssignmentAbsent   = errors.New("alarmd ownership: assignment is absent")
	ErrAssignmentConflict = errors.New("alarmd ownership: Assignment record revision conflict")
	// ErrContentScopeMoved is the fence refusing a writer that declared the
	// content scope it is executing when the Assignment record names another.
	// The lease itself may be perfectly good: it is the view that is behind.
	// It is therefore not a lease decision -- a worker that meets it keeps
	// the Query Group and has to bring its view up to the record, not give
	// the Query Group up.
	ErrContentScopeMoved = errors.New("alarmd ownership: content scope has moved")
)

// LeaseBusyError is ErrLeaseBusy as the store answered it: the lease in the
// way, by its holder's id, owner epoch and session epoch (zero for a lease
// not held under a worker session), and its deadline on the store's clock
// (zero for one held under a session, which has none of its own). A refused
// takeover names what refused it with these, where the bare word could not
// tell one holder from the next.
type LeaseBusyError struct {
	OwnerID           string
	OwnerEpoch        uint64
	SessionEpoch      uint64
	DeadlineUnixMilli int64
}

func (err *LeaseBusyError) Error() string { return ErrLeaseBusy.Error() }

func (err *LeaseBusyError) Unwrap() error { return ErrLeaseBusy }

// ErrNoWorkerSession is ErrLeaseBusy decided before the store was asked: this
// worker holds no session yet to take a lease under (OpenSessionUnder).
var ErrNoWorkerSession = fmt.Errorf("%w: no worker session is held yet", ErrLeaseBusy)

// IsLeaseDecision reports whether err is an authoritative answer from the
// lease store about the fence (stale, not desired, held by another owner)
// rather than a failure to reach the store. Renewal loops retry only the
// latter while the lease is still inside its TTL.
func IsLeaseDecision(err error) bool {
	return errors.Is(err, ErrStaleFence) || errors.Is(err, ErrNotDesired) || errors.Is(err, ErrLeaseBusy)
}

const ControlLeaderIdentity execution.QueryGroupIdentity = "alarmd-control-leader"

type AssignmentReadiness string

const (
	WorkerStarting AssignmentReadiness = "STARTING"
	WorkerReady    AssignmentReadiness = "READY"
	WorkerDraining AssignmentReadiness = "DRAINING"
)

type DependencyStatus string

const (
	DependencyHealthy  DependencyStatus = "HEALTHY"
	DependencyDegraded DependencyStatus = "DEGRADED"
)

// OutputEvidenceSeconds bounds how long a heartbeat can initiate a move.
// OutputReturnSeconds is the cooldown before one failed piece may return.
const OutputEvidenceSeconds = 120

const OutputReturnSeconds = 600

// OutputPath is evidence from actual writes, by wire format. A failed
// attempt says nothing about ownership: the Worker keeps running until
// an ordinary fenced assignment changes it.
type OutputPath struct {
	// Only the original failed piece may return on elective balance
	// after the cooldown. A real ACK clears both fields.
	RetryGroup   string                   `json:"retry_group,omitempty"`
	FailedAt     int64                    `json:"failed_at,omitempty"`
	ACKSlot      int64                    `json:"ack_slot,omitempty"`
	ACK          int64                    `json:"ack,omitempty"`
	FailedGroups map[string]OutputFailure `json:"failed_groups,omitempty"`
}

type OutputFailure struct {
	FirstSlot int64 `json:"first_slot,omitempty"`
	Since     int64 `json:"since"`
	Failed    int64 `json:"failed"`
}

type WorkerRegistration struct {
	// Optional on either side of an upgrade. No evidence means no move.
	Output              map[string]OutputPath `json:"output,omitempty"`
	WorkerID            string                `json:"worker_id"`
	AssignmentReadiness AssignmentReadiness   `json:"assignment_readiness"`
	DependencyStatus    DependencyStatus      `json:"dependency_status"`
	DeploymentProfile   string                `json:"deployment_profile"`
	CapabilitiesDigest  string                `json:"capabilities_digest"`
	// ExecutionContractDigest describes execution capabilities independently
	// of resource budgets and role composition. Empty on older registrations.
	ExecutionContractDigest string    `json:"execution_contract_digest,omitempty"`
	ExpiresAt               time.Time `json:"expires_at"`
	// Capabilities names the control contracts this binary takes part in,
	// by word (CapabilityContentScope, ...). A leader writes a contract's
	// facts only once every ready worker declares it: the digest above says
	// two workers are alike, this says what a worker can do, and a leader
	// deciding whether to start a contract needs the second. Absent from a
	// registration written by a binary from before it, which declares
	// nothing -- the answer a rollout needs.
	Capabilities []string `json:"capabilities,omitempty"`
	// Endpoint is where this worker's control stream is served (host:port
	// of its HTTP listener; the stream shares it), and StreamToken the
	// secret a Worker opening a stream to this worker as Leader must
	// present -- written by the worker into its own registration, so the
	// registry is the trust root (decision-016). Both are absent from a
	// registration written by a binary from before the stream, which
	// neither serves nor joins it. The token is never logged.
	Endpoint    string `json:"endpoint,omitempty"`
	StreamToken string `json:"stream_token,omitempty"`
	// Applied and Load are the worker's acknowledgement and occupancy as of
	// this heartbeat. Both are optional: a registration written by a worker
	// that does not report them decodes with nil, which a reader takes as
	// unknown and never as lagging or idle. Nothing in routing reads them.
	Applied *AppliedControlFacts `json:"applied,omitempty"`
	Load    *WorkerLoad          `json:"load,omitempty"`
	// Declined names the Query Groups this worker will not run while an
	// execution of theirs is hung here - past its deadline and its grace,
	// ignoring its cancellation (design 02 section 6.5) - with the stage it
	// is stuck in. The worker let each one's lease go; a leader places it on
	// another worker and never back here while it is named. Each entry holds
	// one of the worker's execution slots until its execution returns, so
	// there are never more than the worker's ActiveExecutionLimit. Absent
	// from a binary that does not decline, and ignored by a leader from
	// before it, which leaves the Query Group where it is as before.
	Declined []DeclinedQueryGroup `json:"declined,omitempty"`
	// UnreadableTimelines names the Query Groups whose last round here met a
	// Schedule timeline that does not decode (SCHEDULE_UNREADABLE) or whose
	// key is not there at all (SCHEDULE_MISSING), the first
	// MaxReportedUnreadableTimelines of them in Query Group order, and
	// UnreadableTimelinesTotal how many there are in all. A name is a request
	// to look, not a verdict: a leader reads each named timeline again,
	// rewrites the ones it cannot decode either and opens again the ones it
	// finds absent;
	// before this, nothing told it and the Query Group ran nothing for as
	// long as the timeline's key lived. A name is dropped by the first later
	// round of that Query Group that runs a Slot. Absent from a binary that
	// does not report, and ignored by a leader from before it, which leaves
	// the timeline as it is until a cutover reads it.
	UnreadableTimelines      []string `json:"unreadable_timelines,omitempty"`
	UnreadableTimelinesTotal int      `json:"unreadable_timelines_total,omitempty"`
	// RealtimeDecodeFailing names the realtime topics this worker reads whose
	// every message has failed to decode since one last did, past the bounds
	// (realtimeinput.DecodeFailing, 016 section 5.6): a leader holds each to
	// polling, REALTIME_DECODE_FAILING, for a hold. One entry at most for each
	// topic the worker reads. Absent from a binary that does not report, and
	// ignored by a leader from before it: either way the items are read in
	// process and their periods PARTIAL, as before.
	RealtimeDecodeFailing []RealtimeDecodeFailing `json:"realtime_decode_failing,omitempty"`
	// RealtimeSalt is what this worker read of each realtime topic it reads, for the Leader to split a group by salt
	// on (016 section 4): the partitions its shared reader lists, and how many rows it read with a salt and without,
	// counted since it started. Absent from a binary that does not report: a Leader then splits no group by salt.
	RealtimeSalt []RealtimeSaltReading `json:"realtime_salt,omitempty"`
	// RealtimeMetricFields is, for each host basic topic this worker reads, the fields every schema its messages were
	// written by over the last window reads as a metric (016 section 5.6): a Leader polls a strategy whose metric is
	// not one of them rather than have every message of the topic refused. A topic it has read no message of, or one
	// left out (RealtimeMetricFieldsOmittedReasons), is not listed; absent from a binary that does not report: either
	// way the Leader holds no strategy for it.
	RealtimeMetricFields []RealtimeMetricFields `json:"realtime_metric_fields,omitempty"`
}

// RealtimeMetricFields is the fields of a host basic topic's rows a strategy's metric may be read from, sorted.
type RealtimeMetricFields struct {
	Cluster string   `json:"cluster"`
	Topic   string   `json:"topic"`
	Fields  []string `json:"fields"`
}

// Why a topic's metric fields are left out of a registration, the closed set RealtimeMetricFieldsOmittedReasons lists:
// too_many_fields, more than the worker reports of one topic; registration_bytes, the registration's room for them
// spent on the topics before it.
const (
	RealtimeMetricFieldsTooMany           = "too_many_fields"
	RealtimeMetricFieldsRegistrationBytes = "registration_bytes"
)

// RealtimeMetricFieldsOmittedReasons is the closed set of why a topic's metric fields are left out of a registration.
func RealtimeMetricFieldsOmittedReasons() []string {
	return []string{RealtimeMetricFieldsTooMany, RealtimeMetricFieldsRegistrationBytes}
}

// RealtimeSaltReading is what a worker read of a realtime topic: its cluster and name, the partitions its shared
// reader lists, and the rows it read with a bk_salt and without, since the worker started.
type RealtimeSaltReading struct {
	Cluster    string `json:"cluster"`
	Topic      string `json:"topic"`
	Partitions int32  `json:"partitions,omitempty"`
	Salted     uint64 `json:"salted,omitempty"`
	Unsalted   uint64 `json:"unsalted,omitempty"`
}

// RealtimeDecodeFailing is a realtime topic a worker reads failing to decode:
// its cluster and name, the latest message's reason, and when the first of
// the messages in a row was read.
type RealtimeDecodeFailing struct {
	Cluster string    `json:"cluster"`
	Topic   string    `json:"topic"`
	Reason  string    `json:"reason,omitempty"`
	Since   time.Time `json:"since"`
}

// DeclinedQueryGroup is one Query Group a worker declines, and the stage its
// hung execution last entered (execution.SlotStages).
type DeclinedQueryGroup struct {
	QueryGroup string `json:"query_group"`
	Stage      string `json:"stage,omitempty"`
}

// Declines says whether the worker declines queryGroup.
func (worker WorkerRegistration) Declines(queryGroup execution.QueryGroupIdentity) bool {
	for _, declined := range worker.Declined {
		if declined.QueryGroup == string(queryGroup) {
			return true
		}
	}
	return false
}

// MaxReportedUnreadableTimelines bounds the names a registration carries. A
// decode failure that spans a fleet would otherwise put every owned Query
// Group on every heartbeat; the total still says how many.
const MaxReportedUnreadableTimelines = 64

// AppliedControlFacts says which version of each versioned control fact the
// worker executes by. ActivationRecordRevision is the record revision of the
// Activation it last parsed, zero before it parsed one. SettingsVersion is
// reserved for settings published by the control plane and stays empty until
// they exist.
type AppliedControlFacts struct {
	ActivationRecordRevision uint64 `json:"activation_record_revision"`
	SettingsVersion          string `json:"settings_version,omitempty"`
}

// WorkerLoad is the worker's own occupancy at the heartbeat, copied from the
// capacity its fleet snapshot already reports; it adds no measurement. It is
// written for a scheduler that will weigh it later, and read by nothing yet.
//
// Placement reads only RetainedPoolBytes, which is fixed by the container
// (the cost ledger's byte constraint). The query budget is the memory's share
// and fixed too, but it says how much the worker may run at once, not how much
// work it should be given; anything here the worker re-derives from the work
// it owns (the queues, config.DeriveSchedulerShape) would move work every time
// it followed the work, and the next derivation would move it back.
type WorkerLoad struct {
	OwnedQueryGroups int     `json:"owned_query_groups"`
	PermitsHeld      int     `json:"permits_held"`
	PermitBudget     int     `json:"permit_budget"`
	PermitSeconds    float64 `json:"permit_seconds"`
	Waiting          int     `json:"waiting"`
	MemoryUsedBytes  uint64  `json:"memory_used_bytes,omitempty"`
	MemoryLimitBytes uint64  `json:"memory_limit_bytes,omitempty"`
	// RetainedPoolBytes is this Worker's retained-byte pool, the limit its
	// Slots' retained bytes are held under, as the Worker derived it: what
	// the Control Leader judges the byte constraint against (decision-020
	// section 5.7). Zero from a Worker that does not report it, which the
	// Leader reads as "not judged", not as "no pool".
	RetainedPoolBytes uint64 `json:"retained_pool_bytes,omitempty"`
	// RetainedHigh is this Worker's concurrent retained-byte occupancy as it
	// measured it (014 C1 section 8): what the Control Leader judges the byte
	// constraint by in place of the sum of its Query Groups' peaks, which
	// read four times what was ever held at once. Nil from a Worker that does
	// not report it, read as "not reported" - and then the whole fleet is
	// judged by the sum, as before. A reading of zero is a reading.
	RetainedHigh *RetainedHighReading `json:"retained_high,omitempty"`
	// RetainedShareBytes is the most one Query Group may hold on this Worker,
	// as the Worker derived it (its own per-Query-Group share): the Leader
	// does not place a Query Group whose peak is past it. Zero from a Worker
	// that does not report it, which is not checked.
	RetainedShareBytes uint64 `json:"retained_share_bytes,omitempty"`
}

// RetainedHighReading is a Worker's retained-byte occupancy over the window
// it covers: Bytes, the most its Slots held reserved at once, taken at every
// reservation; WindowSeconds, how much of the hour the reading spans - less
// than an hour after a start; LongPeriodBytes, the peaks of the Query Groups
// it holds whose period is longer than the window, whose Slots the window
// may not have seen.
type RetainedHighReading struct {
	Bytes           uint64 `json:"bytes"`
	WindowSeconds   int64  `json:"window_seconds"`
	LongPeriodBytes uint64 `json:"long_period_bytes"`
}

func (load *WorkerLoad) validate() error {
	if load == nil {
		return nil
	}
	if load.OwnedQueryGroups < 0 || load.PermitsHeld < 0 || load.PermitBudget < 0 || load.Waiting < 0 ||
		load.PermitSeconds < 0 || load.PermitSeconds != load.PermitSeconds {
		return errors.New("alarmd ownership: invalid worker load")
	}
	if load.RetainedHigh != nil && load.RetainedHigh.WindowSeconds < 0 {
		return errors.New("alarmd ownership: invalid retained high-water window")
	}
	return nil
}

// WorkerCompatibility is the static deployment contract used before
// Rendezvous routing. It deliberately excludes runtime health and Worker
// identity so dependency degradation does not cause ownership churn.
type WorkerCompatibility struct {
	DeploymentProfile       string
	CapabilitiesDigest      string
	ExecutionContractDigest string
}

func (compatibility WorkerCompatibility) Validate() error {
	if compatibility.DeploymentProfile == "" || compatibility.CapabilitiesDigest == "" {
		return errors.New("alarmd ownership: incomplete worker compatibility")
	}
	return nil
}

func (worker WorkerRegistration) Compatibility() WorkerCompatibility {
	return WorkerCompatibility{
		DeploymentProfile: worker.DeploymentProfile, CapabilitiesDigest: worker.CapabilitiesDigest,
		ExecutionContractDigest: worker.ExecutionContractDigest,
	}
}

// Matches compares the execution contract when both peers declare it. Mixed
// versions use the existing capability digest; a declared contract mismatch
// never falls back to that legacy comparison.
//
// Retire the fallback once the previous upstream snapshot declares
// ExecutionContractDigest: a peer that does not declare it is then older
// than anything an upgrade starts from. The legacy CapabilitiesDigest
// comparison, and the digest itself, go with it.
func (compatibility WorkerCompatibility) Matches(other WorkerCompatibility) bool {
	if compatibility.DeploymentProfile != other.DeploymentProfile {
		return false
	}
	if compatibility.ExecutionContractDigest != "" && other.ExecutionContractDigest != "" {
		return compatibility.ExecutionContractDigest == other.ExecutionContractDigest
	}
	return compatibility.CapabilitiesDigest == other.CapabilitiesDigest
}

func (worker WorkerRegistration) Validate() error {
	if worker.WorkerID == "" || worker.ExpiresAt.IsZero() || worker.Compatibility().Validate() != nil {
		return errors.New("alarmd ownership: incomplete worker registration")
	}
	switch worker.AssignmentReadiness {
	case WorkerStarting, WorkerReady, WorkerDraining:
	default:
		return errors.New("alarmd ownership: invalid assignment readiness")
	}
	switch worker.DependencyStatus {
	case DependencyHealthy, DependencyDegraded:
	default:
		return errors.New("alarmd ownership: invalid dependency status")
	}
	return worker.Load.validate()
}

// ControlLeader is who holds the control leader lease, as the lease hash
// names it: the worker id and the term. Read by a Worker looking for the
// Leader's stream endpoint; the lease token is not part of it.
type ControlLeader struct {
	OwnerID    string
	OwnerEpoch uint64
}

// CapabilityContentScope is the decision-016 content contract: a worker
// that declares it names the content each Slot runs under on every fenced
// write, and follows a pending content change from its renewal replies. A
// leader writes content scopes into Assignment records only once every
// ready worker declares it; until then, and again if one that does not
// joins, the records carry no scope and the fence compares what it always
// compared. The gate is about leaders as much as workers: a leader from
// before this contract moves an owner without clearing a pending scope,
// and the fleet it could be elected from is the ready set.
const CapabilityContentScope = "content-scope.v1"

// CapabilityShardAware is the decision-020 split contract (section 4.7.7): a
// worker that declares it indexes activations by (Plan, shard index) and
// executes a strategy split into pieces; one that does not refuses an
// activation naming the same Plan twice, whole, and executes nothing until
// the split is withdrawn. A Leader publishes a split only while every ready
// worker declares it, and withdraws every split to one piece when one that
// does not joins: a rollback is the ordinary case, and a rollback into a
// split fleet without this would stop every rolled-back replica at once.
// The gate is a runtime fact, not a release discipline.
const CapabilityShardAware = "shard-aware.v1"

// CapabilityGate is a fleet contract's answer for one ready set
// (capabilityGate): the split contract's, the realtime input's.
type CapabilityGate struct {
	// Admitted says every ready worker declares the contract, so what it
	// gates - a split, realtime input - may be published. False where no
	// worker is ready, which refuses nothing either (Asked).
	Admitted bool
	// Ready is how many workers were asked; Unaware the ids of those that
	// do not declare the contract, in id order. Unaware is what the page
	// shows while a rollout is in flight and what a rollback puts back.
	Ready   int
	Unaware []string
}

// Asked says a ready worker was there to ask. With none the gate neither
// admits nor refuses: what was decided of the workers there were stands
// until one is ready. Read as a refusal, a deployment whose one worker was
// killed would take back, for the time nobody runs anything, what the worker
// that comes next runs - and put it back then, each way a cutover.
func (gate CapabilityGate) Asked() bool { return gate.Ready > 0 }

// ShardSplitGate is the split contract's answer for one ready set.
type ShardSplitGate = CapabilityGate

// ShardSplitAdmission decides the gate for a ready set, the same set the
// round's placements use; a registration that has expired is not in it, so
// a replica that is gone does not hold a split.
func ShardSplitAdmission(workers []WorkerRegistration) ShardSplitGate {
	return capabilityGate(workers, CapabilityShardAware)
}

// capabilityGate is a fleet contract's gate for a ready set: admitted when
// every ready worker declares the capability, with the ones that do not.
func capabilityGate(workers []WorkerRegistration, capability string) CapabilityGate {
	gate := CapabilityGate{Ready: len(workers)}
	for _, worker := range workers {
		if !worker.Declares(capability) {
			gate.Unaware = append(gate.Unaware, worker.WorkerID)
		}
	}
	sort.Strings(gate.Unaware)
	gate.Admitted = len(workers) > 0 && len(gate.Unaware) == 0
	return gate
}

// CapabilitySegmentSkip is the stable-segment skip contract (design 014
// B3, stage 3): a worker that declares it reads a Plan's stable members'
// State through their segments when a Slot of it leaves their writes out,
// and follows the Assignment's segment_skip word. A Leader sets that word
// only while every ready worker declares it, and takes it back when one that
// does not joins: a worker without it reads every member's own key, which a
// skipped write left behind.
const CapabilitySegmentSkip = "segment-skip.v1"

// SegmentSkipHeld is the word for the skip the values asked for and the
// Leader did not set because a ready worker does not declare
// CapabilitySegmentSkip. It names the replica; on a fleet that asked for no
// skip the count of them is zero.
const SegmentSkipHeld = "SEGMENT_SKIP_HELD"

// SegmentSkipAdmission decides the skip contract's gate for a ready set, the
// way ShardSplitAdmission decides the split's.
func SegmentSkipAdmission(workers []WorkerRegistration) ShardSplitGate {
	return capabilityGate(workers, CapabilitySegmentSkip)
}

// CapabilitySegmentSkipNoData is the stable-segment skip of the no-data
// family (design 014 next9 ⑥): a worker that declares it keeps the synthetic
// series of a Plan's no-data view in segments of their own and reads them
// through those when a Slot of it leaves their writes out, and follows the
// Assignment's segment_skip_no_data word. A Leader sets that word only beside
// the segment_skip word and only while every ready worker declares this, and
// takes it back with that word, or when one that does not joins: a worker
// without it reads every synthetic series' own key.
const CapabilitySegmentSkipNoData = "segment-skip-no-data.v1"

// SegmentSkipNoDataAdmission decides the no-data family's skip gate for a
// ready set, the way SegmentSkipAdmission decides the skip's.
func SegmentSkipNoDataAdmission(workers []WorkerRegistration) ShardSplitGate {
	return capabilityGate(workers, CapabilitySegmentSkipNoData)
}

// CapabilityMultiDetect is the detection of an item over several inputs
// (015 F1): a worker that declares it validates and binds a requirement of
// role MULTI_DETECT_INPUT and compiles MultiDetectThreshold. A worker
// without it refuses such a requirement in a Slot's header, and with it every
// Plan of the Query Group the Slot runs - the single-query ones beside it
// too - so a Leader releases such Plans into the Catalog only while every
// ready worker declares it. The same word as strategy.MultiDetectCapability,
// the gate the algorithm's registry capability names.
const CapabilityMultiDetect = "multi-detect.v1"

// MultiDetectAdmission decides that release for a ready set, the way
// SegmentSkipAdmission decides the skip's.
func MultiDetectAdmission(workers []WorkerRegistration) ShardSplitGate {
	return capabilityGate(workers, CapabilityMultiDetect)
}

// CapabilityRealtimeInput is the realtime input contract (design 016 A8): a worker that declares it reads a realtime Query
// Group's points from the channel's inner topic, holds the open periods' buckets and closes each period as that Query
// Group's Slot. A worker without it would read such a Query Group through the query path, which has nothing to read, so a
// Leader places realtime Query Groups only while every ready worker declares it.
const CapabilityRealtimeInput = "realtime-input.v1"

// RealtimeInputHeld is the word a realtime item carries while its Query Group is held because a ready worker does not
// declare CapabilityRealtimeInput; the page names those workers.
const RealtimeInputHeld = "REALTIME_INPUT_HELD"

// RealtimeInputAdmission decides the realtime input gate for a ready set, the way MultiDetectAdmission decides its
// release.
func RealtimeInputAdmission(workers []WorkerRegistration) CapabilityGate {
	return capabilityGate(workers, CapabilityRealtimeInput)
}

// CapabilityRealtimeBasereport is reading a host basic table's channel (016 section 5.6): a worker that declares it
// decodes its wide rows and projects each referenced field to a point. A worker that reads realtime input without it
// refuses those rows, so a Leader reads such a table's items in process only while every ready worker declares it.
const CapabilityRealtimeBasereport = "realtime-basereport.v1"

// RealtimeBasereportAdmission decides, for a ready set, whether a host basic table's realtime items may be read in
// process: every ready worker declares CapabilityRealtimeBasereport.
func RealtimeBasereportAdmission(workers []WorkerRegistration) CapabilityGate {
	return capabilityGate(workers, CapabilityRealtimeBasereport)
}

// CapabilityCrossPieceNoData is judging absence across the pieces of a split strategy (016 B9 6.2): a worker that
// declares it writes each piece's no-data record and judges the groups spanning pieces on piece 0. A Query Group whose
// Plan is such a piece and detects no-data is placed only on a worker declaring it; a worker that does not skips that
// Plan's no-data by name (SKIPPED_PIECE_UNSUPPORTED) and judges its thresholds. A worker declares it where it reads
// realtime input (016 B9 section 11, item 4): the groups split by series hash are realtime groups.
const CapabilityCrossPieceNoData = "cross-piece-no-data.v1"

// CapabilitySeriesHashPieces is reading a realtime Query Group split by series hash piece by piece (016 B9 section
// 5): of the points of a piece's input a worker that declares it takes only those whose series falls in its piece,
// the others counted not_owned. A Leader splits a realtime group further only while every ready worker declares it:
// a worker without it judges every series of the input in each piece it holds, once a piece. A worker declares it
// where it reads realtime input (016 B9 section 11, item 4), and refuses a piece's object of contract v6 by name
// where it does not.
const CapabilitySeriesHashPieces = "series-hash-pieces.v1"

// SeriesHashPiecesAdmission decides, for a ready set, whether a realtime Query Group may be split into more pieces:
// every ready worker declares CapabilitySeriesHashPieces.
func SeriesHashPiecesAdmission(workers []WorkerRegistration) CapabilityGate {
	return capabilityGate(workers, CapabilitySeriesHashPieces)
}

// CapabilitySaltPieces is reading a realtime Query Group split by salt piece by piece (016 section 4): a worker that
// declares it claims a piece's points by their rows' salt, reads the partitions its pieces' salts are written to, and
// carries a piece's state between series hash and salt pieces. A Leader splits a group by salt only while every ready
// worker declares it.
const CapabilitySaltPieces = "salt-pieces.v1"

// SaltPiecesAdmission decides, for a ready set, whether a realtime Query Group may be split by salt: every ready
// worker declares CapabilitySaltPieces.
func SaltPiecesAdmission(workers []WorkerRegistration) CapabilityGate {
	return capabilityGate(workers, CapabilitySaltPieces)
}

// CrossPieceNoDataAdmission decides, for a ready set, whether a Query Group a Plan of which detects no-data may be
// split into more pieces (016 B9 6.2): every ready worker declares CapabilityCrossPieceNoData.
func CrossPieceNoDataAdmission(workers []WorkerRegistration) CapabilityGate {
	return capabilityGate(workers, CapabilityCrossPieceNoData)
}

// Declares reports whether the registration names the capability.
func (worker WorkerRegistration) Declares(capability string) bool {
	for _, declared := range worker.Capabilities {
		if declared == capability {
			return true
		}
	}
	return false
}

// AllDeclare reports whether every worker in the set names the capability.
// An empty set declares nothing: a contract is started for a fleet, not
// for nobody.
func AllDeclare(workers []WorkerRegistration, capability string) bool {
	if len(workers) == 0 {
		return false
	}
	for _, worker := range workers {
		if !worker.Declares(capability) {
			return false
		}
	}
	return true
}

// PlacementReason says why an Assignment names the worker it names.
// RENDEZVOUS is the sticky hash every Assignment carries today. REBALANCE is
// a move the Control Leader makes to even the owned counts out after the
// ready set changed; nothing writes it yet. Readers accept it one release
// ahead of any writer, so that a rollout never has a new Leader publish a
// record an old Worker refuses.
type PlacementReason string

const (
	PlacementRendezvous PlacementReason = "RENDEZVOUS"
	PlacementRebalance  PlacementReason = "REBALANCE"
	// PlacementByteConstraint is a move the Control Leader makes because
	// the holder's Query Groups' retained-byte peaks summed past its pool's
	// share (decision-020 section 5.7). Accepted by readers first; the
	// writer still says REBALANCE until every reader accepts this word,
	// so a rollout never has a new Leader publish a record an old Worker
	// refuses.
	PlacementByteConstraint PlacementReason = "BYTE_CONSTRAINT"
)

func (reason PlacementReason) valid() bool {
	return reason == PlacementRendezvous || reason == PlacementRebalance || reason == PlacementByteConstraint
}

type AssignmentRecord struct {
	QueryGroup           execution.QueryGroupIdentity
	DesiredWorkerID      string
	AssignmentGeneration uint64
	RecordRevision       uint64
	ControlEpoch         uint64
	PlacementReason      PlacementReason
	// AssignedAt is the leader's own account of when it decided, on the
	// leader's clock, stored as given. It is not on the clock the record's
	// lease deadline and EffectiveAt are on (Redis's, see FenceLua), so a
	// difference between them is a difference between two clocks, not a
	// duration; nothing should compute one.
	AssignedAt time.Time
	// ContentScope names what the desired worker is authorized to execute
	// for this Query Group: the digest of its executable view. Empty until a
	// leader has written one; the fence compares it only against writers
	// that declare theirs (decision-016).
	ContentScope string
	// PendingContentScope and EffectiveAt describe a content change that has
	// been decided but not yet taken effect: the record still authorizes
	// ContentScope, and switches to the pending one at EffectiveAt, which is
	// never earlier than the lease deadline the current holder was renewed
	// to plus ContentSwitchMargin. Renewal does not extend a lease past it.
	// Both are zero when no change is pending. EffectiveAt is on Redis's
	// clock, as the record holds it (FenceLua); a holder that needs it on
	// its own clock reads it from the Lease its renewal returned.
	PendingContentScope string
	EffectiveAt         time.Time
	// TimelineRecordRevision is the revision of this Query Group's Schedule
	// timeline record as the leader last wrote it, copied here so a holder
	// learns it from the same renewal that brings its content scope. The
	// timeline is the authority on which Segment is open; this is the
	// record's word on which timeline that is, and the executable view the
	// holder installed previews the same number (decision-016 batch 4). Zero
	// on a record no leader has written it to yet: a reader treats zero as
	// "not said", never as revision zero, which no timeline has.
	TimelineRecordRevision uint64
	// SegmentSkip, when not zero, is the control epoch of the Leader that
	// let this Query Group's Slots leave their stable members' writes out
	// (CapabilitySegmentSkip). A worker follows it only while it equals the
	// epoch of the view it has installed, the Leader it runs under now: a
	// word set by an earlier Leader - one a rollback put back, which does
	// not know the word and so never takes it back - is ignored. Zero is no
	// skip.
	SegmentSkip uint64
	// SegmentSkipNoData is SegmentSkip's word for the no-data family's
	// synthetic series (CapabilitySegmentSkipNoData), set and followed the
	// same way, by the same epoch; a worker leaves their writes out only
	// while it follows both words. Zero is no skip of them.
	SegmentSkipNoData uint64
	// ObservedAt is the server instant a fence check read the record at, on
	// the clock EffectiveAt is on; zero for a record read any other way.
	ObservedAt time.Time
}

// ContentChangePending reports whether the record carries a content change
// that has not taken effect yet.
func (record AssignmentRecord) ContentChangePending() bool {
	return record.PendingContentScope != "" && !record.EffectiveAt.IsZero()
}

// AssignmentDecision is a Control Leader decision based on one observed
// Assignment revision. ExpectedRecordRevision is zero only for first publish.
type AssignmentDecision struct {
	QueryGroup      execution.QueryGroupIdentity
	DesiredWorkerID string
	// HolderWorkerID is the worker the Leader expects holds the lease now --
	// the record's current desired worker -- whose session the publication
	// reads to tell a holder that is gone from one that is draining. Empty
	// is the decision's own desired worker.
	HolderWorkerID         string
	ExpectedRecordRevision uint64
	PlacementReason        PlacementReason
	DecidedAt              time.Time
	// ContentScope is the executable view this decision authorizes. Empty
	// leaves whatever the record names untouched, so a leader that does not
	// yet compute it publishes exactly as before. A non-empty scope that
	// differs from the record's, for a desired worker that is unchanged and
	// holds a live lease, is written as pending and takes effect after that
	// lease's deadline; with no live lease, or together with a change of
	// desired worker, it is written directly.
	ContentScope string
	// WithdrawContentScope clears the record's scope and any pending change,
	// so the fence compares the lease alone again. It is written directly,
	// not as a pending change: withdrawing the comparison refuses nobody, so
	// there is no holder to protect from it. It is the rollback path of the
	// content contract and what a leader writes when a worker that does not
	// declare the contract joins the fleet. Exclusive with ContentScope.
	WithdrawContentScope bool
	// TimelineRecordRevision, when not zero, is written to the record as the
	// revision of the Query Group's timeline; zero leaves whatever the record
	// holds. A placement names it so a Query Group's first record carries
	// the number the cutover would otherwise have been the only writer of.
	TimelineRecordRevision uint64
	// SetSegmentSkip writes the record's SegmentSkip as the epoch of the
	// Leader publishing it - the epoch its fence holds, read by the script,
	// which is also the epoch of the view that Leader publishes - and
	// WithdrawSegmentSkip clears it. Neither leaves it as it is. Neither
	// moves the record's revision: the word is the Leader's to restate, as
	// the timeline revision is.
	SetSegmentSkip      bool
	WithdrawSegmentSkip bool
	// SetSegmentSkipNoData and WithdrawSegmentSkipNoData are the same for
	// the record's SegmentSkipNoData.
	SetSegmentSkipNoData      bool
	WithdrawSegmentSkipNoData bool
}

func (decision AssignmentDecision) Validate() error {
	if decision.QueryGroup == "" || decision.DesiredWorkerID == "" || decision.DecidedAt.IsZero() ||
		!decision.PlacementReason.valid() {
		return errors.New("alarmd ownership: invalid Assignment decision")
	}
	if decision.WithdrawContentScope && decision.ContentScope != "" {
		return errors.New("alarmd ownership: an Assignment decision cannot both name and withdraw a content scope")
	}
	if decision.SetSegmentSkip && decision.WithdrawSegmentSkip {
		return errors.New("alarmd ownership: an Assignment decision cannot both set and withdraw the segment skip")
	}
	if decision.SetSegmentSkipNoData && decision.WithdrawSegmentSkipNoData {
		return errors.New("alarmd ownership: an Assignment decision cannot both set and withdraw the no-data segment skip")
	}
	return nil
}

func (record AssignmentRecord) Validate() error {
	if record.QueryGroup == "" || record.DesiredWorkerID == "" || record.AssignmentGeneration == 0 ||
		record.RecordRevision == 0 || record.ControlEpoch == 0 || record.AssignedAt.IsZero() {
		return errors.New("alarmd ownership: incomplete Assignment record")
	}
	if !record.PlacementReason.valid() {
		return fmt.Errorf("alarmd ownership: unsupported placement reason %q", record.PlacementReason)
	}
	return nil
}

// Lease is what a holder was admitted to, expressed on the holder's own
// clock. The store mints deadlines on Redis's clock and judges expiry there
// (FenceLua); what comes back to the holder is the remaining duration, added
// to the instant the holder passed in when it asked -- an instant from before
// the round trip, so the holder's deadline is always a little earlier than
// the server's and never later. Deadline and EffectiveAt are therefore
// comparable with the holder's clock and with nothing else; the same
// instants as Redis holds them are on the AssignmentRecord, which stays on
// Redis's clock.
type Lease struct {
	Fence    execution.OwnerFence
	Deadline time.Time
	// ContentScope is what the Assignment record authorized this lease for
	// at the moment it was acquired or renewed, and PendingContentScope /
	// EffectiveAt the change it will switch to, when one is pending. A
	// renewal under a pending change is capped at EffectiveAt, which is how
	// the holder learns it must be on the new content by then: under the cap
	// Deadline and EffectiveAt are the same instant. All empty for the
	// control leader identity, which has no Assignment record.
	ContentScope        string
	PendingContentScope string
	EffectiveAt         time.Time
	// TimelineRecordRevision is the record's word on which timeline revision
	// the Query Group is on, as of this renewal; zero when the record does
	// not say. See AssignmentRecord.TimelineRecordRevision.
	TimelineRecordRevision uint64
	// SessionEpoch is the worker session the lease was taken under (A2), and
	// TTL how long a confirmation lets its holder act; both zero for a lease
	// its holder renews itself.
	SessionEpoch uint64
	TTL          time.Duration
}

// ContentChangePending reports whether the lease was renewed under a content
// change that has not taken effect yet.
func (lease Lease) ContentChangePending() bool {
	return lease.PendingContentScope != "" && !lease.EffectiveAt.IsZero()
}

type PublicationAuthority struct {
	Fence    execution.OwnerFence
	Deadline time.Time
}

type FencedCASStatus string

const (
	FencedCASApplied    FencedCASStatus = "APPLIED"
	FencedCASConflict   FencedCASStatus = "CONFLICT"
	FencedCASStaleOwner FencedCASStatus = "STALE_OWNER"
	// FencedCASContentMoved is the fence refusing a writer whose declared
	// content scope is no longer the one the Assignment record names. The
	// error beside it is ErrContentScopeMoved, not ErrStaleFence.
	FencedCASContentMoved FencedCASStatus = "CONTENT_MOVED"
)

// FencedCASRequest is one fenced write of a control value. It names no
// instant: whether the fence's lease is live is decided on Redis's clock
// inside the script (FenceLua), not from anything the writer says.
type FencedCASRequest struct {
	Fence           execution.OwnerFence
	Namespace       string
	ExpectedMissing bool
	Expected        []byte
	Value           []byte
	TTL             time.Duration
	// ContentScope, when set, is the executable view the writer is acting
	// on; the fence then also refuses a record that names another. Empty
	// keeps the fence as it was before the field existed.
	ContentScope string
}
