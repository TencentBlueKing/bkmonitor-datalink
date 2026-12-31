// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package worker

import (
	"slices"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
)

// queryAvailabilityEvidence folds the existing validated binding traversal.
// Duplicate consumers of a physical query do not change these set predicates.
// Aggregate PRIMARY facts and completion causes deliberately play no role.
type queryAvailabilityEvidence struct {
	// early is the events written early for each Plan's records of a
	// realtime period, as its primary queries said (noteEarlyEvents).
	early                 map[execution.PlanIdentity]planEarly
	primarySeen           bool
	primaryNotUnavailable bool
	available             bool
	primaryDelivered      bool
	nonBackendFailure     bool
	// reason is the first unavailable primary's own reason, and targets
	// what that query had asked for.
	reason  execution.ReasonCode
	targets *observability.RequestTargetsFacts
	// primaryEmptiedOutside says a primary query came back empty only
	// because every series it returned was withheld as outside the
	// monitoring target; primaryWithheldOtherwise that a primary query
	// withheld a series for any other reason, which leaves the claim
	// unproven.
	primaryEmptiedOutside    bool
	primaryWithheldOtherwise bool
	// primaryEmptiedIdentity says a primary query came back empty because
	// every series it returned was withheld as one the target's identity
	// could not read (target_key_missing); primaryWithheldNotIdentity that a
	// primary query withheld a series for any other reason, which leaves
	// the claim unproven. withheld, withheldOutside and withheldKeyMissing
	// add up the primary queries' counts, and identitySamples keeps a few.
	primaryEmptiedIdentity                        bool
	primaryWithheldNotIdentity                    bool
	withheld, withheldOutside, withheldKeyMissing uint64
	identitySamples                               []execution.IdentitySample
	// clock is the slowest primary query's budget and elapsed time.
	clock *execution.PhysicalQueryClock
	// sliced says the Slot is read in slices. A slice that holds no series
	// (emptySlice) is answered at once by a backend that answers none that
	// holds any: it says the Query Group can be read only where every other
	// slice was answered too (sliceUnanswered is one that was not, or was
	// left unread), and cannot where one was not, by the backend
	// (backendUnanswered).
	sliced, emptySlice, sliceUnanswered, backendUnanswered bool
	// sentLateTimeout says a primary query timed out after being sent late
	// (timedOutSentLate).
	sentLateTimeout bool
	// mayAnswer says a primary query failed for a reason a later read may
	// not meet, and refused that one failed for a reason it would.
	mayAnswer, refused bool
	// dependencyMayAnswer says a query for another input than the primary
	// failed for a reason a later read may not meet.
	dependencyMayAnswer bool
	// short says a primary query was answered short of what it should hold,
	// and unanswered that it was not and holds what came another way; a later
	// read may hold the rest (ProviderRouteFacts.AskAgain).
	short, unanswered bool
	// inPart says a primary query was answered in part
	// (execution.PhysicalQueryCompletion.AnsweredInPart).
	inPart bool
}

// roundMissed is whether a round whose primary was not answered is one to
// ask for again: a primary query of it may be answered later, and none was
// refused as it is written.
func (e queryAvailabilityEvidence) roundMissed() bool { return e.mayAnswer && !e.refused }

// noteFailure notes why a query was not answered, a slice's the attempt's
// window left unread among them: that one says nothing of the backend, and
// its series are as much not judged. A consumer set aside before its query was
// sent says nothing, unless the Slot had run out of time for it.
func (e *queryAvailabilityEvidence) noteFailure(binding execution.NamedInputBinding, physical execution.PhysicalQueryCompletion) {
	if physical.Completeness != execution.CompletenessUnavailable {
		return
	}
	attempts := physical.RouteFacts.Attempts
	if binding.Role != execution.InputRolePrimary {
		e.dependencyMayAnswer = e.dependencyMayAnswer || slices.ContainsFunc(attempts, execution.TransientAttempt)
		return
	}
	switch {
	case slices.ContainsFunc(attempts, execution.TransientAttempt),
		len(attempts) == 0 && binding.ReasonCode == execution.ReasonCode(contract.ReasonExecutionBudgetExhausted):
		e.mayAnswer = true
	case len(attempts) > 0:
		e.refused = true
	}
}

