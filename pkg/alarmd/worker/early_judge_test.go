// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package worker_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/access"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/evaluation"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeperiod"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/worker"
)

// capturedEvaluator is the Slot's evaluator, keeping each request it is
// asked.
type capturedEvaluator struct {
	execution.Evaluator
	mu       sync.Mutex
	requests []execution.EvaluationRequest
}

func (evaluator *capturedEvaluator) Evaluate(ctx context.Context, request execution.EvaluationRequest) (execution.EvaluationResult, error) {
	evaluator.mu.Lock()
	evaluator.requests = append(evaluator.requests, request)
	evaluator.mu.Unlock()
	return evaluator.Evaluator.Evaluate(ctx, request)
}

// earlyEvaluator answers every early judgement with judged, or err, keeping
// each request and the open periods it was asked over.
type earlyEvaluator struct {
	judged   evaluation.EarlyJudgement
	err      error
	requests []execution.EvaluationRequest
	open     [][]int64
}

func (evaluator *earlyEvaluator) JudgeEarly(_ context.Context, request execution.EvaluationRequest, open []int64) (evaluation.EarlyJudgement, error) {
	evaluator.requests = append(evaluator.requests, request)
	evaluator.open = append(evaluator.open, slices.Clone(open))
	return evaluator.judged, evaluator.err
}

// portsDelivery delivers an early point by the Slot's own query source, as
// the period source delivers it by the period's provider
// (realtimeperiod.Source's DeliverEarly).
type portsDelivery struct {
	source execution.QueryExecutionSource
}

func (delivery portsDelivery) DeliverEarly(ctx context.Context, contractRef execution.FrozenExecutionContractRef, _ access.FrozenPlan,
	_ realtimeperiod.EarlyPoint, consumer execution.QueryExecutionConsumer) (execution.QueryExecutionCompletion, error) {
	return delivery.source.Execute(ctx, execution.QueryExecutionRequest{Contract: contractRef, Operation: execution.OperationNormal,
		AttemptNo: 1}, consumer)
}

// templateDelivery delivers by the Slot's own query source a completion
// that admits no record of the series - access leaving out a record its
// targets as resolved now do not take - each consumer's binding only the
// completion's EMPTY template, as access projects it (completionBindings).
type templateDelivery struct {
	source execution.QueryExecutionSource
}

func (delivery templateDelivery) DeliverEarly(ctx context.Context, contractRef execution.FrozenExecutionContractRef, _ access.FrozenPlan,
	_ realtimeperiod.EarlyPoint, consumer execution.QueryExecutionConsumer) (execution.QueryExecutionCompletion, error) {
	filtered := &filteringConsumer{QueryExecutionConsumer: consumer}
	completion, err := delivery.source.Execute(ctx, execution.QueryExecutionRequest{Contract: contractRef, Operation: execution.OperationNormal,
		AttemptNo: 1}, filtered)
	if err != nil {
		return completion, err
	}
	for _, binding := range filtered.dropped {
		template := binding
		template.Dataset = execution.NewDataset(nil)
		template.View, _ = execution.NewDatasetView(template.Dataset, []uint32{})
		template.DataState = execution.DataStateEmpty
		completion.CompletionBindings = append(completion.CompletionBindings, template)
	}
	return completion, nil
}

// filteringConsumer takes no series, keeping the bindings it was offered.
type filteringConsumer struct {
	execution.QueryExecutionConsumer
	dropped []execution.NamedInputBinding
}

func (consumer *filteringConsumer) ConsumeSeries(_ context.Context, batch execution.SeriesExecutionBatch) error {
	consumer.dropped = append(consumer.dropped, batch.Inputs...)
	return nil
}

// earlyPeriod is the fixture's period the Slot reads.
const earlyPeriod = int64(1_788_000_000 - 60)

