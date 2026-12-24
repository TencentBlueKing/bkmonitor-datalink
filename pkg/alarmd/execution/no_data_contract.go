// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2025 Tencent. All rights reserved.
// Licensed under the MIT License.

package execution

import (
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"sort"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
)

// NoDataMemorySchema versions the stored no-data memory record.
//
// It is here from the first version rather than added when a second one is
// needed, because the version has to be readable from a record written before
// anyone knew a second version would exist. A record with no version field is
// not a version-1 record; it is a record whose shape has to be guessed.
type NoDataMemorySchema uint32

const (
	// NoDataMemorySchemaV1 stores per-group timestamps and nothing else, all of
	// them in one encoded value. This build still reads it and never writes it.
	NoDataMemorySchemaV1 NoDataMemorySchema = 1
	// NoDataMemorySchemaV2 stores one field per group beside a header field,
	// and is written as a delta.
	//
	// The change is not an optimisation. A whole memory in one value has a
	// largest size it may reach, and the set of groups a Plan remembers only
	// grows, so every Plan with enough groups eventually reaches it and stops
	// remembering anything - at the moment absence is being detected, which is
	// when each group's record grows by its first-absent time. One field per
	// group is the shape the platform's own Python cache has always had, and it
	// has no such ceiling.
	NoDataMemorySchemaV2 NoDataMemorySchema = 2
	// NoDataMemorySchemaV3 adds the two facts a limited tracking horizon needs:
	// per group when tracking of its absence stopped, and per Plan when the
	// history roster was exhausted by that stopping.
	//
	// They are stored rather than derived because deriving them would mean
	// comparing each group's first-absent time against the horizon in force
	// right now, and the horizon is a setting somebody changes. Raising it from
	// a day to a week would then reopen every absence that had already been
	// stopped, which is the one thing the ruling says must not happen. A record
	// of what was decided does not move when the rule that decided it moves.
	//
	// A v2 record read by this build has neither field, which reads as not yet
	// suppressed and not yet exhausted - correct, because no build that wrote a
	// v2 record had a horizon to stop anything with.
	NoDataMemorySchemaV3 NoDataMemorySchema = 3
	// NoDataMemorySchemaV4 changes nothing a record stores and one thing it
	// states: the memory digest no longer depends on the order of the groups
	// (decision-020 batch 8, 2.7, ruled 11-10). A v3 digest is taken over the
	// whole memory sorted by key, which a round that reads the memory in scan
	// segments cannot compute without holding every group; a v4 digest folds
	// each group's own digest into a sum that any order and any segmentation
	// reach alike (NoDataMemoryDigestAccumulator).
	//
	// Old records only have to decode. The store's guard compares the digest
	// of the header it read against the one it is handed, never recomputes a
	// stored digest, so a v1, v2 or v3 record is read as before and replaced
	// by a v4 one on its next write. There is no dual write and no migration.
	//
	// The upgrade has exactly two edges, both accepted when this was ruled:
	//
	//   - A Slot written by the old build and retried by the new one meets a
	//     record at its own apply version whose digest differs only because
	//     the algorithm did: one same_version_other_statement conflict
	//     (StateVersionConflictSameVersionOtherStatement), counted by the
	//     existing conflict counter, and the next round carries a newer apply
	//     version and passes.
	//   - It cannot be rolled back. A build that reads at most v3 meets a v4
	//     header as StateSchemaUnsupported (NoDataMemoryReadable), so every
	//     Plan the new build wrote has no no-data detection until the new build
	//     returns. The deployment it replaces runs alarmd as a shadow, so this is written for the
	//     final design rather than for a rollback.
	NoDataMemorySchemaV4 NoDataMemorySchema = 4
	// MaxSupportedNoDataMemorySchema is the newest record shape this build can
	// read. A record above it was written by a newer build than this one, which
	// happens during a rollback, and the rule for it is in NoDataMemoryReadable.
	MaxSupportedNoDataMemorySchema = NoDataMemorySchemaV4
	// WrittenNoDataMemorySchema is the one shape this build writes. Reading
	// four and writing one is the whole coexistence rule: a Plan whose record
	// is still v1, v2 or v3 is read from it and written to v4, and no build
	// ever writes two shapes so no reader has to merge them.
	WrittenNoDataMemorySchema = NoDataMemorySchemaV4
)

