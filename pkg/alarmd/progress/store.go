// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2025 Tencent. All rights reserved.
// Licensed under the MIT License.

package progress

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/ownership"
)

const schemaV2 = "alarmd-schedule-progress-v2"

const schemaRangeV1 = "alarmd-schedule-progress-expired-range-v1"

const schemaRangeV2 = "alarmd-schedule-progress-expired-range-v2"

type ControlStore interface {
	ReadControl(context.Context, execution.QueryGroupIdentity, string) ([]byte, bool, error)
	FencedCompareAndSet(context.Context, ownership.FencedCASRequest) (ownership.FencedCASStatus, error)
}

// ControlBatchStore is the optional batched form of ControlStore. A control
// store that offers it lets LoadProgressBatch read many Query Groups in a few
// round trips; one that does not is read one Query Group at a time.
type ControlBatchStore interface {
	ControlStore
	ReadControlBatch(context.Context, []execution.QueryGroupIdentity, string) ([]ownership.ControlRead, error)
}

// ControlBudgetStore is a control store that reads a batch within what a
// caller admits (LoadProgressWithin).
type ControlBudgetStore interface {
	ReadControlWithin(context.Context, []execution.QueryGroupIdentity, string, func(uint64) bool) ([]ownership.ControlRead, int, error)
}

type ContinuousSlotResolver interface {
	NextSlotAfter(context.Context, execution.QueryGroupIdentity, execution.EvaluationTime) (execution.EvaluationTime, error)
}

type StoreOptions struct {
	Prefix  string
	Control ControlStore
	Slots   ContinuousSlotResolver
	Now     func() time.Time
	// Observer is optional. It receives observation-only facts about Progress
	// decisions that replace a persisted value, such as a superseded projection.
	Observer observability.Observer
	// Reads is optional. It is told of every read the owner's calls make of
	// the record, by caller and by whether the key or the owner's record
	// answered it (progress_reads_total).
	Reads func(caller, source string)
	// Superseded is optional. It is told of every field of an unfinished
	// Slot's projection a fenced BeginSlot replaced with its attempt's, once
	// a field, when the write applied (SupersededProjectionFields,
	// progress_projection_superseded_total).
	Superseded func(field string)
	// Conflicts is optional. It is told of every BeginSlot, commit and
	// expired range the record refused as a conflict, once a call, by the
	// operation (ProgressConflictOperations) and the fact that refused it
	// (execution.ProgressConflicts, progress_conflicts_total).
	Conflicts func(operation, reason string)
	// AppliedWhole is optional. It is told of every query-free completion
	// committed for a Slot an earlier attempt had applied whole, by its
	// kind, when the write applied (progress_query_free_applied_total): how
	// often an attempt ends between its apply and its commit.
	AppliedWhole func(kind string)
	// MissedRecordLost is optional. It is told, once a range, of a committed
	// expired range whose record may have had missed rounds nothing here
	// remembers (rangeMissed, missed_rounds_record_lost_total).
	MissedRecordLost func()
}

// The fields of an unfinished Slot's projection a later fenced attempt of
// the same Slot can change, the closed vocabulary of
// progress_projection_superseded_total and of the superseded line's
// differing fields: the contract, the earliest query deadline, the
// keep-until derivation, the due Plan targets.
const (
	SupersededContract       = "contract"
	SupersededDeadline       = "deadline"
	SupersededKeepUntil      = "keep_until"
	SupersededDuePlanTargets = "due_plan_targets"
)

// SupersededProjectionFields lists them, for the metric's cells.
var SupersededProjectionFields = []string{SupersededContract, SupersededDeadline, SupersededKeepUntil, SupersededDuePlanTargets}

// The operations a conflict is counted under (StoreOptions.Conflicts): a
// BeginSlot, a commit, an expired range's begin or commit.
const (
	ProgressConflictBegin  = "begin"
	ProgressConflictCommit = "commit"
	ProgressConflictRange  = "range"
)

// ProgressConflictOperations lists them, for the metric's cells.
var ProgressConflictOperations = []string{ProgressConflictBegin, ProgressConflictCommit, ProgressConflictRange}

// QueryFreeAppliedKinds are the completions a Slot applied whole by an
// earlier attempt can be committed as (StoreOptions.AppliedWhole), for the
// metric's cells.
var QueryFreeAppliedKinds = []string{string(execution.CompletionGapSkipped), string(execution.CompletionSnapshotUnavailable)}

type Store struct {
	options StoreOptions
	// owned is each Query Group's record as its owner last read or wrote it
	// (owner_record.go).
	owned ownerRecords
	// ranges is what the records whose range this process began kept beside
	// it, for its commit to put back (rangeMissed).
	ranges rangeMissed
}

type envelope struct {
	Schema   string                     `json:"schema"`
	Progress execution.ScheduleProgress `json:"progress"`
}

type DeterministicInvalidError struct{ Err error }

func (err *DeterministicInvalidError) Error() string {
	return fmt.Sprintf("progress: deterministic-invalid persisted value: %v", err.Err)
}

func (err *DeterministicInvalidError) Unwrap() error { return err.Err }

func (err *DeterministicInvalidError) DeterministicControlFact() {}

func NewStore(options StoreOptions) (*Store, error) {
	if options.Prefix == "" || strings.ContainsAny(options.Prefix, "{} \t\r\n") ||
		options.Control == nil || options.Slots == nil || options.Now == nil {
		return nil, fmt.Errorf("progress: invalid store options")
	}
	return &Store{options: options}, nil
}

func (store *Store) LoadProgress(ctx context.Context, identity execution.ProgressIdentity) (execution.ProgressLoadResult, error) {
	name, err := store.namespace(identity)
	if err != nil {
		return execution.ProgressLoadResult{}, err
	}
	raw, missing, err := store.options.Control.ReadControl(ctx, identity.QueryGroup, name)
	if err != nil {
		return execution.ProgressLoadResult{}, err
	}
	return store.decodeLoaded(identity, raw, missing)
}

