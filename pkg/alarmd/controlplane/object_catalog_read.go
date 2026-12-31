// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2025 Tencent. All rights reserved.
// Licensed under the MIT License.

package controlplane

import (
	"bytes"
	"container/list"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/go-redis/redis/v8"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
)

// A Worker that reads a Query Group by content reads a few kilobytes named
// by a digest instead of the whole Snapshot named by a revision. The object
// is immutable, so a copy in this process never goes stale and is evicted
// only for room; two Slots of one process that miss the same digest share
// one network read; and the bytes read are hashed before they are trusted.
//
// Every Segment written before the catalog existed, and every Segment whose
// object is not stored anymore, is read the way it always was, from the
// Snapshot the Segment's Publication names, and that fallback is counted:
// while the Snapshot is still written it is the authority, and a fallback
// that nobody sees is how a catalog silently stops being used.

// ErrCatalogObjectCorrupt reports stored bytes that do not hash to the
// digest that names them.
var ErrCatalogObjectCorrupt = errors.New("alarmd controlplane: catalog object does not match its digest")

// ErrCatalogObjectContractNewer reports stored bytes of a contract version
// this build does not read but recognizes as a later one of the same
// contract: an object a newer build published. It is kept apart from
// ErrCatalogObjectCorrupt because the two mean opposite things to a reader.
// A corrupt object is a defect in the store; an object of a newer contract
// is this replica being the old one in a rollout, which every version bump
// of the object produces for exactly as long as the rollout takes. Read as
// corruption, a rollout looks like every strategy's object breaking at once,
// and that is what the v3 bump would have looked like on every replica
// still on v2.
var ErrCatalogObjectContractNewer = errors.New("alarmd controlplane: catalog object is of a contract newer than this build")

const (
	objectReadKindQueryGroup    = "query_group"
	objectReadKindOutputContext = "output_context"
	objectReadKindSegment       = "segment"

	objectReadHit     = "hit"
	objectReadMiss    = "miss"
	objectReadShare   = "share"
	objectReadMissing = "missing"
	objectReadInvalid = "invalid"
	// objectReadNewer is an object of a contract this build does not read
	// yet: the outcome of being the older replica in a rollout.
	objectReadNewer = "newer"

	segmentReadObject         = "object"
	segmentReadLegacySegment  = "legacy_segment"
	segmentReadWithoutRef     = "segment_without_ref"
	segmentReadObjectMissing  = "object_missing"
	segmentReadObjectInvalid  = "object_invalid"
	segmentReadObjectNewer    = "object_newer"
	segmentReadObjectMismatch = "object_mismatch"
)

type objectCacheEntry struct {
	key   string
	bytes int
	value any
}

// objectReadCache keeps decoded catalog objects by digest, least recently
// used first out, bounded by entries and by the bytes of the payloads they
// were decoded from.
type objectReadCache struct {
	mu         sync.Mutex
	entries    map[string]*list.Element
	order      *list.List
	bytes      int
	maxEntries int
	maxBytes   int
	// working is what the cache is about to hold (cacheWorkingSet), in
	// stored bytes like bytes.
	working cacheWorkingSet
	// hits, misses and evictions are its outcomes since it was configured.
	hits, misses, evictions uint64
	// clears is how many times a term ending dropped it whole.
	clears uint64
	// decoded is the running process's reading of the decoded charge.
	decoded decodedSampler
}

func newObjectReadCache(maxEntries, maxBytes int) *objectReadCache {
	return &objectReadCache{entries: make(map[string]*list.Element), order: list.New(), maxEntries: maxEntries, maxBytes: maxBytes}
}

// lookup returns the cached object and the stored size it was decoded from.
func (cache *objectReadCache) lookup(key string) (any, int, bool) {
	if cache == nil {
		return nil, 0, false
	}
	cache.mu.Lock()
	defer cache.mu.Unlock()
	element, ok := cache.entries[key]
	if !ok {
		cache.misses++
		return nil, 0, false
	}
	cache.hits++
	cache.order.MoveToFront(element)
	entry := element.Value.(*objectCacheEntry)
	return entry.value, entry.bytes, true
}