// NoDataMemoryReadable says whether this build may load and replace a stored
// no-data memory record of the given schema.
//
// An unreadable record is left exactly as it is: not loaded, not applied to,
// not cleared. That is the whole rollout rule in one sentence, and the reason
// it works is that the record holds timestamps rather than a count of rounds.
// A build that skips a Plan for a hundred rounds and then reads the record
// again derives the same absence duration a build that ran every one of those
// rounds would derive, because the duration comes from when the group was last
// seen and when it was first called absent - not from how many times anyone
// looked. Clearing the record instead would restart the clock and hide an
// outage that had been running the whole time; writing to it in a shape the
// writer does not understand would corrupt it for the build that does.
//
// Schema zero is not a record at all - it is the absence of one, which is the
// normal state before a Plan's first no-data round - so it reads as readable
// and loads as empty memory.
//
// One consequence, stated here so it is not mistaken for a defect later. When
// the pause ends and the record is readable again, a group that was absent
// throughout reports a duration that includes the pause, because the duration
// is measured from FirstAbsent and that is when the absence began. It is
// correct: the data really was missing for that whole span, and nobody was
// watching is not the same as nothing was wrong. Counting rounds instead would
// report the shorter number - the rounds that happened to run - which is the
// under-report this design exists to avoid.
func NoDataMemoryReadable(schema NoDataMemorySchema) bool {
	return schema <= MaxSupportedNoDataMemorySchema
}

// PlanNoDataMemoryUpdate is one round's whole statement about a Plan's no-data
// memory: the memory it now holds, and the record it read to get there.
//
// The delta and the digest are both derived from this, by the builder, and that
// is the point of passing it rather than passing them. They have to agree - the
// digest names the memory the delta results in - and nothing in the mutation
// can check that they do, because the mutation deliberately does not carry the
// memory. One input with two derived products cannot disagree; two inputs the
// caller fills in separately eventually do, and the disagreement is a memory
// that reads as already applied while holding something else.
type PlanNoDataMemoryUpdate struct {
	Identity PlanNoDataIdentity
	// GroupLimit is PlanNoDataMutation.GroupLimit, forwarded.
	GroupLimit uint32
	// DerivedFrom is which record Loaded and ExpectedMarkerRevision came out
	// of. See PlanNoDataMutation.DerivedFrom: it decides both whether the
	// expected revision means anything to the record being written and whether
	// the statement is a delta or the whole memory.
	DerivedFrom            NoDataRepresentation
	ExpectedMarkerRevision uint64
	// LoadedApplyVersion is the apply version of the record this round read,
	// zero when it read none. See PlanNoDataMutation.LoadedApplyVersion.
	LoadedApplyVersion ApplyVersion
	ApplyVersion       ApplyVersion
	ScheduleRevision   PlanScheduleRevision
	RosterVersion      string
	// PresentAsOf is the round this Plan last had data in: this round's time
	// when anything reported, and otherwise LoadedPresentAsOf carried forward.
	PresentAsOf int64
	// TrackingExhaustedAt is this round's Plan-level fact and
	// LoadedTrackingExhaustedAt the one the record held. The second is not
	// decoration: the builder refuses a round that clears the fact without data
	// having arrived, and that question cannot be asked without knowing what
	// was there before. See the checks in BuildPlanNoDataMutation.
	TrackingExhaustedAt       int64
	LoadedTrackingExhaustedAt int64
	// Memory is the whole memory after this round, in any order.
	Memory []NoDataGroupMemory
	// Loaded and LoadedPresentAsOf are the record this round read. Both are
	// needed: the delta is what changed in the stored values, and a group's
	// stored value depends on the record's present-as-of as well as on its own
	// timestamps, so a group can keep both its timestamps and still need
	// writing because the round it is being compressed against moved.
	Loaded            []NoDataGroupMemory
	LoadedPresentAsOf int64
}

