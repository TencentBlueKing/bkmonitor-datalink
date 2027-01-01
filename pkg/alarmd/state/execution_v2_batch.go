// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2025 Tencent. All rights reserved.
// Licensed under the MIT License.

package state

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"sync"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/ownership"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/segment"
)

// Batch bounds for Runtime State storage round trips. They are constants on
// purpose: they protect storage and worker memory and never change what is
// stored, so they are not tenant or deployment knobs.
const (
	// runtimeLoadBatchItems bounds the keys carried by one MGET.
	runtimeLoadBatchItems = execution.StatePreflightBatchItems
	// runtimeLoadBatchBytes bounds what one MGET is expected to return.
	//
	// The apply side has had a byte bound since it was written, and the reason
	// given there applies unchanged here: with MaxValueBytes up to 512 KiB, an
	// item bound alone lets one call carry 128 MiB. The read side was given
	// only the item bound, and a Query Group whose records had grown to 345 KiB
	// each duly asked for 86 MB in a single MGET - which does not fit a 3 s
	// read timeout, failed identically on every attempt, and took the whole
	// Slot with it.
	//
	// Sized like the apply side's, since the two move the same records through
	// the same connection.
	runtimeLoadBatchBytes = 8 << 20
	// runtimeApplyBatchItems bounds the compare-and-set calls in one pipeline
	// round trip.
	runtimeApplyBatchItems = 256
	// runtimeApplyBatchBytes bounds the encoded new values staged for one
	// pipeline round trip. With MaxValueBytes up to 512 KiB an item bound alone
	// could stage 128 MiB; whichever bound is reached first cuts the batch.
	runtimeApplyBatchBytes = 8 << 20
	// runtimeApplyBatchesInFlight is how many of a request's batches are
	// exchanged at once (decision-020 0.6.x throughput design 3.1-3): the
	// next one is encoded and sent while the one before is on the server.
	// The server runs one script at a time; two keep it from waiting on this
	// side between them.
	runtimeApplyBatchesInFlight = 2
	// runtimeWitnessMaxGroups and runtimeWitnessMaxItems bound the preflight
	// witnesses retained between LoadRuntime and ApplyRuntime. Evicting a
	// witness only sends its item through the sequential re-read path.
	runtimeWitnessMaxGroups = 4096
	runtimeWitnessMaxItems  = 1 << 18
)

// FenceKeyResolver locates the ownership facts fenced Runtime State writes
// verify. The ownership Redis store implements it read-only.
type FenceKeyResolver interface {
	FenceKeys(execution.QueryGroupIdentity) ownership.FenceKeys
}

// runtimeWitness is what LoadRuntime proves about one key so ApplyRuntime can
// compare without reading the value again: the digest of the bytes it saw plus
// the persisted version facts the old re-read path classified against.
type runtimeWitness struct {
	// The record the evaluator read, or missing when the key held none. The
	// version rule classifies the mutation against these, because they are
	// what the mutation's expected revision and version were taken from.
	missing        bool
	digest         string
	blobRevision   uint64
	applyVersion   execution.ApplyVersion
	mutationDigest execution.MutationDigest
	// The framed key's own facts. Every write goes to the framed key, so the
	// compare-and-set expects these - missing means create, otherwise the
	// exact bytes seen - and the record written continues framedRevision.
	framedMissing  bool
	framedDigest   string
	framedRevision uint64
	// cached says these bytes came from the State cache rather than from a
	// read: a conflict on such a key may be an external change (§4.4).
	cached bool
}

type runtimeSlotWitnesses struct {
	sequence uint64
	items    map[execution.StateKeyIdentity]runtimeWitness
	bytes    int64
}

// runtimeWitnessEntryBytes is one remembered witness's fixed heap: its key
// (five string headers, 80 B) and value (120 B) as they sit in the group's
// map, scaled by about 1.6 for the slots a bucketed map keeps empty between
// its load factor and its last growth. An estimate from the layout, not a
// probe; nothing charges it to a budget, so it only has to read the right
// order of magnitude against the heap.
const runtimeWitnessEntryBytes = 320

// runtimeWitnessBytes is what one witness is counted at: the fixed entry plus
// the strings it alone keeps alive - the series digest of its key and the
// digests it decoded from the record, each rounded to its allocation. The
// Plan identity and State generation of the key are left out: every series
// of a Plan carries the same ones, so they cost per Plan, not per witness.
// digest is counted only when it is not framedDigest, which is what LoadRuntime
// assigns it from.
func runtimeWitnessBytes(identity execution.StateKeyIdentity, witness runtimeWitness) int64 {
	bytes := runtimeWitnessEntryBytes + sizeClass(len(identity.SeriesIdentityDigest)) +
		sizeClass(len(witness.framedDigest)) + sizeClass(len(witness.mutationDigest)) +
		sizeClass(len(witness.applyVersion.SlotDigest))
	if witness.digest != witness.framedDigest {
		bytes += sizeClass(len(witness.digest))
	}
	return bytes
}

// RuntimeWitnessStats is the witness cache as its gauges read it, and the
// witnesses it let go of unconsumed since the process started, by when.
type RuntimeWitnessStats struct {
	Items int
	Bytes int64
	// Landed is the witnesses a window let go of as it landed - its keys no
	// write of it took (ReleaseRuntimeWitnesses) - and Ended those an attempt
	// left when it ended (ReleaseSlotWitnesses).
	Landed, Ended RuntimeWitnessRelease
}

// RuntimeWitnessRelease is witnesses let go of without an apply taking
// them: how many, and their bytes as the cache counted them.
type RuntimeWitnessRelease struct {
	Items uint64
	Bytes uint64
}

// runtimeWitnessCache keeps preflight witnesses by the Slot they were read
// for. A query group's Slots run one after another, but a round read in
// slices judges the rounds missed before it slice by slice, while the writes
// of the slices before are still being applied (worker judgeMissedRounds):
// two Slots of one query group are read and written at once, and neither's
// witnesses may be dropped for the other's - a write that finds none is
// judged a conflict. A Slot's go as its attempt ends (release), and with them
// any an earlier Slot left. A witness is consumed by the apply that uses it.
type runtimeWitnessCache struct {
	mu       sync.Mutex
	slots    map[execution.SlotIdentity]*runtimeSlotWitnesses
	total    int
	bytes    int64
	sequence uint64
	// landed and ended count the witnesses let go of unconsumed
	// (RuntimeWitnessStats).
	landed, ended RuntimeWitnessRelease
}

func newRuntimeWitnessCache() *runtimeWitnessCache {
	return &runtimeWitnessCache{slots: make(map[execution.SlotIdentity]*runtimeSlotWitnesses)}
}

func (cache *runtimeWitnessCache) remember(slot execution.SlotIdentity, identity execution.StateKeyIdentity, witness runtimeWitness) {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	group := cache.slots[slot]
	if group == nil {
		group = &runtimeSlotWitnesses{items: make(map[execution.StateKeyIdentity]runtimeWitness)}
		cache.slots[slot] = group
	}
	if previous, exists := group.items[identity]; exists {
		cache.adjustLocked(group, -runtimeWitnessBytes(identity, previous))
	} else {
		cache.total++
	}
	group.items[identity] = witness
	cache.adjustLocked(group, runtimeWitnessBytes(identity, witness))
	cache.sequence++
	group.sequence = cache.sequence
	cache.evictLocked(slot)
}

// markCached marks a remembered witness as served from the State cache.
func (cache *runtimeWitnessCache) markCached(slot execution.SlotIdentity, identity execution.StateKeyIdentity) {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if group := cache.slots[slot]; group != nil {
		if witness, found := group.items[identity]; found {
			witness.cached = true
			group.items[identity] = witness
		}
	}
}

func (cache *runtimeWitnessCache) take(slot execution.SlotIdentity, identity execution.StateKeyIdentity) (runtimeWitness, bool) {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	return cache.takeLocked(slot, identity)
}