// announce is entries a reader is about to read from Redis and store here
// (cacheWorkingSet); the reader defers settle on what it returns.
func (cache *objectReadCache) announce(entries int) *cacheReading {
	if cache == nil {
		return nil
	}
	cache.mu.Lock()
	defer cache.mu.Unlock()
	return cache.working.announceLocked(&cache.mu, entries)
}

// store keeps value under key, struck from reading, the announcement it was
// read under.
func (cache *objectReadCache) store(reading *cacheReading, key string, value any, bytes int) {
	if cache == nil || cache.maxEntries <= 0 || cache.maxBytes <= 0 || bytes > cache.maxBytes {
		return
	}
	cache.decoded.observe(value, bytes)
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if element, ok := cache.entries[key]; ok {
		cache.working.storedLocked(reading, 0)
		cache.order.MoveToFront(element)
		return
	}
	for cache.order.Len() > 0 && (cache.order.Len() >= cache.maxEntries || cache.bytes+bytes > cache.maxBytes) {
		oldest := cache.order.Back()
		entry := oldest.Value.(*objectCacheEntry)
		cache.order.Remove(oldest)
		delete(cache.entries, entry.key)
		cache.bytes -= entry.bytes
		cache.evictions++
	}
	cache.entries[key] = cache.order.PushFront(&objectCacheEntry{key: key, bytes: bytes, value: value})
	cache.bytes += bytes
	cache.working.storedLocked(reading, bytes)
}

// clear drops every cached object, in place and under the lock, keeping
// the budget, the outcome counters and the working set: a read announced
// before it still stores what it read and settles as it would have.
func (cache *objectReadCache) clear() {
	if cache == nil {
		return
	}
	cache.mu.Lock()
	defer cache.mu.Unlock()
	cache.entries = make(map[string]*list.Element)
	cache.order.Init()
	cache.bytes = 0
	cache.clears++
}

// ForgetCachedObjects drops the catalog objects and output contexts this
// process keeps decoded. A Leader reads them for the whole publication; as
// a Worker it reads only its own Query Groups', which it reads again on its
// next Slots.
func (repository *RedisCatalogRepository) ForgetCachedObjects() {
	if repository == nil {
		return
	}
	repository.objects().clear()
}

type objectReadFlight struct {
	done  chan struct{}
	value any
	bytes int
	err   error
}

// objectReadFlights joins concurrent reads of one digest in this process
// into one network read, the way Snapshot reads are joined.
type objectReadFlights struct {
	mu    sync.Mutex
	byKey map[string]*objectReadFlight
}

// ConfigureObjectCache bounds the decoded catalog objects this process keeps.
//
// Safe to call while objects are being read: the new cache replaces the old
// one in one atomic store, and a reader holds whichever it loaded for the one
// lookup or store it makes. The process configures it once, before anything
// reads; a caller that configures it again while the loops run -- a test
// dropping what this process has kept, to read a lost object from Redis --
// used to race every reader of the field. A read already in flight when the
// cache is replaced stores into the new one: the key is the content's digest,
// so what it stores is right, and the new cache simply does not start empty.
func (repository *RedisCatalogRepository) ConfigureObjectCache(maxEntries, maxBytes int) error {
	if repository == nil || maxEntries <= 0 || maxBytes <= 0 {
		return errors.New("alarmd controlplane: invalid catalog object cache budget")
	}
	repository.objectCache.Store(newObjectReadCache(maxEntries, maxBytes))
	return nil
}

// TimelineCacheBudget is the control timeline cache as a detection budget of
// observation memory (package memoryline): its working set
// (cacheWorkingSet) and what it holds, in decoded bytes
// (cachedTimelineBytes).
func (repository *RedisCatalogRepository) TimelineCacheBudget() (size, held uint64) {
	if repository == nil || repository.controlCache == nil {
		return 0, 0
	}
	return repository.controlCache.timelineBudget()
}