// earlyJudgeRig is a coordinator over the recording ports and its early
// judge, the Slot of the fixture's period frozen as slotRequest's.
type earlyJudgeRig struct {
	ports       *recordingPorts
	coordinator *worker.SlotExecutionCoordinator
	slot        *capturedEvaluator
	early       *earlyEvaluator
	judge       *worker.EarlyJudge
	slotMoved   bool
	record      contract.CanonicalRecordV2
	revision    string
	state       execution.StateStore
	delivery    worker.EarlyDelivery
	// targets, when set, resolves the Plans' targets.
	targets worker.TargetResolver
	// frozenReads counts the reads of the period's Slot (FrozenPlans);
	// revise, when set, is how the Slot's contract is frozen now, and
	// resolving runs as one is read. delivered is the contract each point
	// was delivered by.
	frozenReads int
	revise      func(*execution.FrozenExecutionContractRef)
	resolving   func()
	delivered   []execution.FrozenExecutionContractRef
	// now, when set, is the judge's clock; the Slot's evaluation time
	// otherwise.
	now time.Time

	// slotReads is how the Slot of each point's period was come by, as the judge said.
	slotReads []string
}

// contractsDelivered is a delivery that keeps the contract each point is
// delivered by.
type contractsDelivered struct {
	worker.EarlyDelivery
	seen *[]execution.FrozenExecutionContractRef
}

func (delivery contractsDelivered) DeliverEarly(ctx context.Context, contractRef execution.FrozenExecutionContractRef, plan access.FrozenPlan,
	point realtimeperiod.EarlyPoint, consumer execution.QueryExecutionConsumer) (execution.QueryExecutionCompletion, error) {
	*delivery.seen = append(*delivery.seen, contractRef)
	return delivery.EarlyDelivery.DeliverEarly(ctx, contractRef, plan, point, consumer)
}

func newEarlyJudgeRig(t *testing.T, configure func(*earlyJudgeRig)) *earlyJudgeRig {
	t.Helper()
	trace := []string{}
	r := &earlyJudgeRig{ports: &recordingPorts{trace: &trace, ready: true}, early: &earlyEvaluator{
		judged: evaluation.EarlyJudgement{Result: evaluation.EarlyNotAbnormal}}}
	r.slot = &capturedEvaluator{Evaluator: r.ports}
	r.state = r.ports
	input := validInternalExecution()
	r.record = input.Inputs[0].Dataset.Records()[0]
	revision, err := realtimeperiod.HeldRevision(input.DuePlans[0].CompiledPlan)
	if err != nil {
		t.Fatal(err)
	}
	r.revision = revision
	if configure != nil {
		configure(r)
	}
	ports := r.ports
	coordinator, err := worker.NewSlotExecutionCoordinator(worker.Ports{OpenAlerts: ports, Finalization: ports, Activation: ports,
		Query: ports, Sequencer: ports, Evaluator: r.slot, Admission: ports, GapGuard: ports, NoData: worker.SharedNoDataStore,
		Hosts: worker.SharedHostBusiness, Events: ports, State: r.state, Progress: ports, Targets: r.targets,
		Observer: observability.ObserverFunc(func(context.Context, observability.Observation) {})},
		worker.ProvisionalBudget{MaxSeries: 100, MaxRetainedBytes: 1 << 20, MaxStateMutations: 100, MaxEvents: 100, MaxGapMutations: 10})
	if err != nil {
		t.Fatal(err)
	}
	var delivery worker.EarlyDelivery = portsDelivery{source: ports}
	if r.delivery != nil {
		delivery = r.delivery
	}
	delivery = contractsDelivered{EarlyDelivery: delivery, seen: &r.delivered}
	r.judge, err = worker.NewEarlyJudge(coordinator, worker.EarlyJudgeConfig{Evaluator: r.early, Delivery: delivery,
		FrozenPlans: func(_ context.Context, queryGroup execution.QueryGroupIdentity, start int64) (execution.EvaluationTime,
			execution.FrozenExecutionContractRef, access.FrozenPlan, error) {
			r.frozenReads++
			if r.slotMoved {
				return 0, execution.FrozenExecutionContractRef{}, access.FrozenPlan{}, realtimeperiod.ErrPeriodSlotMoved
			}
			contractRef := slotRequest(execution.OperationNormal).Contract
			if queryGroup != contractRef.Slot.QueryGroup || start != earlyPeriod {
				return 0, execution.FrozenExecutionContractRef{}, access.FrozenPlan{}, errors.New("fixture: another period")
			}
			if r.revise != nil {
				r.revise(&contractRef)
			}
			if r.resolving != nil {
				r.resolving()
			}
			return contractRef.Slot.EvaluationTime, contractRef, access.FrozenPlan{}, nil
		},
		ObserveSlotRead: func(result string) { r.slotReads = append(r.slotReads, result) },
		Now: func() time.Time {
			if !r.now.IsZero() {
				return r.now
			}
			return time.Unix(int64(slotRequest(execution.OperationNormal).Contract.Slot.EvaluationTime), 0)
		}})
	if err != nil {
		t.Fatal(err)
	}
	r.coordinator = coordinator
	return r
}