// LoadProgressBatch loads the Progress of many Query Groups, bounded by
// count alone: the production readers of batches read within bytes
// (LoadProgressWithin), and this serves a store that cannot say how long its
// records are. Every entry of
// the result is filled: a per-identity error is returned in place, so one
// unreadable or invalid Progress does not hide the others. A transport
// failure of a whole batch is reported on every identity of that batch.
func (store *Store) LoadProgressBatch(ctx context.Context, identities []execution.ProgressIdentity) ([]execution.ProgressLoadResult, []error) {
	results := make([]execution.ProgressLoadResult, len(identities))
	errs := make([]error, len(identities))
	batched, ok := store.options.Control.(ControlBatchStore)
	if !ok {
		for index, identity := range identities {
			results[index], errs[index] = store.LoadProgress(ctx, identity)
		}
		return results, errs
	}
	queryGroups := make([]execution.QueryGroupIdentity, 0, len(identities))
	positions := make([]int, 0, len(identities))
	for index, identity := range identities {
		if _, err := store.namespace(identity); err != nil {
			errs[index] = err
			continue
		}
		queryGroups = append(queryGroups, identity.QueryGroup)
		positions = append(positions, index)
	}
	if len(queryGroups) == 0 {
		return results, errs
	}
	reads, err := batched.ReadControlBatch(ctx, queryGroups, store.options.Prefix+":progress")
	if err != nil {
		for index := range identities {
			if errs[index] == nil {
				errs[index] = err
			}
		}
		return results, errs
	}
	for offset, index := range positions {
		results[index], errs[index] = store.decodeRead(identities[index], reads[offset])
	}
	return results, errs
}

// decodeRead is one entry of a batched read: its own error, or its record.
func (store *Store) decodeRead(identity execution.ProgressIdentity, read ownership.ControlRead) (execution.ProgressLoadResult, error) {
	if read.Err != nil {
		return execution.ProgressLoadResult{}, read.Err
	}
	return store.decodeLoaded(identity, read.Raw, read.Missing)
}

// LoadProgressWithin is LoadProgressBatch over the longest prefix of
// identities whose records admit accepts, one record's length at a time in
// order, with read how many of identities that was; the rest are left for
// another read. A batch's replies are held at once, and a record carrying an
// unfinished range may be a megabyte (MaxExpiredRangeProjectionBytes): a
// batch bounded by count alone is bounded in memory only by count times
// that. What a refusal means is admit's -- none read, or the first read
// anyway. A store that cannot say how long its records are reads the whole
// batch; a failure to read the lengths or the records fails every identity
// of the batch.
func (store *Store) LoadProgressWithin(ctx context.Context, identities []execution.ProgressIdentity, admit func(uint64) bool) (
	[]execution.ProgressLoadResult, []error, int) {
	budgeted, ok := store.options.Control.(ControlBudgetStore)
	if !ok {
		results, errs := store.LoadProgressBatch(ctx, identities)
		return results, errs, len(identities)
	}
	results, errs := make([]execution.ProgressLoadResult, len(identities)), make([]error, len(identities))
	// An identity that names no Query Group is an error in its place and no
	// read; the prefix admitted is of the ones that can be read.
	queryGroups := make([]execution.QueryGroupIdentity, 0, len(identities))
	positions := make([]int, 0, len(identities))
	for index, identity := range identities {
		if _, err := store.namespace(identity); err != nil {
			errs[index] = err
			continue
		}
		queryGroups = append(queryGroups, identity.QueryGroup)
		positions = append(positions, index)
	}
	if len(queryGroups) == 0 {
		return results, errs, len(identities)
	}
	reads, admitted, err := budgeted.ReadControlWithin(ctx, queryGroups, store.options.Prefix+":progress", func(length uint64) bool {
		return admit(recordCharge(length))
	})
	if err != nil {
		for index := range errs {
			if errs[index] == nil {
				errs[index] = err
			}
		}
		return results, errs, len(identities)
	}
	read := len(identities)
	if admitted < len(positions) {
		read = positions[admitted]
	}
	for offset := 0; offset < admitted; offset++ {
		index := positions[offset]
		results[index], errs[index] = store.decodeRead(identities[index], reads[offset])
		// Let the raw record go as soon as it is decoded: the batch then
		// holds its decoded records and what is still raw, not both whole.
		reads[offset] = ownership.ControlRead{}
	}
	return results[:read], errs[:read], read
}

// recordCharge is what a record of length bytes is admitted as: 3/2 of it,
// the charge the object cache puts on what it decodes. Read and decoded one
// after another, a batch holds each record raw and then decoded. Decoded, a
// record without an unfinished range is about 0.8 of its length; one with a
// range, measured from 2 plans to the 4,380 that reach the record's 1 MiB
// bound, is 0.67 to 1.31 of it, the highest tooth at 299 plans, where the
// plans' slice has just grown past what it holds (1.45 under the race
// detector). None is above the charge.
func recordCharge(length uint64) uint64 {
	return length + length/2
}

func (store *Store) decodeLoaded(identity execution.ProgressIdentity, raw []byte, missing bool) (execution.ProgressLoadResult, error) {
	if missing {
		return execution.ProgressLoadResult{Status: execution.ProgressMissing}, nil
	}
	value, err := decode(raw)
	if err != nil {
		return execution.ProgressLoadResult{}, &DeterministicInvalidError{Err: err}
	}
	if value.Identity != identity {
		return execution.ProgressLoadResult{}, &DeterministicInvalidError{Err: fmt.Errorf("persisted identity does not match requested identity")}
	}
	result := execution.ProgressLoadResult{Status: execution.ProgressFound, Progress: &value}
	return result, result.Validate(identity)
}

func (store *Store) BeginSlot(ctx context.Context, request execution.ProgressBeginRequest) (execution.ProgressBeginResult, error) {
	if request.Identity.QueryGroup == "" || request.Projection.Contract.Slot.QueryGroup != request.Identity.QueryGroup {
		return execution.ProgressBeginResult{}, fmt.Errorf("progress: invalid BeginSlot identity")
	}
	if request.Remaining != nil && request.Settled == nil {
		return execution.ProgressBeginResult{}, fmt.Errorf("progress: remaining rounds require a settled prefix")
	}
	if err := request.OwnerFence.Validate(request.Projection.Contract); err != nil {
		return execution.ProgressBeginResult{}, err
	}
	if err := request.Projection.Validate(); err != nil {
		return execution.ProgressBeginResult{}, err
	}
	name, err := store.namespace(request.Identity)
	if err != nil {
		return execution.ProgressBeginResult{}, err
	}
	unread := execution.ProgressBeginResult{Status: execution.ProgressRetryableIO, ReasonCode: execution.ReasonCode(contract.ReasonRedisUnavailable)}
	// A projection the attempt supersedes is reported once, from the record
	// the write ended on: a write that conflicts on the owner's record and is
	// made again would otherwise report it twice (fencedWrite). Its line is
	// written however the write ended; its fields are counted only when the
	// write replaced the projection.
	var superseded func(replaced bool)
	result, err := fencedWrite(ctx, store, ProgressReadBegin, request.Identity.QueryGroup, name, request.OwnerFence, unread,
		func(result execution.ProgressBeginResult) bool {
			// Judged on the owner's record, now read again: what that pass
			// would have reported goes with it, though the read fails.
			if result.Status == execution.ProgressConflict {
				superseded = nil
				return true
			}
			return false
		},
		func(raw []byte, missing bool) (execution.ProgressBeginResult, error) {
			superseded = nil
			return store.beginSlotOn(ctx, request, name, raw, missing, &superseded)
		})
	if superseded != nil {
		superseded(err == nil && result.Status == execution.ProgressCommitted)
	}
	// Counted once, from the pass the write ended on, as a commit is.
	if err == nil && result.Status == execution.ProgressConflict && store.options.Conflicts != nil {
		store.options.Conflicts(ProgressConflictBegin, execution.ConflictWord(result.Conflict))
	}
	return result, err
}