// ObjectCacheBudget is the catalog object cache as a detection budget of
// observation memory: its working set (cacheWorkingSet) and what it holds,
// charged as the objects decoded from the stored bytes it counts
// (decodedObjectBytes).
func (repository *RedisCatalogRepository) ObjectCacheBudget() (size, held uint64) {
	cache := repository.objects()
	if cache == nil {
		return 0, 0
	}
	cache.mu.Lock()
	defer cache.mu.Unlock()
	return uint64(decodedObjectBytes(cache.working.sizeLocked(cache.bytes, cache.maxBytes))),
		uint64(decodedObjectBytes(max(cache.bytes, 0)))
}

// ObjectCacheStats is the catalog object cache's outcomes and occupancy,
// in stored bytes.
type ObjectCacheStats struct {
	Hits, Misses, Evictions uint64
	// Clears counts the whole-cache drops a term ending makes.
	Clears    uint64
	Occupancy ControlTimelineCacheOccupancy
}

// ObjectCacheStats reads the object cache in force, zero before one is
// configured.
func (repository *RedisCatalogRepository) ObjectCacheStats() ObjectCacheStats {
	cache := repository.objects()
	if cache == nil {
		return ObjectCacheStats{}
	}
	cache.mu.Lock()
	defer cache.mu.Unlock()
	return ObjectCacheStats{
		Hits: cache.hits, Misses: cache.misses, Evictions: cache.evictions, Clears: cache.clears,
		Occupancy: ControlTimelineCacheOccupancy{
			Entries: cache.order.Len(), Bytes: cache.bytes,
			MaxEntries: cache.maxEntries, MaxBytes: cache.maxBytes, Evictions: cache.evictions,
		},
	}
}

// decodedObjectBytes is the heap the object cache's entries take for stored
// bytes of them: the decoded Query Group objects, and each entry's list
// element and map slot. The cache counts stored bytes, so its unused budget
// in stored bytes is this much heap still to come.
//
// Measured 2026-09-29 by TestDecodedQueryGroupObjectHeapFootprint: retained
// heap per decoded copy (32 copies held across two collections each side)
// against its payload, worst of three: 0.84 at one Plan, 1.04
// at three, 1.34 at eighteen - the tallest tooth, where the Plans slice's
// doubling lands past a size class - and 1.29 at eighty. Under -race every
// reading rises by about 0.1 and the tooth reaches 1.46. Three halves covers
// both, with the entry's overhead, which is under a tenth of the smallest
// object.
func decodedObjectBytes(stored int) int {
	return stored * decodedObjectBytesNumerator / decodedObjectBytesDenominator
}

const (
	decodedObjectBytesNumerator   = 3
	decodedObjectBytesDenominator = 2
)

// DecodedObjectReading is the object cache's sampled reading of its decoded
// charge (decodedSampler), zero before a cache is configured.
func (repository *RedisCatalogRepository) DecodedObjectReading() DecodedObjectReading {
	if cache := repository.objects(); cache != nil {
		return cache.decoded.reading()
	}
	return DecodedObjectReading{}
}

// objects is the object cache in force, nil before one is configured; every
// method of the cache treats nil as empty.
func (repository *RedisCatalogRepository) objects() *objectReadCache {
	return repository.objectCache.Load()
}

func (repository *RedisCatalogRepository) observeObjectRead(ctx context.Context, kind, result string) {
	repository.observe(ctx, observability.Observation{
		Component: observability.ComponentControlPlane, Stage: observability.StageObjectRead,
		Result: observability.ResultSuccess, ObjectRead: &observability.ObjectReadFacts{Kind: kind, Result: result},
	})
}

