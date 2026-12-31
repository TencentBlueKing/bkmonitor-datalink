// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2025 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package fleet

// Aliased: a test helper in this package is named execution.
import (
	"sort"
	"strings"

	routedetail "github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
)

// A Finding is what the page renders for one object, decided here.
//
// The page has four questions -- does anyone have to act, on which objects
// first, why, and where -- and it answers them by reading the finding and
// nothing else. The decision is made once, on the evidence, in one place:
// which line of the first screen the object is under (or none), which fold
// within it, who acts on that line, and the two dimensions of the object's own
// state that the row shows.
//
// There used to be a vocabulary between the evidence and the check -- one word
// per combination of "what is it doing now", "how did the last round end",
// "what do its windows hold" and "who owns that" -- and every question a reader
// asked added a word to it. The words are gone. What remains is the checks,
// which are rules over the dimensions, and the dimensions themselves.

// Owner is who has to act. It is a property of the check the object is under,
// not of the object: the line on the first screen and the row under it cannot
// name two owners.
type Owner string

const (
	// OwnerAlarmd: capacity or design of this deployment could have prevented
	// it. These decide the verdict.
	OwnerAlarmd Owner = "ALARMD"
	// OwnerData: the data is not arriving, or the backend is not answering.
	OwnerData Owner = "DATA"
	// OwnerStrategy: the strategy's own definition -- dimensions, window,
	// algorithm -- is what has to change.
	OwnerStrategy Owner = "STRATEGY"
	// OwnerNobody: under no line. Working as designed, and either resolving on
	// its own or not a problem at all.
	OwnerNobody Owner = "NOBODY"
	// OwnerUndetermined: the evidence does not decide between owners. Stays on
	// this deployment's side of the page rather than being handed to whichever
	// owner is likeliest, because a guess handed to the wrong person is work
	// nobody will find the cause of.
	OwnerUndetermined Owner = "UNDETERMINED"
	// OwnerPlatform: the platform that writes what this deployment reads --
	// the strategy cache, the host cache -- wrote something this deployment
	// cannot use, or nothing. Not this deployment's capacity or design, and
	// not the strategy's definition either: a document without the identity
	// fields the contract requires is the writer's to fix, and the strategy
	// it describes is not being detected until it is.
	OwnerPlatform Owner = "PLATFORM"
	// OwnerCapability: this build does not run it, by a capability it
	// declares it does not have -- a query source, an algorithm, a target
	// form, FTA. Nothing in the deployment or the strategy changes that; a
	// build that has the capability does. Not an action item: waiting for
	// the build is the whole of what anyone can do.
	OwnerCapability Owner = "CAPABILITY"
	// OwnerStrategyOrCollection: the strategy's identity fields (its target)
	// or the labels the collection writes -- the two disagree, and the
	// row's identity evidence shows which side to align.
	OwnerStrategyOrCollection Owner = "STRATEGY_OR_COLLECTION"
)

// Owners lists every owner, for the page's completeness check.
var Owners = []Owner{OwnerAlarmd, OwnerData, OwnerStrategy, OwnerNobody, OwnerUndetermined, OwnerPlatform, OwnerCapability, OwnerStrategyOrCollection}

// Finding is what the page renders for one object.
type Finding struct {
	// Check is the line of the first screen the object is under, empty when it
	// is under none, and Group the fold within it.
	Check Check  `json:"check,omitempty"`
	Group string `json:"group,omitempty"`
	// Owner is the check's owner, or NOBODY for an object under no check.
	Owner Owner `json:"owner"`
	// Schedule and Result are two of the four dimensions the row shows. The
	// other two -- how long, and the window counts -- are on the anomaly.
	Schedule Schedule `json:"schedule,omitempty"`
	Result   Result   `json:"result,omitempty"`
}

// checkOf decides which check an object is under, from the evidence, or that
// it is under none. The third result says the object reached DEFECT for want
// of any rule matching, rather than because a rule said so: a failure mode
// nobody has classified counts against this deployment until somebody does,
// and that has to be visible rather than absorbed.
//
// Most specific evidence first. A stalled object is stalled whatever its last
// code said; an object whose turn has been missed is not being evaluated,
// whatever its last round said; the window counts say more about a window
// reason than the word does; and only then are the codes read.
func checkOf(anomaly Anomaly, schedule Schedule) (check Check, under bool, unclassified bool) {
	check, under, unclassified = checkOnCounts(anomaly, schedule)
	// A window short only at minutes the strategy was outside its own active
	// hours is the configuration doing what it was written to do, however the
	// row got to a window line -- its own reason, or a guard raised for
	// another and held because those rounds cannot fill it. It reads as a
	// round outside its hours does (EFFECTIVE_TIME_INACTIVE): under no line.
	if outOfHoursLine(check) && outOfHoursEvidence(anomaly.Coverage) {
		return "", false, false
	}
	// A window line whose every short window is short only by minutes the
	// query answered whole without the series is the data's, however the row
	// got to the window line -- its own reason, a guard it is held under, or
	// a code. The shape of it is a host that misses whole minutes, and it sat
	// on this deployment's undetermined list.
	// A window line whose series reports less often than its window has
	// positions is that cadence, whichever window line the counts reached:
	// a window that never fills because the series is sparser than it, not
	// one that cannot be decided. Read before SERIES_SPARSE, whose evidence
	// such a series also carries - every minute between its points is one
	// the query answered without it - and which would send the data owner
	// to look for points the series never sends.
	if (check == CheckWindowUndecided || check == CheckSeriesDataMissing) && windowLineReason(anomaly.CauseReason) &&
		anomaly.Coverage.SparserThanWindow() {
		return CheckSeriesSparserThanWindow, true, false
	}
	if (check == CheckWindowUndecided || check == CheckSeriesDataMissing) && sparseEvidence(anomaly.Coverage) {
		return CheckSeriesSparse, true, false
	}
	return check, under, unclassified
}