// BuildPlanNoDataMutation derives one round's delta and the identity of the
// memory it results in.
//
// An empty delta is a legitimate mutation only in the sense that the caller
// should not send one: a round that changes nothing has nothing to write, and
// the caller checks that before building. It is not rejected here, because
// "the memory is already what this round would write" is a decision about
// whether to spend a mutation, not a property of the statement.
func BuildPlanNoDataMutation(update PlanNoDataMemoryUpdate) (PlanNoDataMutation, error) {
	memory, err := canonicalNoDataMemory(update.Memory)
	if err != nil {
		return PlanNoDataMutation{}, err
	}
	loaded, err := canonicalNoDataMemory(update.Loaded)
	if err != nil {
		return PlanNoDataMutation{}, fmt.Errorf("alarmd execution: loaded no-data memory is not storable: %w", err)
	}
	if update.PresentAsOf < 0 || update.LoadedPresentAsOf < 0 {
		return PlanNoDataMutation{}, errors.New("alarmd execution: no-data present-as-of must not be negative")
	}
	if update.TrackingExhaustedAt < 0 || update.LoadedTrackingExhaustedAt < 0 {
		return PlanNoDataMutation{}, errors.New(
			"alarmd execution: no-data tracking-exhausted-at must not be negative")
	}
	if update.TrackingExhaustedAt != 0 && len(memory) != 0 {
		// Exhausted means the roster was emptied by the horizon, and emptied is
		// the whole of what the fact says. A history roster expires by deleting
		// its groups, and an explicitly expected group is suppressed rather than
		// deleted and so never exhausts anything - which leaves no round that
		// legitimately states both.
		//
		// It follows that a round which finds groups must clear the fact, and
		// not only a round that saw data: a Plan whose roster was exhausted and
		// which then gains an explicit target has groups again while nothing has
		// reported. Clearing it there costs nothing, because with a non-empty
		// roster the fact has no reader - it exists to tell an emptied roster
		// from a Plan that never had groups, and that question is only asked
		// when the roster is empty. This refusal is what makes forgetting that
		// loud: the Plan's every write fails by name instead of the fact
		// quietly outliving what it described.
		return PlanNoDataMutation{}, fmt.Errorf(
			"alarmd execution: a Plan no-data memory exhausted at %d still holds %d groups",
			update.TrackingExhaustedAt, len(memory))
	}
	if update.LoadedTrackingExhaustedAt != 0 && update.TrackingExhaustedAt == 0 &&
		update.PresentAsOf <= update.LoadedPresentAsOf && len(memory) == 0 {
		// Raising the horizon must not revive what it stopped, and the Plan-level
		// fact is stopped the same way a group is. There are exactly two rounds
		// that legitimately clear it: one where data arrived, which moves the
		// round this Plan last had data in, and one where the roster has groups
		// again, which is where the check above requires it to be cleared and
		// where the fact has no reader left anyway. What remains - a memory
		// still empty, no data, and the fact gone - is a round that recomputed
		// it from a setting instead of reading what was decided.
		//
		// The group clause is not decoration. Without it this refusal and the
		// one above close on the same round: a Plan whose roster was exhausted
		// and which gains an explicit target has groups and no data, so keeping
		// the fact is refused there and clearing it was refused here, and the
		// Plan could never write again.
		return PlanNoDataMutation{}, fmt.Errorf(
			"alarmd execution: a Plan no-data memory exhausted at %d was cleared while still empty and "+
				"without data arriving (present-as-of stayed at %d)",
			update.LoadedTrackingExhaustedAt, update.PresentAsOf)
	}
	if update.PresentAsOf < update.LoadedPresentAsOf {
		// The Plan cannot have last had data earlier than the record already
		// says it did. A round that saw nothing carries the stored value
		// forward; one that moved it backwards would make every group stored
		// without an absence claim a last-seen time before the one it had.
		return PlanNoDataMutation{}, fmt.Errorf(
			"alarmd execution: no-data present-as-of %d is older than the record's %d",
			update.PresentAsOf, update.LoadedPresentAsOf)
	}
	for _, group := range memory {
		if group.LastSeen > update.PresentAsOf {
			// A group seen after the Plan last had data is not a memory anyone
			// can store: the round it names is the last-seen time of every
			// group stored without an absence, so a group ahead of it would
			// have to be written the long way to be written at all, and the
			// two would then disagree about when this Plan last reported.
			return PlanNoDataMutation{}, fmt.Errorf(
				"alarmd execution: no-data group %q was last seen at %d, after the Plan last had data at %d",
				group.GroupKey, group.LastSeen, update.PresentAsOf)
		}
	}
	if len(memory) > math.MaxUint32 {
		return PlanNoDataMutation{}, errors.New("alarmd execution: no-data memory holds more groups than can be counted")
	}
	mutation := PlanNoDataMutation{
		Identity:               update.Identity,
		SchemaVersion:          WrittenNoDataMemorySchema,
		DerivedFrom:            update.DerivedFrom,
		LoadedApplyVersion:     update.LoadedApplyVersion,
		ExpectedMarkerRevision: update.ExpectedMarkerRevision,
		ApplyVersion:           update.ApplyVersion,
		ScheduleRevision:       update.ScheduleRevision,
		RosterVersion:          update.RosterVersion,
		PresentAsOf:            update.PresentAsOf,
		TrackingExhaustedAt:    update.TrackingExhaustedAt,
		GroupCount:             uint32(len(memory)),
		GroupLimit:             update.GroupLimit,
	}
	if mutation.ReplacesWholeRecord() {
		// Nothing to take a difference against: no record was loaded, so the
		// statement carries every group and the store replaces what it holds.
		loaded = nil
	}
	mutation.Set, mutation.Del = noDataMemoryDelta(memory, update.PresentAsOf, loaded, update.LoadedPresentAsOf)
	memoryDigest, err := derivePlanNoDataMemoryDigest(mutation, memory)
	if err != nil {
		return PlanNoDataMutation{}, err
	}
	mutation.MemoryDigest = memoryDigest
	statement, err := derivePlanNoDataStatementDigest(mutation)
	if err != nil {
		return PlanNoDataMutation{}, err
	}
	mutation.MutationDigest = statement
	return mutation, nil
}

