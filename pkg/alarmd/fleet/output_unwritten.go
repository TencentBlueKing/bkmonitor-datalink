// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package fleet

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	model "github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/ownership"
)

// Events this replica decided and cannot write, for a reason that is the
// output's and not the event's: a broker down, an account refused, a topic
// that is not there, a disk full, brokers too old for the standard event.
//
// Each such object already has a row that says its last round's failure. What
// no row says is the deployment's side of it: that alerts are not going out,
// since when, and whose. Which rounds are judged again once the output is back
// is the scheduler's and the worker's to decide, and missed_rounds_total says
// what became of each. An event the sink refuses for what is in it
// (client_rejected) is not here: it is its strategy's, on its row and counted
// by output_events_rejected_total, and the others go out.

// OutputUnwrittenStanding is how long events must have gone unwritten before
// the replica says so: a partition changing leader, or a broker restarted, is
// over before.
const OutputUnwrittenStanding = 3 * time.Minute

// outputUnwrittenNamed is how many strategies a cause names.
const outputUnwrittenNamed = 8

// OutputUnwrittenCauses is what an unwritten event's cause can be, the
// metrics' label set: every kind of output failure that is not the event's.
var OutputUnwrittenCauses = slices.DeleteFunc(slices.Clone(observability.OutputFailureKinds),
	func(kind string) bool { return kind == observability.OutputFailureClientRejected })

// OutputUnwrittenFacts is one cause a replica cannot write its events for.
// Since is the first of the failures that have not passed; Text what the latest
// said, and Format the wire format it was of.
type OutputUnwrittenFacts struct {
	Cause      string        `json:"cause"`
	Objects    int           `json:"objects"`
	Since      time.Time     `json:"since"`
	LastAt     time.Time     `json:"last_at"`
	Text       string        `json:"text,omitempty"`
	Format     string        `json:"format,omitempty"`
	Strategies []StrategyRef `json:"strategies,omitempty"`
	// StrategiesTotal is how many strategies there are of those named.
	StrategiesTotal int `json:"strategies_total"`
}

// unwrittenOutput is one object's failure to write its events of one wire
// format, from the first write that failed until its rounds write them again.
// Each format is written to its own topic, so one says nothing of another.
type unwrittenOutput struct {
	since, failedAt time.Time
	kind, text      string
	// strategies is those the failures were of, and when each last failed or was
	// evaluated.
	strategies map[StrategyRef]time.Time
	// The attempt under way: whether a write of the round's failed, one was
	// acknowledged, and its Slot was completed.
	failed, wrote, completed bool
	// movedOn says a round since the failure completed and none of its writes
	// failed. It may have had nothing to write, so alone it does not say the
	// output is back.
	movedOn bool
}

// outputStrategyGone is how long a strategy goes without an evaluation, its
// object's others evaluated, before it is taken for deleted, disabled or edited
// onto another object. One evaluated less often than that says its failure
// again at its next round.
const outputStrategyGone = 24 * time.Hour

// noteOutputFailed records a write that failed as failure says. Called with
// the lock held.
func (tracker *Tracker) noteOutputFailed(state *queryGroupState, failure FailureRef, observation observability.Observation, trace observability.TraceFields, at time.Time) {
	kind := failure.Kind
	if kind == "" {
		kind = observability.OutputFailureUnknown
	}
	format := messageFormat(observation)
	if kind == observability.OutputFailureClientRejected {
		// Refused for what is in it, and the rest of the batch written.
		if observation.OutputUnwritten < messagesOf(observation) {
			tracker.noteOutputWritten(state, observation, trace.EvaluationTime, at)
		}
		return
	}
	if observation.OutputUnwritten == 0 {
		return
	}
	unwritten := state.unwritten[format]
	if unwritten == nil || tracker.passed(format, unwritten) {
		if state.unwritten == nil {
			state.unwritten = map[string]*unwrittenOutput{}
		}
		unwritten = &unwrittenOutput{since: at, strategies: map[StrategyRef]time.Time{}}
		state.unwritten[format] = unwritten
	}
	// Only a retryable delivery failure. A refused event, a snapshot
	// failure or an execution that has not returned is not this signal.
	if format != "" && observation.ReasonCode == contract.ReasonOutputACKUnknown &&
		(kind == observability.OutputFailureAckUnknown || kind == observability.OutputFailureSinkNotOpen || kind == observability.OutputFailureUnknown) {
		tracker.noteRetryableWrite(format, trace, observation.OutputSeriesHashPiece, at.Unix())
	}
	unwritten.movedOn = false
	unwritten.failedAt, unwritten.kind, unwritten.text = at, kind, failure.Text
	unwritten.strategies[StrategyRef{StrategyID: trace.StrategyID, BusinessID: trace.BusinessID}] = at
	// What a supplement could not write says nothing of the round's own writes
	// after it: those say whether the output is back.
	unwritten.failed = unwritten.failed || observation.Operation != observability.OperationSupplement
}