// judgeOne is how judge answers request asked alone.
func judgeOne(judge *worker.EarlyJudge, request realtimeperiod.EarlyRequest) (realtimeperiod.EarlyVerdict, error) {
	answers := judge.JudgeEarly(context.Background(), []realtimeperiod.EarlyRequest{request})
	return answers[0].Verdict, answers[0].Err
}

// request is the writer's request for the fixture's record, judged under
// revision, over open.
func (r *earlyJudgeRig) request(open ...int64) realtimeperiod.EarlyRequest {
	return realtimeperiod.EarlyRequest{Point: realtimeperiod.EarlyPoint{QueryGroup: "query-group", Plan: planIdentity(),
		PeriodStart: earlyPeriod, Held: realtimeperiod.HeldPlan{Identity: planIdentity(), Revision: r.revision}},
		Record: r.record, Open: open}
}

// comparableEvaluation is a request as two of one series compare: its
// Plans by their fingerprints, its effective time facts by what they say
// of each Level - their windows are of the instant each decided at - each
// binding's records apart from its Dataset, its decision time and open
// alert copy left out: an early judgement decides at its own instant and
// carries no copy, which an ABNORMAL record does not read (016 B5 section
// 4).
type comparableEvaluation struct {
	request   execution.EvaluationRequest
	plans     []string
	effective []string
	records   [][]contract.CanonicalRecordV2
}

func comparableOf(request execution.EvaluationRequest) comparableEvaluation {
	var compared comparableEvaluation
	request.Header.DecisionTime, request.OpenAlerts = 0, nil
	request.Header.DuePlans = slices.Clone(request.Header.DuePlans)
	for index := range request.Header.DuePlans {
		fingerprints := request.Header.DuePlans[index].CompiledPlan.Fingerprints()
		compared.plans = append(compared.plans, fingerprints.Detect+"/"+fingerprints.Trigger)
		request.Header.DuePlans[index].CompiledPlan = nil
	}
	for _, bound := range request.Header.EffectiveTimeFacts {
		compared.effective = append(compared.effective, fmt.Sprintf("%+v %s %s", bound.Consumer, bound.SeriesIdentity, bound.Fact.Status()))
	}
	request.Header.EffectiveTimeFacts = nil
	request.Inputs = slices.Clone(request.Inputs)
	for index := range request.Inputs {
		bindings := slices.Clone(request.Inputs[index].Inputs)
		for position := range bindings {
			if bindings[position].Dataset != nil {
				compared.records = append(compared.records, bindings[position].Dataset.Records())
			}
			bindings[position].Dataset, bindings[position].View = nil, nil
		}
		request.Inputs[index].Inputs = bindings
	}
	compared.request = request
	return compared
}

// An early judgement is asked the request the period's Slot evaluates the
// series by: built from the Slot's delivery by the Slot's code - its
// header, every input's bindings whole, its State, the group's markers,
// its host overlay and named outputs - decided at its own instant and
// carrying no open alert copy (016 B5 4b).
func TestAnEarlyJudgementIsAskedTheRequestItsPeriodsSlotEvaluatesTheSeriesBy(t *testing.T) {
	// Its host placed by id with another address: the alert identity of the
	// early event and the closing one reads the same overlay (section 6,
	// cell 10).
	r := newEarlyJudgeRig(t, func(r *earlyJudgeRig) {
		r.ports.hostOverlays = map[execution.PlanIdentity]map[string]json.RawMessage{
			planIdentity(): {"bk_target_ip": json.RawMessage(`"198.51.100.8"`), "bk_target_cloud_id": json.RawMessage(`"0"`)}}
	})
	if _, err := judgeOne(r.judge, r.request()); err != nil {
		t.Fatalf("judged early: %v", err)
	}
	result, err := r.coordinator.Execute(context.Background(), slotRequest(execution.OperationNormal))
	if err != nil || !result.Completed {
		t.Fatalf("Execute() result=%+v error=%v", result, err)
	}
	var closing []execution.EvaluationRequest
	for _, request := range r.slot.requests {
		if len(request.Inputs) != 0 && request.Inputs[0].SeriesIdentity == execution.SeriesIdentityDigest(r.record.DimensionIdentity.Digest) {
			closing = append(closing, request)
		}
	}
	if len(closing) != 1 || len(r.early.requests) != 1 {
		t.Fatalf("%d closing requests of the series, %d early: want one each", len(closing), len(r.early.requests))
	}
	if closing[0].HostOverlay == nil {
		t.Fatal("fixture: the Slot evaluates the series with no host overlay")
	}
	if early, slot := comparableOf(r.early.requests[0]), comparableOf(closing[0]); !reflect.DeepEqual(early, slot) {
		t.Fatalf("asked early\n%+v\nthe Slot evaluates\n%+v\nwant one request", early, slot)
	}
}