// ValidateDigest checks the whole payload the store was handed.
//
// The memory itself is not here and cannot be recomputed - that is the point of
// sending a delta - but it does not have to be: the statement digest covers the
// memory digest, so a payload whose memory digest was changed, or whose delta
// was, fails this. What the store cannot check is whether the memory digest is
// the digest of the memory the writer actually held; that is the writer's to
// get right, and the builder is the only thing that produces one.
func (mutation PlanNoDataMutation) ValidateDigest() error {
	if mutation.MutationDigest == "" || mutation.MemoryDigest == "" {
		return errors.New("alarmd execution: Plan no-data mutation is not canonical")
	}
	if err := mutation.validateStatement(); err != nil {
		return err
	}
	expected, err := derivePlanNoDataStatementDigest(mutation)
	if err != nil {
		return err
	}
	if mutation.MutationDigest != expected {
		return errors.New("alarmd execution: Plan no-data mutation digest does not match its payload")
	}
	return nil
}

// derivePlanNoDataStatementDigest is the identity of one write: everything on
// the wire, including the digest of the memory it claims to produce.
func derivePlanNoDataStatementDigest(mutation PlanNoDataMutation) (MutationDigest, error) {
	if err := mutation.validateStatement(); err != nil {
		return "", err
	}
	if mutation.MemoryDigest == "" {
		return "", errors.New("alarmd execution: Plan no-data mutation states no resulting memory")
	}
	// A whole record is stated by its memory digest and group count, not by
	// its groups: they are staged a segment at a time, some before the
	// statement exists (NoDataStaged), and the store proves the staged ones
	// fold to that digest before it puts them in place. A delta is stated by
	// its groups, which it carries whole.
	set := mutation.Set
	if mutation.ReplacesWholeRecord() {
		set = nil
	}
	digest, err := contract.DeriveCanonicalDigestV2("alarmd-plan-no-data-statement-v3", struct {
		Identity               PlanNoDataIdentity   `json:"identity"`
		SchemaVersion          NoDataMemorySchema   `json:"schema_version"`
		DerivedFrom            NoDataRepresentation `json:"derived_from"`
		ExpectedMarkerRevision uint64               `json:"expected_marker_revision"`
		LoadedApplyVersion     ApplyVersion         `json:"loaded_apply_version"`
		ApplyVersion           ApplyVersion         `json:"apply_version"`
		ScheduleRevision       PlanScheduleRevision `json:"schedule_revision"`
		RosterVersion          string               `json:"roster_version"`
		PresentAsOf            int64                `json:"present_as_of"`
		TrackingExhaustedAt    int64                `json:"tracking_exhausted_at"`
		MemoryDigest           MutationDigest       `json:"memory_digest"`
		GroupCount             uint32               `json:"group_count"`
		Set                    []NoDataGroupDelta   `json:"set"`
		Del                    []string             `json:"del"`
	}{
		mutation.Identity, mutation.SchemaVersion, mutation.DerivedFrom, mutation.ExpectedMarkerRevision,
		mutation.LoadedApplyVersion, mutation.ApplyVersion,
		mutation.ScheduleRevision, mutation.RosterVersion, mutation.PresentAsOf, mutation.TrackingExhaustedAt,
		mutation.MemoryDigest, mutation.GroupCount, set, mutation.Del,
	})
	if err != nil {
		return "", fmt.Errorf("alarmd execution: derive Plan no-data statement digest: %w", err)
	}
	return MutationDigest(digest), nil
}