// checkOnCounts is the line the row's codes and counts put it under, before
// the window evidence is read.
func checkOnCounts(anomaly Anomaly, schedule Schedule) (check Check, under bool, unclassified bool) {
	// A code the table files as this deployment's own defect is the line,
	// whatever else the row says: a gap guard in conflict with itself stops
	// the Slot, so the object also stalls, and filing it as stalled first
	// sent the reader to "restart the replica" for a defect that repeats
	// until fixed -- and flickered between the two lines every time the
	// object changed owner.
	if check, decided := codeVerdict(anomaly); decided && check == CheckDefect {
		return CheckDefect, true, false
	}
	// This deployment's own client refusing to write the round's events is
	// the same kind of line: a refusal the client decided, repeated every
	// round until the configuration, the converter or the brokers' version
	// changes. Read from the failure's kind, because the code it arrives
	// under is the one the broker not answering also arrives under.
	if _, kind, isOutput := outputFailureOf(anomaly); isOutput && failureThisRound(anomaly) &&
		(kind == observability.OutputFailureClientRejected || kind == observability.OutputFailureBrokerTooOld) {
		return CheckDefect, true, false
	}
	switch {
	case anomaly.Stalled:
		return CheckRoundsStalled, true, false
	case anomaly.AwaitingView != nil:
		// The view's one wait, past what the design expects of it: its own
		// line, ahead of the code table, which files VIEW_NOT_EXECUTABLE as
		// a dependency that is down.
		return CheckAwaitingView, true, false
	case schedule == ScheduleOverdue, anomaly.Kind == KindOverdueWake:
		return CheckSlotsOverdue, true, false
	case anomaly.Kind == KindNoData:
		return CheckNoDataPersistent, true, false
	case anomaly.Kind == KindIdentityUnmatched:
		return CheckIdentityUnmatched, true, false
	case anomaly.Kind == KindEmptyEveryRound && anomaly.EmptyEveryRound != nil &&
		anomaly.EmptyEveryRound.Cause == EmptyEveryRoundCauseOutsideTarget:
		return CheckEmptyAfterTarget, true, false
	case anomaly.Kind == KindEmptyEveryRound:
		return CheckEmptyEveryRound, true, false
	case anomaly.Kind == KindQuiet:
		return CheckQuiet, true, false
	case anomaly.Kind == KindLogCountEmpty:
		return CheckLogCountEmpty, true, false
	case anomaly.Kind == KindFilteredEmpty:
		return CheckFilteredEmpty, true, false
	case anomaly.Kind == KindAnswerTruncated:
		return CheckAnswerTruncated, true, false
	case anomaly.Kind == KindSourceUnknownHeld:
		return CheckSourceUnknownHeld, true, false
	case anomaly.Kind == KindTargetUnresolved:
		return CheckDependencyDown, true, false
	case anomaly.Kind == KindNewAlertsBurst:
		return CheckNewAlertsBurst, true, false
	case anomaly.Kind == KindNoDataMemoryRefused:
		return CheckNoDataMemoryRefused, true, false
	case anomaly.Kind == KindRetainedShareApproaching:
		return CheckRetainedShareApproaching, true, false
	case anomaly.Kind == KindReadBeforeComplete:
		return CheckReadBeforeComplete, true, false
	case anomaly.Kind == KindReadHeld && anomaly.ReadHold != nil && anomaly.ReadHold.AtLimit:
		// Held at the limit, its data landing past it: the rounds are read
		// before the data is all there, which is what READ_BEFORE_COMPLETE
		// says - detecting, its results not to be taken as they stand, the
		// time_delay the strategy owner's to move - and not READ_HELD, whose
		// rounds read the data whole.
		return CheckReadBeforeComplete, true, false
	case anomaly.Kind == KindReadHeld:
		return CheckReadHeld, true, false
	case anomaly.Kind == KindLatePastRound:
		return CheckLatePastRound, true, false
	case anomaly.Kind == KindLateSeriesMissed:
		return CheckLateSeriesMissed, true, false
	case anomaly.Kind == KindQueryCooldown, anomaly.HeldBy == heldByCooldown:
		// Cooldown is what this deployment does about a backend that keeps not
		// answering; the line is the backend's, unless the backend answered and
		// refused. A round the cooldown held until its Slot fell past the
		// replay range is the same line: the skip is the cooldown's
		// consequence and the cooldown is the failure's. Read by the round's
		// own outcome it was "detection abandoned", this deployment's, for
		// capacity -- and the same object moved back to the failure's line on
		// the next probe and out again on the next skip. The failure is read
		// whatever Slot it was seen on, because the holder says the skip is
		// its doing.
		return cooldownLine(anomaly.Failure), true, false
	}
	// The window counts and the guard describe the last round that
	// completed. A round that failed since is read by its own facts, below:
	// an object whose last completion was warming and whose latest round
	// failed is a failed round, and the page follows the latest round even
	// when the object alternates -- one round failing, one completing
	// degraded -- because that is what the object is doing.
	if !failedExecution(anomaly.ReasonCode) {
		if anomaly.CauseReason == "HISTORY_WARMING" || anomaly.CauseReason == "HISTORY_GAPPED" {
			if check, under, decided := windowCheck(anomaly.CauseReason, anomaly.Coverage); decided {
				return check, under, false
			}
			// No counts because the observer refused them, not because the
			// round had none: the refusal is the finding, not the coarse
			// reading of a reason whose counts are missing.
			if anomaly.Coverage == nil && anomaly.CoverageRejected != nil {
				return CheckCoverageReadingRefused, true, false
			}
		}
		// A reason carried by a durable history guard is not this round's
		// finding. A Level judged WARMING or GAPPED under some trigger -- a
		// configuration change, a gap marker -- reports that trigger's reason on
		// every UNKNOWN outcome until the guard releases, and the counts beside
		// it stay live. Read through the code table, CONFIG_DRIFT under a guard
		// became "配置状态说不清" for six strategies whose configuration had not
		// changed and whose snapshot, query and schedule revisions were identical
		// before and after two of them recovered. The question such a row poses
		// is why the guard has not released, which is a window question: it goes
		// under the undecided window, folded on the trigger and on whether the
		// live window is still short or already full.
		if held, line := guardHeld(anomaly); held {
			if !line {
				// The round a guard converges on: full window, first round of
				// it. Not a line, and not a configuration question either.
				return "", false, false
			}
			// A guard this process's own state change raised, on a window
			// still within the rounds refilling it takes: alarmd's doing,
			// and it ends by itself.
			if selfRewarming(anomaly) {
				return CheckWindowRewarming, true, false
			}
			return CheckWindowUndecided, true, false
		}
	}
	if check, decided := codeVerdict(anomaly); decided {
		if check == "" {
			return "", false, false
		}
		return check, true, false
	}
	if restoredWithoutEvidence(anomaly) {
		return CheckObservationGap, true, false
	}
	return CheckDefect, true, true
}

// cooldownLine is the line a query cooldown's failure puts its object on:
// the refusal's when the backend answered and refused, the pool's reason
// read by its code when that is all there is, the backend not answering
// otherwise. A skip the cooldown held is that line's consequence too.
func cooldownLine(failure *FailureRef) Check {
	if queryRejected(failure) {
		return refusalCheck(failure)
	}
	// The pool's reason, read from its record or its last probe: a code
	// with no response detail, so it is read by the code.
	if failure != nil && failure.Source == FailureFromPoolRecord {
		if landing, known := codeChecks[failure.Code]; known && !landing.normal {
			return landing.check
		}
	}
	return CheckBackendNotAnswering
}

// codeVerdict is what the code table says about the row's codes, read in
// the order they are trusted: the cause's reason, the cause, the query
// failure's code, the round's outcome. Decided with an empty check is a
// code the table calls normal. Not decided is a row no code reaches.
func codeVerdict(anomaly Anomaly) (check Check, decided bool) {
	// A round that failed on a query whose deadline ran out while this
	// deployment was still delivering the answer is this deployment's,
	// whichever word the round ended with. The failure's code says so
	// (QUERY_DELIVERY_TIMEOUT), and so does its detail, which a replica of
	// an earlier build still writes with code OTHER; the round's own word
	// would file it as an unnamed failure at no step or, from a source
	// error, as a dependency down.
	if deliveryTimedOutThisRound(anomaly) {
		return CheckDefect, true
	}
	for _, code := range decisionCodes(anomaly) {
		if code == "" {
			continue
		}
		verdict, known := codeChecks[code]
		if !known {
			continue
		}
		if verdict.normal {
			return "", true
		}
		if (verdict.check == CheckBackendNotAnswering && queryRejected(anomaly.Failure)) || verdict.check == CheckQueryRefused {
			return refusalCheck(anomaly.Failure), true
		}
		if verdict.check == CheckDetectionAbandoned && fullyExecuted(anomaly) {
			// The Slot was given up for bookkeeping, not for detection: an
			// earlier attempt had executed every Plan.
			return CheckBookkeepingAbandoned, true
		}
		return verdict.check, true
	}
	return "", false
}