// loadObject reads one catalog object by key: the process cache first, then
// one shared network read whose bytes are hashed against digest before they
// are decoded, cached and returned. The stored size of the object comes back
// with it on every path, hit included, because the local view is sized from
// it and a hit is by far the common path.
func (repository *RedisCatalogRepository) loadObject(
	ctx context.Context,
	kind, key string, domain func([]byte) (string, error), digest string,
	decode func([]byte) (any, error),
) (any, int, error) {
	if repository == nil || repository.client == nil || digest == "" {
		return nil, 0, errors.New("alarmd controlplane: catalog object digest is required")
	}
	if value, size, ok := repository.objects().lookup(key); ok {
		repository.observeObjectRead(ctx, kind, objectReadHit)
		return value, size, nil
	}
	flights := &repository.objectFlights
	flights.mu.Lock()
	if flights.byKey == nil {
		flights.byKey = make(map[string]*objectReadFlight)
	}
	flight, joined := flights.byKey[key]
	if !joined {
		flight = &objectReadFlight{done: make(chan struct{})}
		flights.byKey[key] = flight
	}
	flights.mu.Unlock()
	if joined {
		// Timed, because this wait has no deadline of its own and produces no
		// error when it is long: the joiner waits for whatever the leader is
		// doing, and if the leader is slow every joiner is silently slow with
		// it.
		waited := time.Now()
		select {
		case <-flight.done:
		case <-ctx.Done():
			observability.ObserveSlotWait(ctx, repository.observer, observability.SlotWaitObjectShare, "", waited, time.Now)
			return nil, 0, ctx.Err()
		}
		observability.ObserveSlotWait(ctx, repository.observer, observability.SlotWaitObjectShare, "", waited, time.Now)
		if flight.err == nil {
			repository.observeObjectRead(ctx, kind, objectReadShare)
		}
		return flight.value, flight.bytes, flight.err
	}
	reading := repository.objects().announce(1)
	defer reading.settle()
	flight.value, flight.bytes, flight.err = repository.readObject(ctx, kind, key, domain, digest, decode)
	flights.mu.Lock()
	delete(flights.byKey, key)
	flights.mu.Unlock()
	close(flight.done)
	if flight.err == nil {
		repository.objects().store(reading, key, flight.value, flight.bytes)
	}
	return flight.value, flight.bytes, flight.err
}

func (repository *RedisCatalogRepository) readObject(
	ctx context.Context,
	kind, key string, domain func([]byte) (string, error), digest string,
	decode func([]byte) (any, error),
) (any, int, error) {
	payload, err := repository.client.Get(ctx, key).Bytes()
	if errors.Is(err, redis.Nil) {
		repository.observeObjectRead(ctx, kind, objectReadMissing)
		return nil, 0, ErrCatalogObjectUnavailable
	}
	if err != nil {
		return nil, 0, activationDependencyIO(err)
	}
	// The domain is read off the bytes for an object whose contract has more
	// than one version, so an object of a version this build does not know
	// is refused by name here rather than failing the digest check.
	name, err := domain(payload)
	if errors.Is(err, ErrCatalogObjectContractNewer) {
		repository.observeObjectRead(ctx, kind, objectReadNewer)
		return nil, 0, err
	}
	if err != nil {
		repository.observeObjectRead(ctx, kind, objectReadInvalid)
		return nil, 0, fmt.Errorf("%w: %v", ErrCatalogObjectCorrupt, err)
	}
	hashed, err := contract.DeriveCanonicalDigestV2OverCanonical(name, payload)
	if err != nil || hashed != digest {
		repository.observeObjectRead(ctx, kind, objectReadInvalid)
		return nil, 0, ErrCatalogObjectCorrupt
	}
	value, err := decode(payload)
	if err != nil {
		repository.observeObjectRead(ctx, kind, objectReadInvalid)
		return nil, 0, fmt.Errorf("%w: %v", ErrCatalogObjectCorrupt, err)
	}
	repository.observeObjectRead(ctx, kind, objectReadMiss)
	return value, len(payload), nil
}