// beginSlotOn is BeginSlot on the record raw (missing when there is none).
func (store *Store) beginSlotOn(ctx context.Context, request execution.ProgressBeginRequest, name string, raw []byte, missing bool,
	superseded *func(replaced bool)) (execution.ProgressBeginResult, error) {
	var err error
	current := execution.ScheduleProgress{Identity: request.Identity, NextSlot: request.Projection.Contract.Slot.EvaluationTime}
	// abandoned is the unfinished Slot a later Segment skipped, reported once
	// the write that records the skip applies.
	var abandoned *execution.UnfinishedSlotProjection
	if !missing {
		current, err = decode(raw)
		if err != nil {
			return execution.ProgressBeginResult{}, &DeterministicInvalidError{Err: err}
		}
		if current.Identity != request.Identity {
			return beginConflict(execution.ConflictIdentityMismatch, 0, 0), nil
		}
		if current.UnfinishedRange != nil {
			return beginConflict(execution.SkipRefusalRangeInFlight, 0, 0), nil
		}
		if current.UnfinishedSlot != nil {
			persisted := *current.UnfinishedSlot
			requested := request.Projection.Contract.Slot.EvaluationTime
			newerSegment := request.Projection.Contract.ScheduleSegmentStart > persisted.Contract.ScheduleSegmentStart
			switch {
			case current.NextSlot == requested && request.Projection.Contract.ScheduleSegmentStart >= persisted.Contract.ScheduleSegmentStart:
				// The latest fenced attempt owns an unfinished Slot: nothing has been
				// committed for it, so its projection replaces the persisted one,
				// whether the Segment is the same or a later one now owns the time.
				if !persisted.Equal(request.Projection) {
					*superseded = func(replaced bool) {
						store.observeSupersededProjection(ctx, request.Identity.QueryGroup, persisted, request.Projection, replaced)
					}
				}
			case current.NextSlot != requested && newerSegment:
				// A later Segment owns the unfinished Slot's time and moves the
				// cursor: the persisted contract can never be re-frozen.
				abandonedAt := current.NextSlot
				next, abandonErr := store.abandonUnfinishedSlot(ctx, &current, requested)
				if abandonErr != nil {
					return execution.ProgressBeginResult{}, abandonErr
				}
				if next != requested {
					return beginConflict(execution.SkipRefusalCursorMoved, next, abandonedAt), nil
				}
				if requested > abandonedAt {
					abandoned = &persisted
				}
			default:
				// Another Slot on the same or an older Segment, or the same Slot
				// seen through an older Segment, is not the latest view.
				if current.NextSlot == requested {
					return beginConflict(execution.ConflictSegmentOlder, 0, 0), nil
				}
				return beginConflict(execution.SkipRefusalCursorMoved, current.NextSlot, current.NextSlot), nil
			}
		} else if current.NextSlot != request.Projection.Contract.Slot.EvaluationTime {
			// A cutover can leave the persisted cursor on the old Schedule grid.
			// Only the exact successor independently resolved from completed facts
			// may replace that cursor before the unfinished projection is written.
			currentNext, resolveErr := store.resolveCurrentNextSlot(ctx, current)
			if resolveErr != nil {
				return execution.ProgressBeginResult{}, resolveErr
			}
			if currentNext != request.Projection.Contract.Slot.EvaluationTime {
				return beginConflict(execution.SkipRefusalCursorMoved, currentNext, current.NextSlot), nil
			}
			current.NextSlot = currentNext
		}
	}
	if settled := request.Settled; settled != nil {
		if !matchesSupplement(current, settled, request.Remaining) {
			return beginConflict(execution.SkipRefusalCursorMoved, current.NextSlot, current.NextSlot), nil
		}
		// The supplement already wrote its events under this fence.
		// Keep this Slot unfinished, including across owner changes.
		current.Missed = request.Remaining
		current.LastReask = settled.After(current.LastReask)
	}
	projection := request.Projection
	current.UnfinishedSlot = &projection
	encoded, err := encode(current)
	if err != nil {
		return execution.ProgressBeginResult{}, err
	}
	status, applyErr := store.options.Control.FencedCompareAndSet(ctx, ownership.FencedCASRequest{
		Fence: request.OwnerFence, Namespace: name, ContentScope: request.ContentScope,
		ExpectedMissing: missing, Expected: raw, Value: encoded, TTL: 0,
	})
	store.settleWrite(request.Identity.QueryGroup, request.OwnerFence, status, missing, raw, encoded)
	switch status {
	case ownership.FencedCASApplied:
		if abandoned != nil {
			store.observeAbandonedSlot(ctx, request, *abandoned)
		}
		return execution.ProgressBeginResult{Status: execution.ProgressCommitted}, nil
	case ownership.FencedCASConflict:
		return beginConflict(execution.SkipRefusalCASConflict, 0, 0), nil
	case ownership.FencedCASStaleOwner:
		return execution.ProgressBeginResult{Status: execution.ProgressStaleOwner}, nil
	case ownership.FencedCASContentMoved:
		return execution.ProgressBeginResult{Status: execution.ProgressContentMoved}, nil
	default:
		_ = applyErr
		return execution.ProgressBeginResult{Status: execution.ProgressRetryableIO, ReasonCode: execution.ReasonCode(contract.ReasonRedisUnavailable)}, nil
	}
}

// matchesSupplement refuses a stale prefix even when the Slot is unchanged.
func matchesSupplement(current execution.ScheduleProgress, settled *execution.ReaskSummary, remaining *execution.MissedRounds) bool {
	missed := current.Missed
	if missed == nil || settled.Validate() != nil || settled.Open != (remaining != nil) ||
		settled.First != missed.From || settled.Last >= current.NextSlot {
		return false
	}
	left := missed.Rounds
	for _, count := range settled.Outcomes {
		if count.Rounds > left {
			return false
		}
		left -= count.Rounds
	}
	if remaining == nil {
		return left == 0
	}
	return left > 0 && left == remaining.Rounds && remaining.PartJudged == missed.PartJudged &&
		remaining.From == settled.Last+execution.RealtimePeriodSeconds && remaining.From < current.NextSlot &&
		uint64(current.NextSlot-remaining.From) == left*execution.RealtimePeriodSeconds
}

