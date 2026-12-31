// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package controlplane

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"time"

	"github.com/go-redis/redis/v8"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
	alarmdprogress "github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/progress"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/redisbatch"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/redisfailure"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/strategy"
)

const scheduleTimelineSchemaVersion = "alarmd-control-schedule-timeline-v1"

var (
	ErrScheduleUnavailable = errors.New("alarmd controlplane: schedule unavailable")
	ErrScheduleConflict    = errors.New("alarmd controlplane: schedule activation conflict")
	// ErrScheduleTimelineAbsent is a Query Group's Schedule timeline key that
	// is not there at all - evicted, expired, deleted - as opposed to a
	// timeline that has no Segment for a Slot, which is unavailable too. It
	// is ErrScheduleUnavailable to every reader that asks for that, so no
	// branch that tested for it before goes another way; the Worker names a
	// round that met it by its own word and reports the Query Group, and the
	// Control Leader opens the timeline again (RepairUnreadableTimelines).
	ErrScheduleTimelineAbsent = fmt.Errorf("%w: the timeline key is absent", ErrScheduleUnavailable)
	// ErrQueryGroupRetiring is a Query Group leaving the catalog: its
	// timeline retired at or before the time asked about and no Segment
	// covers that time. A publication that drops the Query Group retires its
	// timeline at the cutover, so this is also how "no longer in the catalog"
	// reads. Asked again it answers the same until the owner's lease moves,
	// unlike a store that did not answer. It is wrapped beside
	// ErrScheduleUnavailable, which the read returned before it existed, so
	// no reader that tested for that goes another way.
	ErrQueryGroupRetiring = errors.New("alarmd controlplane: the Query Group is leaving the catalog")
)

type FreezeSlotContractFailureClass string

const (
	FreezeSlotFailureScheduleRead       FreezeSlotContractFailureClass = "schedule_read"
	FreezeSlotFailureScheduleMismatch   FreezeSlotContractFailureClass = "schedule_mismatch"
	FreezeSlotFailureSnapshotRead       FreezeSlotContractFailureClass = "snapshot_read"
	FreezeSlotFailurePlanMaterialize    FreezeSlotContractFailureClass = "plan_materialize"
	FreezeSlotFailureInputClosure       FreezeSlotContractFailureClass = "input_closure"
	FreezeSlotFailureContractValidation FreezeSlotContractFailureClass = "contract_validation"
)

// FreezeSlotContractError identifies the bounded stage that rejected a frozen
// Slot. Error deliberately omits the underlying fact while Unwrap preserves it
// for errors.Is/errors.As and local tests.
type FreezeSlotContractError struct {
	Class FreezeSlotContractFailureClass
	Err   error
}

func (err *FreezeSlotContractError) Error() string {
	return "alarmd controlplane: FreezeSlotContract failed"
}

func (err *FreezeSlotContractError) Unwrap() error { return err.Err }

func freezeSlotContractError(class FreezeSlotContractFailureClass, err error) error {
	return &FreezeSlotContractError{Class: class, Err: err}
}

type DeterministicScheduleError struct{ Err error }

func (err *DeterministicScheduleError) Error() string {
	return fmt.Sprintf("alarmd controlplane: deterministic-invalid persisted Schedule: %v", err.Err)
}

func (err *DeterministicScheduleError) Unwrap() error { return err.Err }

type persistedScheduleSegment struct {
	Schedule         execution.FrozenQueryGroupSchedule `json:"schedule"`
	Plans            []PlanActivationRecord             `json:"plans"`
	ReactivatedAfter *execution.EvaluationTime          `json:"reactivated_after,omitempty"`
	// Repair marks the Segment the Control Leader opened in place of a
	// timeline it could not carry on (execution.SegmentRepair): the Worker
	// whose cursor stood in the lost Segments records the jump to it under
	// the mark's word. Omitted on every other Segment, and ignored by a build
	// without the field - its decode is not strict - which jumps silently as
	// before. It travels with the Segment through later cutovers and prunes,
	// so a closed repaired Segment still says what it was.
	Repair *execution.SegmentRepair `json:"repair,omitempty"`
}

// persistedScheduleTimeline is the stored shape every build of a deployment
// reads: an unreadable timeline is read as corrupt bytes
// (SCHEDULE_UNREADABLE) and rewritten by the Leader, never as another
// build's. A change to this shape, its Segments, or the validation a decode
// runs that an earlier build cannot read must bring its own rollout handling
// - a new schema version an earlier Leader leaves alone (other_schema), or a
// reading of the mixed fleet during the rollout - because nothing here tells
// an earlier build's Worker from corrupt bytes.
type persistedScheduleTimeline struct {
	SchemaVersion  string                       `json:"schema_version"`
	RecordRevision uint64                       `json:"record_revision"`
	QueryGroup     execution.QueryGroupIdentity `json:"query_group"`
	Segments       []persistedScheduleSegment   `json:"segments"`
	RetiredAt      *execution.EvaluationTime    `json:"retired_at,omitempty"`
}

// retiredBefore reports whether activating this Query Group at boundary
// reopens a retired timeline. It is the one predicate behind reactivation:
// the CAS side uses it to append a ReactivatedAfter Segment instead of
// creating a fresh timeline, and the reconciler uses it to restart the Query
// Group's Plans through WARMING. Both read the persisted timeline, so the
// answer does not depend on whether the Draining projection still remembers
// the Query Group.
func (timeline persistedScheduleTimeline) retiredBefore(boundary execution.EvaluationTime) bool {
	return timeline.RetiredAt != nil && *timeline.RetiredAt < boundary
}

type scheduleTimelineUpdate struct {
	expected []byte
	next     persistedScheduleTimeline
}

// Every Schedule timeline written here carries the same Catalog TTL as the
// Snapshot occurrence and the Active Set written next to it in ARGV[5]. No
// Slot can execute without its Snapshot, so a timeline that outlives the
// Snapshot it describes serves nobody; the Control Leader renews the
// timelines the current Activation still references on the same tick that
// renews the Snapshot, and every other timeline expires with its publication.
//
// The per-key EXISTS guard below runs only on the first activation a
// deployment ever performs: CompareAndSetInitialScheduleActivation rejects
// every expectation whose RecordRevision is not zero, so a running cluster
// never executes this script. A timeline left behind by a retired Query
// Group can only exist after at least one activation, so a retired key cannot
// reach this path through any code path. The one way to reach it is an
// administrative deletion of the activation header and records while the
// timeline keys are left in place: the header is then unavailable, this
// script refuses the leftover keys, InitialScheduleActivator.Ensure swallows
// that conflict and reads the header back, and every tick fails as
// unavailable until the leftover timelines expire with their Catalog TTL.
// That is the intended outcome of a partial deletion, not a gap, and "the key
// must not exist" is the right guard here. It is deliberately not relaxed to
// look symmetric with the branch of the cutover script that takes an empty
// expected value: relaxing it would let a stale timeline be silently
// overwritten on first activation with no test able to catch it. A retired
// Query Group that returns is handled by the caller of the cutover script,
// the reactivation branch of CompareAndSetPublicationScheduleActivation,
// which reads the persisted timeline and appends a ReactivatedAfter Segment
// instead of creating a fresh timeline, so expected carries the real prior
// bytes.
const compareAndSetInitialSchedulesScript = `
local header = redis.call('GET', KEYS[1])
if ARGV[1] == '' then
  if header then return 0 end
elseif not header or header ~= ARGV[1] then
  return 0
end
-- The active set is named by its digest and checked when written, so a
-- key of that name and length is the set (N15). ARGV[4] is its length, not
-- the set itself; checked here, in the write, rather than before it.
if redis.call('STRLEN', KEYS[3]) ~= tonumber(ARGV[4]) then return 0 end
local timelines = tonumber(ARGV[6])
local last_timeline = 3 + timelines
for index = 4, last_timeline do
  if redis.call('EXISTS', KEYS[index]) == 1 then return 0 end
end
redis.call('PEXPIRE', KEYS[3], ARGV[5])
redis.call('SET', KEYS[1], ARGV[2])
redis.call('SET', KEYS[2], ARGV[3])
for index = 4, last_timeline do
  redis.call('SET', KEYS[index], ARGV[index + 3], 'PX', ARGV[5])
end
-- Each rewritten timeline's revision goes onto its Assignment record in
-- this same write, where the record exists; the keys follow the timelines
-- and the revisions follow the payloads.
for offset = 1, #KEYS - last_timeline do
  local record = KEYS[last_timeline + offset]
  if redis.call('EXISTS', record) == 1 then
    redis.call('HSET', record, 'timeline_record_revision', ARGV[6 + timelines + offset])
  end
end
return 1
`

// Each timeline is fenced on the SHA-1 of the bytes the caller read, not on
// the bytes themselves: the call already carries every rewritten timeline
// once, and carrying the old bytes as well doubled a payload that had grown
// past what the write timeout allows. An empty expectation still means the
// key must be absent, and an existing key with empty content is present
// (an empty Lua string is true), so the two cases stay apart.
// compareAndSetCutoverSchedulesScript writes one activation: the header,
// the activation record, the Active Set's expiry, the activation delta and
// every Schedule timeline the activation changed, fenced on the bytes each
// timeline had when it was read. KEYS[4] is the delta of this record
// revision: the Query Groups whose timelines this same script writes, so a
// Worker that sees the new header knows which cached timelines to drop and
// which to keep, from the same write that changed them.
const compareAndSetCutoverSchedulesScript = `
-- Checked before anything is read or written: an error raised after the
-- first write leaves the writes before it in place, since a script is not
-- rolled back. A caller that passes the layout of an older version of this
-- script is refused here, whole.
local timelines = tonumber(ARGV[7])
if not timelines or ARGV[8] == nil or #KEYS < 5 + timelines or #ARGV < 8 + 2 * timelines + (#KEYS - 5 - timelines) then
  return redis.error_reply('alarmd cutover script: argument layout does not match')
end
local header = redis.call('GET', KEYS[1])
if not header or header ~= ARGV[1] then return 0 end
-- The active set is named by its digest and checked when written, so a
-- key of that name and length is the set (N15). ARGV[4] is its length, not
-- the set itself; checked here, in the write, rather than before it.
if redis.call('STRLEN', KEYS[3]) ~= tonumber(ARGV[4]) then return 0 end
local last_timeline = 5 + timelines
for index = 6, last_timeline do
  local current = redis.call('GET', KEYS[index])
  local expected_index = 2 * index - 3
  local expected = ARGV[expected_index]
  if expected == '' then
    if current then return 0 end
  elseif not current or redis.sha1hex(current) ~= expected then
    return 0
  end
end
redis.call('PEXPIRE', KEYS[3], ARGV[5])
redis.call('SET', KEYS[1], ARGV[2])
redis.call('SET', KEYS[2], ARGV[3])
redis.call('SET', KEYS[4], ARGV[6], 'PX', ARGV[5])
-- KEYS[5] is the set of Query Groups this cutover held back, with no
-- expiry: losing it would let the next cutover take them for unchanged. The
-- activation body counts it, so a set that is lost anyway is noticed.
if ARGV[8] == '' then
  redis.call('DEL', KEYS[5])
elseif ARGV[8] ~= '=' then
  redis.call('SET', KEYS[5], ARGV[8])
end
for index = 6, last_timeline do
  local next_index = 2 * index - 2
  redis.call('SET', KEYS[index], ARGV[next_index], 'PX', ARGV[5])
end
-- Each rewritten timeline's revision goes onto its Assignment record in
-- this same write, where the record exists; the keys follow the timelines
-- and the revisions follow the payloads.
for offset = 1, #KEYS - last_timeline do
  local record = KEYS[last_timeline + offset]
  if redis.call('EXISTS', record) == 1 then
    redis.call('HSET', record, 'timeline_record_revision', ARGV[8 + 2 * timelines + offset])
  end
end
return 1
`

const activationDeltaSchemaVersion = "alarmd-control-activation-delta-v1"

// activationDelta is what one activation changed, keyed by its record
// revision: the Query Groups whose Schedule timelines it wrote. A Worker
// keeps every other cached timeline across the header change. Full means the
// activation rewrote the timeline of every Query Group it leaves active, so
// the list would say nothing "drop everything" does not, and reads as that.
type activationDelta struct {
	SchemaVersion  string                         `json:"schema_version"`
	RecordRevision uint64                         `json:"record_revision"`
	Full           bool                           `json:"full,omitempty"`
	QueryGroups    []execution.QueryGroupIdentity `json:"query_groups,omitempty"`
}

// encodeActivationDelta lists what the activation changed unless the list
// covers every Query Group active after it. There is no count past which the
// list is cut: it once said "full" past 2000 Query Groups, a number the
// fleet had already outgrown, and every Worker then dropped every cached
// timeline and read each one it owns again, where a list would have kept
// those that did not change. The list is never the large part of the write:
// it holds at most one identity per Query Group the same write rewrites a
// whole timeline for, beside the whole active set.
func encodeActivationDelta(revision uint64, changed []execution.QueryGroupIdentity, active map[execution.QueryGroupIdentity]struct{}) ([]byte, error) {
	delta := activationDelta{SchemaVersion: activationDeltaSchemaVersion, RecordRevision: revision}
	if coversActive(changed, active) {
		delta.Full = true
	} else {
		delta.QueryGroups = append([]execution.QueryGroupIdentity(nil), changed...)
		sort.Slice(delta.QueryGroups, func(i, j int) bool { return delta.QueryGroups[i] < delta.QueryGroups[j] })
	}
	return json.Marshal(delta)
}

// coversActive is whether every Query Group in active is in changed.
func coversActive(changed []execution.QueryGroupIdentity, active map[execution.QueryGroupIdentity]struct{}) bool {
	if len(changed) < len(active) {
		return false
	}
	listed := make(map[execution.QueryGroupIdentity]struct{}, len(changed))
	for _, identity := range changed {
		listed[identity] = struct{}{}
	}
	for identity := range active {
		if _, ok := listed[identity]; !ok {
			return false
		}
	}
	return true
}

func (repository *RedisCatalogRepository) activationDeltaKey(revision uint64) string {
	return repository.prefix + ":activation_delta:" + strconv.FormatUint(revision, 10)
}

// loadActivationDelta reads the delta of one record revision. Absent, or
// unreadable, or written by another schema, it reports not present, and the
// reader drops everything as it would have without deltas.
func (repository *RedisCatalogRepository) loadActivationDelta(ctx context.Context, revision uint64) (activationDelta, bool, error) {
	payload, err := repository.client.Get(ctx, repository.activationDeltaKey(revision)).Bytes()
	if errors.Is(err, redis.Nil) {
		return activationDelta{}, false, nil
	}
	if err != nil {
		return activationDelta{}, false, activationDependencyIO(err)
	}
	var delta activationDelta
	if err := json.Unmarshal(payload, &delta); err != nil ||
		delta.SchemaVersion != activationDeltaSchemaVersion || delta.RecordRevision != revision {
		return activationDelta{}, false, nil
	}
	return delta, true, nil
}

// CompareAndSetPublicationScheduleActivation advances one confirmed
// publication at one shared EvaluationTime. Every previously active Query
// Group is either cut over or retired, and every new Query Group is activated
// in the same Redis CAS as the Plan activation fact.
func (repository *RedisCatalogRepository) CompareAndSetPublicationScheduleActivation(
	ctx context.Context,
	expected ActivationExpectation,
	next ActivationState,
	boundary execution.EvaluationTime,
	progress ScheduleActivationProgressReader,
) error {
	return repository.compareAndSetPublicationScheduleActivation(ctx, expected, next, boundary, progress, nil)
}