// fullyExecuted reports whether the row's evidence says an earlier attempt
// executed every Plan of the Slot the row was decided on: the latest
// completion's evidence for an object row, the span's for a record.
func fullyExecuted(anomaly Anomaly) bool {
	if anomaly.Skip != nil {
		return anomaly.Skip.FullyApplied()
	}
	return anomaly.ExecutionEvidence != nil && anomaly.ExecutionEvidence.Reading == routedetail.EvidenceReadingFullyApplied
}

// decisionCodes is the row's codes in the order they are trusted, shared by
// the check and by the reading so the line and its stage cannot come from
// two different codes. For a row whose latest round completed: the cause's
// reason, the cause, the query failure's code, the round's outcome. For a
// row whose latest round failed, only this round's facts: the failure's
// code when the failure named this round, then the outcome. The cause
// describes the last round that completed and is not this round's -- read
// cause first, a row whose last completion was skipped past the replay
// window and whose rounds since were refused by a gap guard sat under
// "检测已停" while the refusal repeated every thirty seconds; and one whose
// rounds since failed with an error nobody named was still explained by the
// skip, with the error's words beside it. A failed round with no name of
// its own is unclassified, which is what it is. A failure kept from an
// earlier Slot is not this round's either and gets no say.
func decisionCodes(anomaly Anomaly) []string {
	failureCode := ""
	if anomaly.Failure != nil {
		failureCode = anomaly.Failure.Code
	}
	if !failureThisRound(anomaly) {
		// The comment above promised this for both branches and the code
		// kept it for one: a completed round read the failure's code
		// whatever Slot it was from, so one failed round's word decided
		// every degraded round after it until a healthy completion cleared
		// the failure -- a state-version conflict that failed one Slot kept
		// the object on DEFECT for as long as its series stayed short.
		failureCode = ""
	}
	if failedExecution(anomaly.ReasonCode) {
		return []string{failureCode, anomaly.ReasonCode}
	}
	return []string{anomaly.CauseReason, string(anomaly.Cause), failureCode, anomaly.ReasonCode}
}

// failureThisRound says the row's query failure belongs to its latest round:
// by Slot when both are known, by clock against the latest round's when the
// failure is stamped but a Slot is not. A failure with neither -- a row
// from a publisher before either field -- is read as it always was, as the
// round's: the fields exist to exclude a failure the evidence places in
// another round, not to exclude one the evidence says nothing about.
func failureThisRound(anomaly Anomaly) bool {
	if anomaly.Failure == nil {
		return false
	}
	if anomaly.RoundSlot != 0 && anomaly.Failure.Slot != 0 {
		return anomaly.Failure.Slot == anomaly.RoundSlot
	}
	if anomaly.Failure.At != nil {
		return !anomaly.Failure.At.Before(anomaly.ReasonLastAt)
	}
	return true
}

// gapRestoredWithoutCause is the fold, within the observation gap, of objects
// rebuilt from a record that kept the completion kind and not the cause.
const gapRestoredWithoutCause = "RESTORED_WITHOUT_CAUSE"

// queryRejected reports a backend that answered and refused, as opposed to one
// that did not answer.
//
// The two share every code -- QUERY_UNAVAILABLE, the cooldown pool -- and are
// different people's problems. A timeout or a 5xx is the backend; a query the
// backend read and rejected is the query: either this deployment built or
// routed it wrongly for that source, or the strategy names a table or field
// that does not exist. A live deployment held 350 objects in the cooldown pool
// on exactly this, every one of them filed as the backend's, while the backend
// was answering every request with a status saying the field did not exist.
//
// Which of the two it is, is not decided here, because nothing on the anomaly
// decides it; what is decided is that it is not the backend being down, so it
// does not go to the data owner. The detail grammar is the emitter's: a
// response status the provider returned, or an HTTP 4xx.
// guardHeld says whether the object's completeness this round was held by a
// durable guard rather than computed, with a reason that is not a window word
// of its own; and whether that is a line. A guard over a live window that is
// still short is a line: the row is waiting on the window. A guard over a
// full window is a line from its second round: the guard converges on the
// first full record, so a second round in that state is a guard that should
// have released. The first such round is neither a line nor a configuration
// question.
//
// The window words themselves never reach here: checkOf reads them through
// windowCheck first, which decides every guarded shape. And a CONFIG_DRIFT
// on a round whose revisions actually moved is this round's own drift, not
// a carried one, however the window is guarded; nor is a query failure this
// round met itself.
func guardHeld(anomaly Anomaly) (held bool, line bool) {
	coverage := anomaly.Coverage
	if coverage == nil || coverage.Levels == 0 || coverage.Guarded == 0 || anomaly.CauseReason == "" {
		return false, false
	}
	if anomaly.CauseReason == "CONFIG_DRIFT" && anomaly.ConfigChanged {
		return false, false
	}
	// So is a guard whose reason is the query failure of this very round: a
	// history read refused every round raises the guard again every round,
	// and the window never fills because of it. Read as a window waiting to
	// fill, strategies whose week-old read the storage refused for hours sat
	// under SERIES_SPARSE, sent to the data owner for points nobody lost.
	if anomaly.Failure != nil && anomaly.Failure.Code == anomaly.CauseReason && failureThisRound(anomaly) {
		return false, false
	}
	if coverage.Short == 0 {
		// Its own counter, not the reason clock: that clock runs on the
		// completion/reason pair and does not restart when the window
		// fills, so on the round a guard should converge it already reads
		// as many rounds as the window was short for -- and the first
		// version of this read that as a guard overdue to release.
		return true, coverage.HeldFullRounds >= 2
	}
	return true, true
}

// refusalCheck decides between the two refusals on what the backend said.
// A status that names something as not existing is the backend reading the
// strategy's table or field and answering that it is not there: that is the
// strategy's, confirmed by the backend itself, and the pool card already
// calls these strategies unusable. A status that names nothing -- a bare
// 4xx, or a status this build has no reading of -- stays undetermined.
//
// A substring rule over an open vocabulary, deliberately in the safe
// direction: a status it does not recognise stays on this deployment's side
// of the page rather than being handed to the strategy owner.
//
// A refusal the provider classed as the storage's per-query sample limit
// is the strategy's query as written asking for more than one query may
// read: the strategy cannot be evaluated until its owner narrows it, or the
// storage's limit is raised (PLAN_UNEVALUABLE). A PromQL parse error is not
// filed the same way. It is the strategy's text only where the PromQL is the
// owner's as written; a multi-query expression is text alarmd composes
// from the owner's queries (compilePromQLExpression), and a parse error
// there may be alarmd's own. Nothing on the failure says which of the two
// the query was, and no Plan carries it without moving its query revision,
// so a parse error stays on the undetermined refusal line.
func refusalCheck(failure *FailureRef) Check {
	if refusalNamesMissingTarget(failure) {
		return CheckQueryTargetMissing
	}
	if refusalNamesStrategyQuery(failure) {
		return CheckPlanUnevaluable
	}
	return CheckQueryRefused
}

// refusalNamesStrategyQuery says the provider classed the refusal as the
// query's sample limit (routedetail.RejectionClassVMSampleLimit).
func refusalNamesStrategyQuery(failure *FailureRef) bool {
	return failure != nil && failure.Rejection != nil && failure.Rejection.Class == routedetail.RejectionClassVMSampleLimit
}