func (store *Store) CommitProgress(ctx context.Context, request execution.ProgressCommitRequest) (execution.ProgressCommitResult, error) {
	if err := request.Validate(); err != nil {
		return execution.ProgressCommitResult{}, err
	}
	if err := validateEnabledCompletion(request.Completion); err != nil {
		return execution.ProgressCommitResult{}, err
	}
	name, err := store.namespace(request.Identity)
	if err != nil {
		return execution.ProgressCommitResult{}, err
	}
	result, err := fencedWrite(ctx, store, ProgressReadCommit, request.Identity.QueryGroup, name, request.OwnerFence, retryable(),
		func(result execution.ProgressCommitResult) bool { return result.Status == execution.ProgressConflict },
		func(raw []byte, missing bool) (execution.ProgressCommitResult, error) {
			return store.commitProgressOn(ctx, request, name, raw, missing)
		})
	// Counted once, from the pass the write ended on: a conflict met on the
	// owner's record is read again and written once more (fencedWrite).
	if err == nil && result.Status == execution.ProgressConflict && store.options.Conflicts != nil {
		store.options.Conflicts(ProgressConflictCommit, execution.ConflictWord(result.Conflict))
	}
	return result, err
}

// commitConflict is a commit refused by the fact refusal names.
func commitConflict(refusal execution.ProgressSkipRefusal) execution.ProgressCommitResult {
	return execution.ProgressCommitResult{Status: execution.ProgressConflict, Conflict: refusal}
}

// beginConflict is a BeginSlot refused by the fact refusal names; for a
// cursor not at the requested Slot, the Slot the record's completed facts
// derive as next and the cursor it stores.
func beginConflict(refusal execution.ProgressSkipRefusal, recordNext, storedNext execution.EvaluationTime) execution.ProgressBeginResult {
	return execution.ProgressBeginResult{Status: execution.ProgressConflict, Conflict: refusal, RecordNext: recordNext, StoredNext: storedNext}
}

// queryFreeAppliedWhole is a query-free completion of a Slot an earlier
// attempt applied whole: it evaluated every Plan, sent its events and wrote
// its State, and ended before it wrote its Slot down - the crash window
// between the apply and the commit. Such a completion is no gap
// (shouldFoldRecentGap).
func queryFreeAppliedWhole(completion execution.SlotCompletion) bool {
	return (completion.Kind == execution.CompletionGapSkipped || completion.Kind == execution.CompletionSnapshotUnavailable) &&
		completion.Evidence != nil && completion.Evidence.FullyApplied()
}

// commitProgressOn is CommitProgress on the record raw (missing when there
// is none).
func (store *Store) commitProgressOn(ctx context.Context, request execution.ProgressCommitRequest, name string, raw []byte, missing bool) (
	execution.ProgressCommitResult, error) {
	var current execution.ScheduleProgress
	if !missing {
		var decodeErr error
		current, decodeErr = decode(raw)
		if decodeErr != nil {
			return execution.ProgressCommitResult{}, &DeterministicInvalidError{Err: decodeErr}
		}
		if current.Identity != request.Identity {
			return execution.ProgressCommitResult{}, &DeterministicInvalidError{Err: fmt.Errorf("persisted identity does not match commit identity")}
		}
		if current.UnfinishedRange != nil {
			return commitConflict(execution.SkipRefusalRangeInFlight), nil
		}
		currentNext, resolveErr := store.resolveCurrentNextSlot(ctx, current)
		if resolveErr != nil {
			return execution.ProgressCommitResult{}, resolveErr
		}
		if currentNext != request.ExpectedNextSlot {
			refused := commitConflict(execution.SkipRefusalCursorMoved)
			refused.RecordNext, refused.StoredNext = currentNext, current.NextSlot
			return refused, nil
		}
		if !request.Projection.IsZero() &&
			(current.UnfinishedSlot == nil || !current.UnfinishedSlot.Equal(request.Projection)) {
			return execution.ProgressCommitResult{}, &DeterministicInvalidError{Err: fmt.Errorf("persisted unfinished Slot projection does not match completion")}
		}
	} else if !request.Projection.IsZero() {
		return commitConflict(execution.SkipRefusalProgressMissing), nil
	}
	nextSlot, err := store.options.Slots.NextSlotAfter(ctx, request.Identity.QueryGroup, request.ExpectedNextSlot)
	if err != nil {
		return execution.ProgressCommitResult{}, fmt.Errorf("progress: resolve next continuous Slot: %w", err)
	}
	if nextSlot <= request.ExpectedNextSlot {
		return execution.ProgressCommitResult{}, fmt.Errorf("progress: next continuous Slot must follow completion")
	}
	next := execution.ScheduleProgress{Identity: request.Identity, NextSlot: nextSlot,
		LastCompletionKind: request.Completion.Kind,
		// Copied from the round that is committing, not read back from
		// anywhere: every field is already in hand here, so the summary costs
		// no round trip and cannot disagree with the commit it describes.
		//
		// Written on every commit, so it is always the last one. There is no
		// merge with what was stored: a summary of the previous round kept
		// beside this one would be two answers to a question that has one.
		LastCompletion: &execution.LastCompletionSummary{
			Slot:              request.ExpectedNextSlot,
			CompletedAt:       store.options.Now().UTC().Format(time.RFC3339),
			Kind:              request.Completion.Kind,
			ReasonCode:        request.Completion.ReasonCode,
			Contract:          request.Completion.Contract,
			TargetResolutions: request.Completion.TargetResolutions,
			Empty:             emptyRoundOf(request.Completion.Primary, request.ContentScope, previousEmpty(current, missing)),
		}}
	if !missing {
		next.LastFullSlot = current.LastFullSlot
		next.CurrentOrRecentGap = current.CurrentOrRecentGap
		next.LastReask = current.LastReask
	}
	// A piece may have written its last supplement but never judged the
	// waiting Slot. If it expires, ask for that Slot on the next read.
	move := request.Missed
	if request.Completion.Kind == execution.CompletionGapSkipped && request.Completion.Primary == nil &&
		current.UnfinishedSlot != nil && current.Missed == nil && current.LastReask != nil &&
		current.LastReask.Last == request.ExpectedNextSlot-execution.RealtimePeriodSeconds {
		move.Transient = true
	}
	next.Missed = execution.MovedMissedRounds(current.Missed, request.ExpectedNextSlot, request.Completion.Primary, move)
	if request.Missed.Summary != nil {
		next.LastReask = request.Missed.Summary.After(next.LastReask)
	}
	// Which Plans consumed their pieces' sources is kept as an anchor is,
	// less a Plan whose activation no longer names those sources.
	next.SourcesConsumed = execution.MergeSourcesConsumed(current.SourcesConsumed, request.Completion.Sources)
	if request.Completion.Primary != nil && request.Completion.Primary.Completeness == execution.CompletenessFull {
		next.LastFullSlot = request.ExpectedNextSlot
	}
	noteDataAndEmptyRun(&next, current, request.Completion.Kind, request.ExpectedNextSlot)
	if shouldFoldRecentGap(current, request.Completion) {
		next.CurrentOrRecentGap = foldRecentGap(current, request)
	}
	encoded, err := encode(next)
	if err != nil {
		return execution.ProgressCommitResult{}, err
	}
	status, applyErr := store.options.Control.FencedCompareAndSet(ctx, ownership.FencedCASRequest{
		Fence: request.OwnerFence, Namespace: name, ContentScope: request.ContentScope,
		ExpectedMissing: missing, Expected: raw, Value: encoded, TTL: 0,
	})
	store.settleWrite(request.Identity.QueryGroup, request.OwnerFence, status, missing, raw, encoded)
	switch status {
	case ownership.FencedCASApplied:
		if queryFreeAppliedWhole(request.Completion) && store.options.AppliedWhole != nil {
			store.options.AppliedWhole(string(request.Completion.Kind))
		}
		return execution.ProgressCommitResult{Status: execution.ProgressCommitted}, nil
	case ownership.FencedCASConflict:
		return commitConflict(execution.SkipRefusalCASConflict), nil
	case ownership.FencedCASStaleOwner:
		return execution.ProgressCommitResult{Status: execution.ProgressStaleOwner}, nil
	case ownership.FencedCASContentMoved:
		return execution.ProgressCommitResult{Status: execution.ProgressContentMoved}, nil
	default:
		if applyErr != nil {
			return retryable(), nil
		}
		return retryable(), nil
	}
}