// compareAndSetPublicationScheduleActivation is the cutover with the Query
// Groups the Workers report an unreadable timeline for (reported, may be
// nil): each of them is read even when the manifest shows it unchanged, so
// the cutover that follows a report rewrites the timeline rather than
// trusting the manifest past it.
func (repository *RedisCatalogRepository) compareAndSetPublicationScheduleActivation(
	ctx context.Context,
	expected ActivationExpectation,
	next ActivationState,
	boundary execution.EvaluationTime,
	progress ScheduleActivationProgressReader,
	reported map[execution.QueryGroupIdentity]struct{},
) (err error) {
	if repository == nil || repository.client == nil || boundary <= 0 {
		return fmt.Errorf("%w: publication schedule activation is required", ErrCutoverRequest)
	}
	if err := validateActivationTransition(expected, next); err != nil {
		return err
	}
	if expected.RecordRevision == 0 {
		return fmt.Errorf("%w: publication schedule activation requires an existing activation", ErrCutoverRequest)
	}
	previous, err := repository.LoadActivation(ctx)
	if err != nil {
		return err
	}
	if !activationMatchesExpectation(previous, expected) {
		return ErrActivationConflict
	}
	if next.Pending != nil || next.Current.PublicationEpoch <= previous.Current.PublicationEpoch ||
		next.Current.SnapshotRevision == previous.Current.SnapshotRevision {
		return fmt.Errorf("%w: publication activation must advance to one new current publication", ErrCutoverRequest)
	}
	published, err := repository.loadPublishedGroups(ctx, next.Current)
	if err != nil {
		return err
	}
	next.SchemaVersion = activationSchemaVersion

	newGroups := published.groups
	previousContent, err := repository.loadActivatedContent(ctx, previous)
	if err != nil {
		return err
	}
	oldGroups := previousContent.groups
	previousBlocked := make(map[execution.QueryGroupIdentity]BlockedQueryGroup, len(previousContent.blocked))
	for _, group := range previousContent.blocked {
		previousBlocked[group.QueryGroup] = group
	}
	reactivating, held, _, err := repository.partitionReactivations(ctx, previous.Draining, newGroups, boundary, progress)
	if err != nil {
		return err
	}
	// A held Query Group is in the publication and stays in Draining: it
	// gets no Segment now, its Plans are not activated, and it is not part
	// of the population this activation must cover. It comes back through
	// the same-publication reactivation once it has drained.
	activeGroups := newGroups
	if len(held) > 0 {
		activeGroups = make(map[execution.QueryGroupIdentity]QueryGroup, len(newGroups))
		for identity, group := range newGroups {
			activeGroups[identity] = group
		}
		for _, projection := range held {
			delete(activeGroups, projection.QueryGroup)
		}
	}
	wantedDraining, err := expectedDrainingProjection(
		previous.Draining, oldGroups, newGroups, reactivating, boundary, repository.drainingRetirement(ctx, progress, boundary),
	)
	if err != nil {
		return err
	}
	if !sameDrainingProjection(wantedDraining, next.Draining) {
		return fmt.Errorf("%w: publication activation has an invalid draining projection", ErrCutoverRequest)
	}

	// next.Plans arrives as a candidate record for every Plan of the new
	// publication. Which candidates are persisted is decided below, per
	// Query Group, against the persisted open Segment; the records of a
	// Query Group whose content did not change are the previous ones.
	candidate := next
	carried, err := activationRecordMap(previous.Plans)
	if err != nil {
		return err
	}
	newContent := published.segmentContents()
	// Until this process has read every open Segment once and found each one
	// naming the content the manifest says it names, it trusts no manifest
	// entry: the first cutover of a process reads every carried-over Query
	// Group, later ones read only the Query Groups whose content or contexts
	// the manifest shows changed. Every writer keeps the open Segments and
	// the manifest in step, and the activation header serializes writers.
	readAll := !previousContent.complete || !repository.contentCutoverVerified.Load()
	// Only the Query Groups this cutover opens or re-cuts need their content:
	// the ones it keeps are decided from the content entries alone.
	needed := make([]execution.QueryGroupIdentity, 0)
	for identity, newGroup := range activeGroups {
		if _, existed := oldGroups[identity]; !existed {
			needed = append(needed, identity)
			continue
		}
		previousRefs, known := previousContent.refsFor(newGroup)
		_, wasBlocked := previousBlocked[identity]
		if readAll || wasBlocked || previousContent.digests[identity] != newContent[identity].digest || !known ||
			!execution.SameOutputContextRefs(previousRefs, newContent[identity].refs) {
			needed = append(needed, identity)
		}
	}
	if err := repository.materialize(ctx, published, needed); err != nil {
		return err
	}

	now := time.Unix(int64(boundary), 0)
	cutover := newCutoverFacts()
	cutover.contentSource = previousContent.source
	defer func() { repository.observeCutover(ctx, cutover, err) }()
	updates := make([]scheduleTimelineUpdate, 0, len(oldGroups)+len(newGroups))
	candidates := make([]pruneCandidate, 0, len(oldGroups))
	plans := make([]PlanActivationRecord, 0, len(candidate.Plans))
	readHoldPrevious := make(map[execution.PlanKey]readHoldOrigin)
	oldIdentities := make([]execution.QueryGroupIdentity, 0, len(oldGroups))
	for identity := range oldGroups {
		oldIdentities = append(oldIdentities, identity)
	}
	sort.Slice(oldIdentities, func(i, j int) bool { return oldIdentities[i] < oldIdentities[j] })
	// While every open Segment is read, the current activation is checked
	// the other way round too: a record it holds for a Plan no open Segment
	// carries is an activation that cannot be recovered from the Segments,
	// and a cutover must not quietly drop it.
	coveredPrevious := make(map[execution.PlanKey]struct{}, len(carried))
	// A Query Group whose open Segment fails a precondition only a write
	// outside this path could have broken is held back rather than failing
	// the whole publication: it keeps the records it carries and its
	// timeline is not written. Its records are kept apart from the others so
	// the coverage the publication owes is checked on everyone else.
	var blockedNow []BlockedQueryGroup
	var blockedPlans []PlanActivationRecord
	blockedGroups := make(map[execution.QueryGroupIdentity]struct{})
	reopened := 0
	// repaired counts the timelines this cutover rewrites because they did
	// not decode; they are counted rewritten once the write lands.
	repaired := 0
	repairedGroups := make(map[execution.QueryGroupIdentity]struct{})
	var previousPublished *PublishedContent
	previousPlansOf := func(group execution.QueryGroupIdentity) ([]execution.PlanKey, execution.ObjectDigest, []execution.OutputContextRef, error) {
		if earlier, ok := previousBlocked[group]; ok {
			return earlier.Plans, earlier.ActivatedDigest, earlier.ActivatedRefs, nil
		}
		if previousPublished == nil {
			content, err := repository.LoadPublishedContent(ctx, previous.Current)
			if err != nil {
				return nil, "", nil, err
			}
			previousPublished = &content
		}
		entry := previousPublished.Groups[group]
		return entry.Plans, entry.Digest, entry.Refs, nil
	}
	// unreadKeys is the Plans of the Query Groups the activation read left out
	// because their timelines did not decode: they have no record in
	// previous, which is the read's gap, not an activation that dropped them.
	unreadKeys := make(map[execution.PlanKey]struct{})
	for _, skipped := range previous.SkippedTimelines {
		if _, existed := oldGroups[skipped.QueryGroup]; !existed {
			continue
		}
		keys, _, _, keysErr := previousPlansOf(skipped.QueryGroup)
		if keysErr != nil {
			return keysErr
		}
		for _, key := range keys {
			if _, held := carried[key]; !held {
				unreadKeys[key] = struct{}{}
			}
		}
	}
	settle := func(group execution.QueryGroupIdentity, remains bool, reason, detail string,
		openDigest execution.ObjectDigest, openRefs []execution.OutputContextRef) error {
		keys, activatedDigest, activatedRefs, err := previousPlansOf(group)
		if err != nil {
			return err
		}
		for _, key := range keys {
			coveredPrevious[key] = struct{}{}
		}
		if !remains {
			// Leaving the publication: there is nothing to keep running, and
			// the draining projection already expects it gone.
			cutover.decided(cutoverRetiredUnwritten, group)
			return nil
		}
		for _, key := range keys {
			if record, ok := carried[key]; ok {
				blockedPlans = append(blockedPlans, record)
			}
		}
		blockedGroups[group] = struct{}{}
		blockedNow = append(blockedNow, blockedAt(previousBlocked, group, reason, detail, boundary,
			keys, activatedDigest, activatedRefs, openDigest, openRefs))
		cutover.decided(cutoverBlocked, group)
		return nil
	}
	// keptWithoutRead is the Query Groups the manifest shows unchanged, whose
	// open Segment is left as it is without a read. Every other one is read,
	// in pipelined batches a window ahead of the walk (cutoverTimelines): a
	// process's first cutover reads every open Segment, and one round trip
	// each is what made it tens of seconds on a few thousand Query Groups.
	// A Query Group a Worker reports an unreadable timeline for is read
	// whatever the manifest says: the manifest says nothing about the bytes.
	// It needs no content loaded for that (needed above): unchanged, its
	// records name the publication they were activated under, and a rewrite
	// takes that publication's content (segmentContentFor).
	keptWithoutRead := func(queryGroup execution.QueryGroupIdentity) bool {
		newGroup, remains := newGroups[queryGroup]
		_, named := reported[queryGroup]
		if _, wasBlocked := previousBlocked[queryGroup]; !remains || readAll || wasBlocked || named {
			return false
		}
		previousRefs, known := previousContent.refsFor(newGroup)
		return previousContent.digests[queryGroup] == newContent[queryGroup].digest && known &&
			execution.SameOutputContextRefs(previousRefs, newContent[queryGroup].refs)
	}
	toRead := make([]execution.QueryGroupIdentity, 0, len(oldIdentities))
	for _, queryGroup := range oldIdentities {
		if !keptWithoutRead(queryGroup) {
			toRead = append(toRead, queryGroup)
		}
	}
	timelines := repository.cutoverTimelines(toRead)
	// behind is the latest open Segment the walk found starting at or after
	// the boundary, within MaxClockSkew of it: the activation is cut again
	// one second past it (boundaryBehindError) rather than settling the
	// Query Group as if it could not be cut.
	var behind *boundaryBehindError
	for _, queryGroup := range oldIdentities {
		// Recorded before anything can fail on it: the cutover returns at its
		// first failure, so this names the one that stopped it.
		cutover.failedAt(queryGroup)
		newGroup, remains := newGroups[queryGroup]
		if keptWithoutRead(queryGroup) {
			// Kept without a read: the manifest names the same content and
			// the same contexts, so the open Segment is left as it is.
			kept := make([]PlanActivationRecord, 0, len(newGroup.Plans))
			missing := false
			for _, plan := range newGroup.Plans {
				record, ok := carried[plan.Key()]
				if !ok {
					missing = true
					break
				}
				kept = append(kept, record)
			}
			if missing {
				if err := settle(queryGroup, remains, CutoverReasonActivationRecordMissing,
					"a kept Query Group has a Plan without a current activation record", "", nil); err != nil {
					return err
				}
				continue
			}
			plans = append(plans, kept...)
			cutover.decided(cutoverKept, queryGroup)
			continue
		}
		timeline, raw, err := timelines.timeline(ctx, queryGroup)
		if errors.Is(err, ErrScheduleUnavailable) {
			// The key is gone: evicted, or expired. This used to fail the whole
			// cutover as a dependency that did not answer, on every publication,
			// under a word that said to wait. The Query Group ran nothing without
			// its timeline; it is opened again as a new one, and the script
			// writes only if the key is still absent then.
			keys, _, _, keysErr := previousPlansOf(queryGroup)
			if keysErr != nil {
				return keysErr
			}
			for _, key := range keys {
				coveredPrevious[key] = struct{}{}
			}
			if !remains {
				cutover.decided(cutoverRetiredUnwritten, queryGroup)
				continue
			}
			// The candidate records say which publication the Segment names: the
			// new one when the content changed, the one the carried records were
			// activated under when it did not - its content is the same, and the
			// records are kept as they were (segmentContentFor). The Segment is
			// marked, so the Worker whose cursor stood in the lost timeline
			// records the Slots it lost under SCHEDULE_REOPENED rather than
			// jumping past them: a key that went missing is named, never taken
			// for benign. Written only while the key is still absent.
			opened, openErr := repository.repairedQueryGroupTimeline(ctx, published, candidate, newGroup, boundary, nil,
				execution.SegmentRepair{Kind: execution.SegmentRepairAbsent, AtUnixMilli: int64(boundary) * 1000})
			if openErr != nil {
				return openErr
			}
			updates = append(updates, opened.update)
			plans = append(plans, opened.records...)
			reopened++
			cutover.decided(cutoverReopened, queryGroup)
			continue
		}
		var unreadable *DeterministicScheduleError
		if errors.As(err, &unreadable) {
			// Bytes that do not decode: nothing in them can be carried on, and
			// holding the Query Group back with them left it running nothing
			// until somebody deleted the key by hand. A Query Group that stays
			// gets the timeline a rewrite gives it - one Segment from the
			// boundary on the content and records it runs, marked, fenced on
			// these bytes. One that leaves, or whose bytes another schema
			// wrote, or whose replacement cannot be built, is settled as
			// before.
			detail := "timeline unreadable: " + err.Error()
			if remains && !writtenByAnotherSchema(raw) {
				opened, repairErr := repository.repairedQueryGroupTimeline(ctx, published, candidate, newGroup, boundary, raw,
					execution.SegmentRepair{Kind: execution.SegmentRepairUnreadable, AtUnixMilli: int64(boundary) * 1000})
				if repairErr == nil {
					keys, _, _, keysErr := previousPlansOf(queryGroup)
					if keysErr != nil {
						return keysErr
					}
					for _, key := range keys {
						coveredPrevious[key] = struct{}{}
					}
					updates = append(updates, opened.update)
					plans = append(plans, opened.records...)
					repaired++
					repairedGroups[queryGroup] = struct{}{}
					cutover.decided(cutoverRepaired, queryGroup)
					continue
				}
				repository.timelineRepairs.add(TimelineRepairFailed, 1)
				repository.observeTimelineRepairFailure(ctx, queryGroup, repairErr)
				detail += "; rewrite failed: " + repairErr.Error()
			} else if remains {
				repository.timelineRepairs.add(TimelineRepairOtherSchema, 1)
			}
			if err := settle(queryGroup, remains, CutoverReasonTimelineMissing, detail, "", nil); err != nil {
				return err
			}
			continue
		}
		if err != nil {
			return err
		}
		if _, named := reported[queryGroup]; named {
			repository.timelineRepairs.add(TimelineRepairDecodesAgain, 1)
		}
		cutover.read++
		last := len(timeline.Segments) - 1
		if last < 0 || timeline.RetiredAt != nil {
			if err := settle(queryGroup, remains, CutoverReasonTimelineMissing,
				fmt.Sprintf("segments=%d retired_at=%v", len(timeline.Segments), timeline.RetiredAt), "", nil); err != nil {
				return err
			}
			continue
		}
		open := timeline.Segments[last]
		if start := open.Schedule.Segment.Start; open.Schedule.Segment.End == nil && start >= boundary &&
			time.Duration(start-boundary)*time.Second < execution.MaxClockSkew {
			// An open Segment that starts at the boundary or after it: the
			// activation before this one was cut in the same second, or on
			// a clock ahead of this one. It cannot be closed at the
			// boundary (a Segment ending where it starts is invalid), and
			// settling it left a Query Group that leaves the publication
			// with its timeline open on its old Plans, current and draining
			// at once. Every such Segment is found first; the cutover then
			// refuses, naming the boundary past all of them, and the
			// reconciler cuts there.
			if behind == nil || start+1 > behind.floor {
				behind = &boundaryBehindError{floor: start + 1, conflict: &ScheduleConflictError{
					Reason: CutoverReasonBoundaryBehindOpenSegment, QueryGroup: queryGroup,
					Detail: fmt.Sprintf("open_start=%d boundary=%d", start, boundary)}}
			}
			continue
		}
		if open.Schedule.Segment.End != nil || open.Schedule.Segment.Start >= boundary {
			end := "open"
			if open.Schedule.Segment.End != nil {
				end = fmt.Sprintf("%d", *open.Schedule.Segment.End)
			}
			if err := settle(queryGroup, remains, CutoverReasonOpenSegmentClosed,
				fmt.Sprintf("open_start=%d open_end=%s boundary=%d", open.Schedule.Segment.Start, end, boundary), "", nil); err != nil {
				return err
			}
			continue
		}
		openRefs := open.Schedule.Segment.OutputContextRefs
		if count := len(open.Schedule.Segment.OutputContextRevisions); count > 0 {
			openRefs = open.Schedule.Segment.OutputContextRevisions[count-1].Refs
		}
		// A source that names the content must agree with the Segment; a
		// Segment that disagrees was changed outside this path, and this path
		// does not repair it: it is held back, and deleting its timeline key
		// lets the next cutover open it again. A Segment that names no content
		// has nothing to disagree with; it is cut below, as any Segment whose
		// content is not the published one is.
		if oldDigest, named := previousContent.digests[queryGroup]; named && open.Schedule.Segment.ObjectDigest != "" &&
			open.Schedule.Segment.ObjectDigest != oldDigest {
			if err := settle(queryGroup, remains, CutoverReasonOpenDigestMismatch,
				fmt.Sprintf("open_digest=%s activation_digest=%s published_digest=%s content_source=%s",
					open.Schedule.Segment.ObjectDigest, oldDigest, newContent[queryGroup].digest, previousContent.source),
				open.Schedule.Segment.ObjectDigest, openRefs); err != nil {
				return err
			}
			continue
		}
		if err := validateOpenSegmentActivation(previous, open); err != nil {
			if err := settle(queryGroup, remains, CutoverReasonActivationRecordMissing, err.Error(),
				open.Schedule.Segment.ObjectDigest, openRefs); err != nil {
				return err
			}
			continue
		}
		for _, record := range open.Plans {
			coveredPrevious[record.Fact.Key()] = struct{}{}
		}
		if remains && open.Schedule.Segment.ObjectDigest != "" && open.Schedule.Segment.ObjectDigest == newContent[queryGroup].digest {
			// Same execution content: the Segment and its records stay. Only
			// the output contexts may have moved, and they move by revision.
			plans = append(plans, open.Plans...)
			segment := open.Schedule.Segment
			inForce := segment.OutputContextRefs
			if count := len(segment.OutputContextRevisions); count > 0 {
				inForce = segment.OutputContextRevisions[count-1].Refs
			}
			if execution.SameOutputContextRefs(inForce, newContent[queryGroup].refs) {
				cutover.decided(cutoverKept, queryGroup)
				continue
			}
			revised := open.Schedule
			revised.Segment.OutputContextRevisions = append(append([]execution.OutputContextRevision(nil), segment.OutputContextRevisions...),
				execution.OutputContextRevision{Since: repository.outputContextRevisionSince(segment, boundary), Refs: newContent[queryGroup].refs})
			cutover.revisionsFolded += pruneOutputContextRevisions(&revised, repository.segmentRetention, now)
			if err := revised.Validate(); err != nil {
				return err
			}
			timeline.Segments[last].Schedule = revised
			timeline.RecordRevision++
			if err := validateScheduleTimeline(timeline); err != nil {
				return err
			}
			if dead := repository.deadSegmentPrefix(timeline, now); dead > 0 {
				candidates = append(candidates, pruneCandidate{update: len(updates), dead: dead})
			}
			updates = append(updates, scheduleTimelineUpdate{expected: raw, next: timeline})
			cutover.decided(cutoverRevised, queryGroup)
			continue
		}
		closed := open.Schedule
		closed.Segment.End = &boundary
		if err := closed.Validate(); err != nil {
			return err
		}
		closedRecords := make(map[execution.PlanKey]PlanActivationRecord, len(open.Plans))
		for _, record := range open.Plans {
			closedRecords[record.Fact.Key()] = record
		}
		for _, plan := range closed.Plans {
			record := closedRecords[plan.Key()]
			origin := readHoldOrigin{generation: record.Fact.Selected.StateGeneration}
			last := int64(boundary) - 1
			last -= (last - int64(plan.Spec.Alignment)) % plan.Spec.EvaluationIntervalSeconds
			// The same last legal Slot readhold's closeRecord fixes.
			if last < int64(closed.Segment.Start) || !plan.Spec.IsAligned(execution.EvaluationTime(last)) {
				// An intermediate segment that never ran a Slot adds no new
				// deadline. Keep the previous real segment's bridge directly.
				if previous := record.PreviousReadHold; previous != nil {
					origin.ref = *previous
					readHoldPrevious[plan.Key()] = origin
					continue
				}
				if len(timeline.Segments) == 1 {
					continue
				}
				origin.ref = ReadHoldPredecessorRef{QueryGroup: queryGroup, ClosedAt: boundary}
			} else {
				origin.ref = ReadHoldPredecessorRef{QueryGroup: queryGroup, ClosedAt: boundary, PreviousSlot: execution.EvaluationTime(last),
					CompletionOffsetMillis: plan.Spec.CompletionOffsetSeconds() * 1000}
			}
			readHoldPrevious[plan.Key()] = origin
		}
		timeline.Segments[last].Schedule = closed
		timeline.RecordRevision++
		if remains {
			segment, err := scheduleSegmentForGroup(published.content.Publication, newGroup, boundary,
				published.content.Groups[queryGroup])
			if err != nil {
				return err
			}
			opened, err := repository.materializeSchedule(ctx, segment)
			if err != nil {
				return err
			}
			records, err := activationRecordsForSchedule(candidate, opened)
			if err != nil {
				return err
			}
			timeline.Segments = append(timeline.Segments, persistedScheduleSegment{Schedule: opened, Plans: records})
			plans = append(plans, records...)
			cutover.decided(cutoverCut, queryGroup)
		} else {
			retiredAt := boundary
			timeline.RetiredAt = &retiredAt
			cutover.decided(cutoverRetired, queryGroup)
		}
		if err := validateScheduleTimeline(timeline); err != nil {
			return err
		}
		if dead := repository.deadSegmentPrefix(timeline, now); dead > 0 {
			candidates = append(candidates, pruneCandidate{update: len(updates), dead: dead})
		}
		updates = append(updates, scheduleTimelineUpdate{expected: raw, next: timeline})
	}
	if behind != nil {
		cutover.failedAt(behind.conflict.QueryGroup)
		return behind
	}
	if readAll {
		// Both ways round: every record the activation holds is carried by an
		// open Segment, and every Plan an open Segment carries has a record -
		// but for the Plans of a Query Group the activation read could not
		// decode, whose records are what this cutover writes back.
		covered := 0
		for key := range coveredPrevious {
			if _, held := carried[key]; held {
				covered++
				continue
			}
			if _, unread := unreadKeys[key]; !unread {
				return fmt.Errorf("%w: an open Segment carries Plan %v the current activation has no record for", ErrActivationRecordMissing, key)
			}
		}
		if covered != len(carried) {
			return fmt.Errorf("%w: current activation names Plans no open Segment carries", ErrActivationRecordMissing)
		}
	}
	newIdentities := make([]execution.QueryGroupIdentity, 0, len(activeGroups))
	for identity := range activeGroups {
		if _, existed := oldGroups[identity]; !existed {
			newIdentities = append(newIdentities, identity)
		}
	}
	sort.Slice(newIdentities, func(i, j int) bool { return newIdentities[i] < newIdentities[j] })
	for _, queryGroup := range newIdentities {
		opened, err := repository.openQueryGroupTimeline(ctx, published.content.Publication, newGroups[queryGroup],
			published.content.Groups[queryGroup], boundary, candidate, now, cutover)
		if err != nil {
			return err
		}
		if opened.dead > 0 {
			candidates = append(candidates, pruneCandidate{update: len(updates), dead: opened.dead})
		}
		updates = append(updates, opened.update)
		plans = append(plans, opened.records...)
	}
	// The link is written in the existing timeline/activation CAS. A new
	// owner can find the previous QG without scanning state or relying on the
	// shorter-lived draining projection. Kept links survive content changes
	// until their lifetime.
	linker := readHoldLinker{origins: readHoldPrevious, carried: carried, facts: cutover,
		expiredBefore: boundary - execution.EvaluationTime(ReadHoldLinkLifetime/time.Second)}
	for i := range updates {
		for j := range updates[i].next.Segments {
			segment := &updates[i].next.Segments[j]
			if segment.Schedule.Segment.Start == boundary && segment.Schedule.Segment.End == nil {
				linker.carry(segment.Plans, segment.Schedule.Segment.QueryGroup, true)
			}
		}
	}
	groupsByPlan := make(map[execution.PlanKey]execution.QueryGroupIdentity)
	for group := range activeGroups {
		for _, key := range published.content.Groups[group].Plans {
			groupsByPlan[key] = group
		}
	}
	for i := range plans {
		linker.carry(plans[i:i+1], groupsByPlan[plans[i].Fact.Key()], false)
	}
	// Coverage is owed by everyone the cutover did not hold back. A blocked
	// Query Group's carried records name what it ran, which may not be the
	// Plans the publication gives it now; a carried record for a Plan another
	// Query Group now owns gives way to that one.
	coverageGroups := activeGroups
	if len(blockedGroups) > 0 {
		coverageGroups = make(map[execution.QueryGroupIdentity]QueryGroup, len(activeGroups))
		for identity, group := range activeGroups {
			if _, blocked := blockedGroups[identity]; !blocked {
				coverageGroups[identity] = group
			}
		}
	}
	if err := validateContentCoverage(plans, coverageGroups); err != nil {
		return err
	}
	owned := make(map[execution.PlanKey]struct{}, len(plans))
	for _, record := range plans {
		owned[record.Fact.Key()] = struct{}{}
	}
	for _, record := range blockedPlans {
		if _, taken := owned[record.Fact.Key()]; taken {
			continue
		}
		owned[record.Fact.Key()] = struct{}{}
		plans = append(plans, record)
	}
	sort.Slice(plans, func(i, j int) bool { return lessPlanIdentity(plans[i].Fact.Plan, plans[j].Fact.Plan) })
	next.Plans = plans
	next.BlockedCount, next.BlockedDigest = len(blockedNow), blockedDigest(blockedNow)
	blockedPayload, err := encodeBlockedSet(blockedNow)
	if err != nil {
		return err
	}
	// The assembled state is validated the way the candidate was at the top:
	// the active set reference is only assigned by the persistence step.
	assembled := next
	assembled.SchemaVersion = ""
	if err := validateActivationState(assembled); err != nil {
		return err
	}
	if err := repository.pruneTimelines(ctx, updates, candidates, progress, cutover); err != nil {
		return err
	}
	if err := repository.persistCutoverActivation(ctx, expected, next, updates, cutover, blockedPayload); err != nil {
		if errors.Is(err, ErrActivationConflict) {
			repository.timelineRepairs.add(TimelineRepairConflict, repaired)
		}
		return err
	}
	repository.timelineRepairs.add(TimelineRepairRewritten, repaired)
	if len(previous.SkippedTimelines) > 0 {
		repository.skippedTimelines.stillUnread(previous.SkippedTimelines, repairedGroups)
	}
	repository.blocked.record(blockedNow, previousContent.accounting, reopened, repository.scheduleTimelineKey)
	if readAll {
		repository.contentCutoverVerified.Store(true)
	}
	return nil
}