func (mutation PlanNoDataMutation) validateStatement() error {
	if mutation.Identity.Plan.Validate() != nil || mutation.Identity.StateGeneration == "" ||
		mutation.ScheduleRevision == "" {
		return errors.New("alarmd execution: incomplete Plan no-data mutation")
	}
	if mutation.SchemaVersion != WrittenNoDataMemorySchema {
		return fmt.Errorf("alarmd execution: Plan no-data mutation schema %d is not writable by this build",
			mutation.SchemaVersion)
	}
	switch mutation.DerivedFrom {
	case NoDataRepresentationNone, NoDataRepresentationPerGroup, NoDataRepresentationSources:
	default:
		// Not defaulted to the per-group value. That default would make an
		// unset field mean "this is a delta against the stored record", which
		// is the one reading that silently drops groups, and it would make the
		// field's absence indistinguishable from a caller that meant it.
		return fmt.Errorf(
			"alarmd execution: Plan no-data mutation does not say which record it was derived from (%q)",
			mutation.DerivedFrom)
	}
	if mutation.ReplacesWholeRecord() && len(mutation.Del) != 0 {
		return errors.New(
			"alarmd execution: a Plan no-data mutation that replaces the record has nothing to delete from it")
	}
	// The loaded version goes with the record: a statement derived from one
	// names the version it read, and one derived from none names nothing. A
	// zero beside a named record would let the store's "did the record move
	// since the read" comparison pass on a value nobody read.
	if mutation.DerivedFrom == NoDataRepresentationNone {
		if mutation.LoadedApplyVersion != (ApplyVersion{}) {
			return errors.New("alarmd execution: a Plan no-data mutation derived from no record cannot name a loaded version")
		}
		if mutation.ExpectedMarkerRevision != 0 {
			return errors.New("alarmd execution: a Plan no-data mutation derived from no record cannot expect a revision")
		}
	} else {
		if err := mutation.LoadedApplyVersion.Validate(); err != nil {
			return fmt.Errorf("alarmd execution: a Plan no-data mutation derived from a record must name the version it read: %w", err)
		}
		// Every record found carries a revision of one or more; a statement
		// that read one and expects zero is the shape the store would apply as
		// a delta to a record it believes absent -- a per-group record written
		// holding only the groups that changed. Not reachable today, because
		// the decoders refuse a found record at revision zero, and refused
		// here so that it stays unreachable when they change.
		if mutation.ExpectedMarkerRevision == 0 {
			return errors.New("alarmd execution: a Plan no-data mutation derived from a record must expect its revision")
		}
	}
	if mutation.RosterVersion == "" {
		return errors.New("alarmd execution: Plan no-data mutation requires the roster version it was decided against")
	}
	if err := mutation.ApplyVersion.Validate(); err != nil {
		return err
	}
	if mutation.PresentAsOf < 0 {
		return errors.New("alarmd execution: no-data present-as-of must not be negative")
	}
	touched := make(map[string]struct{}, len(mutation.Set)+len(mutation.Del))
	previous := ""
	for index, group := range mutation.Set {
		if group.GroupKey == "" {
			return errors.New("alarmd execution: Plan no-data mutation group requires a key")
		}
		if index > 0 && group.GroupKey <= previous {
			return errors.New("alarmd execution: Plan no-data mutation groups are not in canonical order")
		}
		previous = group.GroupKey
		touched[group.GroupKey] = struct{}{}
		if group.Absent == nil {
			if mutation.PresentAsOf == 0 {
				return errors.New(
					"alarmd execution: a Plan that has never had data cannot store a group as present")
			}
			continue
		}
		if group.Absent.LastSeen < 0 || group.Absent.FirstAbsent < 0 {
			return errors.New("alarmd execution: Plan no-data mutation timestamps must not be negative")
		}
		if group.Absent.LastSeen == 0 && group.Absent.FirstAbsent == 0 {
			return errors.New("alarmd execution: Plan no-data mutation group remembers nothing and must be omitted")
		}
		if group.Absent.FirstAbsent == 0 && group.Absent.LastSeen == mutation.PresentAsOf {
			// Both encodings would read back the same, and two ways to say one
			// thing is two digests for one memory.
			return errors.New("alarmd execution: a group last seen in the present round must be stored as present")
		}

	}
	previous = ""
	for index, key := range mutation.Del {
		if key == "" {
			return errors.New("alarmd execution: Plan no-data mutation delete requires a key")
		}
		if index > 0 && key <= previous {
			return errors.New("alarmd execution: Plan no-data mutation deletes are not in canonical order")
		}
		previous = key
		if _, both := touched[key]; both {
			return fmt.Errorf("alarmd execution: Plan no-data mutation both writes and deletes group %q", key)
		}
	}
	if int(mutation.GroupCount) < len(mutation.Set) {
		return errors.New("alarmd execution: Plan no-data memory holds fewer groups than the mutation writes")
	}
	return nil
}