func validateEnabledCompletion(completion execution.SlotCompletion) error {
	switch completion.Kind {
	case execution.CompletionFull, execution.CompletionFullEmpty,
		execution.CompletionPartialGap, execution.CompletionUnavailable,
		execution.CompletionTerminal, execution.CompletionGapSkipped,
		execution.CompletionSnapshotUnavailable:
		// ProgressCommitRequest.Validate has already checked the complete result,
		// PRIMARY and reason contract. Persist every completion enabled through
		// G3b so one local deterministic terminal cannot stop the Worker.
		return nil
	default:
		return fmt.Errorf("progress: store does not accept completion kind %q in the current Gate", completion.Kind)
	}
}

// noteDataAndEmptyRun writes onto next the two facts the fleet page restores a
// no-data object from: the last Slot that completed with records, and the
// first Slot of the run of empty completions the cursor is in.
//
// It reads the completion's kind and nothing else. The Completeness the
// LastFullSlot rule reads is Full for an empty round too -- an empty round is
// a complete one -- which is exactly why LastFullSlot cannot answer "when did
// this object last have records".
//
// Only records end the run. A gap, an unavailable or a terminal round between
// two empty ones is not evidence of records either, so the run's start stands
// through it and the fleet page measures the span from first empty Slot to
// last empty Slot across it. The pruned skip that drops the continuity anchors
// keeps both facts for the same reason: whether the object ever had records
// is not an anchor on the timeline.
//
// A run that the record cannot date -- the last round was empty but the field
// is zero, which is what a build without the field wrote back when it
// committed the object during a mixed-version roll -- starts at the earliest
// empty Slot the record can still prove, the summary's Slot, rather than at
// this one. Either way the start is a lower bound on the run and the hour the
// page waits fires late, never early.
func noteDataAndEmptyRun(next *execution.ScheduleProgress, current execution.ScheduleProgress,
	kind execution.CompletionKind, slot execution.EvaluationTime) {
	next.LastDataSlot, next.EmptyRunSinceSlot = current.LastDataSlot, current.EmptyRunSinceSlot
	switch kind {
	case execution.CompletionFull:
		next.LastDataSlot, next.EmptyRunSinceSlot = slot, 0
	case execution.CompletionFullEmpty:
		if next.EmptyRunSinceSlot != 0 {
			return
		}
		next.EmptyRunSinceSlot = slot
		if current.LastCompletionKind == execution.CompletionFullEmpty && current.LastCompletion != nil &&
			current.LastCompletion.Slot > 0 && current.LastCompletion.Slot < slot {
			next.EmptyRunSinceSlot = current.LastCompletion.Slot
		}
	}
}

func shouldFoldRecentGap(
	current execution.ScheduleProgress,
	completion execution.SlotCompletion,
) bool {
	switch completion.Kind {
	case execution.CompletionGapSkipped, execution.CompletionSnapshotUnavailable:
		// A Slot that missed its replay window is a gap unless an earlier
		// attempt at it already evaluated every Plan it was going to. That
		// attempt sent its events and wrote its state; all it failed to do was
		// write down that it had, which is not a detection that did not happen.
		//
		// Every Plan, not one of them. A partially applied Slot really did
		// leave some Plans unevaluated, and the consumers that read a gap as
		// fact -- no-data, expired ranges -- have to keep seeing it: the cost of
		// one gap too many is one extra evaluation, and the cost of one too few
		// is a miss nobody can see.
		//
		// Not folded, the completion moves neither the last full Slot nor the
		// gap; the continuity anchor reads it from the completion summary
		// (ContinuityAnchor).
		return !queryFreeAppliedWhole(completion)
	case execution.CompletionPartialGap, execution.CompletionTerminal:
		return true
	case execution.CompletionUnavailable:
		// A FULL+DATA result can remain guarded by an earlier query-free
		// GAP_SKIPPED episode. Preserve that episode instead of replacing it with
		// a second summary for the same durable guard.
		return completion.Primary == nil || completion.Primary.Completeness != execution.CompletenessFull ||
			completion.Primary.DataState != execution.DataStateData || current.CurrentOrRecentGap == nil ||
			current.CurrentOrRecentGap.Kind != execution.CompletionGapSkipped ||
			current.CurrentOrRecentGap.ReasonCode != completion.ReasonCode
	default:
		return false
	}
}

func foldRecentGap(
	current execution.ScheduleProgress,
	request execution.ProgressCommitRequest,
) *execution.ProgressGapSummary {
	if current.LastCompletionKind == request.Completion.Kind && current.CurrentOrRecentGap != nil &&
		current.CurrentOrRecentGap.Kind == request.Completion.Kind &&
		current.CurrentOrRecentGap.ReasonCode == request.Completion.ReasonCode {
		next := *current.CurrentOrRecentGap
		next.LastSlot = request.ExpectedNextSlot
		next.Count++
		return &next
	}
	return &execution.ProgressGapSummary{
		Kind: request.Completion.Kind, ReasonCode: request.Completion.ReasonCode,
		FirstSlot: request.ExpectedNextSlot, LastSlot: request.ExpectedNextSlot, Count: 1,
		Evidence: request.Completion.Evidence,
	}
}