// cutoverTimelines is the stored bytes of the timelines a cutover reads, in
// the order its walk reads them, a window at a time (redisbatch.Windows):
// the timelines after the last whose lengths add up to at most the cutover's
// read bound, or the one timeline larger than it, one pipeline of values,
// with each timeline's length read once in pipelines of redisbatch.Batch.
// The walk asks for the next timeline, and the next window is read when it
// passes the last. A window is let go when the walk moves past it; the
// bytes the walk keeps are the fences of the timelines it writes. Reading
// them all before the walk held every open Segment of a process's first
// cutover at once.
//
// Each is decoded as the one read the cutover used to make would have:
// absent is ErrScheduleUnavailable, bytes that do not decode are a
// DeterministicScheduleError returned beside those bytes, and the bytes are
// the expectation the write is fenced on. A read that fails fails the
// cutover, as the single read it replaces did, and so does a window Redis
// answered any key of with an error (LOADING, BUSY, a key of another type;
// redisbatch.UnansweredError): that says nothing about the timeline, and the
// cutover writes nothing.
type cutoverTimelines struct {
	identities []execution.QueryGroupIdentity
	windows    *redisbatch.Windows
	// window holds the values of identities[start:start+len(window)];
	// next is the index of the one the walk asks for next.
	window      []redisbatch.Value
	start, next int
}

func (repository *RedisCatalogRepository) cutoverTimelines(identities []execution.QueryGroupIdentity) *cutoverTimelines {
	keys := make([]string, len(identities))
	for index, identity := range identities {
		keys[index] = repository.scheduleTimelineKey(identity)
	}
	return &cutoverTimelines{identities: identities,
		windows: redisbatch.NewWindows(repository.client, keys, repository.cutoverReadBound())}
}

// timeline is the next Query Group's timeline; the walk asks for them in
// the order it was given them.
func (timelines *cutoverTimelines) timeline(ctx context.Context, queryGroup execution.QueryGroupIdentity) (
	persistedScheduleTimeline, []byte, error,
) {
	if timelines.next >= len(timelines.identities) || timelines.identities[timelines.next] != queryGroup {
		return persistedScheduleTimeline{}, nil, fmt.Errorf("alarmd controlplane: cutover read %s out of order", queryGroup)
	}
	if timelines.next >= timelines.start+len(timelines.window) {
		// The window before is dropped before the next is read: only one is
		// held at a time.
		timelines.window = nil
		start, window, err := timelines.windows.Next(ctx)
		if err != nil {
			return persistedScheduleTimeline{}, nil, activationDependencyIO(err)
		}
		if start != timelines.next || len(window) == 0 {
			return persistedScheduleTimeline{}, nil, errors.New("alarmd controlplane: a cutover read returned the wrong shape")
		}
		timelines.window, timelines.start = window, start
	}
	value := timelines.window[timelines.next-timelines.start]
	timelines.next++
	if value.Missing {
		return persistedScheduleTimeline{}, nil, ErrScheduleTimelineAbsent
	}
	timeline, err := decodeScheduleTimeline(queryGroup, value.Raw)
	if err != nil {
		// The bytes go back with the decode failure: a rewrite of the
		// timeline is fenced on exactly them.
		return persistedScheduleTimeline{}, value.Raw, err
	}
	return timeline, value.Raw, nil
}

// CompareAndSetInitialScheduleActivation establishes zero or more first
// Schedule Segments together with their Plan activation facts. Module 02 owns
// the choice of facts; this method only validates and atomically persists them.
// openedQueryGroupTimeline is one Query Group's timeline with a Segment opened
// for the publication: new when the Query Group had none, reopened after its
// retirement otherwise.
type openedQueryGroupTimeline struct {
	update  scheduleTimelineUpdate
	records []PlanActivationRecord
	dead    int
}

// openQueryGroupTimeline opens the publication's Segment for a Query Group
// that the current activation does not run: one the publication adds, one
// that returns from a retirement its Draining projection has forgotten, or
// one that was held out of an earlier activation and has now drained. A
// retired timeline may only be reopened once its retirement lies before the
// boundary.
func (repository *RedisCatalogRepository) openQueryGroupTimeline(
	ctx context.Context,
	publication SnapshotPublicationRef,
	group QueryGroup,
	named ContentEntry,
	boundary execution.EvaluationTime,
	candidate ActivationState,
	now time.Time,
	cutover *cutoverFacts,
) (openedQueryGroupTimeline, error) {
	segment, err := scheduleSegmentForGroup(publication, group, boundary, named)
	if err != nil {
		return openedQueryGroupTimeline{}, err
	}
	opened, err := repository.materializeSchedule(ctx, segment)
	if err != nil {
		return openedQueryGroupTimeline{}, err
	}
	records, err := activationRecordsForSchedule(candidate, opened)
	if err != nil {
		return openedQueryGroupTimeline{}, err
	}
	result := openedQueryGroupTimeline{records: records}
	timeline, raw, err := repository.loadScheduleTimelineForUpdate(ctx, group.Identity)
	cutover.read++
	switch {
	case errors.Is(err, ErrScheduleUnavailable):
		timeline = persistedScheduleTimeline{SchemaVersion: scheduleTimelineSchemaVersion,
			RecordRevision: 1, QueryGroup: group.Identity,
			Segments: []persistedScheduleSegment{{Schedule: opened, Plans: records}}}
	case err != nil:
		return openedQueryGroupTimeline{}, err
	default:
		// Whether the Query Group is new or returning is decided by its
		// persisted timeline, not by the Draining projection: the projection
		// drops a Query Group as soon as one activation sees it drained, while
		// its retired timeline lives on for the Catalog TTL. Appending to the
		// retired timeline keeps the Segments a Slot replayed from before the
		// retirement still reads, and hands the CAS the real prior bytes to
		// fence on.
		if !timeline.retiredBefore(boundary) {
			return openedQueryGroupTimeline{}, ErrScheduleConflict
		}
		retiredAt := *timeline.RetiredAt
		timeline.RetiredAt = nil
		timeline.RecordRevision++
		timeline.Segments = append(timeline.Segments, persistedScheduleSegment{
			Schedule: opened, Plans: records, ReactivatedAfter: &retiredAt,
		})
		result.dead = repository.deadSegmentPrefix(timeline, now)
	}
	if err := validateScheduleTimeline(timeline); err != nil {
		return openedQueryGroupTimeline{}, err
	}
	result.update = scheduleTimelineUpdate{expected: raw, next: timeline}
	cutover.decided(cutoverAdded, group.Identity)
	return result, nil
}

// partitionReactivations splits the Draining Query Groups the publication
// brings back into the ones whose retirement has drained (reactivating) and
// the ones whose has not (held), and says how many reappeared in all. The
// reconciler and both CAS paths decide by it, so the Draining projection the
// reconciler proposes is the one the CAS accepts.
func (repository *RedisCatalogRepository) partitionReactivations(
	ctx context.Context,
	draining []DrainingQueryGroup,
	newGroups map[execution.QueryGroupIdentity]QueryGroup,
	boundary execution.EvaluationTime,
	progress ScheduleActivationProgressReader,
) (map[execution.QueryGroupIdentity]struct{}, []DrainingQueryGroup, int, error) {
	reactivating := make(map[execution.QueryGroupIdentity]struct{})
	var held []DrainingQueryGroup
	reappeared := 0
	for _, projection := range draining {
		if _, exists := newGroups[projection.QueryGroup]; !exists {
			continue
		}
		reappeared++
		reactivatable, err := repository.drainingReactivatable(ctx, projection, boundary, progress)
		if err != nil {
			return nil, nil, 0, err
		}
		if !reactivatable {
			held = append(held, projection)
			continue
		}
		reactivating[projection.QueryGroup] = struct{}{}
	}
	return reactivating, held, reappeared, nil
}

// CompareAndSetHeldReactivation brings Query Groups that an earlier
// activation held out of the current publication back into it, once their
// retirement has drained. The publication does not change: the record
// revision advances by one, the reactivated Query Groups leave Draining and
// get their Segment opened, and their Plans join the activation. Nothing
// else about the activation moves. next carries the reconciler's proposal;
// reactivating names the Query Groups it decided have drained, and the CAS
// decides the same way before it writes.
func (repository *RedisCatalogRepository) CompareAndSetHeldReactivation(
	ctx context.Context,
	expected ActivationExpectation,
	next ActivationState,
	reactivating map[execution.QueryGroupIdentity]struct{},
	boundary execution.EvaluationTime,
	progress ScheduleActivationProgressReader,
) (err error) {
	if repository == nil || repository.client == nil || boundary <= 0 || len(reactivating) == 0 {
		return errors.New("alarmd controlplane: held reactivation is required")
	}
	if err := validateActivationTransition(expected, next); err != nil {
		return err
	}
	previous, err := repository.LoadActivation(ctx)
	if err != nil {
		return err
	}
	if !activationMatchesExpectation(previous, expected) {
		return ErrActivationConflict
	}
	if next.Pending != nil || next.Current != previous.Current {
		return errors.New("alarmd controlplane: held reactivation must keep the current publication")
	}
	published, err := repository.loadPublishedGroups(ctx, previous.Current)
	if err != nil {
		return err
	}
	groups := published.groups
	drained, _, _, err := repository.partitionReactivations(ctx, previous.Draining, groups, boundary, progress)
	if err != nil {
		return err
	}
	for identity := range reactivating {
		if _, ok := drained[identity]; !ok {
			return ErrReactivationNotDrained
		}
	}
	wantedDraining := make([]DrainingQueryGroup, 0, len(previous.Draining))
	for _, projection := range previous.Draining {
		if _, reactivated := reactivating[projection.QueryGroup]; reactivated {
			continue
		}
		wantedDraining = append(wantedDraining, projection)
	}
	if !sameDrainingProjection(wantedDraining, next.Draining) {
		return errors.New("alarmd controlplane: held reactivation has an invalid draining projection")
	}
	next.SchemaVersion = activationSchemaVersion
	now := time.Unix(int64(boundary), 0)
	cutover := newCutoverFacts()
	cutover.contentSource = "held"
	defer func() { repository.observeCutover(ctx, cutover, err) }()
	identities := make([]execution.QueryGroupIdentity, 0, len(reactivating))
	for identity := range reactivating {
		identities = append(identities, identity)
	}
	sort.Slice(identities, func(i, j int) bool { return identities[i] < identities[j] })
	if err := repository.materialize(ctx, published, identities); err != nil {
		return err
	}
	updates := make([]scheduleTimelineUpdate, 0, len(identities))
	candidates := make([]pruneCandidate, 0, len(identities))
	plans := append([]PlanActivationRecord(nil), previous.Plans...)
	for _, identity := range identities {
		opened, err := repository.openQueryGroupTimeline(ctx, previous.Current, groups[identity],
			published.content.Groups[identity], boundary, next, now, cutover)
		if err != nil {
			return err
		}
		if opened.dead > 0 {
			candidates = append(candidates, pruneCandidate{update: len(updates), dead: opened.dead})
		}
		updates = append(updates, opened.update)
		plans = append(plans, opened.records...)
	}
	sort.Slice(plans, func(i, j int) bool { return lessPlanIdentity(plans[i].Fact.Plan, plans[j].Fact.Plan) })
	next.Plans = plans
	assembled := next
	assembled.SchemaVersion = ""
	if err := validateActivationState(assembled); err != nil {
		return err
	}
	if err := repository.pruneTimelines(ctx, updates, candidates, progress, cutover); err != nil {
		return err
	}
	// The publication does not change, and neither does the set of Query
	// Groups a cutover held back from it.
	next.BlockedCount, next.BlockedDigest = previous.BlockedCount, previous.BlockedDigest
	return repository.persistCutoverActivation(ctx, expected, next, updates, cutover, blockedSetUnchanged)
}