// noDataMemoryDelta is what changed in the stored values, not in the
// timestamps.
//
// The difference decides the whole representation. A group present in both
// rounds keeps the same stored value while its last-seen time advances with the
// Plan's, and writing it would be writing the same byte back once per group per
// round - which is the cost this change exists to remove. A group whose stored
// value changes is written whether or not its timestamps did.
func noDataMemoryDelta(
	memory []NoDataGroupMemory, presentAsOf int64, loaded []NoDataGroupMemory, loadedPresentAsOf int64,
) ([]NoDataGroupDelta, []string) {
	previous := make(map[string]NoDataGroupDelta, len(loaded))
	for _, group := range loaded {
		previous[group.GroupKey] = noDataGroupValue(group, loadedPresentAsOf)
	}
	var set []NoDataGroupDelta
	kept := make(map[string]struct{}, len(memory))
	for _, group := range memory {
		kept[group.GroupKey] = struct{}{}
		value := noDataGroupValue(group, presentAsOf)
		if before, stored := previous[group.GroupKey]; stored && sameNoDataGroupValue(before, value) {
			continue
		}
		set = append(set, value)
	}
	var deleted []string
	for _, group := range loaded {
		if _, still := kept[group.GroupKey]; !still {
			deleted = append(deleted, group.GroupKey)
		}
	}
	return set, deleted
}

// noDataGroupValue is how one group is stored against a given present-as-of.
//
// Present is the compressed form and it is only reachable for a group whose
// last-seen time is exactly the round being compressed against. Everything else
// - an absence, and equally a group the roster stopped expecting while it was
// present and which therefore kept an older last-seen - is written in full.
func noDataGroupValue(group NoDataGroupMemory, presentAsOf int64) NoDataGroupDelta {
	// Suppression joins the absence in the guard rather than riding on
	// FirstAbsent being set. A suppressed group always carries a first-absent
	// today, so the two conditions agree; spelling both means that if they ever
	// stop agreeing the group is written in full rather than compressed into
	// "present", which is the direction that loses the fact.
	if group.FirstAbsent == 0 && group.SuppressedAt == 0 && presentAsOf > 0 && group.LastSeen == presentAsOf {
		return NoDataGroupDelta{GroupKey: group.GroupKey}
	}
	return NoDataGroupDelta{
		GroupKey: group.GroupKey,
		Absent: &NoDataGroupAbsence{
			LastSeen: group.LastSeen, FirstAbsent: group.FirstAbsent, SuppressedAt: group.SuppressedAt,
		},
	}
}