// refusalNamesMissingTarget is a substring rule over the provider's status
// code. It stays until the provider offers a closed error code to read
// instead: the state it names is a large, useful one, owned by the strategy
// on the backend's own word that the table or field is not there.
func refusalNamesMissingTarget(failure *FailureRef) bool {
	if failure == nil {
		return false
	}
	prefix := routedetail.RouteDetailKindResponse + "=" + routedetail.ResponseFailureStatusPrefix
	if !strings.HasPrefix(failure.Detail, prefix) {
		return false
	}
	status := strings.TrimPrefix(failure.Detail, prefix)
	return strings.Contains(status, "not_exist") || strings.Contains(status, "not_found")
}

// deliveryTimedOutThisRound says the row's latest round failed, and on a
// query whose deadline passed while this deployment was decoding and
// delivering what had arrived of the answer, rather than while it waited
// on the backend. A round that went on to complete is read by its
// completion, and a failure from an earlier Slot is not this round's.
func deliveryTimedOutThisRound(anomaly Anomaly) bool {
	return (failedExecution(anomaly.ReasonCode) || blockedOutcome(anomaly.ReasonCode)) && failureThisRound(anomaly) &&
		anomaly.Failure.Detail == routedetail.DeliveryTimeoutRouteDetail
}

func queryRejected(failure *FailureRef) bool {
	if failure == nil {
		return false
	}
	// The number decides; a failure without one is read by its detail, as
	// a replica of an earlier build still writes it while a rollout is under
	// way.
	return strings.HasPrefix(failure.Detail, routedetail.RouteDetailKindResponse+"="+routedetail.ResponseFailureStatusPrefix) ||
		failure.HTTPStatus >= 400 && failure.HTTPStatus <= 499 ||
		failure.HTTPStatus == 0 && strings.HasPrefix(failure.Detail, routedetail.RouteDetailKindHTTPStatus+"=4")
}

// windowLineReason is a reason that says the window is short: the two the
// summary gives and the guard's.
func windowLineReason(reason string) bool {
	return reason == "HISTORY_WARMING" || reason == "HISTORY_GAPPED" || reason == string(routedetail.CauseGapGuardWarming)
}

// sparseEvidence says every short window of the object is short only by
// minutes the query answered whole without the series, as far as the record
// goes all the way: every short window listed, and every missing minute of
// each one read against a remembered round. A list cut short, a minute read
// as not remembered, one incomplete round or one empty answer, and it is not
// proven, and the row stays where the counts put it.
func sparseEvidence(coverage *HistoryCoverage) bool {
	if coverage == nil || coverage.Short == 0 || len(coverage.Windows) == 0 || uint32(len(coverage.Windows)) > coverage.Short {
		return false
	}
	for _, window := range coverage.Windows {
		if !answeredWindow(window) {
			return false
		}
	}
	// The named windows are at most MaxCoverageWindows of the short ones.
	// The rest are the data's only when their minutes say so: a Query Group
	// several strategies share multiplies its short windows by its Plans, and
	// reading "more short windows than named" as undecided filed three hosts
	// that miss whole minutes as this side's to fix.
	return uint32(len(coverage.Windows)) == coverage.Short || coverage.UnlistedHolesAnswered
}

// outOfHoursLine is a line a short window can bring a row to before its
// window evidence is read: the window lines, and the configuration's line a
// guard's stored reason files it under. SERIES_SPARSE is read from the
// evidence after this, from these lines, so a window short only outside the
// active hours never reaches it.
func outOfHoursLine(check Check) bool {
	return check == CheckWindowUndecided || check == CheckSeriesDataMissing || check == CheckConfigUnresolved
}

// outOfHoursEvidence says every short window is named and short only at
// minutes its Level schedule puts outside the strategy's effective time, as
// the Worker asked the schedule for each hole's own minute. What the round at
// that minute did does not enter: out of hours, a round that answered empty,
// could not query or was given up had nothing due to detect. A short window
// not named, a hole not named, a hole in hours or one whose time the schedule
// could not answer for says nothing of it, and the row keeps the line it was
// on.
func outOfHoursEvidence(coverage *HistoryCoverage) bool {
	if coverage == nil || coverage.Short == 0 || uint32(len(coverage.Windows)) != coverage.Short {
		return false
	}
	for _, window := range coverage.Windows {
		if len(window.Holes) == 0 || uint32(len(window.Holes)) != window.MissingTotal+window.UnusableTotal {
			return false
		}
		for _, hole := range window.Holes {
			if !hole.OutsideEffectiveTime {
				return false
			}
		}
	}
	return true
}

// answeredWindow says a named short window is short only at minutes the query
// answered whole: without the series, or with nothing at all. A minute the
// provider answered FULL and empty is a fact about the data, like one it
// answered without this series; nothing this side did made it empty. A query
// that is itself wrong is empty every round, which is EMPTY_EVERY_ROUND's line
// and never reaches a window, so an empty minute here is the data's and is not
// filed as this side's to fix.
func answeredWindow(window WindowRow) bool {
	if window.Verdict != VerdictDataAbsentWhenQueried && window.Verdict != VerdictQueryAnsweredEmpty {
		return false
	}
	return window.HolesBy.AnsweredWithoutSeries+window.HolesBy.AnsweredEmpty == window.MissingTotal
}

// windowCheck reads a window reason on its counts. decided is false when the
// object carries the reason but no counts at all -- an older replica, or a
// round that summarised nothing -- and the code table then answers with the
// coarse reading. under is false for a window that is a normal value: still
// filling, just re-keyed, a held verdict, a hole that just appeared.
func windowCheck(reason string, coverage *HistoryCoverage) (check Check, under bool, decided bool) {
	if coverage == nil || coverage.Levels == 0 {
		return "", false, false
	}
	// A complete window under a reason that says it is not: the reason is held
	// over from an earlier round and the next round or two releases it.
	if coverage.Short == 0 {
		if coverage.Guarded > 0 {
			return "", false, true
		}
		// Complete and not guarded, under a reason about the window. Nothing
		// here can explain it, and saying "nobody's" about an unexplained row
		// is the wrong direction.
		return "", false, false
	}
	// Windows with nothing in them at all: every round's record arrived and
	// the detection could not use it. The reason it gave is the fold; whose it
	// is -- the strategy naming a field the records do not carry, or the data
	// having lost it -- the counts do not say.
	if coverage.Starved() {
		return CheckWindowUndecided, true, true
	}
	if reason == "HISTORY_GAPPED" {
		if coverage.ShortRounds > coverage.WorstRequired {
			return CheckSeriesDataMissing, true, true
		}
		return "", false, true
	}
	// HISTORY_WARMING.
	if !coverage.Persistent() {
		return "", false, true
	}
	if coverage.Churning() {
		return CheckSeriesChurning, true, true
	}
	switch {
	case coverage.ShortFresh == 0:
		return CheckSeriesDataMissing, true, true
	case coverage.ShortFresh == coverage.Short:
		// Every short window fresh, but not yet for a full window's worth of
		// rounds. The round after a strategy edit looks exactly like this --
		// every series re-keyed at once -- and so does the start of churn. The
		// next rounds decide it and nobody has to act until they do.
		return "", false, true
	default:
		return CheckWindowUndecided, true, true
	}
}