// observeSlices notes a slice's completion, before any query of it, and
// whether the Slot's window left it unread.
func (e *queryAvailabilityEvidence) observeSlices(unread bool) {
	e.sliced = true
	e.sliceUnanswered = e.sliceUnanswered || unread
}

// observeSentLate notes a primary query that timed out after being sent
// late.
func (e *queryAvailabilityEvidence) observeSentLate(binding execution.NamedInputBinding, sentLate bool) {
	if binding.Role == execution.InputRolePrimary && sentLate {
		e.sentLateTimeout = true
	}
}

func (e *queryAvailabilityEvidence) observe(binding execution.NamedInputBinding, physical execution.PhysicalQueryCompletion, streamed, sourceBackend bool) {
	e.noteFailure(binding, physical)
	if binding.Role != execution.InputRolePrimary {
		return
	}
	e.noteEarlyEvents(binding, physical)
	e.short = e.short || physical.RouteFacts.AskAgain == execution.AskAgainShort
	e.unanswered = e.unanswered || physical.RouteFacts.AskAgain == execution.AskAgainUnanswered
	e.inPart = e.inPart || physical.AnsweredInPart()
	e.primarySeen = true
	if physical.Clock != nil && (e.clock == nil || physical.Clock.ElapsedMillis > e.clock.ElapsedMillis) {
		clock := *physical.Clock
		e.clock = &clock
	}
	e.nonBackendFailure = e.nonBackendFailure || (physical.Completeness == execution.CompletenessUnavailable && !sourceBackend)
	emptySlice := e.sliced && physical.Completeness == execution.CompletenessFull && physical.Delivery.Series == 0
	if emptySlice {
		e.emptySlice = true
	} else {
		e.primaryNotUnavailable = e.primaryNotUnavailable || physical.Completeness != execution.CompletenessUnavailable
	}
	unanswered := e.sliced && physical.Completeness == execution.CompletenessUnavailable
	e.sliceUnanswered, e.backendUnanswered = e.sliceUnanswered || unanswered, e.backendUnanswered || unanswered && sourceBackend
	e.primaryDelivered = e.primaryDelivered || streamed
	if physical.Withheld > physical.WithheldOutsideTarget {
		e.primaryWithheldOtherwise = true
	} else if physical.Withheld > 0 && physical.DataState == execution.DataStateEmpty {
		e.primaryEmptiedOutside = true
	}
	if physical.Withheld > physical.WithheldKeyMissing {
		e.primaryWithheldNotIdentity = true
	} else if physical.Withheld > 0 && physical.DataState == execution.DataStateEmpty {
		e.primaryEmptiedIdentity = true
	}
	e.withheld += physical.Withheld
	e.withheldOutside += physical.WithheldOutsideTarget
	e.withheldKeyMissing += physical.WithheldKeyMissing
	for _, sample := range physical.IdentitySamples {
		if len(e.identitySamples) < execution.IdentitySamplesPerQuery {
			e.identitySamples = append(e.identitySamples, sample)
		}
	}
	if physical.Completeness == execution.CompletenessUnavailable && e.reason == "" {
		e.reason = execution.AttributedReason(binding.ReasonCode, binding.UnavailableAttribution)
		e.targets = physical.RouteFacts.RequestTargets
	}
	// FULL_EMPTY establishes availability too, even when a local consumer or
	// algorithm fails. PARTIAL needs actual usable data, not merely an empty
	// partial response. An UNAVAILABLE completion invalidates provisional data.
	e.available = e.available || physical.Completeness == execution.CompletenessFull && !emptySlice ||
		(physical.Completeness == execution.CompletenessPartial && streamed && binding.Disposition == execution.AccessAvailable)
}

func (e queryAvailabilityEvidence) availability() execution.QueryAvailability {
	if e.available || e.emptySlice && !e.sliceUnanswered {
		return execution.QueryAvailabilityAvailable
	}
	if e.primarySeen && !e.primaryNotUnavailable && !e.primaryDelivered && !e.nonBackendFailure && (!e.sliced || e.backendUnanswered) {
		return execution.QueryAvailabilityUnavailable
	}
	return execution.QueryAvailabilityUnknown
}