func sameNoDataGroupValue(left, right NoDataGroupDelta) bool {
	if left.GroupKey != right.GroupKey {
		return false
	}
	if left.Absent == nil || right.Absent == nil {
		return left.Absent == nil && right.Absent == nil
	}
	return *left.Absent == *right.Absent
}

// canonicalNoDataMemory is a whole memory in the one order a digest may be
// taken over, with every group checked for storability.
func canonicalNoDataMemory(groups []NoDataGroupMemory) ([]NoDataGroupMemory, error) {
	canonical := append([]NoDataGroupMemory(nil), groups...)
	sort.Slice(canonical, func(left, right int) bool {
		return canonical[left].GroupKey < canonical[right].GroupKey
	})
	previous := ""
	for index, group := range canonical {
		if group.GroupKey == "" {
			return nil, errors.New("alarmd execution: Plan no-data mutation group requires a key")
		}
		if index > 0 && group.GroupKey == previous {
			return nil, errors.New("alarmd execution: duplicate Plan no-data mutation group")
		}
		previous = group.GroupKey
		if group.LastSeen < 0 || group.FirstAbsent < 0 {
			return nil, errors.New("alarmd execution: Plan no-data mutation timestamps must not be negative")
		}
		if group.LastSeen == 0 && group.FirstAbsent == 0 {
			return nil, errors.New("alarmd execution: Plan no-data mutation group remembers nothing and must be omitted")
		}
	}
	return canonical, nil
}

// derivePlanNoDataMemoryDigest is the identity of the memory a mutation results
// in.
//
// It covers the memory and the facts that make it that memory, and not the
// apply version: the store's idempotency check is the pair (apply version,
// digest), and a digest that already held the version could never answer the
// other question the pair is there for - whether two records with different
// versions hold the same memory. It does not cover the delta either, so two
// rounds reaching one memory from different records agree, which is what keeps
// a retry from reading as a conflict.
//
// The groups are folded one at a time (NoDataMemoryDigestAccumulator), so the
// same memory in any order has the same digest; memory is canonical here, so
// every group is folded once.
func derivePlanNoDataMemoryDigest(
	mutation PlanNoDataMutation, memory []NoDataGroupMemory,
) (MutationDigest, error) {
	var groups NoDataMemoryDigestAccumulator
	for _, group := range memory {
		if err := groups.Add(group); err != nil {
			return "", err
		}
	}
	return groups.MemoryDigest(mutation)
}

// NoDataMemoryDigestAccumulator folds a memory's groups into its digest one
// group at a time, in any order, so a round that reads the memory in segments
// can name the memory it results in without holding it (schema v4).
//
// Each group's digest is SHA-256 over an unambiguous encoding of the group,
// and the fold is their sum modulo 2^256. A sum and not an XOR: XOR is
// order-free too, but a group folded twice cancels out of it, so a scan that
// returned one field twice would digest as a memory without that group. A
// sum moves instead - which still makes the digest wrong, so each group must
// be added exactly once, and deduplicating is the caller's: the per-group
// judgement already judges each key once (nodata.PlanJudge), and the same
// deduplication is what feeds this. Two different memories collide only if
// their sums of SHA-256 values agree modulo 2^256. The groups are the
// platform's own records and the digest is an idempotency identity rather
// than a security boundary, so the generalised-birthday weakening of additive
// set hashes against a chosen-input adversary does not apply here.
type NoDataMemoryDigestAccumulator struct {
	// sum is the fold (contract.DigestSum256), shared with the roster
	// version, which folds its keys alike.
	sum    contract.DigestSum256
	groups uint64
	// lastSeen is the newest last-seen time folded and lastSeenKey its group,
	// for the one per-group check of BuildPlanNoDataMutation a statement
	// built from the fold still has to make (BuildPlanNoDataSegmentedMutation).
	lastSeen    int64
	lastSeenKey string
}