// verdict is what a code decides on its own: the check an object carrying it
// is under, or that the code is a normal value and the object is under none.
// A DEPENDENCY_DOWN code also says whether it is this deployment's own
// Redis-backed stores not answering - State, gaps, progress, the control
// store's timeline, snapshots and activations - or another dependency
// (Kafka, the output client, the CMDB caches, the view, the control plane's
// sets). Every one says which (dependencyStore); the store's are the codes a
// span of Slots given up is attributed to a store outage by (StoreOutageCodes).
type verdict struct {
	check  Check
	normal bool
	store  dependencyStore
}

// dependencyStore is a DEPENDENCY_DOWN code's answer to "is it this
// deployment's own store": undecided on every other code.
type dependencyStore uint8

const (
	storeUndecided dependencyStore = iota
	storeOwn
	storeOther
)

func lands(check Check) verdict { return verdict{check: check} }

// storeDown is a DEPENDENCY_DOWN code that is this deployment's Redis-backed
// stores not answering, or not keeping what they were given.
func storeDown() verdict { return verdict{check: CheckDependencyDown, store: storeOwn} }

// otherDown is a DEPENDENCY_DOWN code of any other dependency.
func otherDown() verdict { return verdict{check: CheckDependencyDown, store: storeOther} }

// StoreOutageCodes is every reason code that is this deployment's own
// Redis-backed stores not answering, sorted: the closed set a skipped span is
// attributed to a store outage by. It is read from codeChecks, the one place
// a code's line is decided.
func StoreOutageCodes() []string {
	codes := make([]string, 0, 16)
	for code, decided := range codeChecks {
		if decided.store == storeOwn {
			codes = append(codes, code)
		}
	}
	sort.Strings(codes)
	return codes
}

// storeOutageCode says a reason code is one of StoreOutageCodes.
func storeOutageCode(code string) bool {
	decided, known := codeChecks[code]
	return known && decided.store == storeOwn
}

var isNormal = verdict{normal: true}