// An early judgement says why it writes nothing, and asks nothing it need
// not: a Plan the period's Slot is not frozen with as the point was judged
// - another revision of its Levels, not due, the Slot moved - is
// plan_revised; an activation moved, or forcing the Plan to warm up, is
// activation_not_settled; a State not read, state_unread; a series the
// delivery admits no record of - its targets as resolved now leaving it out
// - not_admitted, rather than one built from the completion's templates
// alone; a series its period's Slot applied already, slot_applied - none
// asked; a judgement that turns on an open period, or comes to no ABNORMAL
// record, is said as it came (016 B5 section 5).
func TestAnEarlyJudgementSaysWhyItWritesNothing(t *testing.T) {
	for _, tc := range []struct {
		name   string
		set    func(*earlyJudgeRig)
		plan   execution.PlanIdentity
		want   string
		judged bool
	}{
		{name: "another revision", set: func(r *earlyJudgeRig) { r.revision = "another" }, want: observability.RealtimeEarlyPlanRevised},
		{name: "the Slot moved", set: func(r *earlyJudgeRig) { r.slotMoved = true }, want: observability.RealtimeEarlyPlanRevised},
		{name: "not due", plan: execution.PlanIdentity{TenantID: "tenant", BusinessID: "2", StrategyID: "99"},
			want: observability.RealtimeEarlyPlanRevised},
		{name: "an activation moved", set: func(r *earlyJudgeRig) { r.ports.activationChangeAt = 1 },
			want: observability.RealtimeEarlyActivationNotSettled},
		{name: "forced to warm up, its marker short of it", set: func(r *earlyJudgeRig) {
			r.ports.activationForceWarming, r.ports.gapMissing = true, true
		},
			want: observability.RealtimeEarlyActivationNotSettled},
		{name: "State not read", set: func(r *earlyJudgeRig) { r.ports.stateLoadStatus = execution.StateRetryableIO },
			want: observability.RealtimeEarlyStateUnread},
		// Its State at the version this period's Slot writes it at: the Slot
		// applied the series, and wrote its event, already.
		{name: "applied by the Slot already", set: func(r *earlyJudgeRig) { r.ports.alreadyApplied = true },
			want: observability.RealtimeEarlySlotApplied},
		{name: "its series not delivered", set: func(r *earlyJudgeRig) {
			r.record.DimensionIdentity.Digest = "e" + r.record.DimensionIdentity.Digest[1:]
		}, want: observability.RealtimeEarlyNotAdmitted},
		{name: "its series not admitted, the completion carrying its templates", set: func(r *earlyJudgeRig) {
			r.delivery = templateDelivery{source: r.ports}
		}, want: observability.RealtimeEarlyNotAdmitted},
		{name: "deferred", set: func(r *earlyJudgeRig) {
			r.early.judged = evaluation.EarlyJudgement{Result: evaluation.EarlyDeferredOpenPeriod}
		}, want: observability.RealtimeEarlyDeferredOpenPeriod, judged: true},
		{name: "not abnormal", want: observability.RealtimeEarlyNotAbnormal, judged: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newEarlyJudgeRig(t, tc.set)
			request := r.request()
			if tc.plan != (execution.PlanIdentity{}) {
				request.Point.Plan = tc.plan
			}
			verdict, err := judgeOne(r.judge, request)
			if err != nil || verdict.Event != nil || verdict.NotWritten != tc.want || (len(r.early.requests) == 1) != tc.judged {
				t.Fatalf("verdict %+v, error %v, judged %d: want %q written nothing, judged %v", verdict, err,
					len(r.early.requests), tc.want, tc.judged)
			}
		})
	}
}