// storedQueryGroupObject is a decoded Query Group object together with what its
// stored bytes said before anything decoded them.
//
// The two travel together because the cache returns a decoded object without
// going near the bytes again, and the question they answer is precisely
// whether the two agree: a section present in the bytes and absent after
// decoding is a decoding fault, and absent in both is the wrong object. A byte
// count taken only where the decode runs would answer neither -- this worker
// serves four hundred thousand cached reads for every fifty that fetch.
type storedQueryGroupObject struct {
	object QueryGroupObject
	// noDataOccurrences is how many times the stored bytes name the no-data
	// section. It counts occurrences of the key rather than parsing, because
	// parsing is the step under suspicion.
	noDataOccurrences int
}

// noDataOccurrencesIn is how many times a stored Query Group object names the
// no-data section.
//
// One definition, because two paths decode this object into the same cache and
// whichever gets there first supplies the number. Computed in both, the two
// could drift and the reading would depend on which path loaded the object -
// and a test exercising one of them would say nothing about the other.
//
// It counts the key rather than parsing, because parsing is the step under
// suspicion: the whole point of this number is to be read against what parsing
// produced.
func noDataOccurrencesIn(payload []byte) int {
	return bytes.Count(payload, []byte(`"no_data":`))
}

// LoadQueryGroupObject reads the execution content stored under digest.
func (repository *RedisCatalogRepository) LoadQueryGroupObject(ctx context.Context, digest execution.ObjectDigest) (QueryGroupObject, error) {
	stored, _, err := repository.loadStoredQueryGroupObject(ctx, digest)
	if err != nil {
		return QueryGroupObject{}, err
	}
	return stored.object, nil
}

// loadStoredQueryGroupObject returns the decoded object and its stored size.
func (repository *RedisCatalogRepository) loadStoredQueryGroupObject(
	ctx context.Context, digest execution.ObjectDigest,
) (storedQueryGroupObject, int, error) {
	value, size, err := repository.loadObject(ctx, objectReadKindQueryGroup, repository.queryGroupObjectKey(digest), queryGroupObjectDomain, string(digest),
		func(payload []byte) (any, error) {
			var object QueryGroupObject
			if err := json.Unmarshal(payload, &object); err != nil {
				return nil, err
			}
			if !knownQueryGroupObjectVersion(object.ContractVersion) || object.Identity == "" {
				return nil, errors.New("not a Query Group object of this contract")
			}
			return storedQueryGroupObject{
				object: object, noDataOccurrences: noDataOccurrencesIn(payload),
			}, nil
		})
	if err != nil {
		return storedQueryGroupObject{}, 0, err
	}
	return value.(storedQueryGroupObject), size, nil
}

// LoadOutputContext reads the rendering context stored under digest.
func (repository *RedisCatalogRepository) LoadOutputContext(ctx context.Context, digest execution.OutputContextDigest) (OutputContextObject, error) {
	context, _, err := repository.loadOutputContext(ctx, digest)
	return context, err
}

// loadOutputContext returns the decoded context and its stored size.
func (repository *RedisCatalogRepository) loadOutputContext(ctx context.Context, digest execution.OutputContextDigest) (OutputContextObject, int, error) {
	value, size, err := repository.loadObject(ctx, objectReadKindOutputContext, repository.outputContextKey(digest), outputContextDomain, string(digest),
		func(payload []byte) (any, error) {
			var object OutputContextObject
			if err := json.Unmarshal(payload, &object); err != nil {
				return nil, err
			}
			if object.ContractVersion != outputContextContractVersion {
				return nil, errors.New("not an output context of this contract")
			}
			return object, nil
		})
	if err != nil {
		return OutputContextObject{}, 0, err
	}
	return value.(OutputContextObject), size, nil
}