// codeChecks maps the reason codes that decide a check by themselves. The
// window reasons are here too, for objects that carry the reason without the
// counts; with the counts, windowCheck decides first.
var codeChecks = map[string]verdict{
	// This deployment gave up on a span of time. Two causes share the code
	// GAP_SKIPPED at the completion; SCHEDULE_PRUNED is the one that names
	// itself, and it is the retention's doing rather than the capacity's.
	"GAP_SKIPPED":     lands(CheckDetectionAbandoned),
	"SCHEDULE_PRUNED": lands(CheckTimelinePruned),
	// A span the timeline lost too - the record line for those - but lost
	// because the timeline stopped decoding and the Leader rewrote it. Its
	// own word, so the row says that and not retention; the defect behind it
	// is SCHEDULE_UNREADABLE's, which is filed as one while it lasts.
	"SCHEDULE_REPAIRED": lands(CheckTimelinePruned),
	// The same record line, for a span lost because the timeline's key was
	// gone and the cutover opened a new one.
	"SCHEDULE_REOPENED": lands(CheckTimelinePruned),
	// Under no line. The Plan was not in the active set while those Slots went
	// by, so there was nothing to run and nothing was lost: replaying them
	// would produce alerts for a strategy that did not exist at the time.
	// Putting it under a line would ask somebody to act on a stretch that is
	// already over and was correct while it lasted. It still carries its own
	// word rather than the pruned one, because a reader asking where the
	// rounds went is owed the active set and not retention.
	"PLAN_NOT_ACTIVE": isNormal,
	// Under no line either: a round not read because it reads across a table's salt switchover, which the rollout of
	// salt asks for by design and which ends by itself once the reads are past it (016 section 5.7).
	"SALT_SWITCHOVER": isNormal,

	// This deployment's own stores and infrastructure did not answer. Retrying
	// may help, and nobody outside can help.
	"REDIS_UNAVAILABLE": storeDown(),
	// A piece's Plan put off for the group it was re-cut from to land its
	// Slot in flight: waiting on something outside the Slot, which lets it go
	// by itself at that Slot's deadline, as VIEW_NOT_EXECUTABLE does (016 B9).
	"PIECE_SOURCE_UNSETTLED": otherDown(),
	// Not DEPENDENCY_DOWN: this deployment asked for more than it left time to
	// receive, and the fix is the size of the read rather than the health of
	// the store. Landing it with the dependencies is what made 163 of these in
	// one day read as a Redis incident.
	"STATE_READ_TIMEOUT":  lands(CheckDefect),
	"STATE_READ_DEADLINE": lands(CheckDefect),
	// Not a defect and not a dependency: this strategy asks for more of one
	// replica than any single object may hold, and the answer is to shard it.
	"QG_BUDGET_SHARE_EXCEEDED":       lands(CheckPlanUnevaluable),
	"INPUT_SLICE_UNSUPPORTED":        lands(CheckPlanUnevaluable),
	"INPUT_SLICE_VALUE_CONCENTRATED": lands(CheckPlanUnevaluable),
	"INPUT_SLICE_LEAVES_EXHAUSTED":   lands(CheckPlanUnevaluable),
	"INPUT_SLICE_QUERY_TOO_LONG":     lands(CheckPlanUnevaluable),
	// Not a defect: the strategy reads its source's raw series under an agg_dimension that does not name them - a
	// REAL_TIME item grouped by pod, a pod of 26 series - and its owner chooses the dimension (016 B12 section 8).
	"UNAGGREGATED_IDENTITY_NOT_UNIQUE": lands(CheckPlanUnevaluable),
	// A supplement whose kept read did not hold the Slot's planned query.
	// Supplements never reach the tracker, so this records the decision:
	// a defect until why the planned digest differed from the kept one is
	// traced.
	"SUPPLEMENT_KEPT_READ_ABSENT": lands(CheckDefect),
	// The same refusal, after the Runner gave the Slot up for it without
	// another read: a completion cause filed as the round's reason
	// (FiledCauses). The strategy's line, not abandoned detection - waiting
	// or adding replicas does not make one object's Slot fit its share.
	"RESOURCE_SHARE_EXCEEDED": lands(CheckPlanUnevaluable),
	"KAFKA_UNAVAILABLE":       otherDown(),
	"STATE_WRITE_RETRYABLE":   storeDown(),
	"SEGMENT_WRITE_FAILED":    storeDown(),
	"SEGMENT_READ_FAILED":     storeDown(),
	"OUTPUT_ACK_UNKNOWN":      otherDown(),
	// This deployment's own Snapshot store not answering until the Slot's
	// recovery bound. The word is shared with a corrupt Snapshot and an
	// expired replay; the outage record takes it only from the completion
	// naming SNAPSHOT_UNAVAILABLE_PAST_BOUND (storeFailureOf).
	"SNAPSHOT_UNAVAILABLE": storeDown(),
	// A target read from the CMDB caches: in part is the caches as they
	// stand - members dropped, nodes missing - and the round runs on what
	// resolved; not at all is the caches unreadable or not to be decided on,
	// which a TARGET_UNRESOLVED row carries: its round completes like any
	// other, having admitted nothing.
	"TARGET_RESOLUTION_INCOMPLETE":  isNormal,
	"TARGET_RESOLUTION_UNAVAILABLE": otherDown(),
	"SNAPSHOT_RETRY_PENDING":        storeDown(),
	"ACTIVATION_READ_FAILED":        storeDown(),
	// The store answered and the activation record was not in it. That is the
	// infrastructure losing state rather than refusing a read, but it lands
	// here for the same reason the rest do: nobody outside this deployment can
	// help, and the question it sends the reader to is whether this
	// deployment's store is keeping what it is given.
	"ACTIVATION_MISSING": storeDown(),

	// This deployment refused its own output before a broker was asked: the
	// converter would not write the decision, or the Kafka client would not
	// send the record on the protocol it is built with. Both are decided from
	// this process's own content and wiring, and a retry decides them the
	// same way; the Plan completes by the name each round until the strategy
	// or the deployment changes.
	"OUTPUT_CONVERSION_REJECTED": lands(CheckDefect),
	"OUTPUT_CLIENT_REJECTED":     lands(CheckDefect),
	// An output batch held back because the lease it would run under is
	// about to end: one round of it is the mechanism working at a handover
	// or a renewal hiccup; rounds of it mean the lease is not being renewed,
	// which is the store or the leader, not the content.
	"OUTPUT_LEASE_EXPIRING": otherDown(),

	// What this deployment persisted cannot be read back as written. Retrying
	// reads the same bytes.
	"STATE_CORRUPT": lands(CheckDefect),
	// A persisted Snapshot that does not decode: this deployment's own record
	// is wrong (execution.CauseSnapshotCorrupt, the round filed under it).
	"SNAPSHOT_CORRUPT":         lands(CheckDefect),
	"STATE_SCHEMA_UNSUPPORTED": lands(CheckDefect),
	"AUDIT_DROP":               lands(CheckDefect),
	// The Level contract on the record this deployment stored is not the one
	// its compiled Plan asks for. Both sides are this system's own -- it wrote
	// the record and it compiled the Plan -- and retrying compares the same two
	// again, so the Query Group does not complete until one of them changes.
	// Nothing about the data or the strategy is wrong.
	"STATE_LEVEL_CONTRACT_MISMATCH": lands(CheckDefect),
	// The trigger evaluator refused its own state before deciding. Which
	// invariant is on the line as a field; that it failed at all is this
	// deployment's.
	"TRIGGER_INVARIANT": lands(CheckDefect),
	// A release past zero of the process's reservations: this build's own
	// fault, the count stopped at zero rather than wrapped.
	"RESOURCE_POOL_OVER_RELEASE": lands(CheckDefect),
	// The store this deployment routed to cannot do what the write needs. It is
	// wiring rather than weather: retrying reaches the same backend and gets the
	// same answer. It used to arrive as REDIS_UNAVAILABLE, which sent the reader
	// to look at a Redis that was fine and let the work retry forever.
	"BACKEND_CAPABILITY_MISSING": lands(CheckDefect),
	// The gap marker this deployment persisted for a Slot and the one the Slot
	// proposes neither match nor subsume each other. Both are this system's own
	// writes, and retrying compares the same two facts again -- so the Slot
	// does not advance on its own, and the Query Group behind it stops. The
	// refusal carries both values, which is what makes it actionable rather
	// than something to watch.
	"GAP_GUARD_CONFLICT": lands(CheckDefect),
	// The state this deployment persisted for a series moved under the Slot
	// that was writing it: the version the Slot read is no longer the version
	// in the store (STATE_VERSION_CONFLICT, the compare-and-set refused), or
	// the Slot's own version is behind the one already persisted
	// (STATE_STALE_VERSION). Both sides of the comparison are this system's
	// writes -- a concurrent Slot on the same series, a batch applied in part,
	// a previous owner's tail -- and retrying reads the same two versions
	// again. Named at the terminal by the scheduler; before it was, the
	// rounds reached here as internal_unknown and the row carried no code.
	"STATE_VERSION_CONFLICT": lands(CheckDefect),
	"STATE_STALE_VERSION":    lands(CheckDefect),
	// The Plan gap marker moved between this Slot's read and its write. Same
	// reading as the two above and for the same reason: both sides of the
	// comparison are this system's own writes, so the question the row should
	// send a reader to is which two Slots were writing the same Plan-level
	// marker. A defect rather than a dependency - the store answered, it
	// answered no.
	//
	// These are what a same-Slot retry then clears, which is why they need a
	// name more than most: the round completes, the object looks recovered,
	// and the only trace that a second writer exists is this code.
	// A reading, not a refusal: the Slot completed, and what this says is that
	// its evaluation produced a shape the contract forbids. It puts the object
	// under no line, deliberately -- until the shape is understood, counting
	// it against the deployment would put objects on the page for something
	// nobody has decided is their problem.
	"GAP_GUARD_DUPLICATED_ACROSS_BATCHES": isNormal,
	// A refusal, unlike the reading above, and deterministic: the Slot did not
	// complete, and re-running it from the same markers reaches the same
	// disagreement. The object is not detecting, so it belongs on the page.
	"GAP_GUARD_DISAGREE":      lands(CheckDefect),
	"GAP_APPLY_CONFLICT":      lands(CheckDefect),
	"GAP_APPLY_STALE_VERSION": lands(CheckDefect),
	// The write did not land at all. That is the store not answering, which is
	// the dependency's line, beside STATE_WRITE_RETRYABLE above.
	"GAP_WRITE_RETRYABLE": storeDown(),
	// The ownership store refused this deployment's own worker: its fence
	// went stale, the assignment names another worker, another owner holds
	// the lease, or the content scope moved under a fenced write. Each is a
	// mechanism of this system's -- a handover, a lease expiring, a scope
	// change taking effect -- and one round of any of them is that mechanism
	// working. An object does not reach a line on one round: it takes
	// DefaultDegradedRounds in a row, and a worker that keeps being refused
	// for an object it keeps trying is this deployment's ownership loop
	// disagreeing with its own store. Nobody outside can help with that, so
	// it is ours, whichever of the four words it wears.
	//
	// One of the four has a lawful run: a lease held by an owner that went
	// away without releasing stays BUSY to the next desired worker until the
	// lease's TTL runs out, so a clean pod kill is up to LeaseTTL of BUSY in a
	// row, and on a ten-second object three rounds is exactly that TTL. Today
	// no producer puts any of the four on a Slot's terminal reason -- they are
	// on the admission, lease and state lines and the refusals counter -- so
	// this row is not reachable; the first producer to make it reachable
	// (the content-scope work) has to bring the lease TTL onto the snapshot
	// and gate this line on the reason having held longer than TTL plus one
	// period, not on a round count. The mapping is kept so the code is
	// decided rather than absorbed by the default.
	"OWNERSHIP_STALE_FENCE": lands(CheckDefect),
	"OWNERSHIP_NOT_DESIRED": lands(CheckDefect),
	"OWNERSHIP_LEASE_BUSY":  lands(CheckDefect),
	"CONTENT_SCOPE_MOVED":   lands(CheckDefect),
	// A Plan this deployment cannot serve: it asks for a Snapshot kept longer
	// than the retention, or leaves its own queries no time to run. Neither is
	// weather and neither clears itself -- somebody changes the strategy or
	// the deployment -- and the strategy is not being evaluated meanwhile.
	"SNAPSHOT_RETENTION_INSUFFICIENT": lands(CheckDetectionAbandoned),
	"COMPLETION_OFFSET_BELOW_RESERVE": lands(CheckDetectionAbandoned),

	// The control plane did not give the runner something to run. A live read
	// found twelve objects whose strategies had been retired days earlier and
	// were still being retried every thirty seconds: the disposition was known
	// inside the system and never reached the runner.
	"BLOCKED_EXACT_SET_UNAVAILABLE": otherDown(),
	// A timeline that does not decode is a defect - corrupt bytes - not a
	// dependency that is down.
	"SCHEDULE_UNREADABLE": lands(CheckDefect),
	// A timeline whose key the store lost: the store did not have what the
	// round needed, as the span the reopen records is filed under it.
	"SCHEDULE_MISSING":        storeDown(),
	"SLOT_SOURCE_RETRY":       storeDown(),
	"VIEW_NOT_EXECUTABLE":     otherDown(),
	"PROGRESS_BEGIN_FAILED":   storeDown(),
	"PROGRESS_BEGIN_REJECTED": otherDown(),

	// Budgets this deployment allocates itself, at run time: work it gave up on
	// because of its own limits. The next step is capacity, the same as for a
	// span skipped for falling behind.
	"EXECUTION_BUDGET_EXHAUSTED":   lands(CheckDetectionAbandoned),
	"SLOT_BUDGET_EXCEEDED":         lands(CheckDetectionAbandoned),
	"STATE_BUDGET_EXCEEDED":        lands(CheckDetectionAbandoned),
	"VALIDATION_BUDGET_EXCEEDED":   lands(CheckDetectionAbandoned),
	"MESSAGE_BUDGET_EXCEEDED":      lands(CheckDetectionAbandoned),
	"READINESS_BUDGET_INVALID":     lands(CheckDetectionAbandoned),
	"RECORD_TOO_LARGE":             lands(CheckDetectionAbandoned),
	"RESOURCE_HARD_STOP":           lands(CheckDetectionAbandoned),
	"RESOURCE_POOL_HELD_BY_OTHERS": lands(CheckDetectionAbandoned),
	// The per-Slot capacity budgets, as the query failure names the one that
	// rejected: observability.CapacityBudgetFailureCode, one word per budget
	// and OTHER for a budget it does not know. The round's own reason for
	// the same rejection is RESOURCE_HARD_STOP above; the failure's word is
	// read first and used to fall through the table -- the row landed on
	// the fault line as "EVALUATE/UNLOCATED/UNLOCATED" and marked the
	// deployment degraded, for a rejection this deployment decided.
	"BUDGET_SERIES":          lands(CheckDetectionAbandoned),
	"BUDGET_RETAINED_BYTES":  lands(CheckDetectionAbandoned),
	"BUDGET_STATE_MUTATIONS": lands(CheckDetectionAbandoned),
	"BUDGET_EVENTS":          lands(CheckDetectionAbandoned),
	"BUDGET_GAP_MUTATIONS":   lands(CheckDetectionAbandoned),
	"BUDGET_OTHER":           lands(CheckDetectionAbandoned),

	// Budgets the strategy compiler applies to a definition. The compiler is
	// their only producer, emitting them when a definition does not fit within
	// the compile limits -- too many levels, algorithms, conditions, AST nodes,
	// or a trigger window beyond the cap -- and the control plane's catalog
	// files them beside ALGORITHM_UNSUPPORTED as one disposition. They are the
	// strategy's: a plan over budget needs to be made smaller.
	"PLAN_BUDGET_EXCEEDED":  lands(CheckPlanUnevaluable),
	"LEVEL_BUDGET_EXCEEDED": lands(CheckPlanUnevaluable),

	// A round that answered whole with a Level still held by a guard an
	// earlier round's gap opened: the question is why the guard has not yet
	// released, which is the undecided window's, as for a guard held at the
	// window (guardHeld) - not whether the backend answers, which it did.
	"GAP_GUARD_WARMING": lands(CheckWindowUndecided),

	// The backend answered and the deadline passed while this deployment was
	// decoding and delivering it: this deployment's, as the delivery detail
	// already files a round that failed on one (deliveryTimedOutThisRound).
	"QUERY_DELIVERY_TIMEOUT": lands(CheckDefect),
	// The backend was asked and did not answer usefully.
	"QUERY_TIMEOUT":     lands(CheckBackendNotAnswering),
	"QUERY_UNAVAILABLE": lands(CheckBackendNotAnswering),
	// A slice read ahead whose read ended with its context ended and was
	// answered as if whole: in practice the runner stopped the Slot - a
	// rollout, a handover - and the provider said it had finished. Its
	// answer is not one to take, as a backend's that did not answer usefully;
	// filed as this deployment's defect it would count a provider's word
	// after its cancellation as ours, every rollout. The retry reads again.
	"READ_AHEAD_CONTEXT_ENDED": lands(CheckBackendNotAnswering),
	// The backend answered and refused the query as written: the strategy's
	// query is what to look at, not whether the backend is up.
	"QUERY_REJECTED": lands(CheckQueryRefused),
	// The backend answered and the table or field the strategy names does
	// not route in its space: the strategy's, the same line the refusal's
	// detail files it under.
	"QUERY_TARGET_MISSING": lands(CheckQueryTargetMissing),
	// A Plan detected more often than it aggregates over a table whose
	// storage buckets on the aggregation grid: the definition cannot be
	// evaluated as written here, and its owner removes the detect_interval.
	"DETECT_INTERVAL_STORAGE_NOT_SLIDING": lands(CheckPlanUnevaluable),
	// A query with named outputs one of whose outputs answers two points at
	// one time and labels, __name__ aside: the definition cannot be
	// evaluated as written, and its owner aggregates each output to the
	// labels detection reads.
	"QUERY_NAMED_OUTPUT_DUPLICATE_KEY": lands(CheckPlanUnevaluable),
	"QUERY_PARTIAL":                    lands(CheckBackendNotAnswering),
	// The backend answered and the dependency holds no rows: the data the
	// algorithm compares against is missing, the same reading a series with
	// no history point gets.
	"QUERY_EMPTY":          lands(CheckSeriesDataMissing),
	"PROVIDER_UNAVAILABLE": lands(CheckBackendNotAnswering),
	"QUERY_NOT_READY":      lands(CheckBackendNotAnswering),
	"LATE_OUT_OF_WINDOW":   lands(CheckBackendNotAnswering),

	// Coarse readings for a window reason without counts.
	"HISTORY_GAPPED":  lands(CheckSeriesDataMissing),
	"HISTORY_WARMING": lands(CheckWindowUndecided),
	// An input of an item detected over several with no point of the
	// series: the series' data is missing from that input, and the round is
	// undecided for it.
	"MULTI_DETECT_INPUT_MISSING": lands(CheckSeriesDataMissing),

	// The strategy's own configuration, or a change to it. Outside its own
	// effective time is the configuration doing what it was written to do.
	"CONFIG_DRIFT": lands(CheckConfigUnresolved),
	// The same selection coming back after a PLAN_NOT_ACTIVE stretch: nothing
	// changed for anyone to resolve, and the next Slot runs as before.
	"PLAN_REACTIVATED":        isNormal,
	"EFFECTIVE_TIME_INACTIVE": isNormal,
	"EFFECTIVE_TIME_UNKNOWN":  lands(CheckConfigUnresolved),

	// The definition cannot be evaluated as written.
	"ALGORITHM_UNSUPPORTED":                 lands(CheckPlanUnevaluable),
	"MULTIPLE_EVALUATION_UNITS_UNSUPPORTED": lands(CheckPlanUnevaluable),
	"REQUIRED_FEATURE_UNSUPPORTED":          lands(CheckPlanUnevaluable),
	"SCHEMA_MAJOR_UNSUPPORTED":              lands(CheckPlanUnevaluable),
	"PLAN_INVALID":                          lands(CheckPlanUnevaluable),
	"PLAN_DUPLICATE_LEVEL_ID":               lands(CheckPlanUnevaluable),
	// The strategy turned no-data detection on and this build cannot compile
	// the settings, or cannot derive the expected set the target implies.
	//
	// Under no line. It used to land here because the whole Plan was withheld,
	// and the comment argued that a half-wired Plan answers "is this strategy
	// covered" with neither yes nor no. The ruling went the other way and the
	// argument with it: the strategy is evaluated, its thresholds detect, and
	// only its absence detection is suspended. Putting it under "the Plan
	// cannot be evaluated" would file a working strategy as a broken one, and
	// the half that is off is not invisible -- it is counted in
	// catalog_no_data_plans under its own suspended source and listed by
	// strategy, which is the coverage question this belongs to rather than a
	// first-screen line.
	"NO_DATA_CONFIG_INVALID":     isNormal,
	"NO_DATA_ROSTER_UNSUPPORTED": isNormal,
	// The shape the config layer cannot see: a no-data setting that passes
	// validation and then runs its trigger window past a compile limit refuses
	// the whole definition. A reader met by this has a strategy that detects
	// nothing, which is the line above rather than the one beside it. A reading
	// keyed by code alone cannot tell two states apart under one code, which is
	// why this shape has its own.
	"NO_DATA_PLAN_UNCOMPILABLE": lands(CheckPlanUnevaluable),
	// The definition's input projection, not this deployment's state
	// projection: the compiler emits it for a plan whose input_projection is
	// invalid, and the catalog files it as CONFIG_REJECTED beside PLAN_INVALID.
	// The Plan's effective time. The definition names a window or a calendar
	// the compiler cannot turn into a rule, so the strategy detects nothing
	// until it is fixed - the same line as any other definition that cannot be
	// evaluated. The two that are not the definition's fault are below.
	"EFFECTIVE_TIME_INVALID":                   lands(CheckPlanUnevaluable),
	"EFFECTIVE_TIME_SNAPSHOT_INVALID":          lands(CheckPlanUnevaluable),
	"EFFECTIVE_TIME_SNAPSHOT_STATUS_INVALID":   lands(CheckPlanUnevaluable),
	"EFFECTIVE_TIME_CALENDAR_IDENTITY_INVALID": lands(CheckPlanUnevaluable),
	"EFFECTIVE_TIME_CALENDAR_DUPLICATE":        lands(CheckPlanUnevaluable),
	"EFFECTIVE_TIME_CALENDAR_ITEMS_MISSING":    lands(CheckPlanUnevaluable),
	"EFFECTIVE_TIME_ITEM_DUPLICATE":            lands(CheckPlanUnevaluable),
	"EFFECTIVE_TIME_ITEM_INVALID":              lands(CheckPlanUnevaluable),
	"EFFECTIVE_TIME_ITEM_TIME_INVALID":         lands(CheckPlanUnevaluable),
	"EFFECTIVE_TIME_TIME_KIND_INVALID":         lands(CheckPlanUnevaluable),
	"EFFECTIVE_TIME_TIMEZONE_INVALID":          lands(CheckPlanUnevaluable),
	"EFFECTIVE_TIME_REPEAT_INVALID":            lands(CheckPlanUnevaluable),
	"EFFECTIVE_TIME_REPEAT_LIST_INVALID":       lands(CheckPlanUnevaluable),
	"EFFECTIVE_TIME_REPEAT_EVERY_INVALID":      lands(CheckPlanUnevaluable),
	"EFFECTIVE_TIME_REPEAT_UNTIL_INVALID":      lands(CheckPlanUnevaluable),
	// This build cannot read the snapshot's schema: a newer writer, and
	// nothing in the definition or the deployment to change.
	"EFFECTIVE_TIME_SCHEMA_UNSUPPORTED": lands(CheckPlanUnevaluable),
	// The snapshot did not arrive, or arrived without the calendar the
	// strategy names. The definition is not wrong and this build is not
	// lacking anything; a piece of the source is missing, and the strategy
	// detects nothing until it comes -- the line the catalog files these
	// four under (SOURCE_INCOMPLETE), so a strategy withheld for one and a
	// Plan that met one at run time read the same and go to the same owner.
	"EFFECTIVE_TIME_SNAPSHOT_UNAVAILABLE": lands(CheckSourceIncomplete),
	"EFFECTIVE_TIME_CALENDARS_MISSING":    lands(CheckSourceIncomplete),
	"EFFECTIVE_TIME_CALENDAR_NOT_PRESENT": lands(CheckSourceIncomplete),
	"EFFECTIVE_TIME_CALENDAR_MISSING":     lands(CheckSourceIncomplete),
	// A terminal this build's table has no entry for. It is one strategy's
	// refusal like any other, and the compiler's own code travels in the
	// disposition's detail so the next reader is not guessing.
	"COMPILER_TERMINAL_UNCLASSIFIED":      lands(CheckPlanUnevaluable),
	"PROJECTION_INVALID":                  lands(CheckPlanUnevaluable),
	"PLAN_SET_CONFLICT":                   lands(CheckPlanUnevaluable),
	"LEVEL_INVALID":                       lands(CheckPlanUnevaluable),
	"SELECTOR_INVALID":                    lands(CheckPlanUnevaluable),
	"SELECTOR_ORDINAL_INVALID":            lands(CheckPlanUnevaluable),
	"REQUIRED_VALUE_MISSING":              lands(CheckPlanUnevaluable),
	"REQUIRED_VALUE_TYPE_MISMATCH":        lands(CheckPlanUnevaluable),
	"REQUIRED_VALUE_NORMALIZATION_FAILED": lands(CheckPlanUnevaluable),
	"TIME_INVALID":                        lands(CheckPlanUnevaluable),
	"TENANT_INVALID":                      lands(CheckPlanUnevaluable),
	"MALFORMED_JSON":                      lands(CheckPlanUnevaluable),
	"PAYLOAD_DIGEST_MISMATCH":             lands(CheckPlanUnevaluable),
	"RECORD_INVALID":                      lands(CheckPlanUnevaluable),
	"RECORD_IDENTITY_CONFLICT":            lands(CheckPlanUnevaluable),
}