// observeSupersededProjection reports which projection fields the latest
// fenced attempt changed for the same unfinished Slot. It is observation-only:
// the persisted value is replaced regardless, and the field names tell an
// operator whether the contract, the deadline or keep-until derivation, or the
// due Plan targets differed between the two attempts.
func (store *Store) observeSupersededProjection(
	ctx context.Context,
	queryGroup execution.QueryGroupIdentity,
	persisted execution.UnfinishedSlotProjection,
	request execution.UnfinishedSlotProjection,
	replaced bool,
) {
	var fields []string
	if persisted.Contract != request.Contract {
		fields = append(fields, SupersededContract)
	}
	if persisted.EarliestQueryDeadlineUnixMilli != request.EarliestQueryDeadlineUnixMilli {
		fields = append(fields, SupersededDeadline)
	}
	if persisted.KeepUntilUnixMilli != request.KeepUntilUnixMilli {
		fields = append(fields, SupersededKeepUntil)
	}
	if !persisted.DuePlanTargets.Equal(request.DuePlanTargets) {
		fields = append(fields, SupersededDuePlanTargets)
	}
	// Counted once the write replaced the projection - a refused write, or
	// one whose outcome is unknown, replaced nothing and is tried again - and
	// whether or not anything observes: the line is the only other trace of
	// a supersede, and progress_committed is no stage of observation_total.
	if replaced && store.options.Superseded != nil {
		for _, field := range fields {
			store.options.Superseded(field)
		}
	}
	if store.options.Observer == nil {
		return
	}
	defer func() { _ = recover() }()
	store.options.Observer.Observe(ctx, observability.Observation{
		Component: observability.ComponentProgress, Stage: observability.StageProgressCommitted,
		Result: observability.ResultDegraded, ReasonCode: observability.ReasonCode(contract.ReasonConfigDrift),
		Trace: observability.TraceFields{
			QueryGroupKey: string(queryGroup), EvaluationTime: int64(request.Contract.Slot.EvaluationTime),
			ScheduleSegmentStart: int64(request.Contract.ScheduleSegmentStart), SnapshotRevision: string(request.Contract.SnapshotRevision),
		},
		Err: fmt.Errorf("progress: unfinished Slot projection superseded by the latest fenced attempt; differing fields: %s", strings.Join(fields, ",")),
	})
}

// abandonUnfinishedSlot drops the superseded unfinished Slot and moves the
// cursor to the successor the completed facts prove. A later requested Slot
// means the abandoned Slot was skipped, so it is first recorded in the recent
// gap summary exactly as a GAP_SKIPPED completion would be; an earlier one
// means the new grid still reaches that time, so nothing is recorded. It
// returns the proven successor: a requested Slot that is not it conflicts,
// the cursor left where it was, and nothing is written.
func (store *Store) abandonUnfinishedSlot(
	ctx context.Context,
	current *execution.ScheduleProgress,
	requested execution.EvaluationTime,
) (execution.EvaluationTime, error) {
	abandoned := current.NextSlot
	current.UnfinishedSlot = nil
	if requested > abandoned {
		skipped := execution.ProgressCommitRequest{ExpectedNextSlot: abandoned, Completion: execution.SlotCompletion{
			Kind: execution.CompletionGapSkipped, ReasonCode: execution.ReasonCode(contract.ReasonGapSkipped)}}
		current.CurrentOrRecentGap = foldRecentGap(*current, skipped)
		current.LastCompletionKind = execution.CompletionGapSkipped
		current.Missed = current.Missed.Joined(1)
	}
	next, err := store.resolveCurrentNextSlot(ctx, *current)
	if err != nil {
		return 0, err
	}
	if next == requested {
		current.NextSlot = next
	}
	return next, nil
}

func (store *Store) resolveCurrentNextSlot(
	ctx context.Context,
	current execution.ScheduleProgress,
) (execution.EvaluationTime, error) {
	completed, anchored := current.ContinuityAnchor()
	if !anchored {
		return current.NextSlot, nil
	}
	next, err := store.options.Slots.NextSlotAfter(ctx, current.Identity.QueryGroup, completed)
	if err != nil {
		return 0, fmt.Errorf("progress: resolve persisted continuous Slot: %w", err)
	}
	if next <= completed {
		return 0, fmt.Errorf("progress: persisted continuous Slot must follow last completion")
	}
	return next, nil
}

func (store *Store) namespace(identity execution.ProgressIdentity) (string, error) {
	if identity.QueryGroup == "" {
		return "", fmt.Errorf("progress: complete identity is required")
	}
	return store.options.Prefix + ":progress", nil
}

func encode(progress execution.ScheduleProgress) ([]byte, error) {
	if err := progress.Validate(); err != nil {
		return nil, err
	}
	return encodeValidated(progress)
}

// encodeValidated is encode past the record's validation: the bytes stored
// for it, a range record without the fields an older range decoder rejects.
func encodeValidated(progress execution.ScheduleProgress) ([]byte, error) {
	schema := schemaV2
	if progress.UnfinishedRange != nil {
		schema = schemaRangeV1
		if progress.UnfinishedRange.EligibilityV2 != nil {
			schema = schemaRangeV2
		}
		progress.LastCompletion = rangeLastCompletion(progress.LastCompletion)
		// Nor which Plans consumed their pieces' sources, which the range
		// decoder before it rejects: after the range a Plan whose own records
		// are gone or older than its sources reads them again (016 B9 6.1,
		// known scope).
		progress.SourcesConsumed = nil
		// Nor the missed rounds, which the process that began the range
		// puts back as it commits it (rangeMissed).
		progress.Missed, progress.LastReask = nil, nil
	}
	raw, err := json.Marshal(envelope{Schema: schema, Progress: progress})
	if err == nil && progress.UnfinishedRange != nil && len(raw) > execution.MaxExpiredRangeProjectionBytes {
		return nil, execution.ErrExpiredRangeProofTooLarge
	}
	return raw, err
}