// emptiedByTarget says a FULL, EMPTY primary was empty because the target
// selected none of the data its queries returned.
func (e queryAvailabilityEvidence) emptiedByTarget(primary execution.PrimaryInputFact) bool {
	return primary.Completeness == execution.CompletenessFull && primary.DataState == execution.DataStateEmpty &&
		e.primaryEmptiedOutside && !e.primaryWithheldOtherwise
}

// emptiedByIdentity says a FULL, EMPTY primary was empty because every series
// its queries returned was one the target's identity could not read: data
// arrived and none of it built the target's key or passed its model gate.
func (e queryAvailabilityEvidence) emptiedByIdentity(primary execution.PrimaryInputFact) bool {
	return primary.Completeness == execution.CompletenessFull && primary.DataState == execution.DataStateEmpty &&
		e.primaryEmptiedIdentity && !e.primaryWithheldNotIdentity
}

// identityEvidence is what a round emptied by identity carries: the withheld
// counts by reason and the samples; nil for any other round.
func (e queryAvailabilityEvidence) identityEvidence(primary execution.PrimaryInputFact) *execution.IdentityEvidence {
	if !e.emptiedByIdentity(primary) {
		return nil
	}
	return &execution.IdentityEvidence{Withheld: e.withheld, OutsideTarget: e.withheldOutside, KeyMissing: e.withheldKeyMissing,
		Samples: append([]execution.IdentitySample(nil), e.identitySamples...)}
}

// quietWhenEmpty says a FULL, EMPTY primary is an event count of groups that
// came back with no group at all: none had an event in the range asked, the
// state an event stream spends most of its time in - quiet, not absent. An
// event count's primary is the requirement asked from earlier than its
// window (its provider lead); it counts groups when it requires identity
// columns beside the value. Nothing may have been withheld: a group the
// target turned away is the target's empty, and any other withholding
// leaves the answer unproven.
func (e queryAvailabilityEvidence) quietWhenEmpty(primary execution.PrimaryInputFact, requirements []execution.DataRequirement) bool {
	if primary.Completeness != execution.CompletenessFull || primary.DataState != execution.DataStateEmpty ||
		e.primaryEmptiedOutside || e.primaryWithheldOtherwise {
		return false
	}
	for _, requirement := range requirements {
		if requirement.Role == execution.InputRolePrimary && requirement.ProviderLeadSeconds > 0 && len(requirement.RequiredColumns) > 1 {
			return true
		}
	}
	return false
}

// labelFiltered gives the round's primary what its filter and its unfiltered
// witness say: whether it filters, what the witness answered, and whether
// its empty answer was filtered empty.
func (e queryAvailabilityEvidence) labelFiltered(primary *execution.PrimaryInputFact, requirements []execution.DataRequirement,
	bindings []execution.NamedInputBinding) {
	primary.WitnessData = witnessData(requirements, bindings)
	primary.ValueFiltered = valueFiltered(requirements)
	primary.FilteredWhenEmpty = e.filteredWhenEmpty(*primary, requirements)
}

// filteredWhenEmpty says a FULL, EMPTY primary whose expression filters its
// values (DataRequirement.ValueFiltered) was filtered empty: the round's
// unfiltered witness answered FULL with data (witnessData), so the data is
// there and no series passed the filter. A witness that answered anything
// else leaves the empty answer as it was - data that may be missing.
// Withholding rules as for quiet.
func (e queryAvailabilityEvidence) filteredWhenEmpty(primary execution.PrimaryInputFact, requirements []execution.DataRequirement) bool {
	if primary.Completeness != execution.CompletenessFull || primary.DataState != execution.DataStateEmpty ||
		e.primaryEmptiedOutside || e.primaryWithheldOtherwise || primary.WitnessData != execution.WitnessDataFull {
		return false
	}
	for _, requirement := range requirements {
		if requirement.Role == execution.InputRolePrimary && requirement.ValueFiltered {
			return true
		}
	}
	return false
}

// valueFiltered is whether the round's primary filters its values.
func valueFiltered(requirements []execution.DataRequirement) bool {
	for _, requirement := range requirements {
		if requirement.Role == execution.InputRolePrimary && requirement.ValueFiltered {
			return true
		}
	}
	return false
}