// A record judged ABNORMAL whichever way its open periods close is the
// event to write: the one ABNORMAL event the judgement wrote. A judgement
// that wrote none, or failed, is no verdict (016 B5 section 4).
func TestAnEarlyJudgementOfAnAbnormalRecordIsItsEvent(t *testing.T) {
	abnormal := func(events ...contract.TriggerEventV1) evaluation.EarlyJudgement {
		return evaluation.EarlyJudgement{Result: evaluation.EarlyAbnormal, Plan: execution.PlanEvaluationResult{
			StateResults: []execution.StateEvaluation{{Events: events}}}}
	}
	event := contract.TriggerEventV1{EventID: "early-event", EventKind: contract.TriggerEventAbnormal}
	r := newEarlyJudgeRig(t, func(r *earlyJudgeRig) { r.early.judged = abnormal(event) })
	verdict, err := judgeOne(r.judge, r.request())
	if err != nil || verdict.Event == nil || verdict.Event.EventID != "early-event" || verdict.NotWritten != "" {
		t.Fatalf("verdict %+v, error %v: want the ABNORMAL event", verdict, err)
	}
	for name, set := range map[string]func(*earlyJudgeRig){
		"no event":        func(r *earlyJudgeRig) { r.early.judged = abnormal() },
		"judging failed":  func(r *earlyJudgeRig) { r.early.err = errors.New("evaluate") },
		"another outcome": func(r *earlyJudgeRig) { r.early.judged = evaluation.EarlyJudgement{Result: "misjudged"} },
		// The Slot reads the period short of whole: not the period it reads
		// as it closes.
		"a query not whole": func(r *earlyJudgeRig) { r.ports.degraded = true },
	} {
		r := newEarlyJudgeRig(t, set)
		if verdict, err := judgeOne(r.judge, r.request()); err == nil {
			t.Fatalf("%s: verdict %+v, want an error", name, verdict)
		}
	}
}

// historyState is the Slot's State, the series' view - written by an
// earlier Slot - holding a point of each of committed, NORMAL at every
// Level of the fixture's Plan.
type historyState struct {
	*recordingPorts
	committed []int64
}

func (state historyState) LoadRuntime(ctx context.Context, request execution.StatePreflightRequest) (execution.StatePreflightResult, error) {
	loaded, err := state.recordingPorts.LoadRuntime(ctx, request)
	plan := compiledPlanForTest(nil)
	for index := range loaded.Items {
		for _, start := range state.committed {
			point := execution.StateHistoryPoint{RecordID: fmt.Sprintf("%064x", start), SourceTime: start}
			for _, level := range plan.Levels().All() {
				point.Levels = append(point.Levels, execution.StateLevelFact{LevelID: level.Definition().LevelID,
					DetectFingerprint: level.Fingerprints().Detect, Result: execution.LevelFactNormal})
			}
			loaded.Items[index].History = append(loaded.Items[index].History, point)
		}
	}
	return loaded, err
}

// A period the writer saw open whose point the series' State holds was
// committed since: the judgement is over the periods still open (016 B5
// section 2.1).
func TestAnEarlyJudgementIsOverThePeriodsItsStateDoesNotHold(t *testing.T) {
	r := newEarlyJudgeRig(t, func(r *earlyJudgeRig) {
		// Found as an earlier Slot wrote it, older than this one's version.
		r.ports.alreadyApplied = true
		r.ports.storedVersion = &execution.ApplyVersion{StateApplyEpoch: 1, EvaluationTime: frozenContract().Slot.EvaluationTime - 60,
			SlotDigest: "previous-slot"}
		r.state = historyState{recordingPorts: r.ports, committed: []int64{earlyPeriod - 120}}
	})
	if _, err := judgeOne(r.judge, r.request(earlyPeriod-120, earlyPeriod-60)); err != nil {
		t.Fatal(err)
	}
	if len(r.early.open) != 1 || !slices.Equal(r.early.open[0], []int64{earlyPeriod - 60}) {
		t.Fatalf("judged over %v, want the period the State does not hold", r.early.open)
	}
}