// releaseLanded lets go of the witnesses of keys, slot's, a window read and
// has landed: the ones its writes took are gone already, and no write of
// the attempt takes the others - a window writes only its own keys, and a
// key is read in one window of an attempt (worker landWindow). Each it
// finds is counted as landed.
func (cache *runtimeWitnessCache) releaseLanded(slot execution.SlotIdentity, keys []execution.StateKeyIdentity) {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	for _, identity := range keys {
		if witness, found := cache.takeLocked(slot, identity); found {
			cache.landed.Items++
			cache.landed.Bytes += uint64(runtimeWitnessBytes(identity, witness))
		}
	}
}

func (cache *runtimeWitnessCache) takeLocked(slot execution.SlotIdentity, identity execution.StateKeyIdentity) (runtimeWitness, bool) {
	group := cache.slots[slot]
	if group == nil {
		return runtimeWitness{}, false
	}
	witness, found := group.items[identity]
	if !found {
		return runtimeWitness{}, false
	}
	delete(group.items, identity)
	cache.total--
	cache.adjustLocked(group, -runtimeWitnessBytes(identity, witness))
	if len(group.items) == 0 {
		delete(cache.slots, slot)
	}
	return witness, true
}

// forget drops a Query Group's witnesses when this worker lets it go. Nothing
// else would: a Slot's go as its attempt ends and otherwise only under the
// bounds, so a Query Group handed elsewhere in the middle of one kept its
// witnesses here until the bounds pushed them out - up to 2^18 of them, which
// no budget charges.
//
// upTo is the last Slot the releasing session ran. A later Slot's are left
// alone: they are a newer session's of the same Query Group in this process,
// opened before the old one's release got here, and dropping it would send that
// Slot's pending writes down the zero-witness path as conflicts.
func (cache *runtimeWitnessCache) forget(queryGroup execution.QueryGroupIdentity, upTo execution.EvaluationTime) {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	cache.dropUpToLocked(execution.SlotIdentity{QueryGroup: queryGroup, EvaluationTime: upTo})
}

// release drops the witnesses slot's preflights left once its attempt is
// done applying: a member its round left unwritten took none of its own, and
// would keep it for good. A Slot written in windows has let go of each landed
// window's already (releaseLanded): what is left is the last window's, or a
// window's the attempt ended before it landed. An earlier Slot's of the Query
// Group go too - a round runs once the ones before it have, and the missed
// ones it judged are done - and a later one's, the round a missed one is
// judged for among them, are left alone. Each dropped is counted as ended.
func (cache *runtimeWitnessCache) release(slot execution.SlotIdentity) {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	dropped := cache.dropUpToLocked(slot)
	cache.ended.Items += dropped.Items
	cache.ended.Bytes += dropped.Bytes
}

func (cache *runtimeWitnessCache) stats() RuntimeWitnessStats {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	return RuntimeWitnessStats{Items: cache.total, Bytes: cache.bytes, Landed: cache.landed, Ended: cache.ended}
}

// dropUpToLocked drops the witnesses of last and of every Slot of its Query
// Group before it.
func (cache *runtimeWitnessCache) dropUpToLocked(last execution.SlotIdentity) RuntimeWitnessRelease {
	dropped := RuntimeWitnessRelease{}
	for slot, group := range cache.slots {
		if slot.QueryGroup == last.QueryGroup && slot.EvaluationTime <= last.EvaluationTime {
			dropped.Items += uint64(len(group.items))
			dropped.Bytes += uint64(max(group.bytes, 0))
			cache.dropLocked(slot)
		}
	}
	return dropped
}

func (cache *runtimeWitnessCache) dropLocked(slot execution.SlotIdentity) {
	group := cache.slots[slot]
	cache.total -= len(group.items)
	cache.bytes -= group.bytes
	delete(cache.slots, slot)
}

func (cache *runtimeWitnessCache) adjustLocked(group *runtimeSlotWitnesses, bytes int64) {
	group.bytes += bytes
	cache.bytes += bytes
}

// evictLocked drops the least recently touched Slots' witnesses until both
// bounds hold, but for the Query Group's being filled: one large Slot keeps
// its witnesses, and so does the round whose missed ones are being judged.
func (cache *runtimeWitnessCache) evictLocked(current execution.SlotIdentity) {
	for len(cache.slots) > runtimeWitnessMaxGroups || cache.total > runtimeWitnessMaxItems {
		var victim execution.SlotIdentity
		oldest := uint64(0)
		found := false
		for slot, group := range cache.slots {
			if slot.QueryGroup == current.QueryGroup {
				continue
			}
			if !found || group.sequence < oldest {
				victim, oldest, found = slot, group.sequence, true
			}
		}
		if !found {
			return
		}
		cache.dropLocked(victim)
	}
}

// classifyWitnessedMutation reproduces the version classification the
// sequential path performs on a fresh read, using the facts recorded at
// preflight. It reports whether the write may proceed.
func classifyWitnessedMutation(witness runtimeWitness, mutation execution.StateMutation) (execution.StateApplyItemResult, bool) {
	item := execution.StateApplyItemResult{Identity: mutation.Identity}
	if witness.missing {
		if mutation.ExpectedBlobRevision != 0 {
			item.MarkVersionConflict(execution.StateVersionConflictMissing, execution.RuntimeStateView{})
			return item, false
		}
		return item, true
	}
	view := execution.RuntimeStateView{BlobRevision: witness.blobRevision,
		PersistedApplyVersion: witness.applyVersion, PersistedMutationDigest: witness.mutationDigest}
	view.VersionComparison = execution.CompareApplyVersion(view.PersistedApplyVersion, mutation.ApplyVersion)
	classified := execution.ClassifyStateMutationDetail(view, mutation)
	switch classified.Disposition {
	case execution.StateAlreadyApplied:
		item.Status, item.AlreadyApplied, item.StoredBlobRevision = execution.StateApplyAlreadyApplied, classified.AlreadyApplied, view.BlobRevision
		return item, false
	case execution.StateStaleVersion:
		item.Status = execution.StateApplyStale
		return item, false
	case execution.StateVersionConflict:
		item.MarkVersionConflict(classified.VersionConflict, view)
		return item, false
	}
	return item, true
}

// classifyFencedOutcome maps one pipeline reply onto the per-item statuses the
// sequential path produces. A conflict carries the current bytes and is
// classified exactly as a fresh read would be; a write that the version rule
// would still allow but whose bytes moved under us is a CAS conflict.
//
// The conflict is on the framed key, and the revision the write expected there
// is expectedFramed - the framed key's own count, not the mutation's expected
// revision, which belongs to whichever representation the evaluator read. The
// version rule is applied in the framed key's revision space so that a plain
// race on that key is named as one, rather than as a reset or a move between
// two counts that were never comparable.
func (store *ExecutionStore) classifyFencedOutcome(
	ctx context.Context, contractRef execution.FrozenExecutionContractRef, mutation execution.StateMutation, outcome FencedWriteOutcome, expectedFramed uint64,
) execution.StateApplyItemResult {
	item := execution.StateApplyItemResult{Identity: mutation.Identity}
	if outcome.Err != nil {
		item.Status, item.ReasonCode = execution.StateApplyRetryable, execution.ReasonCode(contract.ReasonStateWriteRetryable)
		return item
	}
	switch outcome.Status {
	case FencedWriteApplied:
		item.Status = execution.StateApplied
	case FencedWriteConflictMissing:
		if expectedFramed != 0 {
			item.MarkVersionConflict(execution.StateVersionConflictMissing, execution.RuntimeStateView{})
		} else {
			item.Status, item.ReasonCode = execution.StateApplyCASConflict, execution.ReasonCode(contract.ReasonStateWriteRetryable)
		}
	case FencedWriteConflict:
		raw := outcome.Current
		if len(raw) > store.options.MaxValueBytes {
			item.Status, item.ReasonCode = execution.StateApplyDeterministicInvalid, execution.ReasonCode(contract.ReasonStateBudgetExceeded)
			return item
		}
		view := store.decodeRuntime(ctx, raw, mutation.Identity, contractRef, mutation.ApplyVersion)
		if view.Status == execution.StateDeterministicInvalid {
			item.Status, item.ReasonCode = execution.StateApplyDeterministicInvalid, view.ReasonCode
			return item
		}
		view.VersionComparison = execution.CompareApplyVersion(view.PersistedApplyVersion, mutation.ApplyVersion)
		framedExpectation := mutation
		framedExpectation.ExpectedBlobRevision = expectedFramed
		classified := execution.ClassifyStateMutationDetail(view, framedExpectation)
		switch classified.Disposition {
		case execution.StateAlreadyApplied:
			item.Status, item.AlreadyApplied, item.StoredBlobRevision = execution.StateApplyAlreadyApplied, classified.AlreadyApplied, view.BlobRevision
		case execution.StateStaleVersion:
			item.Status = execution.StateApplyStale
		case execution.StateVersionConflict:
			item.MarkVersionConflict(classified.VersionConflict, view)
		default:
			item.Status, item.ReasonCode = execution.StateApplyCASConflict, execution.ReasonCode(contract.ReasonStateWriteRetryable)
		}
	default:
		item.Status, item.ReasonCode = execution.StateApplyRetryable, execution.ReasonCode(contract.ReasonStateWriteRetryable)
	}
	return item
}