// noDataGroupDigestDomain separates a group's digest from every other SHA-256
// this build takes.
const noDataGroupDigestDomain = "alarmd-plan-no-data-memory-group-v1"

// Add folds one group in. A group a record could not store is refused with
// the message the canonical memory gives it.
func (accumulator *NoDataMemoryDigestAccumulator) Add(group NoDataGroupMemory) error {
	if group.GroupKey == "" {
		return errors.New("alarmd execution: Plan no-data mutation group requires a key")
	}
	if group.LastSeen < 0 || group.FirstAbsent < 0 {
		return errors.New("alarmd execution: Plan no-data mutation timestamps must not be negative")
	}
	if group.LastSeen == 0 && group.FirstAbsent == 0 {
		return errors.New("alarmd execution: Plan no-data mutation group remembers nothing and must be omitted")
	}
	// Length-prefixed key, then the three timestamps at fixed width: no two
	// groups encode alike.
	encoded := make([]byte, 0, len(noDataGroupDigestDomain)+1+binary.MaxVarintLen64+len(group.GroupKey)+24)
	encoded = append(encoded, noDataGroupDigestDomain...)
	encoded = append(encoded, 0)
	encoded = binary.AppendUvarint(encoded, uint64(len(group.GroupKey)))
	encoded = append(encoded, group.GroupKey...)
	encoded = binary.BigEndian.AppendUint64(encoded, uint64(group.LastSeen))
	encoded = binary.BigEndian.AppendUint64(encoded, uint64(group.FirstAbsent))
	encoded = binary.BigEndian.AppendUint64(encoded, uint64(group.SuppressedAt))
	accumulator.sum.Add(sha256.Sum256(encoded))
	accumulator.groups++
	if group.LastSeen > accumulator.lastSeen {
		accumulator.lastSeen, accumulator.lastSeenKey = group.LastSeen, group.GroupKey
	}
	return nil
}

// Groups is how many groups have been folded in.
func (accumulator *NoDataMemoryDigestAccumulator) Groups() uint64 {
	return accumulator.groups
}

// MemoryDigest is the digest of the memory folded so far, under the facts the
// mutation states. The mutation's group count has to be the number folded: a
// digest that named a different memory size than the statement carrying it
// would let the store answer "already applied" for a memory nobody held.
func (accumulator *NoDataMemoryDigestAccumulator) MemoryDigest(mutation PlanNoDataMutation) (MutationDigest, error) {
	if err := mutation.validateStatement(); err != nil {
		return "", err
	}
	if uint64(mutation.GroupCount) != accumulator.groups {
		return "", fmt.Errorf(
			"alarmd execution: the no-data memory digest folds %d groups and the mutation states %d",
			accumulator.groups, mutation.GroupCount)
	}
	digest, err := contract.DeriveCanonicalDigestV2("alarmd-plan-no-data-memory-v4", struct {
		Identity         PlanNoDataIdentity   `json:"identity"`
		SchemaVersion    NoDataMemorySchema   `json:"schema_version"`
		ScheduleRevision PlanScheduleRevision `json:"schedule_revision"`
		RosterVersion    string               `json:"roster_version"`
		PresentAsOf      int64                `json:"present_as_of"`
		// Every fact the record stores is covered here, the Plan-level ones
		// included. A stored field left out would let two records that differ
		// only in it carry one digest, and the store answers "already applied"
		// on a digest match - so the write that set the field would be dropped,
		// silently, on exactly the same-Slot retry the frozen horizon makes
		// routine.
		TrackingExhaustedAt int64  `json:"tracking_exhausted_at"`
		GroupCount          uint32 `json:"group_count"`
		Groups              string `json:"groups"`
	}{
		mutation.Identity, mutation.SchemaVersion, mutation.ScheduleRevision,
		mutation.RosterVersion, mutation.PresentAsOf, mutation.TrackingExhaustedAt,
		mutation.GroupCount, accumulator.sum.Hex(),
	})
	if err != nil {
		return "", fmt.Errorf("alarmd execution: derive Plan no-data memory digest: %w", err)
	}
	return MutationDigest(digest), nil
}