func (repository *RedisCatalogRepository) CompareAndSetInitialScheduleActivation(
	ctx context.Context,
	expected ActivationExpectation,
	next ActivationState,
	facts []execution.InitialScheduleActivationFact,
) error {
	if repository == nil || repository.client == nil {
		return errors.New("alarmd controlplane: initial schedule activation is required")
	}
	if err := validateActivationTransition(expected, next); err != nil {
		return err
	}
	if expected.RecordRevision != 0 {
		return errors.New("alarmd controlplane: initial schedule activation requires empty persisted state")
	}
	next.SchemaVersion = activationSchemaVersion
	timelines := make([]persistedScheduleTimeline, 0, len(facts))
	seen := make(map[execution.QueryGroupIdentity]struct{}, len(facts))
	for _, fact := range facts {
		schedule, err := repository.materializeSchedule(ctx, fact.Segment)
		if err != nil {
			return err
		}
		if err := fact.Validate(schedule); err != nil {
			return err
		}
		if _, duplicate := seen[fact.Segment.QueryGroup]; duplicate {
			return errors.New("alarmd controlplane: duplicate initial Query Group schedule")
		}
		seen[fact.Segment.QueryGroup] = struct{}{}
		records, err := activationRecordsForSchedule(next, schedule)
		if err != nil {
			return err
		}
		timelines = append(timelines, persistedScheduleTimeline{SchemaVersion: scheduleTimelineSchemaVersion,
			RecordRevision: 1, QueryGroup: fact.Segment.QueryGroup,
			Segments: []persistedScheduleSegment{{Schedule: schedule, Plans: records}}})
	}
	if err := validateInitialActivationCoverage(next, timelines); err != nil {
		return err
	}
	return repository.persistInitialActivation(ctx, expected, next, timelines)
}

func validateInitialActivationCoverage(state ActivationState, timelines []persistedScheduleTimeline) error {
	wanted, err := activationRecordMap(state.Plans)
	if err != nil {
		return err
	}
	covered := make(map[execution.PlanKey]PlanActivationRecord, len(wanted))
	for _, timeline := range timelines {
		for _, record := range timeline.Segments[0].Plans {
			if _, duplicate := covered[record.Fact.Key()]; duplicate {
				return errors.New("alarmd controlplane: initial Schedule Segments contain duplicate Plan activation")
			}
			covered[record.Fact.Key()] = record
		}
	}
	if len(covered) != len(wanted) {
		return errors.New("alarmd controlplane: initial Schedule Segments must exactly cover Plan activation")
	}
	for identity, record := range wanted {
		if !covered[identity].Equal(record) {
			return errors.New("alarmd controlplane: initial Schedule Segments must exactly cover Plan activation")
		}
	}
	return nil
}

func activationMatchesExpectation(state ActivationState, expected ActivationExpectation) bool {
	if state.RecordRevision != expected.RecordRevision || state.Current != expected.Current {
		return false
	}
	if state.Pending == nil || expected.Pending == nil {
		return state.Pending == nil && expected.Pending == nil
	}
	return *state.Pending == *expected.Pending
}

func validateOpenSegmentActivation(state ActivationState, segment persistedScheduleSegment) error {
	current, err := activationRecordMap(state.Plans)
	if err != nil {
		return err
	}
	for _, record := range segment.Plans {
		if !current[record.Fact.Key()].Equal(record) {
			return errors.New("alarmd controlplane: open Schedule Segment differs from current Plan activation")
		}
	}
	return nil
}

func activationRecordMap(records []PlanActivationRecord) (map[execution.PlanKey]PlanActivationRecord, error) {
	result := make(map[execution.PlanKey]PlanActivationRecord, len(records))
	for _, record := range records {
		if _, duplicate := result[record.Fact.Key()]; duplicate {
			return nil, errors.New("alarmd controlplane: duplicate Plan activation")
		}
		result[record.Fact.Key()] = record
	}
	return result, nil
}

func validateActivationTransition(expected ActivationExpectation, next ActivationState) error {
	if err := validateActivationState(next); err != nil {
		return err
	}
	if next.RecordRevision != expected.RecordRevision+1 {
		return errors.New("alarmd controlplane: activation record revision must advance by one")
	}
	if expected.RecordRevision == 0 && (expected.Current != (SnapshotPublicationRef{}) || expected.Pending != nil) {
		return errors.New("alarmd controlplane: initial activation expectation must be empty")
	}
	return nil
}

func (repository *RedisCatalogRepository) persistInitialActivation(
	ctx context.Context,
	expected ActivationExpectation,
	next ActivationState,
	timelines []persistedScheduleTimeline,
) error {
	identities := make([]execution.QueryGroupIdentity, 0, len(timelines))
	for _, timeline := range timelines {
		identities = append(identities, timeline.QueryGroup)
	}
	ref, activePayload, err := repository.persistAndVerifyActiveQGSet(ctx, identities)
	if err != nil {
		return err
	}
	next.ActiveQGSetRef = ref
	next.SchemaVersion = activationSchemaVersion
	expectedHeader := ""
	nextHeader, err := activationHeader(next.RecordRevision, next.Current, next.Pending)
	if err != nil {
		return err
	}
	activationPayload, err := encodeActivationHead(next)
	if err != nil {
		return err
	}
	keys := []string{repository.activationHeaderKey(), repository.activationKey(), repository.activeQGSetKey(ref.Digest)}
	args := []interface{}{expectedHeader, nextHeader, activationPayload, activePayload, repository.ttl.Milliseconds(), len(timelines)}
	sort.Slice(timelines, func(i, j int) bool { return timelines[i].QueryGroup < timelines[j].QueryGroup })
	for _, timeline := range timelines {
		if err := validateScheduleTimeline(timeline); err != nil {
			return err
		}
		payload, err := json.Marshal(timeline)
		if err != nil {
			return err
		}
		keys = append(keys, repository.scheduleTimelineKey(timeline.QueryGroup))
		args = append(args, payload)
	}
	if repository.assignmentRecordKey != nil {
		for _, timeline := range timelines {
			keys = append(keys, repository.assignmentRecordKey(timeline.QueryGroup))
			args = append(args, timeline.RecordRevision)
		}
	}
	// Taken before the script goes out, as a renewal's is: the TTL the
	// script sets runs from no earlier than this.
	writtenAt := repository.renewals.now()
	changed, err := repository.client.Eval(ctx, compareAndSetInitialSchedulesScript, keys, args...).Int()
	if err != nil {
		return activationDependencyIO(fmt.Errorf("persist initial schedule activation: %w", err))
	}
	if changed != 1 {
		return ErrActivationConflict
	}
	// The timelines it wrote carry the full TTL: they come due a third of it
	// from now, not on the next round.
	written := make([]string, 0, len(timelines))
	revisions := make(map[execution.QueryGroupIdentity]uint64, len(timelines))
	for _, timeline := range timelines {
		written = append(written, repository.scheduleTimelineKey(timeline.QueryGroup))
		revisions[timeline.QueryGroup] = timeline.RecordRevision
	}
	repository.renewals.renewed(written, writtenAt)
	repository.recordTimelineRevisions(next.RecordRevision, revisions)
	repository.rememberWritten(activationPayload, next)
	return nil
}

func (repository *RedisCatalogRepository) persistCutoverActivation(
	ctx context.Context,
	expected ActivationExpectation,
	next ActivationState,
	updates []scheduleTimelineUpdate,
	cutover *cutoverFacts,
	blocked []byte,
) error {
	active := make(map[execution.QueryGroupIdentity]struct{})
	previous, loadErr := repository.LoadActivation(ctx)
	if loadErr != nil {
		return loadErr
	}
	if previous.SchemaVersion == activationSchemaVersion {
		current, activeErr := repository.LoadActiveQueryGroupSet(ctx, previous.ActiveQGSetRef)
		if activeErr != nil {
			return activeErr
		}
		for _, identity := range current {
			active[identity] = struct{}{}
		}
	} else {
		return fmt.Errorf("alarmd controlplane: activation schema %q is not one this build cuts over from", previous.SchemaVersion)
	}
	for _, update := range updates {
		if update.next.RetiredAt == nil {
			active[update.next.QueryGroup] = struct{}{}
		} else {
			delete(active, update.next.QueryGroup)
		}
	}
	// A draining Query Group is never current. A leaving Query Group whose
	// timeline the cutover could not retire (its key gone, its bytes
	// unreadable, its last Segment already closed: retired_unwritten) has
	// no update above and used to stay in the set beside its draining
	// entry, which every Worker refuses as "current and draining".
	for _, draining := range next.Draining {
		delete(active, draining.QueryGroup)
	}
	identities := make([]execution.QueryGroupIdentity, 0, len(active))
	for identity := range active {
		identities = append(identities, identity)
	}
	ref, activePayload, err := repository.persistAndVerifyActiveQGSet(ctx, identities)
	if err != nil {
		return err
	}
	next.ActiveQGSetRef = ref
	next.SchemaVersion = activationSchemaVersion
	expectedHeader, err := activationHeader(expected.RecordRevision, expected.Current, expected.Pending)
	if err != nil {
		return err
	}
	nextHeader, err := activationHeader(next.RecordRevision, next.Current, next.Pending)
	if err != nil {
		return err
	}
	activationPayload, err := encodeActivationHead(next)
	if err != nil {
		return err
	}
	sort.Slice(updates, func(i, j int) bool { return updates[i].next.QueryGroup < updates[j].next.QueryGroup })
	changedGroups := make([]execution.QueryGroupIdentity, 0, len(updates))
	for _, update := range updates {
		changedGroups = append(changedGroups, update.next.QueryGroup)
	}
	deltaPayload, err := encodeActivationDelta(next.RecordRevision, changedGroups, active)
	if err != nil {
		return err
	}
	keys := []string{repository.activationHeaderKey(), repository.activationKey(), repository.activeQGSetKey(ref.Digest),
		repository.activationDeltaKey(next.RecordRevision), repository.activationBlockedKey()}
	args := []interface{}{expectedHeader, nextHeader, activationPayload, activePayload, repository.ttl.Milliseconds(), deltaPayload, len(updates), blocked}
	payloadBytes := len(expectedHeader) + len(nextHeader) + len(activationPayload) + len(activePayload) + len(deltaPayload) + len(blocked)
	timelineBytes := make([]int, 0, len(updates))
	for _, update := range updates {
		payload, err := json.Marshal(update.next)
		if err != nil {
			return err
		}
		keys = append(keys, repository.scheduleTimelineKey(update.next.QueryGroup))
		fence := timelineFence(update.expected)
		args = append(args, fence, payload)
		payloadBytes += len(fence) + len(payload)
		timelineBytes = append(timelineBytes, len(payload))
	}
	if repository.assignmentRecordKey != nil {
		for _, update := range updates {
			keys = append(keys, repository.assignmentRecordKey(update.next.QueryGroup))
			args = append(args, update.next.RecordRevision)
		}
	}
	cutover.persisted(payloadBytes, timelineBytes)
	writtenAt := repository.renewals.now()
	changed, err := repository.client.Eval(ctx, compareAndSetCutoverSchedulesScript, keys, args...).Int()
	if err != nil {
		return activationDependencyIO(fmt.Errorf("persist schedule cutover: %w", err))
	}
	if changed != 1 {
		return ErrActivationConflict
	}
	written := make([]string, 0, len(updates))
	revisions := make(map[execution.QueryGroupIdentity]uint64, len(updates))
	for _, update := range updates {
		written = append(written, repository.scheduleTimelineKey(update.next.QueryGroup))
		revisions[update.next.QueryGroup] = update.next.RecordRevision
	}
	repository.renewals.renewed(written, writtenAt)
	repository.recordTimelineRevisions(next.RecordRevision, revisions)
	repository.rememberWritten(activationPayload, next)
	return nil
}

func (repository *RedisCatalogRepository) materializeSchedule(
	ctx context.Context,
	segment execution.ScheduleSegmentFact,
) (execution.FrozenQueryGroupSchedule, error) {
	if err := segment.Validate(); err != nil {
		return execution.FrozenQueryGroupSchedule{}, err
	}
	publication := SnapshotPublicationRef{SnapshotRevision: segment.Publication.SnapshotRevision,
		PublicationEpoch: uint64(segment.Publication.PublicationEpoch)}
	group, err := repository.loadPublishedQueryGroup(ctx, publication, segment.QueryGroup)
	if err != nil {
		return execution.FrozenQueryGroupSchedule{}, err
	}
	if group.QueryPlan.QueryRevision != segment.QueryRevision || group.ScheduleRevision != segment.ScheduleRevision {
		return execution.FrozenQueryGroupSchedule{}, errors.New("alarmd controlplane: Schedule Segment differs from frozen Catalog")
	}
	plans := make([]execution.FrozenPlanSchedule, len(group.Plans))
	for index, plan := range group.Plans {
		// The entry names the Plan's piece: activation records are matched to it by the Plan's key, which a piece's
		// index is part of - left out, every piece of a split strategy reads as piece 0 and takes piece 0's record.
		plans[index] = execution.FrozenPlanSchedule{Identity: plan.Identity, ScheduleRevision: plan.ScheduleRevision, Spec: plan.ScheduleSpec,
			Shard: plan.Shard}
	}
	schedule := execution.FrozenQueryGroupSchedule{Segment: segment, Plans: plans}
	if err := schedule.Validate(); err != nil {
		return execution.FrozenQueryGroupSchedule{}, err
	}
	return schedule, nil
}

func activationRecordsForSchedule(state ActivationState, schedule execution.FrozenQueryGroupSchedule) ([]PlanActivationRecord, error) {
	byPlan := make(map[execution.PlanKey]PlanActivationRecord, len(state.Plans))
	for _, record := range state.Plans {
		byPlan[record.Fact.Key()] = record
	}
	records := make([]PlanActivationRecord, len(schedule.Plans))
	for index, plan := range schedule.Plans {
		record, ok := byPlan[plan.Key()]
		if !ok || record.Publication.SnapshotRevision != schedule.Segment.Publication.SnapshotRevision ||
			execution.PublicationEpoch(record.Publication.PublicationEpoch) != schedule.Segment.Publication.PublicationEpoch ||
			record.Fact.Selected.ScheduleRevision != plan.ScheduleRevision {
			return nil, errors.New("alarmd controlplane: Plan activation differs from frozen Schedule Segment")
		}
		records[index] = record
	}
	return records, nil
}

// scheduleSegmentForGroup opens the Segment a Query Group runs under from
// start, naming the execution content and the per-Plan output contexts it
// was activated with so a Worker can read them by content.
func scheduleSegmentForGroup(
	publication SnapshotPublicationRef,
	group QueryGroup,
	start execution.EvaluationTime,
	named ContentEntry,
) (execution.ScheduleSegmentFact, error) {
	// The names come from the publication's manifest; they are not derived
	// again here.
	//
	// They used to be, from the group this function is handed -- and that group
	// has been through the object store and back, while the manifest's names
	// were computed from the Catalog the leader built. Two derivations of one
	// name, and they agree only for as long as assembly returns exactly what
	// was published. When assembly dropped a field, every Segment cut from an
	// assembled group named an object the manifest did not, the cutover refused
	// the mismatch on every later round, and the fleet stopped taking up
	// published content for eleven hours with every other signal healthy.
	//
	// Copying makes that class impossible rather than unlikely: the manifest is
	// what a publication is called, the assembled group is only what it
	// contains, and a field lost in assembly can no longer change a name.
	if named.Digest == "" {
		return execution.ScheduleSegmentFact{}, fmt.Errorf(
			"%w: the publication names no object for Query Group %s", ErrCutoverRequest, group.Identity)
	}
	// And the content is checked against the names before either is written.
	//
	// Copying stops assembly from changing a name. It does not stop assembly
	// from changing the content, and a Segment naming one object while
	// carrying another is the same fault wearing the other mask. Recomputing
	// here is the only place both are in hand at once, so it is where they are
	// compared -- and a disagreement is refused rather than written, because
	// what follows would put a Segment on the store that says one thing and
	// executes another.
	if err := verifySegmentContent(group, named); err != nil {
		return execution.ScheduleSegmentFact{}, err
	}
	objectDigest := named.Digest
	refs := append([]execution.OutputContextRef(nil), named.Refs...)
	sort.Slice(refs, func(i, j int) bool { return lessPlanIdentity(refs[i].Plan, refs[j].Plan) })
	return execution.ScheduleSegmentFact{
		Publication: execution.SnapshotPublicationRef{SnapshotRevision: publication.SnapshotRevision,
			PublicationEpoch: execution.PublicationEpoch(publication.PublicationEpoch)},
		QueryGroup: group.Identity, QueryRevision: group.QueryPlan.QueryRevision,
		ScheduleRevision: group.ScheduleRevision, Start: start,
		ObjectDigest: objectDigest, OutputContextRefs: refs,
	}, nil
}