// The tracker's own vocabularies fold in the same way: an outcome word the
// tracker writes into reason_code has to reach a check, or it falls through
// to DEFECT as unclassified and counts against the deployment for want of
// anyone having said otherwise.
func init() {
	// Rounds that produced nothing. A source this deployment could not read
	// is a dependency; a round that panicked is a defect.
	for _, outcome := range BlockedOutcomes {
		if outcome == "panic" || outcome == "other_error" {
			codeChecks[outcome] = lands(CheckDefect)
			continue
		}
		codeChecks[outcome] = otherDown()
	}
	// The result contract refused what this deployment produced. An invariant
	// this deployment violated is its own, and it repeats until fixed.
	for _, refusal := range ResultContractRefusals {
		codeChecks[refusal] = lands(CheckDefect)
	}
}

// sortOldestFirst orders a list oldest first, then by name so the order is
// total. It is here rather than on the page so that page two continues page
// one, and an object that has been in its state for a day -- costing whatever
// it costs for a day -- is on page one.
func sortOldestFirst(list []Anomaly) {
	for i := 1; i < len(list); i++ {
		for j := i; j > 0 && before(list[j], list[j-1]); j-- {
			list[j], list[j-1] = list[j-1], list[j]
		}
	}
}

func before(left, right Anomaly) bool {
	if !left.Since.Equal(right.Since) {
		return left.Since.Before(right.Since)
	}
	return left.QueryGroup < right.QueryGroup
}