// Only series-hash pieces may consume the bounded handoff list. Any
// failed write invalidates a prior ACK and restarts an existing cooldown.
func (tracker *Tracker) noteRetryableWrite(format string, trace observability.TraceFields, piece bool, now int64) {
	if tracker.outputPaths == nil {
		tracker.outputPaths = make(map[string]ownership.OutputPath)
	}
	path := tracker.outputPaths[format]
	path.ACK, path.ACKSlot = 0, 0
	if path.RetryGroup != "" {
		path.FailedAt = now
	}
	if piece {
		if path.FailedGroups == nil {
			path.FailedGroups = make(map[string]ownership.OutputFailure)
		}
		group := trace.QueryGroupKey
		prev, seen := path.FailedGroups[group]
		if !seen || prev.Failed < now-ownership.OutputEvidenceSeconds {
			prev = ownership.OutputFailure{Since: now, FirstSlot: trace.EvaluationTime}
		}
		if seen || len(path.FailedGroups) < outputGroupLimit {
			prev.Failed = now
			path.FailedGroups[group] = prev
			if now > prev.Since {
				path.RetryGroup, path.FailedAt = group, now
			}
		}
	}
	tracker.outputPaths[format] = path
}

// noteOutputWritten records a write the broker acknowledged; state is nil for an
// object not tracked. Called with the lock held.
func (tracker *Tracker) noteOutputWritten(state *queryGroupState, observation observability.Observation, slot int64, at time.Time) {
	format := writtenFormat(observation)
	if format == "" {
		return
	}
	tracker.outputWrittenAt[format] = at
	if tracker.outputPaths == nil {
		tracker.outputPaths = make(map[string]ownership.OutputPath)
	}
	tracker.outputPaths[format] = ownership.OutputPath{ACK: at.Unix(), ACKSlot: slot}
	if state == nil {
		return
	}
	if unwritten := state.unwritten[format]; unwritten != nil {
		unwritten.wrote = true
	}
}

// noteSupplementOutput follows the one thing of a supplement that is not the
// lookback's to count: whether its events were written. Called with the lock
// held.
func (tracker *Tracker) noteSupplementOutput(queryGroup string, trace observability.TraceFields, observation observability.Observation) {
	if observation.Stage != observability.StageEventACKed {
		return
	}
	at := tracker.now()
	if observation.Err == nil {
		tracker.noteOutputWritten(tracker.groups[queryGroup], observation, trace.EvaluationTime, at)
		return
	}
	if state := tracker.trackedGroup(queryGroup, at); state != nil {
		tracker.noteOutputFailed(state, outputFailureRef(observation, trace.EvaluationTime, at), observation, trace, at)
	}
}

// messageFormat is the wire format of the batch's events that are messages:
// one, a batch being one Plan's. Empty when none is.
func messageFormat(observation observability.Observation) string {
	for key, events := range observation.OutputEventKinds {
		if events > 0 && contract.EventHasMessage(key.Format, key.EventKind) {
			return key.Format
		}
	}
	return ""
}

// writtenFormat is the wire format of what an acknowledged batch wrote, empty
// when it wrote nothing.
func writtenFormat(observation observability.Observation) string {
	if write := observation.OutputWrite; write != nil && write.Published == 0 {
		return ""
	}
	return messageFormat(observation)
}

// messagesOf is how many of the batch's events are messages.
func messagesOf(observation observability.Observation) int64 {
	messages := int64(0)
	for key, events := range observation.OutputEventKinds {
		if contract.EventHasMessage(key.Format, key.EventKind) {
			messages += events
		}
	}
	return messages
}