// loadActivatedGroupsFromOpenSchedules recovers only the old group facts
// needed to close an activation boundary. It is intentionally limited to
// Query Groups also present in the new publication: every active Plan must be
// covered by one immutable open Schedule Segment from the old publication.
// If that exact coverage cannot be proven, the missing Snapshot remains
// unavailable instead of guessing from the new source.
// loadActivatedGroupsFromOpenSchedules rebuilds the activated population
// from the open Segments the activation still references. An open Segment
// is one without an end whose records equal the current activation; which
// publication it names does not matter, because a Query Group whose content
// did not change keeps its Segment across publications. The digest each
// open Segment names is returned beside the skeleton Query Groups, empty for
// a Segment written before Segments named their content.
func (repository *RedisCatalogRepository) loadActivatedGroupsFromOpenSchedules(
	ctx context.Context,
	activation ActivationState,
	candidates map[execution.QueryGroupIdentity]QueryGroup,
) (map[execution.QueryGroupIdentity]QueryGroup, map[execution.QueryGroupIdentity]execution.ObjectDigest, error) {
	expected, err := activationRecordMap(activation.Plans)
	if err != nil {
		return nil, nil, err
	}
	covered := make(map[execution.PlanKey]struct{}, len(expected))
	groups := make(map[execution.QueryGroupIdentity]QueryGroup)
	digests := make(map[execution.QueryGroupIdentity]execution.ObjectDigest)
	identities := make([]execution.QueryGroupIdentity, 0, len(candidates))
	for identity := range candidates {
		identities = append(identities, identity)
	}
	sort.Slice(identities, func(i, j int) bool { return identities[i] < identities[j] })
	for _, identity := range identities {
		timeline, loadErr := repository.loadScheduleTimeline(ctx, identity)
		if errors.Is(loadErr, ErrScheduleUnavailable) {
			continue
		}
		if loadErr != nil {
			return nil, nil, loadErr
		}
		last := len(timeline.Segments) - 1
		if last < 0 || timeline.RetiredAt != nil {
			continue
		}
		open := timeline.Segments[last]
		if open.Schedule.Segment.End != nil {
			continue
		}
		if err := validateOpenSegmentActivation(activation, open); err != nil {
			return nil, nil, err
		}
		for _, record := range open.Plans {
			if !expected[record.Fact.Key()].Equal(record) {
				return nil, nil, ErrSnapshotUnavailable
			}
			if _, duplicate := covered[record.Fact.Key()]; duplicate {
				return nil, nil, ErrSnapshotUnavailable
			}
			covered[record.Fact.Key()] = struct{}{}
		}
		groups[identity] = QueryGroup{
			Identity: identity,
			QueryPlan: execution.QueryPlanFacts{
				QueryRevision: open.Schedule.Segment.QueryRevision,
			},
			ScheduleRevision: open.Schedule.Segment.ScheduleRevision,
		}
		if open.Schedule.Segment.ObjectDigest != "" {
			digests[identity] = open.Schedule.Segment.ObjectDigest
		}
	}
	if len(covered) != len(expected) {
		return nil, nil, ErrSnapshotUnavailable
	}
	return groups, digests, nil
}

// DrainingTerminationWindow is the age past its retirement boundary after
// which a draining Query Group can no longer execute any Slot: every Slot
// before the boundary is then older than the replay age, so neither a normal
// tick nor a replay can still pick it up. The doubled replay age keeps the
// window clear of one replay window worth of clock and delivery skew.
func DrainingTerminationWindow(maxReplayAge time.Duration) time.Duration {
	if maxReplayAge <= 0 {
		return 0
	}
	return 2 * maxReplayAge
}

// DrainingQueryGroupTerminated reports whether the draining Query Group is
// past its termination window at now. A non-positive window never terminates.
func DrainingQueryGroupTerminated(draining DrainingQueryGroup, now execution.EvaluationTime, window time.Duration) bool {
	if window <= 0 || draining.RetiredBoundary <= 0 || now <= draining.RetiredBoundary {
		return false
	}
	return time.Duration(now-draining.RetiredBoundary)*time.Second > window
}

// drainingReactivatable reports whether a previously draining Query Group
// that reappears in the new Snapshot may be reactivated at boundary. Past the
// termination window the entry is retired by rule: nothing can execute its
// retired Slots anymore, so waiting for Progress that cannot advance would
// block every later activation of that Query Group. Inside the window the
// Query Group must have drained, which needs the single Progress reader. The
// reconciler and the CAS side take the same decision from the same inputs.
func (repository *RedisCatalogRepository) drainingReactivatable(
	ctx context.Context,
	draining DrainingQueryGroup,
	boundary execution.EvaluationTime,
	progress ScheduleActivationProgressReader,
) (bool, error) {
	if DrainingQueryGroupTerminated(draining, boundary, repository.drainingRetireAfter) {
		return true, nil
	}
	if progress == nil {
		return false, errors.New("alarmd controlplane: reactivation requires the single Progress reader")
	}
	return repository.queryGroupDrained(ctx, draining.QueryGroup, draining.RetiredBoundary, progress)
}

// retiredQueryGroupsReturning lists the Query Groups of the new publication
// that are absent from the old one but still hold a timeline retired before
// boundary. Activating such a Query Group appends a ReactivatedAfter Segment
// to that timeline rather than opening a fresh one, and every Plan it carries
// restarts through WARMING as a tombstoned interval requires. The Draining
// projection cannot answer this: it forgets a Query Group as soon as one
// activation sees it drained, while the timeline outlives it for the Catalog
// TTL. A missing timeline means a genuinely new Query Group.
//
// The reads go through loadScheduleTimeline, the cached path keyed on the
// activation header, and must stay there: a live read per candidate would
// turn every publication into a keyspace walk. The header changes on every
// activation, so the activation that follows a publication runs on a cold
// cache and this loop costs one GET per candidate. The candidate set is the
// Query Groups the new publication adds, bounded by the size of the new
// publication itself; it is a handful under ordinary editing and reaches the
// whole population only when a publication onboards it at once. The cutover
// that follows already reads every carried-over timeline live, and
// CompareAndSetPublicationScheduleActivation reads each added Query Group
// live as well, so a publication costs at most one read per old Query Group
// plus two per added one. That is the same order as the existing floor, which
// is why this loop is a plain sequential walk rather than a pipeline.
func (repository *RedisCatalogRepository) retiredQueryGroupsReturning(
	ctx context.Context,
	oldGroups map[execution.QueryGroupIdentity]QueryGroup,
	newGroups map[execution.QueryGroupIdentity]QueryGroup,
	boundary execution.EvaluationTime,
) (map[execution.QueryGroupIdentity]struct{}, error) {
	candidates := make([]execution.QueryGroupIdentity, 0, len(newGroups))
	for queryGroup := range newGroups {
		if _, existed := oldGroups[queryGroup]; !existed {
			candidates = append(candidates, queryGroup)
		}
	}
	sort.Slice(candidates, func(i, j int) bool { return candidates[i] < candidates[j] })
	returning := make(map[execution.QueryGroupIdentity]struct{})
	for _, queryGroup := range candidates {
		timeline, err := repository.loadScheduleTimeline(ctx, queryGroup)
		if errors.Is(err, ErrScheduleUnavailable) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if timeline.retiredBefore(boundary) {
			returning[queryGroup] = struct{}{}
		}
	}
	return returning, nil
}

// drainingRetirement decides whether one previously draining Query Group may
// leave the persisted Draining projection at boundary. A terminated entry is
// dropped by age alone; otherwise the entry is dropped only when the Progress
// reader confirms it drained. Every read failure keeps the entry, so pruning
// never blocks an activation and the age bound remains the only guarantee.
func (repository *RedisCatalogRepository) drainingRetirement(
	ctx context.Context,
	progress ScheduleActivationProgressReader,
	boundary execution.EvaluationTime,
) func(DrainingQueryGroup) bool {
	return func(draining DrainingQueryGroup) bool {
		if DrainingQueryGroupTerminated(draining, boundary, repository.drainingRetireAfter) {
			return true
		}
		if progress == nil {
			return false
		}
		drained, err := repository.queryGroupDrained(ctx, draining.QueryGroup, draining.RetiredBoundary, progress)
		return err == nil && drained
	}
}

// expectedDrainingProjection derives the Draining list of the next activation.
// retired, when non-nil, drops previous entries that no longer carry execution
// meaning; it must be the same decision on the reconciler and the CAS side.
func expectedDrainingProjection(
	previous []DrainingQueryGroup,
	oldGroups map[execution.QueryGroupIdentity]QueryGroup,
	newGroups map[execution.QueryGroupIdentity]QueryGroup,
	reactivating map[execution.QueryGroupIdentity]struct{},
	boundary execution.EvaluationTime,
	retired func(DrainingQueryGroup) bool,
) ([]DrainingQueryGroup, error) {
	byGroup := make(map[execution.QueryGroupIdentity]DrainingQueryGroup, len(previous)+len(oldGroups))
	for _, draining := range previous {
		if _, reactivated := reactivating[draining.QueryGroup]; reactivated {
			continue
		}
		if _, duplicate := byGroup[draining.QueryGroup]; duplicate {
			return nil, errors.New("alarmd controlplane: duplicate previous draining Query Group")
		}
		if retired != nil && retired(draining) {
			continue
		}
		byGroup[draining.QueryGroup] = draining
	}
	for queryGroup := range oldGroups {
		if _, remains := newGroups[queryGroup]; remains {
			continue
		}
		if _, alreadyDraining := byGroup[queryGroup]; alreadyDraining {
			return nil, errors.New("alarmd controlplane: active Query Group is already draining")
		}
		byGroup[queryGroup] = DrainingQueryGroup{QueryGroup: queryGroup, RetiredBoundary: boundary}
	}
	result := make([]DrainingQueryGroup, 0, len(byGroup))
	for _, draining := range byGroup {
		result = append(result, draining)
	}
	sort.Slice(result, func(i, j int) bool { return result[i].QueryGroup < result[j].QueryGroup })
	return result, nil
}

func sameDrainingProjection(left, right []DrainingQueryGroup) bool {
	if len(left) != len(right) {
		return false
	}
	ordered := append([]DrainingQueryGroup(nil), right...)
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].QueryGroup < ordered[j].QueryGroup })
	for index := range left {
		if left[index] != ordered[index] {
			return false
		}
	}
	return true
}

func (repository *RedisCatalogRepository) queryGroupDrained(
	ctx context.Context,
	queryGroup execution.QueryGroupIdentity,
	retiredBoundary execution.EvaluationTime,
	progress ScheduleActivationProgressReader,
) (bool, error) {
	timeline, err := repository.loadScheduleTimeline(ctx, queryGroup)
	if err != nil {
		return false, err
	}
	if timeline.RetiredAt == nil || *timeline.RetiredAt != retiredBoundary {
		return false, errors.New("alarmd controlplane: draining projection differs from Schedule retirement")
	}
	identity := execution.ProgressIdentity{QueryGroup: queryGroup}
	load, err := progress.LoadProgress(ctx, identity)
	if err != nil {
		var deterministicControlFact interface{ DeterministicControlFact() }
		if errors.As(err, &deterministicControlFact) {
			return false, err
		}
		return false, activationDependencyIO(err)
	}
	if err := load.Validate(identity); err != nil {
		return false, &alarmdprogress.DeterministicInvalidError{Err: err}
	}
	if load.Status == execution.ProgressFound {
		return load.Progress.UnfinishedRange == nil && load.Progress.NextSlot >= retiredBoundary, nil
	}
	for _, segment := range timeline.Segments {
		if _, hasSlot := segment.Schedule.FirstSlot(); hasSlot {
			return false, nil
		}
	}
	return true, nil
}

func validateScheduleTimeline(timeline persistedScheduleTimeline) error {
	if timeline.SchemaVersion != scheduleTimelineSchemaVersion || timeline.RecordRevision == 0 ||
		timeline.QueryGroup == "" || len(timeline.Segments) == 0 {
		return errors.New("alarmd controlplane: incomplete persisted Schedule timeline")
	}
	for index, segment := range timeline.Segments {
		if err := segment.Schedule.Validate(); err != nil || segment.Schedule.Segment.QueryGroup != timeline.QueryGroup {
			return errors.New("alarmd controlplane: invalid persisted Schedule Segment")
		}
		if _, err := activationRecordsForPersistedSchedule(segment.Plans, segment.Schedule); err != nil {
			return err
		}
		if index == 0 && segment.ReactivatedAfter != nil {
			return errors.New("alarmd controlplane: initial Schedule Segment cannot be a reactivation")
		}
		if index+1 < len(timeline.Segments) {
			nextRecord := timeline.Segments[index+1]
			next := nextRecord.Schedule.Segment
			if segment.Schedule.Segment.End == nil {
				return errors.New("alarmd controlplane: persisted Schedule Segments overlap")
			}
			end := *segment.Schedule.Segment.End
			if end == next.Start {
				if nextRecord.ReactivatedAfter != nil {
					return errors.New("alarmd controlplane: adjacent Schedule Segment cannot carry a reactivation tombstone")
				}
			} else if nextRecord.ReactivatedAfter == nil || *nextRecord.ReactivatedAfter != end || next.Start <= end {
				return errors.New("alarmd controlplane: persisted Schedule Segments are neither adjacent nor tombstone-reactivated")
			}
		} else if timeline.RetiredAt == nil {
			if segment.Schedule.Segment.End != nil {
				return errors.New("alarmd controlplane: final persisted Schedule Segment must remain open")
			}
		} else if segment.Schedule.Segment.End == nil || *segment.Schedule.Segment.End != *timeline.RetiredAt {
			return errors.New("alarmd controlplane: retired Schedule timeline must close exactly at its retirement boundary")
		}
	}
	return nil
}

func activationRecordsForPersistedSchedule(records []PlanActivationRecord, schedule execution.FrozenQueryGroupSchedule) ([]PlanActivationRecord, error) {
	if len(records) != len(schedule.Plans) {
		return nil, errors.New("alarmd controlplane: persisted Plan activation cardinality differs from schedule")
	}
	byPlan := make(map[execution.PlanKey]PlanActivationRecord, len(records))
	for _, record := range records {
		if _, duplicate := byPlan[record.Fact.Key()]; duplicate {
			return nil, errors.New("alarmd controlplane: duplicate persisted Plan activation")
		}
		byPlan[record.Fact.Key()] = record
	}
	for _, plan := range schedule.Plans {
		record, ok := byPlan[plan.Key()]
		if !ok || record.Fact.Selected.ScheduleRevision != plan.ScheduleRevision ||
			record.Publication.SnapshotRevision != schedule.Segment.Publication.SnapshotRevision ||
			execution.PublicationEpoch(record.Publication.PublicationEpoch) != schedule.Segment.Publication.PublicationEpoch {
			return nil, errors.New("alarmd controlplane: persisted Plan activation differs from Schedule Segment")
		}
	}
	return records, nil
}

// loadScheduleTimeline reads the small activation header live and serves the
// decoded timeline cached under that header when present. Callers that already
// hold the header for the same authorization use loadScheduleTimelineAt.
//
// The timeline is shared with every other reader under this header. Readers
// only read it; a caller that intends to write uses
// loadScheduleTimelineForUpdate instead.
func (repository *RedisCatalogRepository) loadScheduleTimeline(
	ctx context.Context,
	queryGroup execution.QueryGroupIdentity,
) (persistedScheduleTimeline, error) {
	if repository == nil || repository.client == nil || queryGroup == "" {
		return persistedScheduleTimeline{}, errors.New("alarmd controlplane: Query Group schedule is required")
	}
	version, err := repository.readControlVersion(ctx)
	if err != nil {
		return persistedScheduleTimeline{}, err
	}
	return repository.loadScheduleTimelineAt(ctx, queryGroup, version)
}

// loadScheduleTimelineForUpdate is the loader for the compare-and-set paths,
// which close the open Segment in place, append the next one, and then hand
// the bytes they read back as the value the write must find unchanged.
//
// It deliberately does not consult the cache. The persisted bytes are the
// expectation a publication is fenced on, and reading them live is the shape
// that operation should have anyway: their freshness then rests on the read
// itself rather than on the version header standing in for it. A publication
// is rare enough that the extra round trip does not register, and keeping the
// cache out of it means the cache never has to hold bytes, nor promise that
// bytes it holds still match the object decoded from them.
//
// Reading live also means the returned timeline is private, so the in-place
// Segment writes that follow cannot reach a shared object.
func (repository *RedisCatalogRepository) loadScheduleTimelineForUpdate(
	ctx context.Context,
	queryGroup execution.QueryGroupIdentity,
) (persistedScheduleTimeline, []byte, error) {
	if repository == nil || repository.client == nil || queryGroup == "" {
		return persistedScheduleTimeline{}, nil, errors.New("alarmd controlplane: Query Group schedule is required")
	}
	return repository.readScheduleTimeline(ctx, queryGroup)
}