// rangeLastCompletion is the last completion a range record carries: the
// summary without the fields the range decoder of a running release does not
// know. Range records are decoded strictly (DisallowUnknownFields, below), and
// during a rolling update or after a rollback an older replica reads what a
// newer one wrote; a field it does not know makes the whole record corrupt to
// it. IdentityRounds, Unfilled, Filtered and the witness counts are such
// fields, all newer than the previous upstream snapshot's decoder. Dropping IdentityRounds costs only
// the run: the range is a run of expired Slots, which ends any run of
// identity-emptied rounds anyway, so the count would start again after it.
// Dropping Unfilled costs a replica restarted during the range the
// unfilled-count word on the group's row until its next real completion
// writes it again; dropping Filtered and the witness counts costs the same
// for the filtered-empty word and restarts the counts, which a range of
// expired Slots ends anyway. TestARangeRecordCarriesOnlyFieldsThePreviousSnapshotDecodes
// holds every field a range record can carry to that decoder's.
func rangeLastCompletion(summary *execution.LastCompletionSummary) *execution.LastCompletionSummary {
	if summary == nil || summary.Empty == nil || summary.Empty.IdentityRounds == 0 && !summary.Empty.Unfilled &&
		!summary.Empty.Filtered && summary.Empty.WitnessDataRounds == 0 && summary.Empty.WitnessMissingRounds == 0 {
		return summary
	}
	copied, empty := *summary, *summary.Empty
	empty.IdentityRounds, empty.Unfilled = 0, false
	empty.Filtered, empty.WitnessDataRounds, empty.WitnessMissingRounds = false, 0, 0
	copied.Empty = &empty
	if !empty.Quiet && !empty.EmptiedByTarget {
		// Nothing else was said about the round: no summary, as before
		// the count was kept.
		copied.Empty = nil
	}
	return &copied
}

// emptyRoundOf is what a whole, empty primary said about its emptiness, with
// the content the round ran under; nil when it said nothing, so the record
// carries nothing for it. Nil too when the commit declares no content: the
// word is restored only under the content it was said under, and without
// one it never would be.
func emptyRoundOf(primary *execution.PrimaryInputFact, contentScope string, previous *execution.EmptyRoundSummary) *execution.EmptyRoundSummary {
	if contentScope == "" || primary == nil || primary.Completeness != execution.CompletenessFull ||
		primary.DataState != execution.DataStateEmpty || !primary.QuietWhenEmpty && !primary.EmptiedByTarget && !primary.UnfilledWhenEmpty &&
		primary.Identity == nil && !primary.FilteredWhenEmpty && primary.WitnessData == execution.WitnessNone {
		return nil
	}
	summary := &execution.EmptyRoundSummary{Quiet: primary.QuietWhenEmpty, EmptiedByTarget: primary.EmptiedByTarget,
		Unfilled: primary.UnfilledWhenEmpty, Filtered: primary.FilteredWhenEmpty, ContentScope: contentScope}
	if primary.WitnessData != execution.WitnessNone {
		// The run's witness counts go on from the previous round's when it
		// was an empty round under the same content; a round with records
		// wrote no summary and ends the run.
		if previous != nil && previous.ContentScope == contentScope {
			summary.WitnessDataRounds, summary.WitnessMissingRounds = previous.WitnessDataRounds, previous.WitnessMissingRounds
		}
		if primary.WitnessData == execution.WitnessDataFull {
			summary.WitnessDataRounds = saturatingIncrement(summary.WitnessDataRounds)
		} else {
			summary.WitnessMissingRounds = saturatingIncrement(summary.WitnessMissingRounds)
		}
	}
	if primary.Identity != nil {
		// The run continues the previous round's when that round was the
		// same kind of empty under the same content.
		summary.IdentityRounds = 1
		if previous != nil && previous.IdentityRounds > 0 && previous.ContentScope == contentScope {
			summary.IdentityRounds = previous.IdentityRounds + 1
		}
	}
	return summary
}

// saturatingIncrement adds one, staying at the largest count once there.
func saturatingIncrement(count uint32) uint32 {
	if count == math.MaxUint32 {
		return count
	}
	return count + 1
}

// previousEmpty is the stored record's last round's empty summary, nil when
// there is none to continue.
func previousEmpty(current execution.ScheduleProgress, missing bool) *execution.EmptyRoundSummary {
	if missing || current.LastCompletion == nil {
		return nil
	}
	return current.LastCompletion.Empty
}

func decode(raw []byte) (execution.ScheduleProgress, error) {
	if len(raw) > execution.MaxExpiredRangeProjectionBytes {
		// Inspect only the envelope discriminator before allocating a range's
		// nested schedules/targets. Existing single-slot v2 remains unchanged.
		var header struct {
			Schema string `json:"schema"`
		}
		if err := json.Unmarshal(raw, &header); err != nil {
			return execution.ScheduleProgress{}, err
		}
		if header.Schema == schemaRangeV1 || header.Schema == schemaRangeV2 {
			return execution.ScheduleProgress{}, execution.ErrExpiredRangeProofTooLarge
		}
	}
	var value envelope
	if err := json.Unmarshal(raw, &value); err != nil {
		return execution.ScheduleProgress{}, err
	}
	if value.Schema != schemaV2 && value.Schema != schemaRangeV1 && value.Schema != schemaRangeV2 {
		return execution.ScheduleProgress{}, fmt.Errorf("unsupported schema %q", value.Schema)
	}
	if (value.Schema == schemaRangeV1 || value.Schema == schemaRangeV2) != (value.Progress.UnfinishedRange != nil) {
		return execution.ScheduleProgress{}, fmt.Errorf("progress schema does not match pending representation")
	}
	if value.Progress.UnfinishedRange != nil && (value.Schema == schemaRangeV2) != (value.Progress.UnfinishedRange.EligibilityV2 != nil) {
		return execution.ScheduleProgress{}, fmt.Errorf("progress range schema does not match proof version")
	}
	if value.Schema == schemaRangeV1 {
		// V1's accepted fields also remain unchanged: explicit null must not
		// smuggle a V2 discriminator under the legacy schema.
		var fields struct {
			Progress struct{ UnfinishedRange map[string]json.RawMessage }
		}
		if err := json.Unmarshal(raw, &fields); err != nil {
			return execution.ScheduleProgress{}, err
		}
		for name := range fields.Progress.UnfinishedRange {
			if strings.EqualFold(name, "EligibilityV2") {
				return execution.ScheduleProgress{}, fmt.Errorf("V2 eligibility in V1 range")
			}
		}
	}
	if value.Schema == schemaRangeV1 || value.Schema == schemaRangeV2 {
		if len(raw) > execution.MaxExpiredRangeProjectionBytes {
			return execution.ScheduleProgress{}, execution.ErrExpiredRangeProofTooLarge
		}
		if _, err := contract.CanonicalJSONV2(json.RawMessage(raw)); err != nil {
			return execution.ScheduleProgress{}, err
		}
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&value); err != nil {
			return execution.ScheduleProgress{}, err
		}
	}
	if err := value.Progress.Validate(); err != nil {
		return execution.ScheduleProgress{}, err
	}
	return value.Progress, nil
}