// notePublished takes a strategy evaluated as published in format out of the
// failures of any other: it writes no more of those, and with nobody left who
// does nothing would ever end them. Called with the lock held.
func (state *queryGroupState) notePublished(strategy StrategyRef, format string, at time.Time) {
	for of, unwritten := range state.unwritten {
		if of != format {
			delete(unwritten.strategies, strategy)
		} else if _, found := unwritten.strategies[strategy]; found {
			unwritten.strategies[strategy] = at
		}
		if len(unwritten.strategies) == 0 {
			delete(state.unwritten, of)
		}
	}
}

// noteUnwrittenRound follows the attempts at an object's Slots: one that
// completed its Slot, wrote and had no write fail ends the failure, and one
// that wrote nothing leaves it to another object's (passed). Called with the
// lock held.
func (state *queryGroupState) noteUnwrittenRound(observation observability.Observation, at time.Time) {
	completed := false
	switch observation.ProgressCompletionKind {
	case "", "GAP_SKIPPED", snapshotUnavailableCompletion:
	default:
		completed = true
	}
	for format, unwritten := range state.unwritten {
		unwritten.completed = unwritten.completed || completed
		if observation.Stage != observability.StageSlotCompleted {
			continue
		}
		if unwritten.completed {
			// A strategy that is not the object's any more would hold the
			// failure for good: the object goes on without it.
			maps.DeleteFunc(unwritten.strategies, func(_ StrategyRef, seen time.Time) bool { return at.Sub(seen) > outputStrategyGone })
			unwritten.movedOn = !unwritten.failed
			if unwritten.movedOn && unwritten.wrote || len(unwritten.strategies) == 0 {
				delete(state.unwritten, format)
			}
		}
		unwritten.failed, unwritten.wrote, unwritten.completed = false, false, false
	}
}

// passed is whether the failure of an object that went on without anything to
// write is over: another object's events of its format were written since.
func (tracker *Tracker) passed(format string, unwritten *unwrittenOutput) bool {
	return unwritten.movedOn && tracker.outputWrittenAt[format].After(unwritten.failedAt)
}

// Keep room for one fully split table per format. All tables share this
// heartbeat budget. Forget frees each entry as its piece moves.
const outputGroupLimit = model.MaxSeriesHashPieces

// OutputPaths snapshots retryable failures or a subsequent ACK of
// each format. It leaves the three-minute alert criterion unchanged.
func (tracker *Tracker) OutputPaths() map[string]ownership.OutputPath {
	if tracker == nil {
		return nil
	}
	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	now := tracker.now().Unix()
	var out map[string]ownership.OutputPath
	for format, p := range tracker.outputPaths {
		maps.DeleteFunc(p.FailedGroups, func(_ string, x ownership.OutputFailure) bool { return x.Failed < now-ownership.OutputEvidenceSeconds })
		if p.RetryGroup == "" && len(p.FailedGroups) == 0 && p.ACK < now-ownership.OutputEvidenceSeconds {
			continue
		}
		if out == nil {
			out = make(map[string]ownership.OutputPath)
		}
		p.FailedGroups = maps.Clone(p.FailedGroups)
		out[format] = p
	}
	return out
}