// runtimeApplyPipeline stages digest-proven writes for one storage target and
// sends them in bounded round trips. Results are written back by item index so
// the caller's order is preserved.
type runtimeApplyPipeline struct {
	store   *ExecutionStore
	guard   *FenceGuard
	request execution.StateApplyRequest
	result  *execution.StateApplyResult
	backend FencedBatchBackend
	target  string
	indexes []int
	writes  []FencedWrite
	// expected is the framed key's revision each write was built against,
	// zero when the key was missing: what a conflict reply is read against.
	expected []uint64
	// cached says each write's witness came from the State cache: only
	// those may be written back over an external change (§4.4).
	cached []bool
	bytes  int
	// inFlight is the batches being exchanged, at most
	// runtimeApplyBatchesInFlight (slots); failed is the first error one of
	// them returned, after which no batch is sent.
	inFlight sync.WaitGroup
	slots    chan struct{}
	mu       sync.Mutex
	failed   error
}

// runtimeApplyBatch is one staged batch, taken out of the pipeline to be
// exchanged while the next one is staged.
type runtimeApplyBatch struct {
	// backend is the target the batch was staged for: the pipeline's own
	// moves on to the next batch's while this one is out.
	backend  FencedBatchBackend
	indexes  []int
	writes   []FencedWrite
	expected []uint64
	cached   []bool
}

func (pipeline *runtimeApplyPipeline) add(
	ctx context.Context, backend FencedBatchBackend, target string, index int, write FencedWrite, expected uint64, cached bool,
) error {
	if len(pipeline.writes) > 0 && (pipeline.target != target || len(pipeline.writes) >= runtimeApplyBatchItems ||
		pipeline.bytes+len(write.Value) > runtimeApplyBatchBytes) {
		if err := pipeline.send(ctx); err != nil {
			// Every batch sent is back before the request returns.
			pipeline.inFlight.Wait()
			return err
		}
	}
	pipeline.backend, pipeline.target = backend, target
	pipeline.indexes = append(pipeline.indexes, index)
	pipeline.writes = append(pipeline.writes, write)
	pipeline.expected = append(pipeline.expected, expected)
	pipeline.cached = append(pipeline.cached, cached)
	pipeline.bytes += len(write.Value)
	return nil
}

// flush sends the staged batch and waits for every batch sent: what the
// request wrote is known once it returns, and its first error with it.
func (pipeline *runtimeApplyPipeline) flush(ctx context.Context) error {
	err := pipeline.send(ctx)
	pipeline.inFlight.Wait()
	if err != nil {
		return err
	}
	pipeline.mu.Lock()
	defer pipeline.mu.Unlock()
	return pipeline.failed
}

// send exchanges the staged batch on a goroutine of its own, once one of the
// runtimeApplyBatchesInFlight is free, and stages the next into empty
// slices. A batch sent after one failed is not sent: the first error - a
// stale owner, a moved content scope - is the request's.
func (pipeline *runtimeApplyPipeline) send(ctx context.Context) error {
	if len(pipeline.writes) == 0 {
		return nil
	}
	if pipeline.slots == nil {
		pipeline.slots = make(chan struct{}, runtimeApplyBatchesInFlight)
	}
	pipeline.slots <- struct{}{}
	pipeline.mu.Lock()
	failed := pipeline.failed
	pipeline.mu.Unlock()
	if failed != nil {
		<-pipeline.slots
		return failed
	}
	batch := runtimeApplyBatch{backend: pipeline.backend, indexes: pipeline.indexes, writes: pipeline.writes,
		expected: pipeline.expected, cached: pipeline.cached}
	pipeline.indexes, pipeline.writes, pipeline.expected, pipeline.cached, pipeline.bytes = nil, nil, nil, nil, 0
	pipeline.inFlight.Add(1)
	go func() {
		defer pipeline.inFlight.Done()
		defer func() { <-pipeline.slots }()
		if err := pipeline.exchange(ctx, batch); err != nil {
			pipeline.mu.Lock()
			if pipeline.failed == nil {
				pipeline.failed = err
			}
			pipeline.mu.Unlock()
		}
	}()
	return nil
}

// exchange exchanges one batch. When the exchange itself fails every item of
// it is in doubt and becomes retryable, exactly like one failed EVAL on the
// sequential path. A stale owner fails the whole request after the other
// replies of the same batch have been recorded. Each batch writes the result
// items of its own indexes, no other batch's.
func (pipeline *runtimeApplyPipeline) exchange(ctx context.Context, batch runtimeApplyBatch) error {
	outcomes, err := batch.backend.CompareAndSetManyByDigest(ctx, pipeline.guard, batch.writes)
	if err != nil || len(outcomes) != len(batch.writes) {
		for _, index := range batch.indexes {
			pipeline.result.Items[index] = execution.StateApplyItemResult{Identity: pipeline.request.Items[index].Identity,
				Status: execution.StateApplyRetryable, ReasonCode: execution.ReasonCode(contract.ReasonStateWriteRetryable)}
		}
		return nil
	}
	stale, moved := false, false
	var restores []int
	for position, index := range batch.indexes {
		outcome := outcomes[position]
		if outcome.Err == nil && outcome.Status == FencedWriteStaleOwner {
			stale = true
			continue
		}
		if outcome.Err == nil && outcome.Status == FencedWriteContentMoved {
			moved = true
			continue
		}
		pipeline.result.Items[index] = pipeline.store.classifyFencedOutcome(ctx, pipeline.request.Contract, pipeline.request.Items[index], outcome, batch.expected[position])
		if batch.cached[position] && pipeline.store.restorable(ctx, pipeline.request, pipeline.request.Items[index].Identity, batch.writes[position], outcome) {
			batch.writes[position].ExpectedMissing = outcome.Status == FencedWriteConflictMissing
			batch.writes[position].ExpectedDigest = ""
			if !batch.writes[position].ExpectedMissing {
				batch.writes[position].ExpectedDigest = ExpectedValueDigest(outcome.Current)
			}
			restores = append(restores, position)
		}
	}
	if len(restores) > 0 && !stale && !moved {
		pipeline.restore(ctx, batch, restores, outcomes)
	}
	if stale {
		return fmt.Errorf("state: runtime state apply for %s: %w", pipeline.request.Contract.Slot.QueryGroup, ownership.ErrStaleFence)
	}
	if moved {
		// Not a stale fence: the lease is live and the Query Group is still
		// this worker's. What is behind is the view it wrote from, so the
		// error names that and the caller re-reads rather than releases.
		return fmt.Errorf("state: runtime state apply for %s: %w", pipeline.request.Contract.Slot.QueryGroup, ownership.ErrContentScopeMoved)
	}
	return nil
}

