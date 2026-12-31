// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2025 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package nodata

import (
	"fmt"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// SlotInput is one Slot's no-data evidence for one Plan, as the worker holds it
// before any of it has been turned into a decision.
//
// The series are their dimensions and nothing else. Absence is decided from
// which groups reported, never from what they reported: a group that sent a
// value this item would call anomalous is present, and a group that sent
// nothing is absent, and no value anywhere changes either.
type SlotInput struct {
	// CrossPiece is AbsenceInput.CrossPiece.
	CrossPiece     *CrossPieceTracking
	Plan           *contract.EvaluationPlanV2
	EvaluationTime int64
	PeriodSeconds  int64
	Completeness   execution.Completeness
	// Series is one entry per series the Slot saw, holding that series'
	// dimensions with values already as text.
	Series []map[string]string
	// KnownHosts is the set of "address|cloud" keys the CMDB index confirmed
	// for this business, for a target roster to be intersected with.
	KnownHosts map[string]struct{}
	// HostsResolved says KnownHosts is an answer about hosts rather than the
	// absence of one. It is false when this process has no host index, and
	// then an empty KnownHosts means "not known" rather than "none".
	HostsResolved bool
	// OutOfBusiness names the groups whose host resolved to another business.
	OutOfBusiness map[string]struct{}
	// TargetResolution is the worker's resolution of the Plan's target plan
	// this Slot. Nil for a Plan without one; nil for a Plan with one means
	// nothing resolved it, which is read as unavailable and never as empty.
	TargetResolution *TargetResolution
	// AnswerTruncated says a primary query of this Plan came back whole by
	// its own account but may have been cut: the query service returns at
	// most a fixed number of groups per terms level and drops the rest
	// without marking the answer (execution.ProviderTruncationFact). The
	// groups it returned are present; the ones it may have dropped are not
	// known absent.
	AnswerTruncated bool
	// RealtimeReadShort says the Plan's realtime channel could not be read
	// and its period, read from the query service, held fewer series than
	// the group has (execution.NoDataWithheldRealtimeReadShort): as with a
	// cut answer, the groups that are there are present and the rest are not
	// known absent.
	RealtimeReadShort bool
	Memory            map[string]GroupMemory
	// TrackingHorizonSeconds and TrackingExhaustedAt are the horizon in force
	// for this Plan and the Plan-level fact the record held. They are carried
	// rather than derived: the horizon lives in the Plan the catalog froze and
	// the fact lives in the memory, and this seam is where the two meet.
	TrackingHorizonSeconds int64
	TrackingExhaustedAt    int64
	// ManualCloses are the absences a user closed by hand (decision-024),
	// applied to Memory before anything is derived from it. Nil when the
	// strategy has none.
	ManualCloses *ManualCloses
}

// SlotOutcome says what happened to one no-data Plan in one Slot. Every Plan
// that detects no-data and did not error lands on exactly one of the three
// named outcomes every Slot, and that is the point: a round in which absence
// was not judged has to say so by name.
//
// It cannot be folded into the verdicts. A round skipped for budget looks
// exactly like a round whose query was not complete if both arrive as
// UNAVAILABLE - and they are not the same thing at all. A history roster only
// grows, so a Plan whose synthetic series do not fit the Slot's remaining
// mutation budget does not fit next round either: that is a permanent stop
// wearing the shape of a transient one, and the only thing that tells them
// apart is a name.
type SlotOutcome string

const (
	// OutcomeNone is the zero outcome: no no-data round happened for this Plan.
	// Either the Plan does not detect no-data at all, or the seam refused it and
	// returned an error. It is not one of the three buckets - a caller reading
	// it as a bucket would be counting refusals as rounds - and a caller must
	// check the error before reading the outcome.
	//
	// The refusing case is meant to be unreachable for a compiled Plan: the
	// catalog withholds a Plan whose roster ClassifyRoster refuses, and the seam
	// calls that same function rather than deriving the class a second time, so
	// the two locks cannot disagree. The seam still refuses rather than guess,
	// because a lock that trusts the other lock is one lock.
	OutcomeNone SlotOutcome = ""
	// OutcomeEvaluated means absence was judged this Slot.
	OutcomeEvaluated SlotOutcome = "EVALUATED"
	// OutcomeSkippedQueryNotFull means the Slot did not see the whole period,
	// so absence is not evidence and no absence was judged. The groups that
	// did arrive are judged present and remembered (A1).
	OutcomeSkippedQueryNotFull SlotOutcome = "SKIPPED_QUERY_NOT_FULL"
	// OutcomeSkippedSlotBudget means the Slot could not carry this Plan's
	// no-data work. The evaluation never produces it - the budget is the
	// worker's fact, not this package's - and it is named here so that both
	// skips are read from one list.
	OutcomeSkippedSlotBudget SlotOutcome = "SKIPPED_SLOT_BUDGET"
	// OutcomeSkippedMemoryUnreadable means the Plan's stored memory was written
	// in a schema this build does not understand, which happens on a rollback.
	// The record is not loaded, not applied to and not cleared, and only this
	// Plan's no-data detection pauses.
	//
	// It is a bucket rather than an error because of how often it happens when
	// it happens at all: during a rollback it is every no-data Plan, every
	// round, for as long as the rollback lasts. An error would fail the Plan's
	// whole evaluation and take its threshold detection down with it - over a
	// no-data record nobody was asking about.
	//
	// Resuming is correct because the record holds timestamps. However many
	// rounds were skipped, the absence duration comes back from when the group
	// was last seen and first called absent, not from a count of rounds that
	// did not run.
	OutcomeSkippedMemoryUnreadable SlotOutcome = "SKIPPED_MEMORY_UNREADABLE"
	// OutcomeSkippedHostsUnresolved means the item's expected set is a host
	// target and this process has no host index to resolve it against.
	//
	// It is a skip rather than an empty roster because the two are opposite
	// answers wearing one shape. A target that resolves to no host is a real,
	// empty expected set and the item then speaks about itself; a target that
	// could not be resolved is not known to be empty, and treating it as empty
	// sends a no-data alert under the whole-item identity while the item's own
	// host groups keep their absences open with nothing left that would ever
	// close them. Nothing is judged, nothing is remembered and no series is
	// produced, so the round leaves no trace but its name. That includes the
	// groups that arrived: whether a host's group is remembered or forgotten,
	// and whether a stopped absence on it recovers, depends on the business
	// the index holds it under (A6), and without the index that is not known.
	OutcomeSkippedHostsUnresolved SlotOutcome = "SKIPPED_HOSTS_UNRESOLVED"
	// OutcomeSkippedDerivationFailed means this Plan's no-data round could not
	// be worked out at all: its memory was not loaded, its Slot could not be
	// turned into the inputs the evaluation takes, or the evaluation refused
	// them. The evaluation never produces it -- these are the caller's own
	// failures -- and it is named here so that all of them are read from one
	// list.
	OutcomeSkippedDerivationFailed SlotOutcome = "SKIPPED_DERIVATION_FAILED"
	// OutcomeSkippedTargetSelectorUnavailable means the item's expected set
	// is a target plan and at least one of its dynamic selectors could not be
	// resolved this Slot - or nothing resolved it at all. The members that did
	// resolve still admit the ordinary detection's records; only absence is
	// not judged, because "not in the set" and "the set is not known" are
	// opposite answers wearing one shape, and judging on the second would
	// close absences and open new ones over a cache that merely blinked.
	// The groups that did arrive are judged present and remembered (A1):
	// their records were admitted as members that did resolve.
	OutcomeSkippedTargetSelectorUnavailable SlotOutcome = "SKIPPED_TARGET_SELECTOR_UNAVAILABLE"
	// OutcomeSkippedTargetMembersDropped means every selector answered but
	// some members failed validation and were dropped. The kept members admit
	// records as usual; absence is not judged because a roster missing the
	// dropped members would read their silence as departure and close their
	// absences. The groups that did arrive are judged present and remembered
	// (A1). It is named apart from the unavailable case so that one
	// long-malformed member cannot quietly hold a Plan's no-data detection
	// down under a reason that looks like an outage.
	OutcomeSkippedTargetMembersDropped SlotOutcome = "SKIPPED_TARGET_MEMBERS_DROPPED"
	// OutcomeSkippedOutputFailed means the round was decided and its verdicts
	// could not be turned into the series the ordinary evaluation reads.
	//
	// It is separate from a failed derivation because the two send a reader to
	// different places: nothing was decided in the first, and something was
	// decided and could not be said in the second -- which is the one that
	// leaves a group's absence known to this process and to nobody else.
	OutcomeSkippedOutputFailed SlotOutcome = "SKIPPED_OUTPUT_FAILED"
	// OutcomeSkippedAnswerTruncated means the Plan's query answered in full
	// by its own account, but the answer may have been cut at the query
	// service's group cap. A group missing from it may be one the cap
	// dropped, so absence is not evidence: judged anyway, every dropped
	// group would read as gone, raise or keep open its absence, and recover
	// when the cut moved elsewhere. No absence is judged; the groups that
	// did arrive are judged present and remembered (A1), or a strategy at the
	// cap would never recover any. It is named apart from SKIPPED_QUERY_NOT_FULL because it
	// does not clear next round: it lasts as long as the groups stay at the
	// cap, which is the strategy's size, not a blip.
	OutcomeSkippedAnswerTruncated SlotOutcome = "SKIPPED_ANSWER_TRUNCATED"
	// OutcomeSkippedRealtimeChannelPending means the Plan reads a realtime
	// input whose channel has not taken effect for its item, or could not be
	// read (execution.ProviderRouteFacts.NoDataWithheld): its points are
	// judged as ever, and nothing of its no-data is - no absence judged, no
	// group judged present, its memory neither moved on nor cleared, an
	// absence open before left open and not said again - until the channel
	// takes effect (016 section 5.4).
	OutcomeSkippedRealtimeChannelPending SlotOutcome = "SKIPPED_REALTIME_CHANNEL_PENDING"
	// OutcomeSkippedRealtimeReadShort means the Plan's realtime channel could
	// not be read and the query service held fewer series of the period than
	// the group has: no absence is judged, and the groups that are there are
	// judged present and remembered, as for a cut answer. For five periods of
	// an outage at most; the period is asked for again (016 B17).
	OutcomeSkippedRealtimeReadShort SlotOutcome = "SKIPPED_REALTIME_READ_SHORT"
	// OutcomeSkippedPieceUnsupported means the Plan is a piece of a split
	// strategy and this worker does not judge absence across its pieces -
	// one not cut by series hash, or a worker without the store of the
	// pieces' records (016 B9 6.2): a group may have series in pieces this
	// one does not see, so a piece alone cannot say it is absent, and the
	// whole item never can. Its points are judged; nothing of its no-data is
	// - no group judged absent or present, its memory left as it was. The
	// Leader places such a piece only on a worker declaring
	// ownership.CapabilityCrossPieceNoData; this is what a worker that does
	// not declare it reads where one is placed on it all the same - by a
	// Leader of a build before the placement, or in the round between a
	// strategy turning no-data on and the placement moving its piece off.
	OutcomeSkippedPieceUnsupported SlotOutcome = "SKIPPED_PIECE_UNSUPPORTED"
)

// SlotOutcomes is every outcome a Plan that detects no-data can land on, for a
// partition to pre-create and for a reader to bound the family by.
var SlotOutcomes = []SlotOutcome{
	OutcomeEvaluated, OutcomeSkippedQueryNotFull, OutcomeSkippedSlotBudget, OutcomeSkippedMemoryUnreadable,
	OutcomeSkippedHostsUnresolved, OutcomeSkippedTargetSelectorUnavailable, OutcomeSkippedTargetMembersDropped,
	OutcomeSkippedDerivationFailed, OutcomeSkippedOutputFailed, OutcomeSkippedAnswerTruncated,
	OutcomeSkippedRealtimeChannelPending, OutcomeSkippedRealtimeReadShort, OutcomeSkippedPieceUnsupported,
}

// TargetResolutionState is what the worker's resolution of a target plan
// amounted to for one Slot, as far as absence is concerned.
type TargetResolutionState string

const (
	// TargetResolutionComplete: every selector answered and every member
	// validated; the members are the expected set.
	TargetResolutionComplete TargetResolutionState = "COMPLETE"
	// TargetResolutionIncomplete: every selector answered but members were
	// dropped in validation; the set is a lower bound, not the roster.
	TargetResolutionIncomplete TargetResolutionState = "INCOMPLETE"
	// TargetResolutionUnavailable: at least one selector could not be
	// resolved; the set is not known.
	TargetResolutionUnavailable TargetResolutionState = "UNAVAILABLE"
)

// TargetResolution is the worker's resolution of a target plan for one Slot,
// reduced to what absence reads: the state and, when complete, the member
// keys. It is the same resolution the admission filter read for the Slot's
// records; this package never derives one of its own.
type TargetResolution struct {
	State   TargetResolutionState
	Members []string
}

// EvaluateSlot turns one Slot's evidence into the no-data decision for it.
//
// It is the seam the worker calls: everything above it is state and wiring,
// everything below it is the projection, the roster and the absence rules. It
// reads no clock, no store and no CMDB index, so a Slot that is retried reaches
// the same decision from the same evidence - which is the property the whole
// evaluation is built on, and the one that stops being true the moment any of
// this is decided inside the worker instead.
//
// A Plan that does not detect no-data returns the zero result and no error. The
// caller does not have to ask twice, and a Plan that gains the section later
// starts being evaluated without the caller changing.
//
// The outcome says whether absence was judged. A Slot that did not see the
// whole period, whose answer may have been cut, or whose target plan did not
// resolve in full, still produces a result -
// every expected group that did not arrive is UNAVAILABLE with its memory
// untouched, and the ones that arrived are judged present - and the outcome is
// what distinguishes that from a round that judged and found nothing absent.
func EvaluateSlot(input SlotInput) (AbsenceResult, SlotOutcome, error) {
	judge, outcome, err := newSlotJudge(input)
	if err != nil || judge == nil {
		return AbsenceResult{}, outcome, err
	}
	result, err := judgeAbsenceResult(judge, input.Memory, memoryKeys(input.Memory))
	if err != nil {
		return AbsenceResult{}, OutcomeNone, err
	}
	return result, outcome, nil
}

// newSlotJudge settles everything about one Slot's round that is known before
// its memory is read, and returns the judgement to feed the memory to. A nil
// judgement is a round that judges nothing, under the outcome returned with
// it. input.Memory is not read.
func newSlotJudge(input SlotInput) (*absenceJudge, SlotOutcome, error) {
	return newSlotJudgeWith(input, nil)
}

// newSlotJudgeWith is newSlotJudge over a present set the caller kept as the
// Slot's series landed, in place of input.Series; nil projects input.Series.
func newSlotJudgeWith(input SlotInput, kept *PresentSet) (*absenceJudge, SlotOutcome, error) {
	if input.Plan == nil || input.Plan.NoData == nil {
		return nil, OutcomeNone, nil
	}
	config := input.Plan.NoData
	class, err := ClassifyTarget(input.Plan.TargetScope, input.Plan.TargetPlan, config.AggDimension)
	if err != nil {
		return nil, OutcomeNone, err
	}
	var members []string
	// targetSkip names a target plan this Slot did not resolve in full. Its
	// round judges no absence, and still judges the groups that arrived
	// (A1): the admission filter let their records in only as members that
	// did resolve, and a target plan's groups are never asked about their
	// business (HostCandidates names no host for it), so nothing a complete
	// resolution would add changes what is said about them. The silent
	// members, and the ones outside what resolved, are left as loaded.
	targetSkip := OutcomeNone
	if class.Source == RosterTargetPlan {
		// The dependency check comes before anything is judged, and it is
		// made whether or not the Slot saw a series: a round with no series
		// under an unavailable selector is the one round that must not be
		// read as "everything is absent".
		switch {
		case input.TargetResolution == nil:
			targetSkip = OutcomeSkippedTargetSelectorUnavailable
		case input.TargetResolution.State == TargetResolutionUnavailable:
			targetSkip = OutcomeSkippedTargetSelectorUnavailable
			members = input.TargetResolution.Members
		case input.TargetResolution.State == TargetResolutionIncomplete:
			targetSkip = OutcomeSkippedTargetMembersDropped
			members = input.TargetResolution.Members
		case input.TargetResolution.State == TargetResolutionComplete:
			members = input.TargetResolution.Members
		default:
			return nil, OutcomeNone, fmt.Errorf("alarmd nodata: unknown target resolution state %q", input.TargetResolution.State)
		}
	}
	if class.Source == RosterTargetStatic && !input.HostsResolved {
		// The expected set is a host target and this process cannot resolve
		// hosts. Building the roster anyway would intersect the target with an
		// empty index and produce an empty expected set, which every rule
		// below reads as "this item expects nothing" -- the one reading that
		// is certainly wrong here. The classes that do not look at hosts are
		// untouched: a history roster comes out of the memory and a whole-item
		// one expects nothing by design, and neither becomes less true because
		// the index is cold.
		return nil, OutcomeSkippedHostsUnresolved, nil
	}
	var present map[string]uint8
	tally := ProjectionTally{}
	if kept != nil {
		if err := kept.claim(config.AggDimension); err != nil {
			return nil, OutcomeNone, err
		}
		present, tally.Dropped = kept.keys, kept.dropped
	} else {
		tally = ProjectSeries(input.Series, config.AggDimension)
	}
	// A history roster is derived from the memory as it is fed, after the
	// manual closes - a closed group has to be gone from it by then, and
	// closing one never moves its last-seen time, which is what the history
	// roster reads. Every other expected set reads no memory and is built
	// here.
	roster := Roster{Source: RosterHistory}
	if class.Source != RosterHistory {
		if roster, err = BuildRoster(RosterRequest{
			AggDimension:  config.AggDimension,
			Scope:         input.Plan.TargetScope,
			Plan:          input.Plan.TargetPlan,
			TargetMembers: members,
			KnownHosts:    input.KnownHosts,
		}); err != nil {
			return nil, OutcomeNone, err
		}
	}
	// None of the four below judges absence; all still judge the groups
	// that arrived (A1). A target that did not resolve in full is named
	// first: the expected set could not be built whatever the answer was.
	// An answer that is not full is named as such, which is the stronger
	// statement; truncated is the answer that says it is full and may not be.
	outcome := OutcomeEvaluated
	switch {
	case targetSkip != OutcomeNone:
		outcome = targetSkip
	case input.Completeness != execution.CompletenessFull:
		outcome = OutcomeSkippedQueryNotFull
	case input.AnswerTruncated:
		outcome = OutcomeSkippedAnswerTruncated
	case input.RealtimeReadShort:
		outcome = OutcomeSkippedRealtimeReadShort
	}
	judge := newAbsenceJudgeOver(AbsenceInput{
		EvaluationTime:         input.EvaluationTime,
		PeriodSeconds:          input.PeriodSeconds,
		Completeness:           input.Completeness,
		Present:                tally.Groups,
		Dropped:                tally.Dropped,
		Roster:                 roster,
		OutOfBusiness:          input.OutOfBusiness,
		TrackingHorizonSeconds: input.TrackingHorizonSeconds,
		TrackingExhaustedAt:    input.TrackingExhaustedAt,
		RecoveryDisabled:       config.RecoveryDisabled,
		AnswerTruncated:        input.AnswerTruncated || input.RealtimeReadShort,
		RosterUnresolved:       targetSkip != OutcomeNone,
		CrossPiece:             input.CrossPiece,
	}, class.Source == RosterHistory, input.ManualCloses, present)
	return judge, outcome, nil
}