func decodeScheduleTimeline(queryGroup execution.QueryGroupIdentity, payload []byte) (persistedScheduleTimeline, error) {
	var timeline persistedScheduleTimeline
	if err := json.Unmarshal(payload, &timeline); err != nil {
		return persistedScheduleTimeline{}, &DeterministicScheduleError{
			Err: fmt.Errorf("decode Schedule timeline: %w", err),
		}
	}
	if timeline.QueryGroup != queryGroup {
		return persistedScheduleTimeline{}, &DeterministicScheduleError{
			Err: errors.New("persisted Schedule timeline identity mismatch"),
		}
	}
	if err := validateScheduleTimeline(timeline); err != nil {
		return persistedScheduleTimeline{}, &DeterministicScheduleError{Err: err}
	}
	return timeline, nil
}

func (repository *RedisCatalogRepository) scheduleTimelineKey(queryGroup execution.QueryGroupIdentity) string {
	return repository.prefix + ":schedule_timeline:" + string(queryGroup)
}

// scheduleTimelineRenewBatch bounds one renewal round trip. The renewal walks
// the Query Groups the current Activation references, never the keyspace, so
// this only caps how many replies one pipeline buffers at once.
const scheduleTimelineRenewBatch = 512

// renewScheduleTimelines extends the Schedule timelines the current Activation
// still references. The active Query Group set and the Draining projection are
// exactly the Query Groups a Worker can still schedule, and every Slot they can
// still execute also needs the Snapshot that the same renewal keeps alive, so
// both objects carry one Catalog TTL and the timeline is never the weaker half.
// A Query Group that leaves both sets stops being renewed and its timeline
// expires with the publication it belonged to. PEXPIRE never creates a key, so
// a timeline retired by a concurrent cutover is at worst kept one more TTL.
func (repository *RedisCatalogRepository) renewScheduleTimelines(
	ctx context.Context,
	active []execution.QueryGroupIdentity,
	draining []DrainingQueryGroup,
	facts *observability.ActiveQGSetFacts,
) error {
	if repository == nil || repository.client == nil {
		return errors.New("alarmd controlplane: Redis catalog repository is required")
	}
	referenced := make(map[execution.QueryGroupIdentity]struct{}, len(active)+len(draining))
	keys := make([]string, 0, len(active)+len(draining))
	appendKey := func(queryGroup execution.QueryGroupIdentity) {
		if queryGroup == "" {
			return
		}
		if _, duplicate := referenced[queryGroup]; duplicate {
			return
		}
		referenced[queryGroup] = struct{}{}
		keys = append(keys, repository.scheduleTimelineKey(queryGroup))
	}
	for _, queryGroup := range active {
		appendKey(queryGroup)
	}
	for _, entry := range draining {
		appendKey(entry.QueryGroup)
	}
	// Only the timelines this term has not renewed or written within a third
	// of the TTL (catalogRenewals): a day's TTL renewed on every thirty-second
	// refresh round was 2,880 renewals of each key per TTL.
	keys, first, now := repository.renewals.timelinesDue(keys, repository.ttl)
	ctx = redisfailure.WithCaller(ctx, redisfailure.CallerCatalogTimelineRenewal)
	for start := 0; start < len(keys); start += scheduleTimelineRenewBatch {
		end := start + scheduleTimelineRenewBatch
		if end > len(keys) {
			end = len(keys)
		}
		batch := keys[start:end]
		if _, err := repository.client.Pipelined(ctx, func(pipe redis.Pipeliner) error {
			for _, key := range batch {
				pipe.PExpire(ctx, key, repository.ttl)
			}
			return nil
		}); err != nil {
			return activationDependencyIO(fmt.Errorf("renew Schedule timelines: %w", err))
		}
		repository.renewals.renewed(batch, now)
		firstInBatch := min(max(first-start, 0), len(batch))
		facts.TimelinesFirst += firstInBatch
		facts.TimelinesAged += len(batch) - firstInBatch
	}
	return nil
}

type RuntimePlanCompiler interface {
	Compile(context.Context, strategy.CompileRequest) (strategy.CompileResult, error)
}

// RedisCatalogRuntime adapts the persisted Catalog and Schedule facts to the
// Scheduler and Progress ports. It owns no local cursor or activation state.
type RedisCatalogRuntime struct {
	repository        *RedisCatalogRepository
	compiler          RuntimePlanCompiler
	stateSemantics    strategy.StateSemantics
	downstreamReserve time.Duration
}

func NewRedisCatalogRuntime(
	repository *RedisCatalogRepository,
	compiler RuntimePlanCompiler,
	stateSemantics strategy.StateSemantics,
	downstreamReserve time.Duration,
) (*RedisCatalogRuntime, error) {
	if repository == nil || compiler == nil || downstreamReserve <= 0 ||
		stateSemantics.StateSchemaVersion == "" || stateSemantics.CodecSemanticsVersion == "" ||
		stateSemantics.IdentitySchemaDigest == "" || stateSemantics.SourceTimeSemanticsVersion == "" ||
		stateSemantics.HistoryCellSemanticsVersion == "" {
		return nil, errors.New("alarmd controlplane: invalid Redis Catalog runtime")
	}
	return &RedisCatalogRuntime{repository: repository, compiler: compiler,
		stateSemantics: stateSemantics, downstreamReserve: downstreamReserve}, nil
}

func (runtime *RedisCatalogRuntime) ReadInitialFrozenSchedule(
	ctx context.Context,
	queryGroup execution.QueryGroupIdentity,
) (execution.FrozenQueryGroupSchedule, error) {
	timeline, err := runtime.repository.loadScheduleTimelineHinted(ctx, queryGroup)
	if err != nil {
		return execution.FrozenQueryGroupSchedule{}, err
	}
	return timeline.Segments[0].Schedule, nil
}

func (runtime *RedisCatalogRuntime) ReadFrozenSchedule(
	ctx context.Context,
	queryGroup execution.QueryGroupIdentity,
	evaluationTime execution.EvaluationTime,
) (execution.FrozenQueryGroupSchedule, error) {
	segment, err := runtime.readPersistedSegment(ctx, queryGroup, evaluationTime)
	if err != nil {
		return execution.FrozenQueryGroupSchedule{}, err
	}
	return segment.Schedule, nil
}

func (runtime *RedisCatalogRuntime) ReadSuccessorFrozenSchedule(
	ctx context.Context,
	queryGroup execution.QueryGroupIdentity,
	segmentEnd execution.EvaluationTime,
) (execution.FrozenQueryGroupSchedule, error) {
	segment, err := runtime.readPersistedSuccessor(ctx, queryGroup, segmentEnd)
	if err != nil {
		return execution.FrozenQueryGroupSchedule{}, err
	}
	return segment.Schedule, nil
}

// ReadScheduleRetirement answers one question - has this Query Group been
// retired, and when - and to answer it loads the whole timeline. In a
// production profile the Slot source spent 23.3% of the process here, which
// before the decoded timelines were cached meant deserializing every Segment
// and recomputing a canonical digest over every Plan to read one nullable
// field. Serving the question from a cached object is what makes that cost
// the map lookup it should always have been.
func (runtime *RedisCatalogRuntime) ReadScheduleRetirement(
	ctx context.Context,
	queryGroup execution.QueryGroupIdentity,
) (execution.EvaluationTime, bool, error) {
	if runtime == nil || runtime.repository == nil || queryGroup == "" {
		return 0, false, errors.New("alarmd controlplane: valid Query Group retirement read is required")
	}
	timeline, err := runtime.repository.loadScheduleTimelineHinted(ctx, queryGroup)
	if err != nil {
		return 0, false, err
	}
	if timeline.RetiredAt == nil {
		return 0, false, nil
	}
	return *timeline.RetiredAt, true, nil
}

func (runtime *RedisCatalogRuntime) NextSlotAfter(
	ctx context.Context,
	queryGroup execution.QueryGroupIdentity,
	completed execution.EvaluationTime,
) (execution.EvaluationTime, error) {
	segment, err := runtime.readPersistedSegment(ctx, queryGroup, completed)
	containsCompletion := true
	if errors.Is(err, ErrScheduleUnavailable) {
		// No Segment holds the anchor. That is the timeline's doing, not the
		// Worker's: a retirement closes the open Segment at the activation's
		// own second, and a Slot begun on it in that same second, then
		// abandoned by the return, leaves its time in the hole between the
		// closed Segment and the reactivated one; a pruned prefix leaves an
		// old anchor before the first retained Segment the same way. The
		// Slots between the anchor and the next Segment never existed on the
		// timeline, so the continuation is that Segment's first Slot, the way
		// a retired Segment's end continues into its successor. Refusing
		// here instead failed every BeginSlot of the Query Group with the
		// same error for as long as the anchor stood, and nothing moved it.
		segment, err = runtime.readPersistedSegmentAfter(ctx, queryGroup, completed)
		containsCompletion = false
	}
	if err != nil {
		return 0, err
	}
	for {
		var next execution.EvaluationTime
		var ok bool
		if containsCompletion {
			next, ok = segment.Schedule.NextSlotAfter(completed)
		} else {
			next, ok = segment.Schedule.FirstSlot()
		}
		if ok && next > completed {
			return next, nil
		}
		if segment.Schedule.Segment.End == nil {
			return 0, ErrScheduleUnavailable
		}
		boundary := *segment.Schedule.Segment.End
		successor, successorErr := runtime.readPersistedSuccessor(ctx, queryGroup, boundary)
		if errors.Is(successorErr, ErrScheduleUnavailable) {
			retiredAt, retired, retirementErr := runtime.ReadScheduleRetirement(ctx, queryGroup)
			if retirementErr != nil {
				return 0, retirementErr
			}
			if retired && retiredAt == boundary && boundary > completed {
				return boundary, nil
			}
		}
		if successorErr != nil {
			return 0, successorErr
		}
		segment = successor
		containsCompletion = false
	}
}

// ReadSegmentRepair says whether the Segment of the Query Group's timeline
// that starts at segmentStart carries the Control Leader's repair mark. A
// Segment that is not there carries none: the question is only asked of a
// Segment navigation has just read.
func (runtime *RedisCatalogRuntime) ReadSegmentRepair(
	ctx context.Context,
	queryGroup execution.QueryGroupIdentity,
	segmentStart execution.EvaluationTime,
) (execution.SegmentRepair, bool, error) {
	if runtime == nil || runtime.repository == nil || queryGroup == "" || segmentStart <= 0 {
		return execution.SegmentRepair{}, false, errors.New("alarmd controlplane: valid Segment repair read is required")
	}
	timeline, err := runtime.repository.loadScheduleTimelineHinted(ctx, queryGroup)
	if err != nil {
		return execution.SegmentRepair{}, false, err
	}
	for _, segment := range timeline.Segments {
		if segment.Schedule.Segment.Start != segmentStart {
			continue
		}
		if segment.Repair == nil {
			return execution.SegmentRepair{}, false, nil
		}
		return *segment.Repair, true, nil
	}
	return execution.SegmentRepair{}, false, nil
}

// readPersistedSegmentAfter returns the earliest Segment that starts after
// evaluationTime, for an anchor no Segment holds. Segments are kept in time
// order, so the first one past the anchor is the continuation.
func (runtime *RedisCatalogRuntime) readPersistedSegmentAfter(
	ctx context.Context,
	queryGroup execution.QueryGroupIdentity,
	evaluationTime execution.EvaluationTime,
) (persistedScheduleSegment, error) {
	if runtime == nil || runtime.repository == nil || evaluationTime <= 0 {
		return persistedScheduleSegment{}, errors.New("alarmd controlplane: valid Catalog runtime and EvaluationTime are required")
	}
	timeline, err := runtime.repository.loadScheduleTimelineHinted(ctx, queryGroup)
	if err != nil {
		return persistedScheduleSegment{}, err
	}
	for _, segment := range timeline.Segments {
		if segment.Schedule.Segment.Start > evaluationTime {
			return segment, nil
		}
	}
	return persistedScheduleSegment{}, ErrScheduleUnavailable
}

func (runtime *RedisCatalogRuntime) readPersistedSuccessor(
	ctx context.Context,
	queryGroup execution.QueryGroupIdentity,
	segmentEnd execution.EvaluationTime,
) (persistedScheduleSegment, error) {
	if runtime == nil || runtime.repository == nil || queryGroup == "" || segmentEnd <= 0 {
		return persistedScheduleSegment{}, errors.New("alarmd controlplane: valid Schedule successor read is required")
	}
	timeline, err := runtime.repository.loadScheduleTimelineHinted(ctx, queryGroup)
	if err != nil {
		return persistedScheduleSegment{}, err
	}
	for index := 1; index < len(timeline.Segments); index++ {
		previous := timeline.Segments[index-1].Schedule.Segment
		if previous.End == nil || *previous.End != segmentEnd {
			continue
		}
		return timeline.Segments[index], nil
	}
	return persistedScheduleSegment{}, ErrScheduleUnavailable
}

func (runtime *RedisCatalogRuntime) FreezeSlotContract(
	ctx context.Context,
	request execution.FreezeSlotContractRequest,
) (execution.FrozenSlotContractFact, error) {
	return runtime.freezeSlotContract(ctx, request, false, false)
}

// PeekSlotContractFact seals the contract FreezeSlotContract would, its checks and its sealing the same, and observes
// nothing: no content freshness, no assembled bytes or no-data hops, no state generation skew. It is a Slot asked about
// ahead of its Runner - a realtime group held by its next Slot, an early point judged by its own (016 B5, B6) - not a
// Slot frozen, and counting it as one would put every realtime group's checks into what each Slot's freeze reports.
func (runtime *RedisCatalogRuntime) PeekSlotContractFact(ctx context.Context, request execution.FreezeSlotContractRequest) (execution.FrozenSlotContractFact, error) {
	return runtime.freezeSlotContract(ctx, request, false, true)
}

// FreezeObservedSlotContract preserves the production contract checks while
// requiring the Segment's retained content. Diagnostics must not build a fleet
// catalog index as a fallback for one missing historical object.
func (runtime *RedisCatalogRuntime) FreezeObservedSlotContract(ctx context.Context, request execution.FreezeSlotContractRequest) (execution.FrozenSlotContractFact, error) {
	return runtime.freezeSlotContract(ctx, request, true, false)
}