// ApplyRuntimeFenced applies like ApplyRuntime but verifies the owner fence
// inside every write. Without a FenceKeyResolver the store cannot locate the
// lease and applies unfenced, relying on the admission-time check as before.
func (store *ExecutionStore) ApplyRuntimeFenced(
	ctx context.Context, request execution.StateApplyRequest, fence execution.StateApplyFence,
) (execution.StateApplyResult, error) {
	if err := fence.Validate(request.Contract); err != nil {
		return execution.StateApplyResult{}, fmt.Errorf("state: invalid runtime apply fence: %w", err)
	}
	if store.options.FenceKeys == nil {
		return store.applyRuntime(ctx, request, nil)
	}
	guard := &FenceGuard{Keys: store.options.FenceKeys.FenceKeys(fence.Fence.QueryGroup), OwnerID: fence.Fence.OwnerID,
		OwnerEpoch: fence.Fence.OwnerEpoch, LeaseToken: fence.Fence.LeaseToken, ContentScope: fence.ContentScope}
	if err := guard.validate(); err != nil {
		return execution.StateApplyResult{}, err
	}
	return store.applyRuntime(ctx, request, guard)
}

func (store *ExecutionStore) applyRuntime(
	ctx context.Context, request execution.StateApplyRequest, guard *FenceGuard,
) (execution.StateApplyResult, error) {
	if err := request.Contract.Validate(); err != nil || len(request.Items) == 0 || len(request.Items) > store.options.MaxItemsPerCall {
		return execution.StateApplyResult{}, fmt.Errorf("state: invalid runtime apply request")
	}
	// One TTL for the request: every key it writes belongs to the same Plan and
	// so has the same retention need. Admission derives it the same way, so a
	// request that was admitted cannot be refused here.
	ttl, err := store.runtimeTTL(request.Retention, request.HorizonSeconds)
	if err != nil {
		if !errors.Is(err, ErrStateBudget) {
			return execution.StateApplyResult{}, fmt.Errorf("state: invalid runtime apply request: %w", err)
		}
		refused := execution.StateApplyResult{Items: rejectRuntimeBudget(request.Items)}
		return refused, refused.Validate()
	}
	result := execution.StateApplyResult{Items: make([]execution.StateApplyItemResult, len(request.Items))}
	keys := make([]string, len(request.Items))
	keyErrors := make([]error, len(request.Items))
	seen := make(map[string]struct{}, len(request.Items))
	duplicate := false
	for index, mutation := range request.Items {
		// Every write goes to the framed key.
		keys[index], keyErrors[index] = RuntimeStateKeyV3(store.options.Prefix, mutation.Identity)
		if keyErrors[index] != nil {
			continue
		}
		if _, repeated := seen[keys[index]]; repeated {
			// A later item must observe the earlier write of the same key.
			// Only the sequential path re-reads between the two, so a request
			// with repeated keys never enters the pipeline.
			duplicate = true
		}
		seen[keys[index]] = struct{}{}
	}
	pipeline := &runtimeApplyPipeline{store: store, guard: guard, request: request, result: &result}
	written := make(map[string]struct{}, len(request.Items))
	// staged is each pipelined write, for the State cache to keep once its
	// outcome is known; a key written any other way is dropped from it.
	staged := make(map[int]stagedWrite, len(request.Items))
	unknown := func() {
		// A request any part of which ended in doubt: a write of it may have
		// landed, so none of its keys is served from the cache (rule 2).
		for index, key := range keys {
			store.cache.dropState(key, request.Contract.Slot.QueryGroup, request.Items[index].Identity, StateCacheDepartUnknown)
		}
	}
	for index, mutation := range request.Items {
		item := execution.StateApplyItemResult{Identity: mutation.Identity}
		// Two refusals, not one. Both reach the line as STATE_CORRUPT, and
		// which one happened is the difference between reading what the
		// producer computed and reading the identity it computed it for.
		//
		// A mutation the admission framed is written from that frame, encoded
		// from its content checked whole there, before the events: here it
		// is proved the same mutation (ValidateSealed), and a write that
		// encodes it again checks its content whole first (encodeChecked).
		// One without a frame is checked whole here.
		framed := admittedFrame(request, index, mutation) != nil
		check := mutation.ValidateDigest
		if framed {
			check = mutation.ValidateSealed
		}
		if err := check(); err != nil {
			item.Status, item.ReasonCode = execution.StateApplyDeterministicInvalid, execution.ReasonCode(contract.ReasonStateCorrupt)
			item.RefusalRule = PackedRuleMutationDigestMismatch
			result.Items[index] = item
			continue
		}
		if keyErrors[index] != nil {
			item.Status, item.ReasonCode = execution.StateApplyDeterministicInvalid, execution.ReasonCode(contract.ReasonStateCorrupt)
			item.RefusalRule = PackedRuleIdentityKeyUnderivable
			result.Items[index] = item
			continue
		}
		target, err := store.options.Router.Route(mutation.Identity.Plan.TenantID, mutation.Identity.Plan.StrategyID)
		if err != nil {
			item.Status, item.ReasonCode = execution.StateApplyRetryable, execution.ReasonCode(contract.ReasonRedisUnavailable)
			result.Items[index] = item
			continue
		}
		witness, witnessed := store.witnesses.take(request.Contract.Slot, mutation.Identity)
		batchBackend, batched := target.Backend.(FencedBatchBackend)
		if !witnessed || !batched || duplicate {
			if err := pipeline.flush(ctx); err != nil {
				unknown()
				return execution.StateApplyResult{}, err
			}
			casBackend, ok := target.Backend.(CompareAndSetBackend)
			if !ok {
				// The routed backend cannot do what this write needs, which is
				// wiring rather than weather: retrying reaches the same backend.
				item.Status = execution.StateApplyDeterministicInvalid
				item.ReasonCode = execution.ReasonCode(contract.ReasonBackendCapabilityMissing)
				result.Items[index] = item
				continue
			}
			result.Items[index] = store.applyRuntimeSequential(ctx, request.Contract, mutation, keys[index], ttl, casBackend, !framed)
			// The later copy of a key this request already wrote meets the
			// earlier copy's bytes one revision up. Name that for what it is
			// -- the producer sent one series twice -- so it does not count as
			// a re-sent write.
			if _, earlier := written[keys[index]]; earlier {
				result.Items[index].RepeatedKey = true
				if result.Items[index].Status == execution.StateApplyAlreadyApplied &&
					result.Items[index].AlreadyApplied == execution.StateAlreadyAppliedRevisionSkew {
					result.Items[index].AlreadyApplied = execution.StateAlreadyAppliedRepeatedKey
				}
			}
			written[keys[index]] = struct{}{}
			continue
		}
		if classified, proceed := classifyWitnessedMutation(witness, mutation); !proceed {
			result.Items[index] = classified
			continue
		}
		encoded, parts, refusal, legacyIDs := store.frameForWrite(request, index, mutation, witness.framedRevision+1, !framed)
		if refusal.reason != "" {
			item.Status, item.ReasonCode = execution.StateApplyDeterministicInvalid, execution.ReasonCode(refusal.reason)
			item.RefusalRule = refusal.rule
			result.Items[index] = item
			continue
		}
		item.LegacyRecordIDs = legacyIDs
		write := FencedWrite{Key: keys[index], ExpectedMissing: witness.framedMissing, ExpectedDigest: witness.framedDigest,
			Value: encoded, TTL: ttl}
		if guard != nil {
			staged[index] = stagedWrite{parts: parts, entry: stateCacheEntry{key: keys[index], group: request.Contract.Slot.QueryGroup,
				identity: mutation.Identity, raw: encoded,
				digest: ExpectedValueDigest(encoded), applyVersion: mutation.ApplyVersion,
				fence: execution.OwnerFence{QueryGroup: request.Contract.Slot.QueryGroup, OwnerID: guard.OwnerID,
					OwnerEpoch: guard.OwnerEpoch, LeaseToken: guard.LeaseToken},
				epoch: mutation.ApplyVersion.StateApplyEpoch, segmentStart: request.Contract.ScheduleSegmentStart,
				slot: request.Contract.Slot.EvaluationTime, usableUntil: store.options.Now().Add(ttl - store.options.StateCacheReplayAge),
				planInterval: longestEvaluationInterval(request.Retention)}}
		}
		if err := pipeline.add(ctx, batchBackend, target.Name, index, write, witness.framedRevision, witness.cached); err != nil {
			unknown()
			return execution.StateApplyResult{}, err
		}
	}
	if err := pipeline.flush(ctx); err != nil {
		unknown()
		return execution.StateApplyResult{}, err
	}
	store.keepWritten(request.Contract.Slot.QueryGroup, keys, result, staged)
	return result, result.Validate()
}

