// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package state

import (
	"bytes"
	"crypto/sha1"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"reflect"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// A stable member's read-back value is kept compact (014 next7 3.3): most of
// a framed record is its JSON header, and every member of one Plan's
// generation carries the same Plan, generation and Levels - their static
// fields and detect fingerprints - in it. The cache keeps those once per
// Plan (compactTemplate) and, per member, only what moves: its digest as
// bytes, its revision, versions and times, its points' bytes as stored, and
// its bytes' SHA-1. A member's entry is found by its digest in its Plan's
// table under its Query Group, not by its 150-character key.
//
// Kept compact only when the member rebuilds to the very bytes read back and
// decodes to the very view they decode to, checked as it is taken in; any
// other is kept as its bytes (compact_declined). A lookup builds the view
// from the template and the member without the JSON, and hands it on to be
// finished - extended, classified, witnessed - as bytes read are.
//
// A value this process wrote is the encoder's own bytes, just written: it is
// taken in parsed once and unchecked (014 next9 1, the second step), but for
// the first of its template in its Plan's table and one in writtenCheckEvery
// of the rest, which are checked as a value read back is; and the sampled
// round of the day rebuilds every member it finds at its stored bytes. A
// member found to differ is a defect of the compact form
// (written_diverged): from the first, every value kept compact is checked,
// and every compact member is let go.

// Why a read-back value was kept as its bytes rather than compact, closed:
// state_cache_compact_declined_total. written_diverged, in the same family,
// is the defect above rather than a value kept as its bytes.
const (
	// StateCacheCompactLegacyFrame: the frame of a record carrying stored
	// record ids (the second frame schema).
	StateCacheCompactLegacyFrame = "legacy_frame"
	// StateCacheCompactSeriesGuard: a record carrying a series guard.
	StateCacheCompactSeriesGuard = "series_guard"
	// StateCacheCompactDigestShape: a digest that is not 64 lowercase
	// hexadecimal characters.
	StateCacheCompactDigestShape = "digest_shape"
	// StateCacheCompactRebuiltBytes: the member rebuilt to other bytes than
	// were read back - a header written another way, by another build.
	StateCacheCompactRebuiltBytes = "rebuilt_bytes"
	// StateCacheCompactRebuiltView: the member decoded to another view than
	// the bytes read back.
	StateCacheCompactRebuiltView = "rebuilt_view"
	// StateCacheCompactUnreadable: the bytes did not parse as a frame.
	StateCacheCompactUnreadable = "unreadable"
	// StateCacheCompactWrittenDiverged: a compact member found to differ
	// from the bytes it was taken in from - a value written, taken in
	// unchecked, that the check found otherwise, or a member the sampled
	// round found not to rebuild to the stored bytes its digest names. Never
	// expected: one is a defect of the compact form.
	StateCacheCompactWrittenDiverged = "written_diverged"
)

// StateCacheCompactDeclineReasons lists them.
var StateCacheCompactDeclineReasons = []string{StateCacheCompactLegacyFrame, StateCacheCompactSeriesGuard,
	StateCacheCompactDigestShape, StateCacheCompactRebuiltBytes, StateCacheCompactRebuiltView, StateCacheCompactUnreadable,
	StateCacheCompactWrittenDiverged}

// writtenCheckEvery is how many of the values written of a template already
// held one is checked as it is taken in: one in 1024, picked by its digest
// (writtenSampled), so a defect any value of a round shows is found within
// the first rounds at a cost of a thousandth of the check.
const writtenCheckEvery = 1024

// writtenSampled is whether a value written with this digest is checked as
// it is taken in: the low ten bits of its first two bytes are zero. Fixed by
// the value, not drawn: the same bytes are picked or passed alike, and each
// round's writes, of new revisions, are other values.
func writtenSampled(witness [sha1.Size]byte) bool {
	return binary.BigEndian.Uint16(witness[:2])%writtenCheckEvery == 0
}

// compactMemberOverhead is a compact member's fixed heap beyond its points
// and Level times: the member struct, its Slot digest, and its slot in its
// Plan's table (014 next7 3.3). The heap probe read 399 bytes a member of
// one Level and one point; the calibration test holds the sum to the heap.
const compactMemberOverhead = 384

// stateCacheCompactCharge is what a compact member is estimated to be charged
// before any of its Query Group's has been measured: the charge compactOf
// gives (member.cost) a one-Level member whose points take one 128-byte class
// and whose two times one 16-byte class. A refused round with no value
// measured is charged it (stateCacheRefusal.mean), and no State entry is
// charged less by the budget (resize).
const stateCacheCompactCharge = compactMemberOverhead + 128 + 16

type compactDigest [32]byte

// compactPlanKey names one Plan generation's compact members under one
// Query Group.
type compactPlanKey struct {
	group      execution.QueryGroupIdentity
	plan       execution.PlanIdentity
	generation execution.StateGeneration
}

// compactPlan is one Plan generation's compact members under one Query
// Group, kept under one fence and one activation: a member read under
// another replaces them all, as each would be judged stale (rules 1 and 6).
type compactPlan struct {
	key          compactPlanKey
	fence        execution.OwnerFence
	epoch        execution.StateApplyEpoch
	segmentStart execution.EvaluationTime
	interval     time.Duration
	templates    map[string]*compactTemplate
	members      map[compactDigest]*compactMember
	// slotDigests holds each Slot digest the members' versions name once,
	// with how many name it: one no member names any more goes
	// (removeCompactLocked), so the table holds the Slots its members were
	// last written at, not every Slot it was ever handed - a member written
	// each round names a new one each round.
	slotDigests map[execution.SlotIdentityDigest]heldSlotDigest
	bytes       int64
}

// heldSlotDigest is a Slot digest a Plan's compact members share, and how
// many of them name it.
type heldSlotDigest struct {
	digest  execution.SlotIdentityDigest
	members int
}

// compactTemplate is what a Plan generation's members share of their
// header: each Level's static fields and detect fingerprint, in Level
// order. Members whose Levels differ in any of them share another.
type compactTemplate struct {
	signature string
	levels    []packedLevel
	levelIDs  []uint32
	prints    []string
	members   int
}

// compactMember is one member's own part of its record and its entry's
// bookkeeping. Never changed once taken in, but for its life and its touch.
type compactMember struct {
	template       *compactTemplate
	series         compactDigest
	revision       uint64
	applyVersion   execution.ApplyVersion
	mutationDigest compactDigest
	lastEventTime  int64
	// times is each Level's LastProcessedEventTime and LastRealPointTime,
	// in the template's Level order.
	times       []int64
	pointCount  int
	points      []byte
	witness     [20]byte
	slot        execution.EvaluationTime
	usableUntil time.Time
	touched     time.Time
	cost        int64
	// sharded and openMember are what the member's latest lookup said of it
	// (StateCacheCell), openMember also its read back's.
	sharded, openMember bool
}

func digestBytes(digest string) (compactDigest, bool) {
	var out compactDigest
	if len(digest) != 64 {
		return out, false
	}
	if _, err := hex.Decode(out[:], []byte(digest)); err != nil || hex.EncodeToString(out[:]) != digest {
		return out, false
	}
	return out, true
}

// digest is the member's stored bytes' digest, as ExpectedValueDigest names
// it.
func (member *compactMember) digest() string {
	return hex.EncodeToString(member.witness[:])
}

// view is the member's record decoded, as decodeRuntimePacked decodes its
// bytes, under identity, the member's own: built anew each time, so a reader
// that changes it changes nothing kept.
func (member *compactMember) view(identity execution.StateKeyIdentity) (execution.RuntimeStateView, error) {
	template := member.template
	levels := make([]execution.RuntimeLevelStateView, len(template.levels))
	for index, level := range template.levels {
		levels[index] = execution.RuntimeLevelStateView{LevelID: level.Mutation.LevelID,
			GapReasonOriginSlot: level.Mutation.GapReasonOriginSlot, LevelStateCompatibility: level.Mutation.LevelStateCompatibility,
			HistoryCompleteness: level.Mutation.HistoryCompleteness, GapReasonCode: level.Mutation.GapReasonCode,
			WarmupRequirementRef: level.Mutation.WarmupRequirementRef, LastProcessedEventTime: member.times[2*index],
			LastRealPointTime: member.times[2*index+1]}
	}
	history, err := decodePackedHistory(member.points, template.levelIDs, template.prints, member.pointCount, identity.SeriesIdentityDigest, nil)
	if err != nil {
		return execution.RuntimeStateView{}, err
	}
	return execution.RuntimeStateView{Identity: identity, BlobRevision: member.revision, PersistedApplyVersion: member.applyVersion,
		PersistedMutationDigest: execution.MutationDigest(hex.EncodeToString(member.mutationDigest[:])),
		LastProcessedEventTime:  member.lastEventTime, Levels: levels, History: history}, nil
}

// frame is the member's record rebuilt under identity, as
// encodeRuntimePackedCounted frames it.
func (member *compactMember) frame(identity execution.StateKeyIdentity) ([]byte, error) {
	template := member.template
	header := packedHeader{Schema: executionStateSchemaV3, Identity: identity, BlobRevision: member.revision,
		ApplyVersion: member.applyVersion, MutationDigest: execution.MutationDigest(hex.EncodeToString(member.mutationDigest[:])),
		LastEventTime: member.lastEventTime, Levels: make([]packedLevel, len(template.levels)), PointCount: member.pointCount}
	for index, level := range template.levels {
		level.Mutation.LastProcessedEventTime, level.Mutation.LastRealPointTime = member.times[2*index], member.times[2*index+1]
		header.Levels[index] = level
	}
	headerBytes, err := json.Marshal(header)
	if err != nil {
		return nil, err
	}
	buffer := make([]byte, 0, len(headerBytes)+len(member.points)+packedFrameHeaderLen+binary.MaxVarintLen64)
	buffer = append(buffer, packedFrameMagic...)
	buffer = append(buffer, packedFrameSchemaV1, packedFrameCodecNone)
	buffer = appendUvarint(buffer, uint64(len(headerBytes)))
	buffer = append(buffer, headerBytes...)
	return append(buffer, member.points...), nil
}

// compactOf is the member raw holds, compact, when it rebuilds to raw and
// decodes to the view raw decodes to; otherwise the reason it is kept as its
// bytes. Built outside the cache's lock, on a template of its own: taking it
// in shares the Plan's template of the same signature and Slot digest
// (keepCompactLocked).
func compactOf(identity execution.StateKeyIdentity, raw []byte) (*compactMember, string) {
	member, declined := compactParsed(identity, raw, sha1.Sum(raw))
	if member == nil {
		return nil, declined
	}
	if declined := compactChecked(member, identity, raw); declined != "" {
		return nil, declined
	}
	return member, ""
}

// compactParsed is the member raw holds under identity, parsed and not yet
// checked to rebuild to raw: what compactOf checks, and what a value this
// process wrote is taken in as (writtenCompact). witness is raw's SHA-1. A
// frame whose header names another series than identity is unreadable here,
// as decoding it is.
func compactParsed(identity execution.StateKeyIdentity, raw []byte, witness [sha1.Size]byte) (*compactMember, string) {
	header, schema, points, err := parsePackedFrame(raw)
	if err != nil {
		return nil, StateCacheCompactUnreadable
	}
	return compactOfHeader(identity, header, schema, points, witness)
}

// compactOfHeader is the member a frame of header, schema and points holds
// under identity, not yet checked to rebuild to the frame: compactParsed's,
// of the header parsed from the bytes, and a value written's, of the header
// its encoder framed them from (packedParts). The second never went through
// the JSON the first did, and the two differ only where encoding/json
// changes a value: a string that is not valid UTF-8, written as U+FFFD. The
// Levels' strings are a template's, and the first value of every template
// is checked whole against its bytes, so a template JSON would change is
// found there (written_diverged); every other string of a header is a
// digest or an identity the contract checks. A free-text field added to the
// header outside the Levels needs a check of its own.
func compactOfHeader(identity execution.StateKeyIdentity, header packedHeader, schema byte, points []byte,
	witness [sha1.Size]byte) (*compactMember, string) {
	switch {
	case header.Schema != executionStateSchemaV3 || header.Identity != identity:
		return nil, StateCacheCompactUnreadable
	case schema != packedFrameSchemaV1 || len(header.LegacyRecordIDs) > 0:
		return nil, StateCacheCompactLegacyFrame
	case header.SeriesGuard != nil:
		return nil, StateCacheCompactSeriesGuard
	}
	series, seriesOK := digestBytes(string(identity.SeriesIdentityDigest))
	mutation, mutationOK := digestBytes(string(header.MutationDigest))
	if !seriesOK || !mutationOK {
		return nil, StateCacheCompactDigestShape
	}
	statics := make([]packedLevel, len(header.Levels))
	times := make([]int64, 2*len(header.Levels))
	for index, level := range header.Levels {
		times[2*index], times[2*index+1] = level.Mutation.LastProcessedEventTime, level.Mutation.LastRealPointTime
		level.Mutation.LastProcessedEventTime, level.Mutation.LastRealPointTime = 0, 0
		statics[index] = level
	}
	signature, err := json.Marshal(statics)
	if err != nil {
		return nil, StateCacheCompactUnreadable
	}
	template := &compactTemplate{signature: string(signature), levels: statics,
		levelIDs: make([]uint32, len(statics)), prints: make([]string, len(statics))}
	for index, level := range statics {
		template.levelIDs[index], template.prints[index] = level.Mutation.LevelID, level.DetectFingerprint
	}
	member := &compactMember{template: template, series: series, revision: header.BlobRevision, applyVersion: header.ApplyVersion,
		mutationDigest: mutation, lastEventTime: header.LastEventTime, times: times, pointCount: header.PointCount,
		points: append([]byte(nil), points...), witness: witness}
	member.cost = compactMemberOverhead + sizeClass(len(member.points)) + sizeClass(8*len(times))
	return member, ""
}

// compactChecked is "" when member rebuilds to raw and decodes to the view
// raw decodes to, and otherwise the reason it is not kept compact.
func compactChecked(member *compactMember, identity execution.StateKeyIdentity, raw []byte) string {
	if rebuilt, err := member.frame(identity); err != nil || !bytes.Equal(rebuilt, raw) {
		return StateCacheCompactRebuiltBytes
	}
	decoded, err := decodedForCompare(raw, identity)
	if err != nil {
		return StateCacheCompactUnreadable
	}
	if view, err := member.view(identity); err != nil || !reflect.DeepEqual(view, decoded) {
		return StateCacheCompactRebuiltView
	}
	return ""
}

// writtenCompact is the compact member a value this process wrote is kept
// as, nil to keep it as its bytes, and whether it was checked as a value
// read back is (014 next9 1, the second step). The bytes are the encoder's
// own, and entry.digest their SHA-1 as the write named it: the member is
// built from the header the encoder framed them from (parts, the third
// step), or parsed from them once where the write has no parts, and
// taken in unchecked - the frame not rebuilt, the view not decoded twice,
// the digest not hashed again - unless the
// process has found a defect of the compact form, the member's template is
// not yet held in its Plan's table, or the value is one of the
// writtenCheckEvery picked; those are checked, and a member the check
// builds otherwise, or declines, is a defect (writtenDiverged).
func (cache *stateCache) writtenCompact(entry stateCacheEntry, parts *packedParts) (*compactMember, bool) {
	witness, ok := witnessOf(entry.digest)
	if !ok || cache.writtenChecked.Load() {
		member, _ := compactOf(entry.identity, entry.raw)
		return member, true
	}
	var member *compactMember
	if parts != nil && parts.pointsAt <= len(entry.raw) {
		member, _ = compactOfHeader(entry.identity, parts.header, parts.schema, entry.raw[parts.pointsAt:], witness)
	} else {
		member, _ = compactParsed(entry.identity, entry.raw, witness)
	}
	if member == nil {
		return nil, true
	}
	if !writtenSampled(witness) && cache.templateHeld(entry.group, entry.identity, member.template.signature) {
		return member, false
	}
	checked, declined := compactOf(entry.identity, entry.raw)
	if checked != nil && reflect.DeepEqual(checked, member) {
		return checked, true
	}
	cache.writtenDiverged(entry.identity, divergedField(entry.identity, member, checked, declined))
	return checked, true
}

// witnessOf is a value's digest, as ExpectedValueDigest names it, as the
// bytes a compact member keeps; false for one of another shape.
func witnessOf(digest string) ([sha1.Size]byte, bool) {
	var witness [sha1.Size]byte
	if len(digest) != 2*sha1.Size {
		return witness, false
	}
	if _, err := hex.Decode(witness[:], []byte(digest)); err != nil {
		return witness, false
	}
	return witness, true
}

// templateHeld is whether the Plan generation of identity under group holds
// a template of signature: its first member was checked as it was taken in.
func (cache *stateCache) templateHeld(group execution.QueryGroupIdentity, identity execution.StateKeyIdentity,
	signature string) bool {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	plan := cache.compactPlans[compactPlanKey{group: group, plan: identity.Plan, generation: identity.StateGeneration}]
	return plan != nil && plan.templates[signature] != nil
}

// divergedField is where a member taken in unchecked parts from the one the
// check builds: the reason the check declined it, the digest, the first
// field of their views that differs, or the member alone.
func divergedField(identity execution.StateKeyIdentity, member, checked *compactMember, declined string) string {
	switch {
	case checked == nil:
		return declined
	case member.witness != checked.witness:
		return "witness"
	}
	held, heldErr := member.view(identity)
	want, wantErr := checked.view(identity)
	if heldErr == nil && wantErr == nil {
		if field := viewMismatch(held, want); field != "bytes" {
			return field
		}
	}
	return "member"
}

// writtenDiverged is a defect of the compact form found under identity, at
// field (written_diverged): counted, and the first kept for every preflight
// after it to hand on (writtenDivergedFirst); from it, every value kept
// compact is checked as it is taken in (writtenCompact), and every compact
// member is let go - each read back at its next lookup and taken in again
// checked. The members go once, at the first: none is taken in unchecked
// after it (applied).
func (cache *stateCache) writtenDiverged(identity execution.StateKeyIdentity, field string) {
	cache.compactDeclined[StateCacheCompactWrittenDiverged].Add(1)
	if !cache.writtenChecked.CompareAndSwap(false, true) {
		return
	}
	cache.diverged.Store(&execution.StateCacheMismatch{Plan: identity.Plan, Kind: StateCacheEntryCompact, Field: field})
	cache.mu.Lock()
	defer cache.mu.Unlock()
	for _, plan := range cache.compactPlans {
		for _, member := range plan.members {
			cache.departCompactLocked(plan, member, StateCacheDepartMismatch)
		}
	}
}

// writtenDivergedFirst is the first defect of the compact form found, nil
// before it: a copy, so a reader that changes it changes nothing kept.
func (cache *stateCache) writtenDivergedFirst() *execution.StateCacheMismatch {
	if cache == nil {
		return nil
	}
	first := cache.diverged.Load()
	if first == nil {
		return nil
	}
	copied := *first
	return &copied
}

// decodedForCompare is a framed record's view as its bytes hold it, before
// any segment extends it: what the State cache compares what it keeps with
// - a compact member as it is taken in, a value against the store's in the
// sampled round's check - and hands to no reader. Every view a reader gets
// is decodeRuntimeCovered's.
func decodedForCompare(raw []byte, identity execution.StateKeyIdentity) (execution.RuntimeStateView, error) {
	return decodeRuntimePacked(raw, identity)
}

// compactOfLocked is the series' compact member under group, and its Plan's
// table, when either is held.
func (cache *stateCache) compactOfLocked(group execution.QueryGroupIdentity, identity execution.StateKeyIdentity) (*compactPlan, *compactMember) {
	plan := cache.compactPlans[compactPlanKey{group: group, plan: identity.Plan, generation: identity.StateGeneration}]
	if plan == nil {
		return nil, nil
	}
	series, ok := digestBytes(string(identity.SeriesIdentityDigest))
	if !ok {
		return plan, nil
	}
	return plan, plan.members[series]
}

// judgeCompactLocked is the lookup word for a series with no entry of its
// bytes, by the rules of §4.3 over its compact member, and the member on a
// hit.
func (cache *stateCache) judgeCompactLocked(request execution.StatePreflightRequest, item execution.StatePreflightItem,
	group execution.QueryGroupIdentity) (string, *compactMember) {
	plan, member := cache.compactOfLocked(group, item.Identity)
	if member == nil {
		return StateCacheMissAbsent, nil
	}
	switch {
	case !cache.now().Before(member.usableUntil):
		cache.departCompactLocked(plan, member, StateCacheDepartExpired)
		return StateCacheMissExpired, nil
	case request.OwnerFence.IsZero() || plan.fence != request.OwnerFence:
		return StateCacheMissFence, nil
	case request.Contract.Slot.EvaluationTime <= member.slot:
		return StateCacheMissReplay, nil
	case plan.epoch != item.ApplyVersion.StateApplyEpoch || plan.segmentStart != request.Contract.ScheduleSegmentStart:
		return StateCacheMissActivation, nil
	}
	return StateCacheHit, member
}

// keepCompactLocked takes in a value compact - one read back, or one written
// (applied) - stamped as entry says, within the budget and the pool's room as
// any entry: what was kept of the series before goes, and a Plan table under
// another fence or activation goes whole - no read under this one is served
// what it holds (rules 1 and 6). A written value keeps what the lookups
// marked of what it replaces, as insertLocked's does, and its Plan's interval
// is read from the write before it under its key, or else from its write's
// retention, when the Plan's table has none. The member shares its Plan's template of the same signature and its
// Slot digest.
func (cache *stateCache) keepCompactLocked(entry stateCacheEntry, member *compactMember, room int64) {
	now := cache.now()
	member.slot, member.usableUntil, member.touched = entry.slot, entry.usableUntil, now
	if previous := cache.byKey[entry.key]; previous != nil {
		if !entry.readback && previous.group == entry.group {
			entry.sharded, entry.openMember = previous.sharded, previous.openMember
			if entry.interval == 0 && previous.written.Before(now) {
				entry.interval = now.Sub(previous.written)
			}
		}
		cache.removeLocked(previous)
	}
	// A written value with no write before it kept as bytes to read its
	// interval from - its Plan's values all kept compact, or rounds that left
	// it unwritten since - takes the one its write's retention names, so that
	// what no round reads any more is let go untouched two intervals on
	// (sweep), as a value kept as its bytes is.
	if entry.interval == 0 && !entry.readback {
		entry.interval = entry.planInterval
	}
	key := compactPlanKey{group: entry.group, plan: entry.identity.Plan, generation: entry.identity.StateGeneration}
	if plan := cache.compactPlans[key]; plan != nil {
		if old := plan.members[member.series]; old != nil {
			if !entry.readback {
				entry.sharded, entry.openMember = old.sharded, old.openMember
			}
			cache.removeCompactLocked(plan, old)
		}
		if plan.fence != entry.fence || plan.epoch != entry.epoch || plan.segmentStart != entry.segmentStart {
			for _, stale := range plan.members {
				cache.departCompactLocked(plan, stale, StateCacheDepartReleased)
			}
		}
	}
	member.sharded, member.openMember = entry.sharded, entry.openMember
	if !cache.admitLocked(entry.group, entry.slot, member.cost, false, true, min(cache.budget, room)) {
		return
	}
	group := cache.groupLocked(entry.group)
	group.read(entry.identity)
	plan := cache.compactPlans[key]
	if plan == nil {
		plan = &compactPlan{key: key, fence: entry.fence, epoch: entry.epoch, segmentStart: entry.segmentStart, interval: entry.interval,
			templates: map[string]*compactTemplate{}, members: map[compactDigest]*compactMember{},
			slotDigests: map[execution.SlotIdentityDigest]heldSlotDigest{}}
		cache.compactPlans[key] = plan
		group.compact[key] = plan
	} else if plan.interval == 0 {
		plan.interval = entry.interval
	}
	if template := plan.templates[member.template.signature]; template != nil {
		member.template = template
	} else {
		plan.templates[member.template.signature] = member.template
	}
	member.template.members++
	held, ok := plan.slotDigests[member.applyVersion.SlotDigest]
	if ok {
		member.applyVersion.SlotDigest = held.digest
	} else {
		held.digest = member.applyVersion.SlotDigest
		cache.compactSlotDigests++
	}
	held.members++
	plan.slotDigests[held.digest] = held
	plan.members[member.series] = member
	plan.bytes += member.cost
	group.bytes += member.cost
	cache.bytes += member.cost
	cache.entries[StateCacheEntryCompact]++
	cache.held.Store(cache.bytes)
}

// removeCompactLocked takes a compact member out and gives its charge back,
// its Plan's table and its group with it once they hold nothing.
func (cache *stateCache) removeCompactLocked(plan *compactPlan, member *compactMember) {
	if plan.members[member.series] != member {
		return
	}
	delete(plan.members, member.series)
	plan.bytes -= member.cost
	// The Slot digest it named goes with the last member naming it.
	if held, ok := plan.slotDigests[member.applyVersion.SlotDigest]; ok {
		held.members--
		if held.members > 0 {
			plan.slotDigests[held.digest] = held
		} else {
			delete(plan.slotDigests, held.digest)
			cache.compactSlotDigests--
		}
	}
	member.template.members--
	if member.template.members == 0 && plan.templates[member.template.signature] == member.template {
		delete(plan.templates, member.template.signature)
	}
	cache.bytes -= member.cost
	cache.entries[StateCacheEntryCompact]--
	cache.held.Store(cache.bytes)
	group := cache.groups[plan.key.group]
	if len(plan.members) == 0 {
		delete(cache.compactPlans, plan.key)
		if group != nil {
			delete(group.compact, plan.key)
		}
	}
	if group != nil {
		group.bytes -= member.cost
		if group.empty() {
			delete(cache.groups, plan.key.group)
		}
	}
}

// departCompactLocked takes a compact member out for reason, counted as a
// State entry's departure.
func (cache *stateCache) departCompactLocked(plan *compactPlan, member *compactMember, reason string) {
	cache.removeCompactLocked(plan, member)
	cache.stateDepartures[reason].Add(1)
}