// freezeSlotContract seals the Slot's contract: from the Segment's retained content alone when observed (a
// supplement's), and reporting what each freeze reports unless quiet (a peek ahead of the Runner, PeekSlotContractFact).
func (runtime *RedisCatalogRuntime) freezeSlotContract(ctx context.Context, request execution.FreezeSlotContractRequest, observed, quiet bool) (execution.FrozenSlotContractFact, error) {
	if err := request.Validate(); err != nil {
		return execution.FrozenSlotContractFact{}, freezeSlotContractError(FreezeSlotFailureContractValidation, err)
	}
	segment, err := runtime.readPersistedSegment(ctx, request.QueryGroup, request.EvaluationTime)
	if err != nil {
		return execution.FrozenSlotContractFact{}, freezeSlotContractError(FreezeSlotFailureScheduleRead, err)
	}
	schedule := segment.Schedule
	if schedule.Segment.ScheduleRevision != request.ScheduleRevision || schedule.Segment.Start != request.ScheduleSegmentStart {
		return execution.FrozenSlotContractFact{}, freezeSlotContractError(FreezeSlotFailureScheduleMismatch,
			errors.New("alarmd controlplane: frozen Slot request differs from persisted Segment"))
	}
	expectedDue := schedule.DuePlanRefs(request.EvaluationTime)
	if !equalDuePlanRefs(expectedDue, request.DuePlans) {
		return execution.FrozenSlotContractFact{}, freezeSlotContractError(FreezeSlotFailureScheduleMismatch,
			errors.New("alarmd controlplane: frozen Slot request differs from exact due Plan set"))
	}
	publication := SnapshotPublicationRef{SnapshotRevision: schedule.Segment.Publication.SnapshotRevision,
		PublicationEpoch: uint64(schedule.Segment.Publication.PublicationEpoch)}
	var group QueryGroup
	// Whether the group came from the content the Segment names, which is
	// what lets a Plan's compile be keyed by that content.
	var byContent bool
	// How many times the stored bytes name the no-data section, when the
	// group came from them: this freeze's assembled_bytes hop.
	var assembledBytes int
	if observed {
		group, assembledBytes, err = runtime.repository.loadObservedSegmentQueryGroup(ctx, schedule.Segment, request.EvaluationTime)
		byContent = err == nil
	} else {
		group, byContent, assembledBytes, err = runtime.repository.loadSegmentQueryGroupContent(ctx, schedule.Segment, request.EvaluationTime, func(ctx context.Context) (QueryGroup, error) {
			return runtime.repository.loadPublishedQueryGroup(ctx, publication, request.QueryGroup)
		})
	}
	contentSegment := schedule.Segment.At(request.EvaluationTime)
	if err != nil {
		if errors.Is(err, ErrCatalogObjectUnavailable) {
			return execution.FrozenSlotContractFact{}, freezeSlotContractError(FreezeSlotFailurePlanMaterialize, err)
		}
		return execution.FrozenSlotContractFact{}, freezeSlotContractError(FreezeSlotFailureSnapshotRead, err)
	}
	// Both maps are one Segment's, that is one Query Group's, so a strategy
	// has one piece in them and the identity names it; the due refs carry
	// the identity alone.
	activationByPlan := make(map[execution.PlanIdentity]PlanActivationRecord, len(segment.Plans))
	for _, record := range segment.Plans {
		activationByPlan[record.Fact.Plan] = record
	}
	planByID := make(map[execution.PlanIdentity]FrozenPlan, len(group.Plans))
	for _, plan := range group.Plans {
		planByID[plan.Identity] = plan
	}
	duePlans := make([]execution.DuePlan, 0, len(request.DuePlans))
	// What the object store handed this worker back for the Segment it is
	// executing, before any of it is compiled. Counted over the assembled
	// group rather than the due set, because a Plan can be dropped by either
	// and the point of the two counts is to say which.
	assembled := 0
	for _, plan := range group.Plans {
		if plan.Plan.NoData != nil {
			assembled++
		}
	}
	frozen := 0
	for _, dueRef := range request.DuePlans {
		plan, ok := planByID[dueRef.Identity]
		record, active := activationByPlan[dueRef.Identity]
		if !ok || !active || plan.ScheduleRevision != dueRef.ScheduleRevision ||
			record.Fact.Selected.ScheduleRevision != dueRef.ScheduleRevision {
			return execution.FrozenSlotContractFact{}, freezeSlotContractError(FreezeSlotFailurePlanMaterialize,
				errors.New("alarmd controlplane: due Plan is absent from frozen Catalog or activation"))
		}
		compiledResult, err := runtime.compiler.Compile(ctx, strategy.CompileRequest{Plan: plan.Plan,
			DatasetContract: group.QueryPlan.Normalization.DatasetContract, StateSemantics: runtime.stateSemantics,
			ContentKey: compileContentKey(byContent, contentSegment, plan)})
		if err != nil {
			return execution.FrozenSlotContractFact{}, freezeSlotContractError(FreezeSlotFailurePlanMaterialize, err)
		}
		compiled, compiledOK := compiledResult.Plan()
		if !compiledOK || compiledResult.PlanTerminal() != nil || len(compiledResult.LevelTerminals()) != 0 {
			return execution.FrozenSlotContractFact{}, freezeSlotContractError(FreezeSlotFailurePlanMaterialize,
				errors.New("alarmd controlplane: frozen Plan cannot be compiled for G1 FULL execution"))
		}
		compiledGeneration := execution.StateGeneration(compiled.StateCompatibilityHash())
		formulaSkew, err := runtime.checkFrozenPlanGeneration(ctx, request, plan, record, segment, compiledGeneration, quiet)
		if err != nil {
			return execution.FrozenSlotContractFact{}, freezeSlotContractError(FreezeSlotFailurePlanMaterialize, err)
		}
		deadline, err := completionDeadline(request.EvaluationTime, request.ReadHoldMillis, plan.ScheduleSpec)
		if err != nil {
			return execution.FrozenSlotContractFact{}, freezeSlotContractError(FreezeSlotFailureContractValidation, err)
		}
		capabilities := levelPartialCapabilities(plan, compiled)
		if compiled.NoData() != nil {
			frozen++
		}
		duePlans = append(duePlans, execution.DuePlan{Identity: plan.Identity, Shard: execution.ShardOf(plan.Shard), CompiledPlan: compiled,
			StateGeneration: record.Fact.Selected.StateGeneration, StateApplyEpoch: record.Fact.Selected.StateApplyEpoch,
			StateCarry:       record.Fact.Selected.Carry,
			NoDataCarry:      record.Fact.Selected.NoDataCarry,
			ShardSources:     record.Fact.Selected.ShardSources,
			ScheduleRevision: plan.ScheduleRevision, ScheduleSpec: plan.ScheduleSpec,
			CompletionDeadlineUnixMilli: deadline, PartialCapabilities: capabilities, RealtimeItem: realtimeItemOf(plan),
			LevelContractRefs:          append([]execution.RuntimeLevelContractRef(nil), plan.LevelContractRefs...),
			NoDataLevelContractRefs:    append([]execution.RuntimeLevelContractRef(nil), plan.NoDataLevelContractRefs...),
			StateGenerationFormulaSkew: formulaSkew})
	}
	// Whether this Segment still names what the control plane publishes. Not
	// part of the no-data hops: it is the same question one level up, asked of
	// the whole execution content rather than one field of it.
	if !observed && !quiet {
		runtime.repository.observeSegmentContentFreshness(ctx, schedule.Segment)
	}
	// The bytes' count, for a group read from them, and both hops after it,
	// reported here and nowhere else: the hops count the same freezes, so
	// the first that reads zero while the one before it does not is where
	// the section is lost (the leader's published count before them).
	if byContent && !quiet {
		runtime.repository.observeAssembledBytes(ctx, contentSegment, assembledBytes)
	}
	// Both hops, reported on every Slot whether either is any or none; a peek is no Slot frozen, and reports neither.
	hops := map[string]int{observability.NoDataHopAssembled: assembled, observability.NoDataHopFrozen: frozen}
	if quiet {
		hops = nil
	}
	for hop, plans := range hops {
		runtime.repository.observe(ctx, observability.Observation{
			Component: observability.ComponentControlPlane, Stage: observability.StageFrozenPlanGeneration,
			Result: observability.ResultSuccess,
			Trace: observability.TraceFields{
				QueryGroupKey:    string(request.QueryGroup),
				EvaluationTime:   int64(request.EvaluationTime),
				SnapshotRevision: string(schedule.Segment.Publication.SnapshotRevision),
			},
			NoDataCensus: &observability.NoDataCensusFacts{Hop: hop, Plans: plans},
		})
	}
	requirements, err := runtime.slotRequirements(group, duePlans, planByID)
	if err != nil {
		return execution.FrozenSlotContractFact{}, freezeSlotContractError(FreezeSlotFailureInputClosure, err)
	}
	fact, err := execution.SealFrozenSlotContractFact(execution.FrozenSlotContractFact{Contract: execution.FrozenExecutionContractRef{
		Slot:             execution.SlotIdentity{QueryGroup: request.QueryGroup, EvaluationTime: request.EvaluationTime},
		SnapshotRevision: schedule.Segment.Publication.SnapshotRevision, QueryRevision: schedule.Segment.QueryRevision,
		ScheduleRevision: request.ScheduleRevision, ScheduleSegmentStart: request.ScheduleSegmentStart,
		ReadHoldMillis: request.ReadHoldMillis,
	}, DuePlans: duePlans, Requirements: requirements, Sourced: sourcedPlansOf(segment.Plans)}, request)
	if err != nil {
		return execution.FrozenSlotContractFact{}, freezeSlotContractError(FreezeSlotFailureContractValidation, err)
	}
	return fact, nil
}

// checkFrozenPlanGeneration decides whether a due Plan may be frozen under the
// state generation its activation record names, and reports whether this
// process derives that generation by another formula than the Leader that
// published it - the skew the Slot's contract validation has to know about
// when the Plan carries no published Level contract refs. That generation is the one the
// Slot executes under: the Coordinator keys the Plan's state by it and compares
// it with the live activation to decide when the Plan re-warms. Three
// generations are in play, and only two of them are persisted facts:
//
//   - recorded: named by the activation record the Control Leader published
//     with the Segment;
//   - stored: carried by the Plan inside the Query Group object the Segment
//     names by digest, computed by the Leader that wrote the object from that
//     same Plan;
//   - compiled: what this process derives by compiling that same Plan.
//
// stored and recorded were published together and have to agree. A record
// that names a generation its own object does not carry is refused: the Slot
// would mutate state keyed by one generation with a Plan of another, which is
// what the generation exists to prevent.
//
// compiled is not a check on content. The Plan it is derived from is the
// stored Plan, whose bytes the object read already hashed against the digest
// the Segment names, so the content this process compiles is the content the
// Leader published, by construction. A compiled generation that differs from
// the stored one can therefore mean one thing only: this process derives the
// hash by another formula (or state semantics) than the Leader that wrote the
// object. That is the ordinary state of a rolling release for the minutes
// until the new Leader republishes, and a version mismatch if it persists. It
// is reported on state_generation_skew_total{kind="formula"} and tolerated.
// Enforcing it, as this did until the release that moved the formula to
// strategy-state-input-closure-v2, blocked every Slot of every Query Group
// from the first Worker restart until the objects written under the old
// formula expired a day later: the Progress cursor cannot pass a Slot that
// will not freeze, and the Leader's own cutover only opens Segments ahead of
// it. The Sep 4 move to the G4 formula had the same shape and was answered
// with the pre-G4 tolerance below, which fits that one migration only; this
// rule holds for any formula because it compares no generation to a formula.
//
// A Plan stored without a generation predates the field, so its record is the
// only persisted generation and nothing published with it can vouch for it.
// Such a record is accepted for a closed Segment when it names the generation
// the pre-G4 formula derives, which is the only generation such a Segment can
// legitimately carry; an open Segment must be cut by the Leader first.
func (runtime *RedisCatalogRuntime) checkFrozenPlanGeneration(
	ctx context.Context,
	request execution.FreezeSlotContractRequest,
	plan FrozenPlan,
	record PlanActivationRecord,
	segment persistedScheduleSegment,
	compiled execution.StateGeneration,
	quiet bool,
) (formulaSkew bool, err error) {
	recorded := record.Fact.Selected.StateGeneration
	if plan.StateGeneration != "" {
		if plan.StateGeneration != recorded {
			if !quiet {
				runtime.observeStateGenerationSkew(ctx, request, segment, plan, "record")
			}
			return false, errors.New("alarmd controlplane: Plan activation state generation differs from the frozen Plan")
		}
		if compiled != plan.StateGeneration {
			if !quiet {
				runtime.observeStateGenerationSkew(ctx, request, segment, plan, "formula")
			}
			return true, nil
		}
		return false, nil
	}
	if compiled == recorded {
		return false, nil
	}
	if segment.Schedule.Segment.End == nil {
		return false, errors.New("alarmd controlplane: open Segment stores a Plan without a state generation")
	}
	executionSemantics := plan.Plan.StrategyIR.ExecutionSemantics
	legacy, err := contract.DeriveStateCompatibilityHashV1(contract.StateCompatibilityInputV1{
		StateSchemaVersion: runtime.stateSemantics.StateSchemaVersion, CodecSemanticsVersion: runtime.stateSemantics.CodecSemanticsVersion,
		IdentitySchemaDigest: runtime.stateSemantics.IdentitySchemaDigest, EvaluationScope: executionSemantics.EvaluationScope,
		AggregationInterval: executionSemantics.AggregationInterval, EvaluationInterval: executionSemantics.EvaluationInterval,
		SourceTimeSemanticsVersion:  runtime.stateSemantics.SourceTimeSemanticsVersion,
		HistoryCellSemanticsVersion: runtime.stateSemantics.HistoryCellSemanticsVersion,
	})
	if err != nil {
		return false, err
	}
	if execution.StateGeneration(legacy) != recorded {
		return false, errors.New("alarmd controlplane: closed Segment stores a Plan without a state generation and its activation names neither the compiled nor the pre-G4 one")
	}
	// A pre-G4 record under a Plan this process compiles to another
	// generation: the same skew, by an older formula.
	return true, nil
}

// observeStateGenerationSkew names the Slot, the Segment and the Plan the
// skew was found on. The counter alone says how many; the line has to say
// which, because a "record" skew is a refused Slot and the only way to find
// the record it refused is from here.
func (runtime *RedisCatalogRuntime) observeStateGenerationSkew(
	ctx context.Context,
	request execution.FreezeSlotContractRequest,
	segment persistedScheduleSegment,
	plan FrozenPlan,
	kind string,
) {
	runtime.repository.observe(ctx, observability.Observation{
		Component: observability.ComponentControlPlane, Stage: observability.StageFrozenPlanGeneration,
		Result: observability.ResultSuccess,
		Trace: observability.TraceFields{
			QueryGroupKey: string(request.QueryGroup), EvaluationTime: int64(request.EvaluationTime),
			ScheduleSegmentStart: int64(segment.Schedule.Segment.Start),
			SnapshotRevision:     string(segment.Schedule.Segment.Publication.SnapshotRevision),
		},
		StateGenerationSkew: &observability.StateGenerationSkewFacts{Kind: kind, StrategyID: plan.Identity.StrategyID},
	})
}

func (runtime *RedisCatalogRuntime) slotRequirements(
	group QueryGroup,
	duePlans []execution.DuePlan,
	planByID map[execution.PlanIdentity]FrozenPlan,
) ([]execution.DataRequirement, error) {
	byID := make(map[execution.RequirementID]*execution.DataRequirement)
	// templateFacts is the query each template-bound primary reads, for the
	// count words and the event lead the threshold path sets on its own
	// primary (countPrimary).
	templateFacts := make(map[execution.RequirementID]execution.QueryPlanFacts)
	dependencyFacts := make(map[execution.RequirementID]execution.QueryPlanFacts)
	legacyDuePlans := make([]execution.DuePlan, 0, len(duePlans))
	legacyLevels := make(map[execution.PlanIdentity]map[uint32]struct{}, len(duePlans))

	for _, due := range duePlans {
		plan, ok := planByID[due.Identity]
		if !ok {
			return nil, errors.New("alarmd controlplane: due Plan has no frozen input facts")
		}
		reserve := runtime.downstreamReserve.Milliseconds()
		if reserve <= 0 || due.ScheduleSpec.EvaluationIntervalSeconds > math.MaxInt64/1000 ||
			reserve >= due.ScheduleSpec.EvaluationIntervalSeconds*1000 {
			return nil, errors.New("alarmd controlplane: invalid downstream execution reserve")
		}

		expected := make(map[execution.RequirementID]uint32)
		explicitPrimary := make(map[uint32]map[execution.RequirementID]struct{})
		for _, level := range due.CompiledPlan.Levels().All() {
			levelID := level.Definition().LevelID
			for _, algorithm := range level.Algorithms().All() {
				algorithmRequirements := algorithm.InputRequirements()
				if len(algorithmRequirements) == 0 {
					continue
				}
				for _, requirement := range algorithmRequirements {
					if requirement.ConsumerLevelID != levelID {
						return nil, errors.New("alarmd controlplane: compiled algorithm input references a different Level")
					}
					identity := execution.RequirementID(requirement.RequirementID)
					if identity == "" {
						return nil, errors.New("alarmd controlplane: compiled algorithm input identity is missing")
					}
					if existingLevel, exists := expected[identity]; exists && existingLevel != levelID {
						return nil, errors.New("alarmd controlplane: compiled algorithm input identity is shared across Levels")
					}
					expected[identity] = levelID
					if requirement.Role == strategy.AlgorithmInputPrimary {
						if explicitPrimary[levelID] == nil {
							explicitPrimary[levelID] = make(map[execution.RequirementID]struct{})
						}
						explicitPrimary[levelID][identity] = struct{}{}
					}
				}
			}
		}
		for _, level := range due.CompiledPlan.Levels().All() {
			levelID := level.Definition().LevelID
			switch len(explicitPrimary[levelID]) {
			case 0:
				if legacyLevels[due.Identity] == nil {
					legacyLevels[due.Identity] = make(map[uint32]struct{})
					legacyDuePlans = append(legacyDuePlans, due)
				}
				legacyLevels[due.Identity][levelID] = struct{}{}
			case 1:
			default:
				return nil, errors.New("alarmd controlplane: compiled Level has multiple PRIMARY input requirements")
			}
		}

		templates := make(map[execution.RequirementID]execution.DataRequirementTemplate, len(plan.RequirementTemplates))
		for _, template := range plan.RequirementTemplates {
			levelID, required := expected[template.RequirementID]
			if !required {
				continue
			}
			if template.ConsumerLevelID != levelID {
				return nil, errors.New("alarmd controlplane: frozen DataRequirement template references a different Level")
			}
			if _, duplicate := templates[template.RequirementID]; duplicate {
				return nil, errors.New("alarmd controlplane: duplicate frozen DataRequirement template")
			}
			originalID := template.RequirementID
			template.RequirementID = ""
			rebuilt, err := execution.BuildDataRequirementTemplate(template)
			if err != nil {
				return nil, fmt.Errorf("alarmd controlplane: invalid frozen DataRequirement template: %w", err)
			}
			if rebuilt.RequirementID != originalID || !equalStrings(rebuilt.RequiredColumns, template.RequiredColumns) {
				return nil, errors.New("alarmd controlplane: frozen DataRequirement template differs from its identity")
			}
			facts, exists := plan.QueryPlans[rebuilt.LogicalQueryRef]
			if !exists {
				return nil, errors.New("alarmd controlplane: frozen DataRequirement has no QueryPlanFacts")
			}
			if err := facts.Validate(); err != nil {
				return nil, fmt.Errorf("alarmd controlplane: invalid frozen QueryPlanFacts: %w", err)
			}
			if execution.LogicalQueryRef(facts.QueryRevision) != rebuilt.LogicalQueryRef {
				return nil, errors.New("alarmd controlplane: frozen QueryPlanFacts differ from logical query reference")
			}
			templates[originalID] = rebuilt
			if rebuilt.Role == execution.InputRolePrimary {
				templateFacts[originalID] = facts
			} else {
				dependencyFacts[originalID] = facts
			}
		}

		for identity, levelID := range expected {
			template, exists := templates[identity]
			if !exists {
				return nil, errors.New("alarmd controlplane: compiled algorithm input has no frozen DataRequirement template")
			}
			bound := template.Bind(execution.DataRequirementConsumer{
				Consumer:                           execution.ConsumerRef{Plan: due.Identity, LevelID: levelID, HasLevel: true},
				ConsumerDeadlineUnixMilli:          due.CompletionDeadlineUnixMilli,
				DownstreamExecutionReserveMilliSec: reserve,
			})
			if existing := byID[identity]; existing != nil {
				existing.Consumers = append(existing.Consumers, bound.Consumers...)
			} else {
				copy := bound
				byID[identity] = &copy
			}
		}
	}

	for identity, facts := range templateFacts {
		if requirement := byID[identity]; requirement != nil {
			countPrimary(requirement, facts, duePlans)
		}
	}

	legacy, err := runtime.primaryRequirements(group, legacyDuePlans, legacyLevels)
	if err != nil {
		return nil, err
	}
	for _, requirement := range legacy {
		if existing := byID[requirement.RequirementID]; existing != nil {
			existing.Consumers = append(existing.Consumers, requirement.Consumers...)
		} else {
			copy := requirement
			byID[requirement.RequirementID] = &copy
		}
		templateFacts[requirement.RequirementID] = group.QueryPlan
	}
	markUnfilteredWitnesses(byID, templateFacts, dependencyFacts)

	result := make([]execution.DataRequirement, 0, len(byID))
	for _, requirement := range byID {
		sort.Slice(requirement.Consumers, func(i, j int) bool {
			left := requirement.Consumers[i].Consumer
			right := requirement.Consumers[j].Consumer
			if left.Plan != right.Plan {
				return lessPlanIdentity(left.Plan, right.Plan)
			}
			if left.HasLevel != right.HasLevel {
				return !left.HasLevel
			}
			return left.LevelID < right.LevelID
		})
		result = append(result, *requirement)
	}
	if err := validateExactlyOnePrimaryPerLevel(duePlans, result); err != nil {
		return nil, err
	}
	sort.Slice(result, func(i, j int) bool { return result[i].RequirementID < result[j].RequirementID })
	return result, nil
}

