// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package uq

import (
	"errors"
	"slices"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

const (
	// partsWaitedRounds is how many rounds in a row a query is waited out in
	// before one is read in parts to see whether it is the query or its
	// storage: the third not answered takes the Query Group to its cooldown.
	partsWaitedRounds = 2
)

// partsSeen is what is known of a query that can be read in parts, cut or not:
// in how many rounds in a row it was last waited out read whole, with the end of
// the last one's window. merged
// is set once it was read whole again: cut after that, it is of the size its
// storage answers now and then, and is tried whole a day later at the earliest.
type partsSeen struct {
	used   time.Time
	waited int
	last   int64
	merged bool
}

// see is what is known of revision's query, and lets go of what is of those
// nobody reads any more. The reading's lock is held.
func (reading *partsReading) see(revision execution.QueryRevision, now time.Time) *partsSeen {
	seen := reading.seen[revision]
	if seen == nil {
		for other, of := range reading.seen {
			if now.Sub(of.used) > partsKeptUnread {
				delete(reading.seen, other)
			}
		}
		seen = &partsSeen{}
		reading.seen[revision] = seen
	}
	seen.used = now
	return seen
}

// waitedOut is whether a request, sent and ended then, was not answered for all
// the time it had: by the provider's word, or by waiting for it to the deadline
// for longer than it was sent late. One it was cut short by is not.
func waitedOut(completion execution.ProviderCompletion, err error, budget queryBudget, sent, ended time.Time) bool {
	sentLate := func(local time.Duration) bool {
		timing := attemptTiming(budget, sent, ended, local)
		return timing == nil || timing.SentLate()
	}
	if err != nil {
		var broken *bodyFailureError
		return errors.As(err, &broken) && broken.detail == execution.BodyRouteDetail(execution.TransportFailureTimeout) &&
			broken.timing != nil && !sentLate(time.Duration(broken.timing.LocalMillis)*time.Millisecond)
	}
	if completion.Completeness != execution.CompletenessUnavailable || len(completion.RouteFacts.Attempts) == 0 {
		return false
	}
	switch attempt := completion.RouteFacts.Attempts[0]; {
	case attempt.Rejection != nil && attempt.Rejection.Class == execution.RejectionClassStorageReadTimeout:
		return true
	case attempt.ReasonCode != execution.ReasonCode(contract.ReasonQueryTimeout):
		return false
	case attempt.HTTPStatus != 0:
		return true
	default:
		return attempt.Detail == execution.TransportRouteDetail(execution.TransportFailureTimeout) && !sentLate(0)
	}
}

// partsOf is what attempt, a formal read of all of a query's own points, may be
// read in parts by; false for one that is not or cannot.
func (client *Client) partsOf(attempt queryIdentity) (execution.HighestInParts, bool) {
	if client.parts == nil || !attempt.Primary || !attempt.Slice.IsZero() || !client.partsOfWindow(attempt) || carriesAPMApp(attempt.Spec) {
		return execution.HighestInParts{}, false
	}
	return execution.HighestInPartsOf(attempt.Spec.PlanFacts)
}

// noteWhole keeps how attempt's query read whole was last answered: waited out
// in partsWaitedRounds rounds in a row it is read in parts by the next one, on
// trial (partsCut.trial). A round waited out counts once, however often it is
// asked and by however many Query Groups; an answer starts the count again and
// ends a trial, and any other failure says nothing of the query's size.
func (client *Client) noteWhole(attempt queryIdentity, answered, waited bool) {
	of, can := client.partsOf(attempt)
	if !can || !answered && !waited {
		return
	}
	reading, revision, round := client.parts, attempt.Spec.PlanFacts.QueryRevision, attempt.Spec.LogicalWindow.End
	reading.mu.Lock()
	defer reading.mu.Unlock()
	seen := reading.see(revision, client.now())
	switch {
	case answered:
		seen.waited = 0
		if cut := reading.cuts[revision]; cut != nil && cut.trial != nil {
			delete(reading.cuts, revision)
		}
	case round <= seen.last || reading.cuts[revision] != nil:
	default:
		seen.waited, seen.last = seen.waited+1, round
	}
	if seen.waited < partsWaitedRounds {
		return
	}
	seen.waited = 0
	client.cutAnew(attempt, of).trial = &partsTrial{after: round}
}

// partsTrial is a query's reads in parts until one of them says that it, not
// its storage, is why it was waited out: those of later rounds than after.
type partsTrial struct {
	after int64
	again bool
}

// settleTrial ends the trial run was read on. Where the storage answers it, the
// query is too large and is read in parts from then on. Else it is the storage,
// and the query is read whole again - unless a single part had the time of the
// others too, which may be the one too large: the next round reads the others
// first.
func (client *Client) settleTrial(run *partsRun) {
	reading := client.parts
	reading.mu.Lock()
	defer reading.mu.Unlock()
	revision := run.attempt.Spec.PlanFacts.QueryRevision
	cut := reading.cuts[revision]
	switch {
	case run.cut.trial == nil || cut == nil || cut.trial != run.cut.trial || run.caller.Err() != nil:
	case run.storageAnswers():
		cut.trial = nil
	case len(run.waited) == 1 && run.fact.Read+1 < run.fact.Of && !cut.trial.again:
		cut.trial = &partsTrial{after: run.attempt.Spec.LogicalWindow.End, again: true}
	default:
		delete(reading.cuts, revision)
	}
}

// afterParts has the query read whole beside the round run answered in parts,
// where that is due.
func (client *Client) afterParts(run *partsRun) {
	if !run.attempt.Primary || run.fact.Read < run.fact.Of {
		return
	}
	client.parts.mu.Lock()
	defer client.parts.mu.Unlock()
	if cut := client.parts.cuts[run.attempt.Spec.PlanFacts.QueryRevision]; cut != nil && cut.trial == nil {
		client.tryWhole(run.attempt, cut)
	}
}

// storageAnswers is whether what was waited out of run was for its size: every
// part was answered, or one refused for its samples, or more were answered with
// series than waited out. One with none is answered by any storage, and one the
// round had no time for says nothing of it.
func (run *partsRun) storageAnswers() bool {
	return len(run.refused) > 0 || run.fact.Read == run.fact.Of || run.found > len(run.waited)
}

// tooLarge is the parts run shows to be: those refused for their samples, and
// where the storage answers the others those waited out, the one an earlier
// round had time for alone among them (slow) if this one had none for it.
func (cut *partsCut) tooLarge(run *partsRun, unread []queryPart) []queryPart {
	slow := cut.slow
	cut.slow = nil
	if !run.storageAnswers() {
		if len(run.waited) == 1 {
			cut.slow = &run.waited[0]
		}
		return nil
	}
	large := slices.Concat(run.refused, run.waited)
	if slow != nil && slices.ContainsFunc(unread, slow.same) {
		large = append(large, *slow)
	}
	return large
}

// readFirst has unread, the parts a round had no time for, read before the
// others by the next one, which would else have none for them again.
func (cut *partsCut) readFirst(unread []queryPart) {
	first := func(part queryPart) bool { return slices.ContainsFunc(unread, part.same) }
	var parts []queryPart
	for _, part := range cut.parts {
		if first(part) {
			parts = append(parts, part)
		}
	}
	cut.parts = append(parts, slices.DeleteFunc(cut.parts, first)...)
}