// applyRuntimeSequential is the original per-key path: read the current value,
// classify it, then compare-and-set against the exact bytes just read. It
// serves callers without a preflight witness and requests with repeated keys.
func (store *ExecutionStore) applyRuntimeSequential(
	ctx context.Context, contractRef execution.FrozenExecutionContractRef, mutation execution.StateMutation,
	framedKey string, ttl time.Duration, backend CompareAndSetBackend, checked bool,
) execution.StateApplyItemResult {
	item := execution.StateApplyItemResult{Identity: mutation.Identity}
	values, err := store.mget(ctx, backend, StateReadSequential, []string{framedKey})
	if err != nil {
		item.Status, item.ReasonCode = execution.StateApplyRetryable, execution.ReasonCode(contract.ReasonRedisUnavailable)
		return item
	}
	var framedRaw []byte
	if len(values) == 1 {
		framedRaw = values[0]
	}
	view := store.readStoredRecord(ctx, execution.StatePreflightRequest{Contract: contractRef},
		execution.StatePreflightItem{Identity: mutation.Identity, ApplyVersion: mutation.ApplyVersion}, framedRaw, nil)
	witness, _ := store.witnesses.take(contractRef.Slot, mutation.Identity)
	if view.Status == execution.StateDeterministicInvalid {
		item.Status, item.ReasonCode = execution.StateApplyDeterministicInvalid, view.ReasonCode
		return item
	}
	if classified, proceed := classifyWitnessedMutation(witness, mutation); !proceed {
		return classified
	}
	encoded, _, refusal, legacyIDs := store.encodeChecked(mutation, witness.framedRevision+1, checked)
	if refusal.reason != "" {
		item.Status, item.ReasonCode = execution.StateApplyDeterministicInvalid, execution.ReasonCode(refusal.reason)
		item.RefusalRule = refusal.rule
		return item
	}
	item.LegacyRecordIDs = legacyIDs
	applied, err := backend.CompareAndSet(ctx, framedKey, framedRaw, framedRaw == nil, encoded, ttl)
	if err != nil {
		item.Status, item.ReasonCode = execution.StateApplyRetryable, execution.ReasonCode(contract.ReasonStateWriteRetryable)
	} else if !applied {
		item.Status, item.ReasonCode = execution.StateApplyCASConflict, execution.ReasonCode(contract.ReasonStateWriteRetryable)
	} else {
		item.Status = execution.StateApplied
	}
	return item
}

// writeRefusal is why a record cannot be written: the reason, the rule that
// refused it and the store's sentence. The zero value is no refusal.
type writeRefusal struct {
	reason, rule, text string
}

// encodeChecked is encodeForWrite of a mutation whose content was checked
// whole (checked), or is checked whole now: a write that encodes a mutation
// the admission framed encodes its content as it stands.
func (store *ExecutionStore) encodeChecked(mutation execution.StateMutation, revision uint64,
	checked bool) ([]byte, *packedParts, writeRefusal, int) {
	if !checked {
		if err := mutation.ValidateDigest(); err != nil {
			return nil, nil, writeRefusal{reason: contract.ReasonStateCorrupt, rule: PackedRuleMutationDigestMismatch}, 0
		}
	}
	return store.encodeForWrite(mutation, revision)
}

// encodeForWrite frames the record every write stores, naming the refusal
// when it cannot: a record that disagrees with the framed contract is
// STATE_CORRUPT - the producer sent something no representation can hold -
// and one that frames but does not fit is the budget. The parts it framed
// the record from come with it (packedParts).
func (store *ExecutionStore) encodeForWrite(mutation execution.StateMutation,
	revision uint64) ([]byte, *packedParts, writeRefusal, int) {
	encoded, parts, legacy, err := encodeRuntimePackedParts(mutation, revision)
	switch {
	case errors.Is(err, ErrPackedContract):
		// The rule travels with the reason. Eight rules share STATE_CORRUPT,
		// and which one refused is the difference between a producer that
		// stopped deriving record ids and one that sent two fingerprints for
		// a Level - different code, different fix.
		return nil, nil, writeRefusal{contract.ReasonStateCorrupt, PackedRefusalRule(err), err.Error()}, 0
	case err != nil:
		return nil, nil, writeRefusal{contract.ReasonStateBudgetExceeded, RuntimeRuleValueNotEncodable, err.Error()}, 0
	case len(encoded) > store.options.MaxValueBytes:
		return nil, nil, writeRefusal{contract.ReasonStateBudgetExceeded, RuntimeRuleValueOverLimit,
			fmt.Sprintf("record encodes to %d bytes, over the value limit of %d bytes", len(encoded), store.options.MaxValueBytes)}, 0
	}
	return encoded, parts, writeRefusal{}, legacy
}

// runtimeValueSizeGroups bounds how many Query Groups the store remembers a
// record size for. Past it the table is dropped and relearned, which costs one
// safe-sized batch per Query Group and never more than that.
const runtimeValueSizeGroups = 4096

// expectedValueBytes is what one record of this Query Group has been costing,
// learned from the reads that came back.
//
// Per Query Group, because record size is a property of one strategy's
// retention and Level count and nothing else. A process-wide average is the
// number that is wrong for every Query Group at once: a replica holding two
// thousand ordinary objects of a few KiB and one object of 345 KiB averages to
// a few KiB, so the one object that needs a small batch is the one that gets
// the largest - which is the shape this bound exists for, unbounded by the
// bound meant to catch it.
//
// Zero until this Query Group has been read.
func (store *ExecutionStore) expectedValueBytes(group execution.QueryGroupIdentity) (uint64, bool) {
	store.valueSizes.mu.RLock()
	defer store.valueSizes.mu.RUnlock()
	size, learned := store.valueSizes.bytes[group]
	return size, learned
}

// observeValueBytes folds one batch's result into that Query Group's average.
//
// Called only for a batch that came back. A failed read has loaded zero bytes,
// and folding that in teaches the opposite of what the failure shows: the
// average falls, the next batch is allowed to be at least as large, and the
// read that was already too big to finish is reissued at the same size. An
// instrument that learns "smaller" from the event it exists to catch reports
// the reverse of the truth precisely when it is consulted.
//
// Recent reads weigh more, because the moment this matters is right after a
// strategy's retention was raised, and a lifetime mean is slowest exactly then.
func (store *ExecutionStore) commitValueBytes(group execution.QueryGroupIdentity, largest int, read bool) {
	if !read || largest < 0 {
		// A read that did not come back teaches nothing. Folded in, a failed
		// batch would lower the bound and the read that was already too big to
		// finish would be reissued at the same size or larger - an instrument
		// that learns "smaller" from the event it exists to catch.
		return
	}
	// The largest single record this round, not the mean of them.
	//
	// A bound sized by a mean is wrong whenever the population is not uniform,
	// and one round's keys are not: a Query Group holds records of every shape
	// its Plans produce, and during a representation migration it holds two
	// populations tens of times apart. The mean is pulled down by the many
	// small ones, the batch grows to match, and the few large ones in it blow
	// the budget. The largest is the only statistic a bound can be built from.
	//
	// Scoped to the round rather than kept forever. A preflight reads every key
	// of the Query Group, so this round's largest is a complete measurement of
	// the population, and next round's bound is built from it. Keeping a
	// high-water mark instead would never come down: a strategy whose records
	// shrank - which is exactly what a migration does - would stay on the
	// smallest batch for as long as the process ran, and the learning this
	// bound exists for would be dead.
	sample := uint64(largest)
	if sample > 0 {
		// A record grows by a point or two between rounds; the bound is built
		// with room for that rather than being exactly last round's largest,
		// so ordinary growth does not spend a round over budget.
		sample += sample / 16
	}
	store.valueSizes.mu.Lock()
	defer store.valueSizes.mu.Unlock()
	if store.valueSizes.bytes == nil {
		store.valueSizes.bytes = make(map[execution.QueryGroupIdentity]uint64, 64)
	}
	if _, known := store.valueSizes.bytes[group]; !known && len(store.valueSizes.bytes) >= runtimeValueSizeGroups {
		// Relearn rather than grow without bound or evict by some rule nobody
		// can predict. Every Query Group pays one safe-sized batch and is back
		// where it was.
		store.valueSizes.bytes = make(map[execution.QueryGroupIdentity]uint64, 64)
	}
	store.valueSizes.bytes[group] = sample
}