// AssembleQueryGroup is the inverse of BuildQueryGroupObject and
// BuildOutputContext: it puts one execution object and the output context of
// each of its Plans back together into the QueryGroup the rest of the module
// reads. PlanRevision is left empty; nothing reads it.
func AssembleQueryGroup(object QueryGroupObject, contexts map[execution.PlanIdentity]OutputContextObject) (QueryGroup, error) {
	if !knownQueryGroupObjectVersion(object.ContractVersion) || object.Identity == "" {
		return QueryGroup{}, errors.New("alarmd controlplane: not a Query Group object of this contract")
	}
	group := QueryGroup{Identity: object.Identity, QueryPlan: object.QueryPlan, MembershipDigest: object.MembershipDigest,
		ScheduleRevision: object.ScheduleRevision, Plans: make([]FrozenPlan, 0, len(object.Plans))}
	for _, plan := range object.Plans {
		context, ok := contexts[plan.Identity]
		if !ok {
			return QueryGroup{}, fmt.Errorf("alarmd controlplane: no output context for Plan %s", plan.Identity.StrategyID)
		}
		if context.ContractVersion != outputContextContractVersion || context.Identity != plan.Identity ||
			context.StrategyRef.TenantID != plan.Strategy.TenantID || context.StrategyRef.StrategyID != plan.Strategy.StrategyID {
			return QueryGroup{}, fmt.Errorf("alarmd controlplane: output context does not belong to Plan %s", plan.Identity.StrategyID)
		}
		strategyIR := plan.StrategyIR
		strategyIR.StrategyRef = context.StrategyRef
		group.Plans = append(group.Plans, FrozenPlan{
			Identity: plan.Identity,
			Plan: contract.EvaluationPlanV2{
				PlanID: plan.PlanID, StrategyRef: context.StrategyRef, InputProjection: plan.InputProjection,
				SourceCompatibility: context.SourceCompatibility, OutputIdentity: plan.OutputIdentity,
				SubjectFacts: context.SubjectFacts, LegacyOutput: context.LegacyOutput, TargetScope: plan.TargetScope, TargetPlan: plan.TargetPlan,
				NoData:                plan.NoData,
				Realtime:              plan.Realtime,
				EffectiveTimeSnapshot: append(json.RawMessage(nil), plan.EffectiveTimeSnapshot...),
				StrategyIR:            strategyIR, WireFormat: context.WireFormat, SignalType: context.SignalType,
				TerminalReasonCode: plan.TerminalReasonCode, GlobalBusiness: context.GlobalBusiness,
				StrategyFacts: context.StrategyFacts, WholeAnswersOnly: plan.WholeAnswersOnly,
			},
			StateGeneration: plan.StateGeneration, ScheduleSpec: plan.ScheduleSpec, ScheduleRevision: plan.ScheduleRevision,
			RequirementTemplates: plan.RequirementTemplates, QueryPlans: plan.QueryPlans,
			Shard: plan.Shard, LevelContractRefs: levelContractRefsOf(plan.LevelContractRefs),
			NoDataLevelContractRefs: levelContractRefsOf(plan.NoDataLevelContractRefs),
		})
	}
	return group, nil
}

// LoadObservedSegmentQueryGroup reads only the content explicitly named by a
// retained Segment. It neither falls back to another publication nor updates
// the Worker's installed local view. Use a diagnostic repository with no observer.
func (repository *RedisCatalogRepository) LoadObservedSegmentQueryGroup(ctx context.Context, segment execution.ScheduleSegmentFact, at execution.EvaluationTime) (QueryGroup, error) {
	group, _, err := repository.loadObservedSegmentQueryGroup(ctx, segment, at)
	return group, err
}

// loadObservedSegmentQueryGroup is LoadObservedSegmentQueryGroup with how
// many times the object's bytes name the no-data section, for the freeze
// that reads it to count.
func (repository *RedisCatalogRepository) loadObservedSegmentQueryGroup(ctx context.Context, segment execution.ScheduleSegmentFact, at execution.EvaluationTime) (QueryGroup, int, error) {
	if repository == nil || segment.ObjectDigest == "" || !segment.Contains(at) {
		return QueryGroup{}, 0, ErrCatalogObjectUnavailable
	}
	group, entry, _, err := repository.loadSegmentQueryGroupByContent(ctx, segment.At(at))
	return group, entry.noDataPlans, err
}