// witnessData is what the round's unfiltered witnesses answered
// (DataRequirement.UnfilteredWitness), matched to their bindings by
// requirement, the worst of several witnesses, WitnessNone when the round has
// none. One witness's bindings are its streamed series, FULL with data, and
// the completion's share, which never carries records - EMPTY for a FULL
// query that delivered its series streamed, UNKNOWN for one that failed
// (access completionBindings) - so a series streamed is DATA unless the
// query failed, and EMPTY is a FULL query that streamed none. A requirement
// marked a witness that reads a primary's own query is no witness - it
// carries the primary's filter - whatever marked it.
func witnessData(requirements []execution.DataRequirement, bindings []execution.NamedInputBinding) execution.WitnessData {
	primaryRefs := make(map[execution.LogicalQueryRef]struct{})
	for _, requirement := range requirements {
		if requirement.Role == execution.InputRolePrimary {
			primaryRefs[requirement.LogicalQueryRef] = struct{}{}
		}
	}
	rank := func(word execution.WitnessData) int { return slices.Index(execution.WitnessDataWords, word) }
	worst := execution.WitnessNone
	for _, requirement := range requirements {
		if _, own := primaryRefs[requirement.LogicalQueryRef]; !requirement.UnfilteredWitness ||
			requirement.Role != execution.InputRoleAlgorithmDependency || own {
			continue
		}
		bound, data, notFull := false, false, false
		for _, binding := range bindings {
			if binding.RequirementID != requirement.RequirementID {
				continue
			}
			bound = true
			switch {
			case binding.Completeness != execution.CompletenessFull:
				notFull = true
			case binding.DataState == execution.DataStateData:
				data = true
			}
		}
		word := execution.WitnessUnbound
		switch {
		case !bound:
		case notFull:
			word = execution.WitnessNotFull
		case data:
			word = execution.WitnessDataFull
		default:
			word = execution.WitnessEmpty
		}
		if worst == execution.WitnessNone || rank(word) < rank(worst) {
			worst = word
		}
	}
	return worst
}

// unfilledWhenEmpty says a FULL, EMPTY primary is a count its provider does
// not zero-fill (DataRequirement.UnfilledCounts): a log count whose groups
// are absent, not zero, while they have no document, so the empty answer
// cannot say whether a group was quiet or its data missing. Grouped or not:
// most ungrouped log counts come back with explicit zeros when quiet, which
// are points and never empty, but some come back with no series at all for
// a range with no document, and that empty is as ambiguous as a group's.
// Withholding rules as for quiet: a group the target turned away is the
// target's empty, and any other withholding leaves the answer unproven.
func (e queryAvailabilityEvidence) unfilledWhenEmpty(primary execution.PrimaryInputFact, requirements []execution.DataRequirement) bool {
	if primary.Completeness != execution.CompletenessFull || primary.DataState != execution.DataStateEmpty ||
		e.primaryEmptiedOutside || e.primaryWithheldOtherwise {
		return false
	}
	for _, requirement := range requirements {
		if requirement.Role == execution.InputRolePrimary && requirement.UnfilledCounts {
			return true
		}
	}
	return false
}

// unavailableReason is why the primary query was unavailable, when it was.
func (e queryAvailabilityEvidence) unavailableReason() execution.ReasonCode {
	if e.availability() != execution.QueryAvailabilityUnavailable {
		return ""
	}
	return e.reason
}

// unavailableTargets is what the query unavailableReason is about had asked
// for, on a round whose primary query was unavailable; nil on any other.
func (e queryAvailabilityEvidence) unavailableTargets() *observability.RequestTargetsFacts {
	if e.availability() != execution.QueryAvailabilityUnavailable {
		return nil
	}
	return e.targets
}

// unknownReason is why a primary query failed when the failure proved
// nothing about the backend: a timeout of a query sent late, and nothing
// else.
func (e queryAvailabilityEvidence) unknownReason() execution.ReasonCode {
	if e.availability() != execution.QueryAvailabilityUnknown || !e.sentLateTimeout {
		return ""
	}
	return execution.ReasonCode(contract.ReasonQueryTimeout)
}