// runtimeLoadBatchLimit is how many keys of this Query Group one MGET may ask
// for: the item bound, reduced to what those records are expected to weigh.
//
// A Query Group nothing has been read for yet gets the only bound that holds
// whatever its records turn out to be - the batch budget divided by the largest
// value the store will accept. That is 16 keys at the shipped limits, which is
// small for the great majority of records nowhere near that size, and it is the
// right price for exactly one call: the alternative is to guess, and the guess
// that matters is the one made for the object whose records are enormous.
// roundLargest is the largest record this preflight has seen so far. Against
// a committed bound it can only tighten: the batches of one round are sized
// by the bound, so the first batch is whatever keys came first, and a first
// batch of small records says nothing about the keys not yet read - the
// committed bound is the last complete measurement of them, and a round that
// replaced it with its own first sixteen would size its second batch for
// 4 KiB records and read 512 KiB ones with it, sixteen times the budget in
// one call. That is the mixed population this bound exists for: a Query
// Group whose records are changing representation holds both sizes at once,
// and so does one whose series differ in age. For a Query Group nothing is
// committed for, the running largest is the only measurement there is, and
// it is what makes a cold Query Group cheap: the first batch is the safe
// sixteen keys, and every batch after it is sized by what those turned out
// to weigh.
func (store *ExecutionStore) runtimeLoadBatchLimit(group execution.QueryGroupIdentity, roundLargest int, roundRead bool) int {
	expected, learned := store.expectedValueBytes(group)
	if roundRead {
		// Including a largest of zero. A round whose keys all came back empty
		// has measured this Query Group - that is what a strategy which has
		// not written state yet looks like, and it is the common case on a
		// cold replica - and refusing to count it would leave every such
		// Query Group on the safe sixteen keys for as long as it stayed cold,
		// which for a thousand keys is sixty round trips where four would do.
		// A round that did not come back is the one that measures nothing, and
		// that is what roundRead is false for.
		if !learned || uint64(roundLargest) > expected {
			expected = uint64(roundLargest)
		}
		learned = true
	}
	if !learned {
		expected = uint64(store.options.MaxValueBytes)
	}
	if expected == 0 {
		// Either nothing bounds a value here, or this Query Group's records
		// have been coming back empty. Both are the item bound.
		return runtimeLoadBatchItems
	}
	limit := int(runtimeLoadBatchBytes / expected)
	switch {
	case limit < 1:
		// One key per call. A single record over the whole batch budget is
		// still read - refusing it here would stop a Plan the store accepts -
		// and it is read alone rather than beside others.
		return 1
	case limit > runtimeLoadBatchItems:
		return runtimeLoadBatchItems
	default:
		return limit
	}
}

// carryLoadBatchLimit bounds the carry pass, and deliberately learns nothing
// from the frame pass: on the round shape the carry pass exists for, every
// frame of the current generation came back empty, and a largest of zero reads
// as "this Query Group's records are empty", which is the item bound. The
// records about to be asked for are the previous generation's, of a size the
// frame pass did not see. So the bound is what the store accepts as a value -
// sixteen keys per call under the production limit, which is what the first
// read of any cold Query Group has always been bounded by.
func (store *ExecutionStore) carryLoadBatchLimit() int {
	expected := uint64(store.options.MaxValueBytes)
	if expected == 0 {
		return runtimeLoadBatchItems
	}
	limit := int(runtimeLoadBatchBytes / expected)
	switch {
	case limit < 1:
		return 1
	case limit > runtimeLoadBatchItems:
		return runtimeLoadBatchItems
	default:
		return limit
	}
}

// runtimeLoadBatch collects consecutive same-target keys for one MGET.
type runtimeLoadBatch struct {
	target  StorageTarget
	indexes []int
	keys    []string
}

// runtimeLoadPass says which pass a batch belongs to and counts what the carry
// pass found.
type runtimeLoadPass struct {
	// carry is the second pass: the previous generation's frame of each
	// series that has no record of its own and whose Plan carries.
	carry                                     bool
	carryFound, carryMissing, carryUnreadable int
	// members is, by item, each series' coverage when it is an open member
	// of its Plan's stable segment: what the cache keeps a value read back
	// by (keepReadback). Nil when the load keeps none: a read no write
	// follows from (Unwitnessed), one under no fence, or no cache.
	members []readbackMember
	// verify is, by item, what the cache held of a series its Plan's sampled
	// round reads back all the same (014 next7 3.6); verified what the
	// checks found.
	verify   map[int]cachedValue
	verified execution.StateCacheVerifyFacts
}

// cachedValue is what the State cache held of a series: its bytes' entry,
// or its compact member.
type cachedValue struct {
	entry  *stateCacheEntry
	member *compactMember
}

// readbackMember is a series' coverage by its Plan's stable segment, when it
// is an open member of it; member is false otherwise.
type readbackMember struct {
	member   bool
	coverage segment.Coverage
}

func (batch *runtimeLoadBatch) reset() {
	batch.indexes, batch.keys = batch.indexes[:0], batch.keys[:0]
}

// runtimeLoadFailure maps one failed read to a refusal.
//
// It used to have two buckets - an identity error was deterministic-invalid
// corrupt state, and "anything else" was retryable IO named after the
// dependency. A read of ours that did not fit its own timeout fell into the
// second, so the fleet view reported a Redis outage for a Redis that was
// answering every other caller. A timeout is now named for what it is: this
// process asked for more than it left time to receive.
func runtimeLoadFailure(view execution.RuntimeStateView, err error) execution.RuntimeStateView {
	var identityErr *IdentityError
	switch {
	case errors.As(err, &identityErr):
		view.BlobRevision, view.Status, view.ReasonCode = 1, execution.StateDeterministicInvalid, execution.ReasonCode(contract.ReasonStateCorrupt)
	case isCallDeadline(err):
		// A deadline on the call, not the connection giving up: the time this
		// read had was spent before or during it by the work above. Named
		// apart from the connection's own timeout because the two are fixed
		// in different places -- see the reason's own comment.
		view.Status, view.ReasonCode = execution.StateRetryableIO, execution.ReasonCode(contract.ReasonStateReadDeadline)
	case isReadTimeout(err):
		view.Status, view.ReasonCode = execution.StateRetryableIO, execution.ReasonCode(contract.ReasonStateReadTimeout)
	default:
		view.Status, view.ReasonCode = execution.StateRetryableIO, execution.ReasonCode(contract.ReasonRedisUnavailable)
	}
	return view
}