// LoadSegmentQueryGroup reads the Query Group a Slot at the evaluation time
// executes under its Segment: by content when the Segment names it and the
// content is stored, and from the Snapshot the Segment's Publication names
// otherwise. The output contexts are the ones in force at the evaluation
// time, so every attempt at one Slot renders with the same context. Every
// way the content path is not taken is counted under its own reason.
func (repository *RedisCatalogRepository) LoadSegmentQueryGroup(
	ctx context.Context,
	segment execution.ScheduleSegmentFact,
	at execution.EvaluationTime,
	fallback func(context.Context) (QueryGroup, error),
) (QueryGroup, error) {
	group, _, err := repository.LoadSegmentQueryGroupContent(ctx, segment, at, fallback)
	return group, err
}

// LoadSegmentQueryGroupContent is LoadSegmentQueryGroup saying whether the
// group was assembled from the content the Segment names. Only then is every
// byte of its Plans and dataset contract in the Query Group object the
// Segment names at the evaluation time and in each Plan's output context it
// names there, both read by digest and checked against it; a group served
// from the Snapshot is not, and says false.
func (repository *RedisCatalogRepository) LoadSegmentQueryGroupContent(
	ctx context.Context,
	segment execution.ScheduleSegmentFact,
	at execution.EvaluationTime,
	fallback func(context.Context) (QueryGroup, error),
) (QueryGroup, bool, error) {
	group, byContent, _, err := repository.loadSegmentQueryGroupContent(ctx, segment, at, fallback)
	return group, byContent, err
}

// loadSegmentQueryGroupContent is LoadSegmentQueryGroupContent with how many
// times the object's bytes name the no-data section when the group came
// from them, for the freeze that reads it to count.
func (repository *RedisCatalogRepository) loadSegmentQueryGroupContent(
	ctx context.Context,
	segment execution.ScheduleSegmentFact,
	at execution.EvaluationTime,
	fallback func(context.Context) (QueryGroup, error),
) (QueryGroup, bool, int, error) {
	if repository == nil || fallback == nil {
		return QueryGroup{}, false, 0, errors.New("alarmd controlplane: Segment Query Group read requires a fallback")
	}
	if !segment.Contains(at) {
		return QueryGroup{}, false, 0, errors.New("alarmd controlplane: Segment Query Group read is outside the Segment")
	}
	segment = segment.At(at)
	if segment.ObjectDigest == "" {
		repository.observeObjectRead(ctx, objectReadKindSegment, segmentReadLegacySegment)
		repository.localView.forget(segment.QueryGroup)
		group, err := fallback(ctx)
		return group, false, 0, err
	}
	group, entry, result, err := repository.loadSegmentQueryGroupByContent(ctx, segment)
	if err == nil {
		repository.observeObjectRead(ctx, objectReadKindSegment, segmentReadObject)
		repository.localView.record(segment.QueryGroup, entry)
		return group, true, entry.noDataPlans, nil
	}
	if result == "" {
		return QueryGroup{}, false, 0, err
	}
	repository.observeObjectRead(ctx, objectReadKindSegment, result)
	// Served from the Snapshot, not by content: the Query Group leaves the
	// view until a Slot is read by content again.
	repository.localView.forget(segment.QueryGroup)
	group, err = fallback(ctx)
	return group, false, 0, err
}