// OutputUnwritten is what this replica cannot write now, by cause; empty when
// everything it decides goes out.
func (tracker *Tracker) OutputUnwritten() []OutputUnwrittenFacts {
	if tracker == nil {
		return nil
	}
	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	byCause, strategies := map[string]*OutputUnwrittenFacts{}, map[string]map[StrategyRef]struct{}{}
	for _, state := range tracker.groups {
		counted := map[string]bool{}
		for format, unwritten := range state.unwritten {
			if tracker.passed(format, unwritten) {
				delete(state.unwritten, format)
				continue
			}
			facts := byCause[unwritten.kind]
			if facts == nil {
				facts = &OutputUnwrittenFacts{Cause: unwritten.kind, Since: unwritten.since}
				byCause[unwritten.kind], strategies[unwritten.kind] = facts, map[StrategyRef]struct{}{}
			}
			if !counted[unwritten.kind] {
				counted[unwritten.kind] = true
				facts.Objects++
			}
			if unwritten.since.Before(facts.Since) {
				facts.Since = unwritten.since
			}
			if unwritten.failedAt.After(facts.LastAt) {
				facts.LastAt, facts.Text, facts.Format = unwritten.failedAt, unwritten.text, format
			}
			for strategy := range unwritten.strategies {
				strategies[unwritten.kind][strategy] = struct{}{}
			}
		}
	}
	var out []OutputUnwrittenFacts
	for _, cause := range OutputUnwrittenCauses {
		if facts := byCause[cause]; facts != nil {
			named := slices.SortedFunc(maps.Keys(strategies[cause]), func(left, right StrategyRef) int {
				return cmp.Or(cmp.Compare(left.StrategyID, right.StrategyID), cmp.Compare(left.BusinessID, right.BusinessID))
			})
			facts.StrategiesTotal = len(named)
			facts.Strategies = named[:min(len(named), outputUnwrittenNamed)]
			out = append(out, *facts)
		}
	}
	return out
}

// PublishesStandard is whether this replica has evaluated a strategy whose
// alerts are published as the standard raw event, which Kafka before 0.11
// cannot carry.
func (tracker *Tracker) PublishesStandard() bool {
	return tracker != nil && tracker.publishesStandard.Load()
}

// StandingUnwritten is the causes that have lasted OutputUnwrittenStanding at
// at.
func StandingUnwritten(facts []OutputUnwrittenFacts, at time.Time) []OutputUnwrittenFacts {
	var standing []OutputUnwrittenFacts
	for _, cause := range facts {
		if at.Sub(cause.Since) >= OutputUnwrittenStanding {
			standing = append(standing, cause)
		}
	}
	return standing
}

// outputUnwrittenDegradations is the standing of a replica that decides events
// and cannot write them: one, whatever the causes, so a count of replicas by
// kind stays one.
func outputUnwrittenDegradations(replica string, facts []OutputUnwrittenFacts, now time.Time) []Degradation {
	standing := StandingUnwritten(facts, now)
	if len(standing) == 0 {
		return nil
	}
	oldest := 0.0
	said := make([]string, 0, len(standing))
	for _, cause := range standing {
		age := now.Sub(cause.Since).Seconds()
		oldest = max(oldest, age)
		named := make([]string, 0, len(cause.Strategies))
		for _, strategy := range cause.Strategies {
			named = append(named, strategy.StrategyID)
		}
		text := fmt.Sprintf("%s (%s): alerts of %d query groups not written since %s (%s), strategies %s",
			cause.Cause, cause.Format, cause.Objects, cause.Since.UTC().Format(time.RFC3339), ageWords(age), strings.Join(named, ", "))
		if more := cause.StrategiesTotal - len(named); more > 0 {
			text += fmt.Sprintf(" and %d more", more)
		}
		if cause.Text != "" {
			text += ": " + cause.Text
		}
		said = append(said, text)
	}
	return []Degradation{{Kind: DegradationOutputUnwritten, Replica: replica, Stage: "output", Text: strings.Join(said, "; "), AgeSeconds: &oldest}}
}

// brokerTooOldDegradations is a standing for each replica that evaluates
// strategies published as the standard raw event and whose brokers cannot carry
// it: said before the first of their alerts is lost, and until the replica finds
// them upgraded. A deployment that publishes every strategy the compatible way
// needs nothing of its brokers and has none.
func brokerTooOldDegradations(view *View, publishStandard map[string]bool) []Degradation {
	path := OutputPathOf(view)
	if path.Reason != OutputPathProtocolUnsupportedByBroker || path.RevisionedPlans == 0 {
		return nil
	}
	var out []Degradation
	for _, replica := range view.PerReplica {
		output := endpointByRole(replica.Dependencies, EndpointOutputKafka)
		if !publishStandard[replica.Replica] || !brokerCappedHeaders(output) {
			continue
		}
		out = append(out, Degradation{Kind: DegradationOutputBrokerTooOld, Replica: replica.Replica, Stage: "output",
			Text: fmt.Sprintf("the alerts of %d of %d strategies cannot be written: %s", path.RevisionedPlans, path.Plans,
				checkDetail(output, EndpointCheckRecordHeaders))})
	}
	return out
}