// isCallDeadline reports whether a read ended because a deadline on the call
// expired. It is checked before isReadTimeout, which accepts both shapes: a
// context deadline surfaces as a net error marked Timeout on some paths, so
// asking the narrower question first is what keeps the two words apart.
//
// A dial that timed out is excluded here for the same reason it is excluded
// there: nothing was read, and the dependency being unreachable is its own
// word.
//
// A cancelled call is not one of these. context.Canceled is the work above
// being stopped -- a graceful shutdown, or a sibling batch's failure bringing
// the parent context down -- and not this read running out of the time it had,
// which is what this word says. The distinction is not academic: the word
// lands on a defect row in the fleet, so counting cancellation here would file
// a defect for every replica every time one is taken down, which is several
// times a day on a deployment that ships. A word that has just been split out
// of two meanings does not get to take on a third.
func isCallDeadline(err error) bool {
	if err == nil {
		return false
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) && opErr.Op == "dial" {
		return false
	}
	return errors.Is(err, context.DeadlineExceeded)
}

// isReadTimeout reports whether a read failed by running out of time rather
// than by the dependency refusing or dropping it.
//
// Both shapes are checked because they arrive by different routes and only one
// of them is a context: the client enforces its own read timeout and returns a
// net error marked Timeout, while a deadline on the call returns the context
// error. A build that checked only the context would keep calling the common
// case - the client timeout - a dependency outage.
func isReadTimeout(err error) bool {
	if err == nil {
		return false
	}
	// A dial that timed out is the dependency not being reachable - a black
	// hole, a partition, a server that is gone - and it is the one timeout that
	// really is REDIS_UNAVAILABLE. Folding it in here would send it to the
	// fleet view as this deployment's own doing and point the page at a read
	// size that had nothing to do with it, which is the same misattribution
	// this naming exists to end, aimed the other way.
	var opErr *net.OpError
	if errors.As(err, &opErr) && opErr.Op == "dial" {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

// loadRuntimeBatch reads one MGET batch and classifies every value on its own,
// recording a witness for each value the apply path may prove against. A
// corrupt or oversize blob affects only its own item; a failed read marks the
// whole batch retryable, exactly as the failed single reads did.
func (store *ExecutionStore) loadRuntimeBatch(
	ctx context.Context, request execution.StatePreflightRequest, batch *runtimeLoadBatch, views []execution.RuntimeStateView, pass *runtimeLoadPass,
) (loaded int64, largest int, read bool) {
	if len(batch.indexes) == 0 {
		return 0, 0, false
	}
	purpose, verify := StateReadRuntime, 0
	if pass.carry {
		purpose = StateReadCarry
	} else {
		for _, index := range batch.indexes {
			if _, checked := pass.verify[index]; checked {
				verify++
			}
		}
	}
	fetchStarted := time.Now()
	values, err := store.mgetVerifying(ctx, batch.target.Backend, purpose, batch.keys, verify)
	if timing := execution.PreflightTimingFrom(ctx); timing != nil {
		decodeStarted := time.Now()
		timing.Fetch += decodeStarted.Sub(fetchStarted)
		defer func() { timing.Decode += time.Since(decodeStarted) }()
	}
	if err == nil && len(values) != len(batch.keys) {
		err = fmt.Errorf("state: invalid backend read cardinality")
	}
	for position, index := range batch.indexes {
		item := request.Items[index]
		if pass.carry {
			// The series stays the missing record it is; what the previous
			// generation held rides beside it. A read that failed carries
			// nothing rather than failing a Slot the series could run
			// without it.
			if err != nil {
				pass.carryUnreadable++
				continue
			}
			raw := values[position]
			loaded += int64(len(raw))
			if len(raw) > largest {
				largest = len(raw)
			}
			views[index].Carried = store.readCarriedRecord(ctx, request, item, raw, pass)
			continue
		}
		view := execution.RuntimeStateView{Identity: item.Identity, Status: execution.StateMissingWarming}
		if err != nil {
			views[index] = runtimeLoadFailure(view, err)
			continue
		}
		raw := values[position]
		loaded += int64(len(raw))
		if len(raw) > largest {
			largest = len(raw)
		}
		views[index] = store.readFramedRecord(ctx, request, item, raw)
		if cached, checked := pass.verify[index]; checked {
			store.verifyCached(request, item, batch.keys[position], raw, cached, pass)
		}
		if pass.members != nil {
			store.keepReadback(request, item, batch.keys[position], raw, views[index], pass.members[index])
		}
	}
	return loaded, largest, err == nil
}

// keepReadback offers the State cache a value the Slot's own preflight read
// back (014 next7 3.1). A member its round leaves unwritten reads the same
// bytes back round after round, Redis only renewing its key: it is kept,
// stamped as a write's entry is, until its page's last renewal's life less
// the replay age - which its key outlives - and its page's next renewal
// moves that on (memberRenewed). A record that was not found, or did not
// read, is no candidate; every other is counted by what became of it.
func (store *ExecutionStore) keepReadback(request execution.StatePreflightRequest, item execution.StatePreflightItem, key string,
	raw []byte, view execution.RuntimeStateView, member readbackMember) {
	switch view.Status {
	case execution.StateFoundReady, execution.StateFoundWarming, execution.StateFoundGapped:
	default:
		return
	}
	switch {
	case !member.member:
		store.cache.countReadback(StateCacheReadbackDeclinedNotMember)
		return
	case !member.coverage.Leaves:
		store.cache.countReadback(StateCacheReadbackDeclinedOperation)
		return
	}
	renewal := member.coverage.Renewal
	usableUntil := time.UnixMilli(renewal.At + renewal.TTL).Add(-store.options.StateCacheReplayAge)
	if !store.options.Now().Before(usableUntil) {
		store.cache.countReadback(StateCacheReadbackDeclinedNoRenewal)
		return
	}
	if !store.cache.keepReadback(stateCacheEntry{key: key, group: request.Contract.Slot.QueryGroup, identity: item.Identity, raw: raw,
		digest: ExpectedValueDigest(raw), applyVersion: view.PersistedApplyVersion, fence: request.OwnerFence,
		epoch: item.ApplyVersion.StateApplyEpoch, segmentStart: request.Contract.ScheduleSegmentStart,
		slot: request.Contract.Slot.EvaluationTime, usableUntil: usableUntil,
		interval: time.Duration(member.coverage.Interval) * time.Second}) {
		store.cache.countReadback(StateCacheReadbackDeclinedRefused)
		return
	}
	store.cache.countReadback(StateCacheReadbackKept)
}

// readCarriedRecord decodes a series' frame under the generation its Plan
// carries from. Only a record that reads as a found one is carried; one that
// is absent, oversize or does not read carries nothing, and each is counted.
func (store *ExecutionStore) readCarriedRecord(
	ctx context.Context, request execution.StatePreflightRequest, item execution.StatePreflightItem, raw []byte, pass *runtimeLoadPass,
) *execution.RuntimeStateView {
	if raw == nil {
		pass.carryMissing++
		return nil
	}
	if len(raw) > store.options.MaxValueBytes {
		pass.carryUnreadable++
		return nil
	}
	previous := item.Identity
	previous.StateGeneration = item.CarryFrom
	view := store.decodeRuntime(ctx, raw, previous, request.Contract, item.ApplyVersion)
	switch view.Status {
	case execution.StateFoundReady, execution.StateFoundWarming, execution.StateFoundGapped:
		pass.carryFound++
		return &view
	default:
		pass.carryUnreadable++
		return nil
	}
}

// readFramedRecord classifies a series from its framed record. The frame is
// handed on decoded: decoding it a second time cost as much as the first -- a
// record of fourteen hundred points is read point by point, each with its
// derived id -- and was half of what reading a long-history Query Group's
// state cost.
func (store *ExecutionStore) readFramedRecord(
	ctx context.Context, request execution.StatePreflightRequest, item execution.StatePreflightItem, framedRaw []byte,
) execution.RuntimeStateView {
	if framedRaw == nil || len(framedRaw) > store.options.MaxValueBytes {
		return store.readStoredRecord(ctx, request, item, framedRaw, nil)
	}
	decoded := store.decodeRuntime(ctx, framedRaw, item.Identity, request.Contract, item.ApplyVersion)
	return store.readStoredRecord(ctx, request, item, framedRaw, &decoded)
}

// readStoredRecord turns the framed value one series holds into the view the
// evaluator reads, and remembers what the apply path will need unless the
// request is Unwitnessed (a read no apply follows from). framedDecoded
// is framedRaw already decoded for the same request and item, or nil to
// decode it here; decoding is a function of those inputs alone, so the view is
// the one a second decode would give.
//
// A record that does not read - oversize, corrupt, or written by a newer
// binary - is refused by name and not witnessed: the apply path re-reads and
// refuses it the same way. A frame this binary does not know is a newer
// binary's record, not garbage, and writing whole over it would roll the
// series back silently on every cross-frame-version rollback.
func (store *ExecutionStore) readStoredRecord(
	ctx context.Context, request execution.StatePreflightRequest, item execution.StatePreflightItem, framedRaw []byte,
	framedDecoded *execution.RuntimeStateView,
) execution.RuntimeStateView {
	if len(framedRaw) > store.options.MaxValueBytes {
		return execution.RuntimeStateView{Identity: item.Identity, BlobRevision: 1, Status: execution.StateDeterministicInvalid,
			ReasonCode: execution.ReasonCode(contract.ReasonStateBudgetExceeded)}
	}
	witness := runtimeWitness{missing: true, framedMissing: framedRaw == nil}
	remember := func() {
		if !request.Unwitnessed {
			store.witnesses.remember(request.Contract.Slot, item.Identity, witness)
		}
	}
	if framedRaw == nil {
		remember()
		return execution.RuntimeStateView{Identity: item.Identity, Status: execution.StateMissingWarming}
	}
	var decoded execution.RuntimeStateView
	if framedDecoded != nil {
		decoded = *framedDecoded
	} else {
		decoded = store.decodeRuntime(ctx, framedRaw, item.Identity, request.Contract, item.ApplyVersion)
	}
	return store.witnessFound(request, item, ExpectedValueDigest(framedRaw), decoded)
}

// readKeptRecord is readStoredRecord for a value the State cache keeps
// compact (014 next7 3.3): decoded already from bytes whose digest is
// digest, finished and witnessed as those bytes would be.
func (store *ExecutionStore) readKeptRecord(ctx context.Context, request execution.StatePreflightRequest, item execution.StatePreflightItem,
	digest string, decoded execution.RuntimeStateView) execution.RuntimeStateView {
	return store.witnessFound(request, item, digest, store.finishRuntime(ctx, decoded, item.Identity, request.Contract, item.ApplyVersion))
}

// witnessFound remembers a found record's view for the apply path, its
// framed bytes' digest digest, unless the request is Unwitnessed; a record
// that does not read is refused by name and not witnessed.
func (store *ExecutionStore) witnessFound(request execution.StatePreflightRequest, item execution.StatePreflightItem, digest string,
	decoded execution.RuntimeStateView) execution.RuntimeStateView {
	if decoded.Status == execution.StateDeterministicInvalid {
		return decoded
	}
	witness := runtimeWitness{framedDigest: digest, framedRevision: decoded.BlobRevision, blobRevision: decoded.BlobRevision,
		applyVersion: decoded.PersistedApplyVersion, mutationDigest: decoded.PersistedMutationDigest, digest: digest}
	if !request.Unwitnessed {
		store.witnesses.remember(request.Contract.Slot, item.Identity, witness)
	}
	return decoded
}

var _ execution.FencedStateStore = (*ExecutionStore)(nil)

// restorable decides whether a conflict on a key the State cache served is
// an external change to write the round's value back over (§4.4): the key
// gone (DEL, eviction), or bytes older than this process last wrote there
// (a rollback) while the Query Group's Progress still has this Slot begun.
// The stored digest alone never decides it: bytes no older than the cached
// ones are a legitimate writer's, and that conflict is an ordinary one.
func (store *ExecutionStore) restorable(
	ctx context.Context, request execution.StateApplyRequest, identity execution.StateKeyIdentity, write FencedWrite, outcome FencedWriteOutcome,
) bool {
	if outcome.Err != nil {
		return false
	}
	switch outcome.Status {
	case FencedWriteConflictMissing:
		return true
	case FencedWriteConflict:
	default:
		return false
	}
	last, found := store.cache.lastWritten(write.Key, request.Contract.Slot.QueryGroup, identity)
	if !found || ExpectedValueDigest(outcome.Current) == last.digest {
		// This process wrote those bytes: its own concurrent write came first.
		return false
	}
	view := store.decodeRuntime(ctx, outcome.Current, identity, request.Contract, last.applyVersion)
	if view.Status == execution.StateDeterministicInvalid ||
		execution.CompareApplyVersion(view.PersistedApplyVersion, last.applyVersion) != execution.ApplyVersionPersistedOlder {
		store.cache.countDeclined(StateCacheDeclineNewerVersion)
		return false
	}
	if store.options.RestoreProgressCheck == nil {
		store.cache.countDeclined(StateCacheDeclineProgressRolledBack)
		return false
	}
	begun, err := store.options.RestoreProgressCheck(ctx, request.Contract.Slot.QueryGroup, request.Contract.Slot.EvaluationTime)
	if err != nil || !begun {
		// The Progress went back with the State: the Slot is replayed from
		// the store, as it would be with no cache.
		store.cache.countDeclined(StateCacheDeclineProgressRolledBack)
		return false
	}
	return true
}

// restore writes the round's values back over the external changes the
// restorable writes met, in one more exchange. One that conflicts again is
// the ordinary conflict already recorded.
func (pipeline *runtimeApplyPipeline) restore(ctx context.Context, batch runtimeApplyBatch, positions []int, first []FencedWriteOutcome) {
	writes := make([]FencedWrite, len(positions))
	for at, position := range positions {
		writes[at] = batch.writes[position]
	}
	outcomes, err := batch.backend.CompareAndSetManyByDigest(ctx, pipeline.guard, writes)
	if err != nil || len(outcomes) != len(writes) {
		return
	}
	for at, position := range positions {
		if outcomes[at].Err != nil || outcomes[at].Status != FencedWriteApplied {
			continue
		}
		index := batch.indexes[position]
		pipeline.result.Items[index] = execution.StateApplyItemResult{Identity: pipeline.request.Items[index].Identity, Status: execution.StateApplied}
		cause := StateCacheRestoreRolledBack
		if first[position].Status == FencedWriteConflictMissing {
			cause = StateCacheRestoreMissing
		}
		pipeline.store.cache.countRestored(cause)
	}
}

// stagedWrite is what a pipelined write stages for the State cache: the
// entry the key's value would be kept as, and the parts its encoder framed
// the value from, nil when the write has none (014 next9 1).
type stagedWrite struct {
	entry stateCacheEntry
	parts *packedParts
}

// keepWritten brings the State cache up to what one request left: an
// applied pipelined write is kept as the key's bytes, and any other outcome
// takes the key out - a conflict, an already-applied or stale refusal, a
// sequential write, whose bytes were not staged. A write in doubt takes out
// every key of the request.
func (store *ExecutionStore) keepWritten(group execution.QueryGroupIdentity, keys []string, result execution.StateApplyResult,
	staged map[int]stagedWrite) {
	if store.cache == nil {
		return
	}
	for _, item := range result.Items {
		if item.Status == execution.StateApplyRetryable {
			for index, key := range keys {
				store.cache.dropState(key, group, result.Items[index].Identity, StateCacheDepartUnknown)
			}
			return
		}
	}
	for index, item := range result.Items {
		if keys[index] == "" {
			continue
		}
		if write, ok := staged[index]; ok && item.Status == execution.StateApplied {
			store.cache.applied(write.entry, write.parts)
			continue
		}
		store.cache.dropState(keys[index], group, item.Identity, StateCacheDepartConflict)
	}
}

// longestEvaluationInterval is the longest evaluation interval a write's
// retention names: the interval a value it writes is let go untouched by in
// the State cache when nothing else names one (keepCompactLocked).
func longestEvaluationInterval(requirements []execution.StateRetentionRequirement) time.Duration {
	var longest time.Duration
	for _, requirement := range requirements {
		longest = max(longest, requirement.EvaluationInterval)
	}
	return longest
}