// loadSegmentQueryGroupByContent returns the assembled Query Group and what
// it cost in stored bytes, or the reason the content path cannot serve this
// Segment. An empty reason with an error is an I/O failure the caller must
// return rather than work around.
func (repository *RedisCatalogRepository) loadSegmentQueryGroupByContent(
	ctx context.Context, segment execution.ScheduleSegmentFact,
) (QueryGroup, localViewEntry, string, error) {
	entry := localViewEntry{object: segment.ObjectDigest}
	stored, size, err := repository.loadStoredQueryGroupObject(ctx, segment.ObjectDigest)
	object := stored.object
	switch {
	case errors.Is(err, ErrCatalogObjectUnavailable):
		return QueryGroup{}, entry, segmentReadObjectMissing, err
	case errors.Is(err, ErrCatalogObjectContractNewer):
		return QueryGroup{}, entry, segmentReadObjectNewer, err
	case errors.Is(err, ErrCatalogObjectCorrupt):
		return QueryGroup{}, entry, segmentReadObjectInvalid, err
	case err != nil:
		return QueryGroup{}, entry, "", err
	}
	if object.Identity != segment.QueryGroup {
		return QueryGroup{}, entry, segmentReadObjectMismatch, errors.New("alarmd controlplane: catalog object belongs to another Query Group")
	}
	entry.objectBytes, entry.plans = size, len(object.Plans)
	contexts := make(map[execution.PlanIdentity]OutputContextObject, len(object.Plans))
	counted := make(map[execution.OutputContextDigest]struct{}, len(object.Plans))
	for _, plan := range object.Plans {
		ref := segment.OutputContextRefFor(plan.Identity)
		if ref == "" {
			return QueryGroup{}, entry, segmentReadWithoutRef, errors.New("alarmd controlplane: Segment names no output context for a Plan")
		}
		context, size, err := repository.loadOutputContext(ctx, ref)
		switch {
		case errors.Is(err, ErrCatalogObjectUnavailable):
			return QueryGroup{}, entry, segmentReadObjectMissing, err
		case errors.Is(err, ErrCatalogObjectContractNewer):
			return QueryGroup{}, entry, segmentReadObjectNewer, err
		case errors.Is(err, ErrCatalogObjectCorrupt):
			return QueryGroup{}, entry, segmentReadObjectInvalid, err
		case err != nil:
			return QueryGroup{}, entry, "", err
		}
		contexts[plan.Identity] = context
		if _, seen := counted[ref]; !seen {
			counted[ref] = struct{}{}
			entry.outputContextBytes += size
		}
	}
	group, err := AssembleQueryGroup(object, contexts)
	if err != nil {
		return QueryGroup{}, entry, segmentReadObjectMismatch, err
	}
	// Counted by the freeze that asked for it, beside the hops after it
	// (observeAssembledBytes): a read that freezes nothing counts nothing.
	entry.noDataPlans = stored.noDataOccurrences
	return group, entry, "", nil
}

// observeAssembledBytes reports what the stored bytes of the Segment's object
// said about no-data, beside the digest that named them and the publication the
// Segment belongs to.
//
// Three of these numbers only mean something together. The count says whether
// the section is in the bytes at all; the digest says which object those bytes
// are; and the revision says which publication the Segment thinks it is
// executing. Read against the decoded count at the same hop, they separate a
// decoding fault from a Segment pointing at an object that never had the
// section -- two failures that produce the same zero at every later hop and
// have now been argued about for three releases.
func (repository *RedisCatalogRepository) observeAssembledBytes(
	ctx context.Context, segment execution.ScheduleSegmentFact, occurrences int,
) {
	repository.observe(ctx, observability.Observation{
		Component: observability.ComponentControlPlane, Stage: observability.StageFrozenPlanGeneration,
		Result: observability.ResultSuccess,
		Trace: observability.TraceFields{
			QueryGroupKey:    string(segment.QueryGroup),
			SnapshotRevision: string(segment.Publication.SnapshotRevision),
			RecordID:         string(segment.ObjectDigest),
		},
		NoDataCensus: &observability.NoDataCensusFacts{
			Hop: observability.NoDataHopAssembledBytes, Plans: occurrences,
		},
	})
}