func validateExactlyOnePrimaryPerLevel(duePlans []execution.DuePlan, requirements []execution.DataRequirement) error {
	primary := make(map[execution.ConsumerRef]int)
	for _, requirement := range requirements {
		if requirement.Role != execution.InputRolePrimary {
			continue
		}
		for _, consumer := range requirement.Consumers {
			primary[consumer.Consumer]++
		}
	}
	for _, due := range duePlans {
		for _, level := range due.CompiledPlan.Levels().All() {
			consumer := execution.ConsumerRef{Plan: due.Identity, LevelID: level.Definition().LevelID, HasLevel: true}
			if primary[consumer] != 1 {
				return errors.New("alarmd controlplane: compiled Level must have exactly one PRIMARY input requirement")
			}
		}
	}
	return nil
}

func (runtime *RedisCatalogRuntime) readPersistedSegment(
	ctx context.Context,
	queryGroup execution.QueryGroupIdentity,
	evaluationTime execution.EvaluationTime,
) (persistedScheduleSegment, error) {
	if runtime == nil || runtime.repository == nil || evaluationTime <= 0 {
		return persistedScheduleSegment{}, errors.New("alarmd controlplane: valid Catalog runtime and EvaluationTime are required")
	}
	timeline, err := runtime.repository.loadScheduleTimelineHinted(ctx, queryGroup)
	if err != nil {
		return persistedScheduleSegment{}, err
	}
	for _, segment := range timeline.Segments {
		if segment.Schedule.Segment.Contains(evaluationTime) {
			return segment, nil
		}
	}
	if timeline.RetiredAt != nil && *timeline.RetiredAt <= evaluationTime {
		return persistedScheduleSegment{}, fmt.Errorf("%w: %w", ErrScheduleUnavailable, ErrQueryGroupRetiring)
	}
	return persistedScheduleSegment{}, ErrScheduleUnavailable
}

// eventCountProviderLeads is, by requirement window, how far before it a
// custom/event count asks the provider from: an event count's group comes
// back only while it holds an event inside the range asked, with zeros for
// the empty steps, and a group that went quiet must stay in the answer until
// it can recover. Recovery reads back N + R - 1 points (a level's
// RequiredDetectHistoryPoints), so the range is N + R windows - the window
// and that many before it - for the most demanding level of the Plans due
// with that window; the window alone is accepted. Only a query that reads
// custom/event and nothing else: a log count is read as a time series, whose
// empty answer does not recover, and every other source answers without
// zero-filled groups to keep. Rounded up to a whole number of steps.
//
// A level written to end on no data (strategy.RecoveryPlan.MissingData)
// ends on the round (R + T + 1) periods after the group's last event, and
// only while the group is in the answer to say its count is zero, so that
// round's range has to reach back to the event: R + T + 1 windows before it.
// The window accepted is the same, so the trigger reads what it read.
func eventCountProviderLeads(query execution.QueryPlanFacts, duePlans []execution.DuePlan) map[int64]int64 {
	if !execution.ReadsEventCountOnly(query) {
		return nil
	}
	var histories []levelHistory
	for _, due := range duePlans {
		window := int64(due.CompiledPlan.EvaluationSemantics().QueryWindow)
		for _, level := range due.CompiledPlan.Levels().All() {
			histories = append(histories, levelHistory{window: window, points: eventLeadPoints(level)})
		}
	}
	return providerLeads(query.StepMillis, histories)
}

// countPrimary gives a template-bound primary what the threshold path gives
// its own (primaryRequirements): the count words, read off the query it
// binds - UnfilledCounts, ZeroIsNoObservation - and, for an event count, the
// provider lead its consumers' Levels need, from the template's own window.
// Whichever algorithm a Level runs - a ring ratio, a comparison - a count is
// read as a count: its zero ends no alert, and its quiet groups stay in the
// answer until they can. The requirement's identity is the template's and is
// not changed.
func countPrimary(requirement *execution.DataRequirement, facts execution.QueryPlanFacts, duePlans []execution.DuePlan) {
	requirement.UnfilledCounts = execution.ReadsUnfilledCounts(facts)
	requirement.ZeroIsNoObservation = execution.ZeroCountIsNoObservation(facts)
	// Not a count word, read off the same query here for the same reason: a template-bound primary is the threshold's
	// in what it reads (016 B12 section 8).
	requirement.UnaggregatedIdentity = execution.UnaggregatedIdentity(facts)
	requirement.ValueFiltered = readsValueFilter(facts)
	if !execution.ReadsEventCountOnly(facts) || requirement.StepMillis <= 0 {
		return
	}
	window := requirement.RelativeWindow.EndOffsetSeconds - requirement.RelativeWindow.StartOffsetSeconds
	var histories []levelHistory
	plans := make(map[execution.PlanIdentity]execution.DuePlan, len(duePlans))
	for _, due := range duePlans {
		plans[due.Identity] = due
	}
	for _, consumer := range requirement.Consumers {
		due, found := plans[consumer.Consumer.Plan]
		if !found {
			continue
		}
		for _, level := range due.CompiledPlan.Levels().All() {
			if level.Definition().LevelID != consumer.Consumer.LevelID {
				continue
			}
			histories = append(histories, levelHistory{window: window, points: eventLeadPoints(level)})
		}
	}
	requirement.ProviderLeadSeconds = providerLeads(requirement.StepMillis, histories)[window]
}

// levelHistory is one due Level's requirement window and the history points
// its trigger reads back.
type levelHistory struct{ window, points int64 }

// eventLeadPoints is how many windows before the accepted one an event
// count's range has to reach for one Level: the history its recovery reads
// back, and for a Level written to end on no data, the R + T + 1 windows to
// the group's last event on the round that ends it.
func eventLeadPoints(level strategy.CompiledLevel) int64 {
	points := int64(level.RequiredDetectHistoryPoints())
	if recovery := level.Recovery(); recovery.MissingData == contract.RecoveryMissingDataEvaluateAsZero {
		points = max(points, int64(recovery.ConsecutiveWindows)+int64(level.Trigger().WindowSize)+1)
	}
	return points
}

// providerLeads is, by window, the most history points of a Level due with
// it times the window, rounded up to a whole number of steps; zero points
// lead nothing.
func providerLeads(stepMillis int64, histories []levelHistory) map[int64]int64 {
	leads := make(map[int64]int64)
	for _, history := range histories {
		lead := history.points * history.window
		if lead*1000%stepMillis != 0 {
			lead = (lead*1000/stepMillis + 1) * stepMillis / 1000
		}
		if lead > leads[history.window] {
			leads[history.window] = lead
		}
	}
	return leads
}

// readsValueFilter is whether a query's expression compares its values: a
// comparison token (<, <=, >, >=, ==, !=) outside quotes in the merged
// expression (MetricMerge), as OsRestart's "a <= 3600", which leaves out
// every series that fails it - an empty answer may be data filtered out, not
// data missing (DataRequirement.ValueFiltered). A PromQL query is not read:
// its comparison may carry the bool modifier, which keeps every series. An
// expression the tokenizer cannot read says nothing.
func readsValueFilter(query execution.QueryPlanFacts) bool {
	if query.PromQL != nil {
		return false
	}
	compares := false
	for rest := query.MetricMerge; rest != ""; {
		token, ok := nextPromQLToken(rest)
		if !ok {
			return false
		}
		switch token {
		case "<", "<=", ">", ">=", "==", "!=":
			compares = true
		}
		rest = rest[len(token):]
	}
	return compares
}

// markUnfilteredWitnesses marks the algorithm dependencies that witness for a
// filtered primary (DataRequirement.UnfilteredWitness): one whose query reads
// what the primary of every Level it serves reads - the same sources and
// clauses - through another query, which filters nothing. OsRestart's uptime
// history is one; a ring ratio's previous point or a year-on-year history is
// the primary's own query, filter and all, and is not. A requirement shared
// by several Plans (its identity has no Plan) witnesses only when it does for
// every consumer. Derived here, where the requirement is bound, and never
// written into the frozen template: the template's bytes are its identity.
func markUnfilteredWitnesses(byID map[execution.RequirementID]*execution.DataRequirement,
	primaryFacts, dependencyFacts map[execution.RequirementID]execution.QueryPlanFacts) {
	type primaryOf struct {
		ref   execution.LogicalQueryRef
		facts execution.QueryPlanFacts
	}
	primaries := make(map[execution.ConsumerRef]primaryOf)
	for id, requirement := range byID {
		if requirement.Role != execution.InputRolePrimary {
			continue
		}
		for _, consumer := range requirement.Consumers {
			primaries[consumer.Consumer] = primaryOf{ref: requirement.LogicalQueryRef, facts: primaryFacts[id]}
		}
	}
	for id, requirement := range byID {
		facts, known := dependencyFacts[id]
		if requirement.Role != execution.InputRoleAlgorithmDependency || !known || len(requirement.Consumers) == 0 ||
			facts.PromQL != nil || readsValueFilter(facts) {
			continue
		}
		witness := true
		for _, consumer := range requirement.Consumers {
			primary, found := primaries[consumer.Consumer]
			if !found || primary.ref == requirement.LogicalQueryRef || !sameSource(primary.facts, facts) {
				witness = false
				break
			}
		}
		requirement.UnfilteredWitness = witness
	}
}

// sameSource is whether two queries read the same data: the same sources and
// the same clauses, whatever their merged expressions do with it.
func sameSource(left, right execution.QueryPlanFacts) bool {
	return len(left.QueryList) > 0 && slices.Equal(left.SourceSemantics, right.SourceSemantics) &&
		reflect.DeepEqual(left.QueryList, right.QueryList)
}

// primaryIdentityFields is the dimensions every series of the query is told
// apart by: the dataset's identity fields. The primary requirement reads them
// beside the value - an event count with any is a count of groups, which is
// what its quiet is decided on - and a strategy lookup names them as the
// Plan's grouping, so the two are one definition.
func primaryIdentityFields(query execution.QueryPlanFacts) []string {
	return append([]string(nil), query.Normalization.DatasetContract.IdentityFields...)
}

func (runtime *RedisCatalogRuntime) primaryRequirements(
	group QueryGroup,
	duePlans []execution.DuePlan,
	levelsByPlan map[execution.PlanIdentity]map[uint32]struct{},
) ([]execution.DataRequirement, error) {
	type requirementKey struct {
		window int64
	}
	byWindow := make(map[requirementKey]*execution.DataRequirement)
	columns := append([]string{"value"}, primaryIdentityFields(group.QueryPlan)...)
	sort.Strings(columns)
	leads := eventCountProviderLeads(group.QueryPlan, duePlans)
	for _, due := range duePlans {
		window := int64(due.CompiledPlan.EvaluationSemantics().QueryWindow)
		key := requirementKey{window: window}
		requirement := byWindow[key]
		if requirement == nil {
			lead := leads[window]
			identity, err := contract.DeriveCanonicalDigestV2("alarmd-primary-requirement-v1", struct {
				QueryRevision execution.QueryRevision `json:"query_revision"`
				WindowSeconds int64                   `json:"window_seconds"`
				// Omitted when zero, so every requirement without a lead
				// keeps the identity it had.
				ProviderLeadSeconds int64 `json:"provider_lead_seconds,omitempty"`
			}{group.QueryPlan.QueryRevision, window, lead})
			if err != nil {
				return nil, err
			}
			requirement = &execution.DataRequirement{RequirementID: execution.RequirementID(identity), ProviderLeadSeconds: lead,
				UnfilledCounts:       execution.ReadsUnfilledCounts(group.QueryPlan),
				ZeroIsNoObservation:  execution.ZeroCountIsNoObservation(group.QueryPlan),
				UnaggregatedIdentity: execution.UnaggregatedIdentity(group.QueryPlan),
				ValueFiltered:        readsValueFilter(group.QueryPlan),
				DatasetName:          execution.DatasetName("primary:" + identity), Role: execution.InputRolePrimary,
				LogicalQueryRef: execution.LogicalQueryRef(group.QueryPlan.QueryRevision),
				RelativeWindow:  execution.RelativeQueryWindow{StartOffsetSeconds: -group.QueryPlan.QueryDelaySeconds - window, EndOffsetSeconds: -group.QueryPlan.QueryDelaySeconds, HalfOpen: true},
				StepMillis:      group.QueryPlan.StepMillis, AlignmentMillis: group.QueryPlan.AlignmentMillis,
				ResultWindowPolicy: execution.ResultWindowExactHalfOpen, ReadinessClass: execution.ReadinessEager,
				RequiredColumns: append([]string(nil), columns...)}
			byWindow[key] = requirement
		}
		reserve := runtime.downstreamReserve.Milliseconds()
		if reserve <= 0 || due.ScheduleSpec.EvaluationIntervalSeconds > math.MaxInt64/1000 ||
			reserve >= due.ScheduleSpec.EvaluationIntervalSeconds*1000 {
			return nil, errors.New("alarmd controlplane: invalid downstream execution reserve")
		}
		levelIDs := make([]uint32, 0, len(levelsByPlan[due.Identity]))
		for levelID := range levelsByPlan[due.Identity] {
			levelIDs = append(levelIDs, levelID)
		}
		sort.Slice(levelIDs, func(i, j int) bool { return levelIDs[i] < levelIDs[j] })
		for _, levelID := range levelIDs {
			requirement.Consumers = append(requirement.Consumers, execution.DataRequirementConsumer{
				Consumer: execution.ConsumerRef{
					Plan: due.Identity, LevelID: levelID, HasLevel: true,
				},
				ConsumerDeadlineUnixMilli:          due.CompletionDeadlineUnixMilli,
				DownstreamExecutionReserveMilliSec: reserve,
			})
		}
	}
	result := make([]execution.DataRequirement, 0, len(byWindow))
	for _, requirement := range byWindow {
		sort.Slice(requirement.Consumers, func(i, j int) bool {
			left := requirement.Consumers[i].Consumer
			right := requirement.Consumers[j].Consumer
			if left.Plan != right.Plan {
				return lessPlanIdentity(left.Plan, right.Plan)
			}
			return left.LevelID < right.LevelID
		})
		result = append(result, *requirement)
	}
	sort.Slice(result, func(i, j int) bool { return result[i].RequirementID < result[j].RequirementID })
	return result, nil
}

// completionDeadline is a due Plan's deadline in a contract frozen with the
// read hold readHoldMillis: its schedule's, that much later.
func completionDeadline(at execution.EvaluationTime, readHoldMillis int64, spec execution.ScheduleSpec) (int64, error) {
	deadline, ok := spec.HeldCompletionDeadlineUnixMilli(at, readHoldMillis)
	if !ok {
		return 0, errors.New("alarmd controlplane: invalid frozen Plan deadline")
	}
	return deadline, nil
}

func equalDuePlanRefs(left, right []execution.FrozenPlanScheduleRef) bool {
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		if left[index] != right[index] {
			return false
		}
	}
	return true
}

// loadScheduleTimelineHinted reads a timeline by the caller's revision hint
// when it carries one, and by the activation header otherwise. A hint the
// body does not bear falls back to the header path: the hint was stale, and
// the cost of that is one probe, never a wrong Segment.
func (repository *RedisCatalogRepository) loadScheduleTimelineHinted(
	ctx context.Context,
	queryGroup execution.QueryGroupIdentity,
) (persistedScheduleTimeline, error) {
	if hint := timelineRevisionHint(ctx); hint > 0 {
		timeline, err := repository.loadScheduleTimelineAtRevision(ctx, queryGroup, hint)
		if err == nil {
			return timeline, nil
		}
		if !errors.Is(err, errTimelineRevisionMoved) {
			return persistedScheduleTimeline{}, err
		}
	}
	return repository.loadScheduleTimeline(ctx, queryGroup)
}

// candidatePublication is the publication the candidate records of a Query
// Group name, when they all name one.
func candidatePublication(candidate ActivationState, group QueryGroup) (SnapshotPublicationRef, bool) {
	byPlan := make(map[execution.PlanKey]SnapshotPublicationRef, len(candidate.Plans))
	for _, record := range candidate.Plans {
		byPlan[record.Fact.Key()] = record.Publication
	}
	var named SnapshotPublicationRef
	for index, plan := range group.Plans {
		publication, ok := byPlan[plan.Key()]
		if !ok || (index > 0 && publication != named) {
			return SnapshotPublicationRef{}, false
		}
		named = publication
	}
	return named, len(group.Plans) > 0
}

// rememberWritten keeps the activation this process just wrote, and lets the
// content memo put out an older publication it no longer carries a Plan on:
// the drain that needed it has ended with this write.
func (repository *RedisCatalogRepository) rememberWritten(payload []byte, next ActivationState) {
	repository.written.remember(payload, next)
	repository.contentMemo.release(func(publication SnapshotPublicationRef) bool {
		if publication == next.Current || next.Pending != nil && publication == *next.Pending {
			return true
		}
		for _, record := range next.Plans {
			if record.Publication == publication {
				return true
			}
		}
		return false
	})
}