func retryable() execution.ProgressCommitResult {
	return execution.ProgressCommitResult{Status: execution.ProgressRetryableIO, ReasonCode: execution.ReasonCode(contract.ReasonRedisUnavailable)}
}

var _ execution.ProgressStore = (*Store)(nil)

// SkipPrunedRange moves a cursor that points into a pruned part of the
// timeline to the earliest Slot the timeline still holds, under the owner's
// fence and against the cursor the caller read. The skipped span becomes a
// GAP_SKIPPED gap with reason SCHEDULE_PRUNED and the last full Slot is
// cleared, because both would otherwise anchor continuity to Slots that no
// longer exist; the cursor the skip sets stands on its own until the first
// completion after it. A Slot in flight goes with the span: a persisted
// projection always stands at the cursor (the decoder refuses any other
// record as corrupt), so it lies inside the span, its Segment is gone, and
// nothing can finish or rebuild it. A range in flight, an absent record and
// a cursor that moved since the caller read it each refuse the skip, and
// the refusal says which.
func (store *Store) SkipPrunedRange(ctx context.Context, request execution.ProgressSkipPrunedRequest) (execution.ProgressSkipResult, error) {
	if err := request.Validate(); err != nil {
		return execution.ProgressSkipResult{}, err
	}
	name, err := store.namespace(request.Identity)
	if err != nil {
		return execution.ProgressSkipResult{}, err
	}
	return fencedWrite(ctx, store, ProgressReadSkip, request.Identity.QueryGroup, name, request.OwnerFence,
		execution.ProgressSkipResult{Status: execution.ProgressRetryableIO},
		func(result execution.ProgressSkipResult) bool { return result.Status == execution.ProgressConflict },
		func(raw []byte, missing bool) (execution.ProgressSkipResult, error) {
			return store.skipPrunedRangeOn(ctx, request, name, raw, missing)
		})
}

// skipPrunedRangeOn is SkipPrunedRange on the record raw (missing when there
// is none).
func (store *Store) skipPrunedRangeOn(ctx context.Context, request execution.ProgressSkipPrunedRequest, name string, raw []byte,
	missing bool) (execution.ProgressSkipResult, error) {
	if missing {
		return execution.ProgressSkipResult{Status: execution.ProgressConflict, Refusal: execution.SkipRefusalProgressMissing}, nil
	}
	current, decodeErr := decode(raw)
	if decodeErr != nil {
		return execution.ProgressSkipResult{}, &DeterministicInvalidError{Err: decodeErr}
	}
	if current.Identity != request.Identity {
		return execution.ProgressSkipResult{}, &DeterministicInvalidError{Err: fmt.Errorf("persisted identity does not match skip identity")}
	}
	if current.UnfinishedRange != nil {
		return execution.ProgressSkipResult{Status: execution.ProgressConflict, Refusal: execution.SkipRefusalRangeInFlight}, nil
	}
	if current.NextSlot != request.ExpectedNextSlot {
		return execution.ProgressSkipResult{Status: execution.ProgressConflict, Refusal: execution.SkipRefusalCursorMoved}, nil
	}
	var inFlight execution.EvaluationTime
	if current.UnfinishedSlot != nil {
		inFlight = current.UnfinishedSlot.Contract.Slot.EvaluationTime
	}
	next := execution.ScheduleProgress{
		Identity: request.Identity, NextSlot: request.ResumeAt, LastCompletionKind: execution.CompletionGapSkipped,
		// Under the reason the caller decided. This wrote SCHEDULE_PRUNED for
		// every skip, so a skip the Worker made for another reason was
		// persisted as retention loss.
		CurrentOrRecentGap: request.SkipGap(),
	}
	// The pruned skip drops the continuity anchors on purpose: the Slots
	// before the cursor are gone from the timeline. The two facts about
	// records are not anchors and survive it, as they survive any skip.
	noteDataAndEmptyRun(&next, current, execution.CompletionGapSkipped, request.ExpectedNextSlot)
	// Nor is which Plans consumed their pieces' sources: a pruned Slot is not
	// a source read again.
	next.SourcesConsumed = current.SourcesConsumed
	// The missed rounds went with the span; how the last ones ended did not.
	next.LastReask = current.LastReask
	encoded, err := encode(next)
	if err != nil {
		return execution.ProgressSkipResult{}, err
	}
	status, applyErr := store.options.Control.FencedCompareAndSet(ctx, ownership.FencedCASRequest{
		Fence: request.OwnerFence, Namespace: name,
		ExpectedMissing: false, Expected: raw, Value: encoded, TTL: 0,
	})
	store.settleWrite(request.Identity.QueryGroup, request.OwnerFence, status, false, raw, encoded)
	switch status {
	case ownership.FencedCASApplied:
		return execution.ProgressSkipResult{Status: execution.ProgressCommitted, InFlightSlot: inFlight, Missed: current.Missed}, nil
	case ownership.FencedCASConflict:
		return execution.ProgressSkipResult{Status: execution.ProgressConflict, Refusal: execution.SkipRefusalCASConflict, InFlightSlot: inFlight}, nil
	case ownership.FencedCASStaleOwner:
		return execution.ProgressSkipResult{Status: execution.ProgressStaleOwner, InFlightSlot: inFlight}, nil
	default:
		_ = applyErr
		return execution.ProgressSkipResult{Status: execution.ProgressRetryableIO}, nil
	}
}

// observeAbandonedSlot reports the unfinished Slot a later Segment moved the
// cursor past, once the write recording the skip applied. Nothing queried it
// and no Plan marker is written for it: the skip is the recent gap on the
// Progress record.
func (store *Store) observeAbandonedSlot(ctx context.Context, request execution.ProgressBeginRequest, abandoned execution.UnfinishedSlotProjection) {
	evaluation := int64(abandoned.Contract.Slot.EvaluationTime)
	observability.ObserveSlotSkipped(ctx, store.options.Observer, observability.TraceFields{
		QueryGroupKey: string(request.Identity.QueryGroup), EvaluationTime: evaluation,
		SnapshotRevision: string(abandoned.Contract.SnapshotRevision), ScheduleSegmentStart: int64(abandoned.Contract.ScheduleSegmentStart),
		OwnerID: request.OwnerFence.OwnerID, OwnerEpoch: request.OwnerFence.OwnerEpoch,
	}, observability.OperationWrite, observability.SlotSkippedFacts{
		Path: observability.SlotSkippedProgressStore, FirstSlot: evaluation, LastSlot: evaluation, SlotCount: 1,
		Reason: contract.ReasonGapSkipped, GapGuard: observability.SkipGapProgressOnly,
		PlanScope: abandoned.DuePlanTargets.PlanScope(),
	})
}
