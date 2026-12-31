// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2025 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-redis/redis/v8"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/config"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/controlplane"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/fleet"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/internal/testwait"
	enginekafka "github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/kafka"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/metric"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/ownership"
)

// configuringPhaseTwoEventSink records the converters it was configured
// with, so a test can see that a sink opened late received the ones
// configured while it was closed.
type configuringPhaseTwoEventSink struct {
	recordingPhaseTwoEventSink
	standardConfigured bool
	legacyTopic        string
}

func (s *configuringPhaseTwoEventSink) ConfigureStandardOutput(enginekafka.StandardEventConverter) error {
	s.standardConfigured = true
	return nil
}

func (s *configuringPhaseTwoEventSink) ConfigureLegacyOutput(_ enginekafka.LegacyEventConverter, topic string, _ int) error {
	s.legacyTopic = topic
	return nil
}

// WriteBatch records without validating: what is under test is whether the
// write reached the inner sink, not the event's shape.
func (s *configuringPhaseTwoEventSink) WriteBatch(_ context.Context, events []contract.TriggerEventV1) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.refuse != nil {
		if err := s.refuse(events); err != nil {
			return err
		}
	}
	s.events = append(s.events, events...)
	return nil
}

// failingThenOpeningOpener fails the first failures attempts and then opens
// the sink it was given.
type failingThenOpeningOpener struct {
	mu       sync.Mutex
	failures int
	calls    int
	sink     productionPhaseTwoEventSink
}

func (opener *failingThenOpeningOpener) Open() (productionPhaseTwoEventSink, error) {
	opener.mu.Lock()
	defer opener.mu.Unlock()
	opener.calls++
	if opener.calls <= opener.failures {
		return nil, errors.New("kafka trigger event sink: open producer: client has run out of available brokers (last dial kafka://user:secret@broker:9092)")
	}
	return opener.sink, nil
}

// The sink that did not open is retried on a doubling interval capped at
// thirty seconds, and the process is told after every attempt; the sink
// opened late receives the converters configured while it was closed, and
// a write before then is a retryable output dependency, not a lost event.
func TestLazyOutputSinkRetriesWithDoublingIntervalsCappedAndConfiguresLate(t *testing.T) {
	inner := &configuringPhaseTwoEventSink{}
	opener := &failingThenOpeningOpener{failures: 8, sink: inner}
	clock := time.Unix(1_700_000_000, 0)
	sink, err := newLazyOutputSink(opener, func() time.Time { return clock })
	if err != nil {
		t.Fatal(err)
	}
	var waits []time.Duration
	var waitsMu sync.Mutex
	released := make(chan struct{})
	sink.sleep = func(ctx context.Context, wait time.Duration) bool {
		waitsMu.Lock()
		waits = append(waits, wait)
		waitsMu.Unlock()
		select {
		case <-ctx.Done():
			return false
		case <-released:
			return true
		}
	}
	var states []outputSinkState
	var statesMu sync.Mutex
	sink.SetOnChange(func(state outputSinkState) {
		statesMu.Lock()
		states = append(states, state)
		statesMu.Unlock()
	})
	if err := sink.ConfigureStandardOutput(nil); err != nil {
		t.Fatal(err)
	}
	if err := sink.ConfigureLegacyOutput(nil, "compat-topic", 1024); err != nil {
		t.Fatal(err)
	}

	sink.Start()
	// The first attempt ran inline and failed: not ready, one attempt, the
	// failure kept without the credential, and a write refused as retryable.
	first := sink.State()
	if first.Ready || first.Attempts != 1 || first.LastFailureAt != clock || !strings.Contains(first.LastFailure, "run out of available brokers") {
		t.Fatalf("state after the first attempt = %+v, want not ready after one failed attempt", first)
	}
	// The text goes through the same redaction the log lines do.
	if strings.Contains(first.LastFailure, "secret@") {
		t.Fatalf("failure text kept a credential: %q", first.LastFailure)
	}
	err = sink.WriteBatch(context.Background(), []contract.TriggerEventV1{{}})
	var retryable interface{ RetryableOutputDependency() }
	if err == nil || !errors.As(err, &retryable) {
		t.Fatalf("write before the sink opened = %v, want a retryable output dependency error", err)
	}
	if len(inner.events) != 0 {
		t.Fatalf("a write before the sink opened reached the inner sink: %+v", inner.events)
	}

	close(released)
	sink.retrying.Wait()
	final := sink.State()
	if !final.Ready || final.Attempts != 9 || final.Since != clock || final.LastFailure != "" || !final.LastFailureAt.IsZero() {
		t.Fatalf("state after opening = %+v, want ready on the ninth attempt with the failure cleared", final)
	}
	wantWaits := []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second,
		30 * time.Second, 30 * time.Second, 30 * time.Second}
	waitsMu.Lock()
	gotWaits := append([]time.Duration(nil), waits...)
	waitsMu.Unlock()
	if !reflect.DeepEqual(gotWaits, wantWaits) {
		t.Fatalf("retry intervals = %v, want doubling from 1s and capped at 30s: %v", gotWaits, wantWaits)
	}
	if !inner.standardConfigured || inner.legacyTopic != "compat-topic" {
		t.Fatalf("the sink opened late was not given the converters configured while closed: standard=%v legacy=%q", inner.standardConfigured, inner.legacyTopic)
	}
	statesMu.Lock()
	reported := append([]outputSinkState(nil), states...)
	statesMu.Unlock()
	if len(reported) != 9 || reported[0].Ready || !reported[8].Ready || reported[8].Attempts != 9 {
		t.Fatalf("reported states = %d (first %+v, last %+v), want one per attempt ending ready", len(reported), reported[0], reported[len(reported)-1])
	}
	if err := sink.WriteBatch(context.Background(), []contract.TriggerEventV1{{EventID: "e1"}}); err != nil {
		t.Fatalf("write after opening = %v", err)
	}
	if len(inner.events) != 1 {
		t.Fatalf("write after opening did not reach the inner sink: %+v", inner.events)
	}
	if err := sink.Close(); err != nil || !inner.closed {
		t.Fatalf("Close() = %v, inner closed = %v", err, inner.closed)
	}
}

// Closing a sink that is still retrying ends the retry; a sink that opens
// after the close is closed again rather than kept.
func TestLazyOutputSinkCloseEndsTheRetry(t *testing.T) {
	inner := &configuringPhaseTwoEventSink{}
	opener := &failingThenOpeningOpener{failures: 1 << 20, sink: inner}
	sink, err := newLazyOutputSink(opener, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	released := make(chan struct{})
	sink.sleep = func(ctx context.Context, _ time.Duration) bool {
		select {
		case <-ctx.Done():
			return false
		case <-released:
			return true
		}
	}
	sink.Start()
	done := make(chan error, 1)
	go func() { done <- sink.Close() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Close() = %v", err)
		}
	case <-testwait.Expired(t):
		t.Fatal("Close() did not end the retry loop")
	}
	if state := sink.State(); state.Ready || state.Attempts != 1 {
		t.Fatalf("state after close = %+v, want the single attempt made before the close", state)
	}
}

// negotiatingOpener fails its first attempt the way an open does when a broker
// does not answer ApiVersions -- carrying the answers it did get -- and opens
// the sink it was given on the next.
type negotiatingOpener struct {
	mu    sync.Mutex
	calls int
	sink  productionPhaseTwoEventSink
}

func (opener *negotiatingOpener) Open() (productionPhaseTwoEventSink, error) {
	opener.mu.Lock()
	defer opener.mu.Unlock()
	opener.calls++
	if opener.calls == 1 {
		return nil, &enginekafka.ProtocolNegotiationError{
			Negotiation: enginekafka.ProtocolNegotiation{
				Configured: "0.10.2.0", Wanted: "0.11.0.0", Negotiated: "0.10.2.0", ProduceVersion: 2, WantedProduceVersion: 3,
				Brokers: []enginekafka.BrokerProtocol{
					{Address: "b1:9092", ID: -1, Answered: true, ProduceMinVersion: 0, ProduceMaxVersion: 2},
					{Address: "b2:9092", ID: -1, ProduceMinVersion: -1, ProduceMaxVersion: -1, Error: "EOF"},
				},
			},
			Err: errors.New("kafka: protocol negotiation: broker b2:9092 did not answer ApiVersions: EOF"),
		}
	}
	return opener.sink, nil
}

// The sink's state carries the brokers' answer: an attempt that failed
// because a broker did not answer keeps the partial answers, naming the
// broker, and the sink opened afterwards replaces them with the agreement it
// speaks under. Before the first attempt there is nothing, and that is a
// different state from either.
func TestLazyOutputSinkStateCarriesTheBrokersAnswer(t *testing.T) {
	inner := &configuringPhaseTwoEventSink{}
	inner.protocol = &enginekafka.ProtocolNegotiation{
		Configured: "0.10.2.0", Wanted: "0.11.0.0", Negotiated: "0.11.0.0", ProduceVersion: 3, WantedProduceVersion: 3, HeadersSupported: true,
		Brokers: []enginekafka.BrokerProtocol{
			{Address: "b1:9092", ID: -1, Answered: true, ProduceMinVersion: 0, ProduceMaxVersion: 7},
			{Address: "b2:9092", ID: -1, Answered: true, ProduceMinVersion: 0, ProduceMaxVersion: 7},
		},
	}
	opener := &negotiatingOpener{sink: inner}
	sink, err := newLazyOutputSink(opener, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	if sink.ProtocolNegotiation() != nil {
		t.Fatal("a sink that has not tried claims an agreement")
	}
	if sink.tryOpen() {
		t.Fatal("the first attempt opened")
	}
	partial := sink.State()
	if partial.Ready || partial.Protocol == nil || len(partial.Protocol.Brokers) != 2 ||
		partial.Protocol.Brokers[1].Answered || partial.Protocol.Brokers[1].Error != "EOF" || partial.Protocol.Negotiated != "0.10.2.0" {
		t.Fatalf("state after a negotiation failure = %+v, want the partial answers naming b2", partial)
	}
	if !strings.Contains(partial.LastFailure, "b2:9092 did not answer") {
		t.Fatalf("last failure = %q", partial.LastFailure)
	}
	if !sink.tryOpen() {
		t.Fatal("the second attempt did not open")
	}
	opened := sink.State()
	if !opened.Ready || opened.Protocol == nil || opened.Protocol.Negotiated != "0.11.0.0" || !opened.Protocol.HeadersSupported ||
		len(opened.Protocol.Brokers) != 2 || !opened.Protocol.Brokers[1].Answered {
		t.Fatalf("state after opening = %+v, want the open sink's agreement", opened)
	}
	// The state's copy is its own: the sink's later answer does not reach
	// back into a state a reader already holds.
	inner.protocol.Brokers[0].ProduceMaxVersion = 1
	if opened.Protocol.Brokers[0].ProduceMaxVersion == 1 {
		t.Fatal("the state shares the sink's broker list")
	}
	if err := sink.Close(); err != nil {
		t.Fatal(err)
	}
}

// reopeningOpener opens a new sink each time, for which the brokers give the
// next of its answers, the last one from then on; nil is one that did not open.
type reopeningOpener struct {
	mu      sync.Mutex
	answers []*enginekafka.ProtocolNegotiation
	opened  []*configuringPhaseTwoEventSink
	calls   int
	hold    chan struct{}
}

func (opener *reopeningOpener) Open() (productionPhaseTwoEventSink, error) {
	opener.mu.Lock()
	answer, hold := opener.answers[min(opener.calls, len(opener.answers)-1)], opener.hold
	opener.calls++
	opener.mu.Unlock()
	if hold != nil {
		<-hold
	}
	if answer == nil {
		return nil, errors.New("no broker answered")
	}
	opened := &configuringPhaseTwoEventSink{}
	opened.protocol = answer
	opener.mu.Lock()
	defer opener.mu.Unlock()
	opener.opened = append(opener.opened, opened)
	return opened, nil
}

// Brokers upgraded are written to at their new version with no restart: a
// write refused for their version asks them again, and one that found them
// changed takes the output over - its converters given, the old one closed. An
// answer that changes nothing, or none, leaves the output as it was, and asks
// at most every thirty seconds, one at a time, and only for a failure the
// brokers' version can be the reason of.
func TestTheOutputIsReopenedWhenItsBrokersAreUpgraded(t *testing.T) {
	negotiation := func(version string, headers bool, answered ...bool) *enginekafka.ProtocolNegotiation {
		protocol := &enginekafka.ProtocolNegotiation{Configured: "0.10.2.0", Wanted: "0.11.0.0", Negotiated: version, HeadersSupported: headers}
		for index, ok := range answered {
			protocol.Brokers = append(protocol.Brokers, enginekafka.BrokerProtocol{Address: fmt.Sprintf("b%d:9092", index+1), Answered: ok})
		}
		return protocol
	}
	old, upgraded := negotiation("0.10.2.0", false, true, true), negotiation("0.11.0.0", true, true, true)
	tooOld, away := &brokerTooOldError{}, &brokerAwayError{retryablePhaseTwoEventError{errOutageSink}}
	start := func(t *testing.T, answers ...*enginekafka.ProtocolNegotiation) (*lazyOutputSink, *reopeningOpener, *time.Time, func(error)) {
		opener := &reopeningOpener{answers: answers}
		clock := time.Unix(1_700_000_000, 0)
		sink, err := newLazyOutputSink(opener, func() time.Time { return clock })
		if err != nil {
			t.Fatal(err)
		}
		if err := errors.Join(sink.ConfigureStandardOutput(nil), sink.ConfigureLegacyOutput(nil, "compat-topic", 1024)); err != nil {
			t.Fatal(err)
		}
		sink.Start()
		t.Cleanup(func() { _ = sink.Close() })
		// fail writes a batch that fails so, and waits for what that asks.
		fail := func(cause error) {
			t.Helper()
			inner := sink.inner.(*configuringPhaseTwoEventSink)
			inner.refuse = func([]contract.TriggerEventV1) error { return cause }
			err := sink.WriteBatch(context.Background(), []contract.TriggerEventV1{{}})
			sink.retrying.Wait()
			inner.refuse = nil
			if !errors.Is(err, cause) {
				t.Fatalf("write = %v, want %v", err, cause)
			}
		}
		return sink, opener, &clock, fail
	}

	t.Run("upgraded", func(t *testing.T) {
		sink, opener, _, fail := start(t, old, upgraded)
		var states []outputSinkState
		sink.SetOnChange(func(state outputSinkState) { states = append(states, state) })
		fail(tooOld)
		if len(opener.opened) != 2 || !opener.opened[0].closed || opener.opened[1].closed {
			t.Fatalf("opened %d outputs, want the second in the first one's place", len(opener.opened))
		}
		if !opener.opened[1].standardConfigured || opener.opened[1].legacyTopic != "compat-topic" {
			t.Fatal("the new output was not given the converters")
		}
		if err := sink.WriteBatch(context.Background(), []contract.TriggerEventV1{{EventID: "e1"}}); err != nil || len(opener.opened[1].events) != 1 {
			t.Fatalf("write = %v with %d events at the new output, want one written", err, len(opener.opened[1].events))
		}
		if len(states) != 1 || !states[0].Ready || states[0].Protocol == nil || !states[0].Protocol.HeadersSupported {
			t.Fatalf("states told = %+v, want the new agreement", states)
		}
	})
	t.Run("asked without a write", func(t *testing.T) {
		sink, opener, _, _ := start(t, old, upgraded)
		sink.AskAgain()
		sink.retrying.Wait()
		if state := sink.State(); len(opener.opened) != 2 || !opener.opened[0].closed || !state.Protocol.HeadersSupported {
			t.Fatalf("opened %d outputs, state %+v, want the upgraded brokers' in the first one's place", len(opener.opened), state)
		}
	})
	// A write that took the output just before it was replaced finds it closed.
	t.Run("a write as the output is replaced", func(t *testing.T) {
		sink, opener, _, _ := start(t, old, upgraded)
		inner, refused := opener.opened[0], 0
		inner.refuse = func([]contract.TriggerEventV1) error {
			refused++
			if refused == 1 {
				sink.mu.Lock()
				sink.inner = &configuringPhaseTwoEventSink{}
				sink.mu.Unlock()
			}
			return enginekafka.ErrDecisionSinkClosed
		}
		if err := sink.WriteBatch(context.Background(), []contract.TriggerEventV1{{EventID: "e1"}}); err != nil {
			t.Fatalf("write = %v, want it written to the new output", err)
		}
		if replacement := sink.inner.(*configuringPhaseTwoEventSink); len(replacement.events) != 1 || refused != 1 {
			t.Fatalf("%d events at the new output after %d tries of the old, want one after one", len(replacement.events), refused)
		}
		sink.mu.Lock()
		sink.inner = inner
		sink.mu.Unlock()
		if err := sink.WriteBatch(context.Background(), []contract.TriggerEventV1{{}}); !errors.Is(err, enginekafka.ErrDecisionSinkClosed) || refused != 2 {
			t.Fatalf("write to a closed output nothing replaced = %v after %d tries, want its own answer after one", err, refused-1)
		}
	})
	t.Run("not upgraded yet, or not answering", func(t *testing.T) {
		sink, opener, clock, fail := start(t, old, old, nil, upgraded)
		fail(tooOld)
		if len(opener.opened) != 2 || opener.opened[0].closed || !opener.opened[1].closed || sink.inner != productionPhaseTwoEventSink(opener.opened[0]) {
			t.Fatal("the same answer replaced the output, or left a second one open")
		}
		fail(tooOld)
		if opener.calls != 2 {
			t.Fatalf("opened %d times, want none within thirty seconds of the last", opener.calls)
		}
		*clock = clock.Add(30 * time.Second)
		fail(tooOld)
		if state := sink.State(); opener.calls != 3 || !state.Ready || state.Protocol == nil || state.Protocol.Negotiated != "0.10.2.0" {
			t.Fatalf("after %d opens the state is %+v, want the output kept when nobody answered", opener.calls, state)
		}
		*clock = clock.Add(30 * time.Second)
		fail(tooOld)
		if state := sink.State(); !state.Protocol.HeadersSupported || !opener.opened[0].closed {
			t.Fatalf("state = %+v, want the upgraded brokers' agreement", state)
		}
	})
	t.Run("for another failure", func(t *testing.T) {
		_, opener, _, fail := start(t, upgraded)
		fail(away)
		fail(errOutageSink)
		if opener.calls != 1 {
			t.Fatalf("opened %d times, want once: every broker had said its version", opener.calls)
		}
	})
	// A broker that had not answered when the version was chosen may be one
	// that refuses it.
	t.Run("a broker unheard when it was opened", func(t *testing.T) {
		_, opener, _, fail := start(t, negotiation("0.11.0.0", true, true, false), old)
		fail(away)
		if len(opener.opened) != 2 || !opener.opened[0].closed {
			t.Fatalf("opened %d outputs, want one at the version both brokers take", len(opener.opened))
		}
	})
	t.Run("closed while asking", func(t *testing.T) {
		sink, opener, _, _ := start(t, old, upgraded)
		opener.mu.Lock()
		opener.hold = make(chan struct{})
		opener.mu.Unlock()
		inner := sink.inner
		sink.askAfter(inner, tooOld)
		sink.AskAgain()
		done := make(chan error, 1)
		go func() { done <- sink.Close() }()
		testwait.Until(t, "the sink to be closing", func() bool {
			sink.mu.Lock()
			defer sink.mu.Unlock()
			return sink.closed
		})
		close(opener.hold)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if opener.calls != 2 || len(opener.opened) != 2 || !opener.opened[0].closed || !opener.opened[1].closed {
			t.Fatalf("opened %d times, want two outputs and both closed", opener.calls)
		}
	})
	// Brokers that do not answer hold a shutdown no longer than its deadline.
	t.Run("shut down while nobody answers", func(t *testing.T) {
		sink, opener, _, _ := start(t, old, upgraded)
		opener.mu.Lock()
		opener.hold = make(chan struct{})
		opener.mu.Unlock()
		sink.AskAgain()
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if err := sink.Shutdown(ctx); err != nil {
			t.Fatal(err)
		}
		if !opener.opened[0].closed || len(opener.opened) != 1 {
			t.Fatal("the output in use was not closed by the shutdown")
		}
		close(opener.hold)
		sink.retrying.Wait()
		if len(opener.opened) != 2 || !opener.opened[1].closed {
			t.Fatal("the output opened after the shutdown was left open")
		}
	})
}

// Brokers too old for the standard event are said once, by a replica that
// evaluates a strategy published so and not before, and said again to be new
// enough; in between they are asked again without a write being lost to ask.
func TestBrokersTooOldAreSaidWhereAStrategyNeedsThem(t *testing.T) {
	old := &enginekafka.ProtocolNegotiation{Configured: "auto", Wanted: "0.11.0.0", Negotiated: "0.10.2.0", WantedProduceVersion: 3,
		Brokers: []enginekafka.BrokerProtocol{{Address: "b1:9092", Answered: true, ProduceMaxVersion: 2}}}
	upgraded := &enginekafka.ProtocolNegotiation{Configured: "auto", Wanted: "0.11.0.0", Negotiated: "0.11.0.0", HeadersSupported: true}
	for _, protocol := range []string{config.OutputProtocolAuto, config.OutputProtocolLegacy} {
		t.Run(protocol, func(t *testing.T) {
			bundle, _ := newBundleWithRecorder(t, newPhaseTwoApplicationHealth(), &fakePhaseTwoControl{}, &fakePhaseTwoOwnership{})
			bundle.dependencies.Config.PhaseTwo.Output.Protocol = protocol
			tracker := fleet.NewTracker(nil, "pod-a", time.Now)
			bundle.fleetTracker = tracker
			var said []string
			bundle.dependencies.Observer = observability.ObserverFunc(func(_ context.Context, observation observability.Observation) {
				if observation.Stage == observability.StageStartup {
					said = append(said, fmt.Sprintf("%s: %v", observation.Result, observation.Err))
				}
			})
			asked := 0
			bundle.askOutputAgain = func() { asked++ }
			evaluated := func(strategy, format string) {
				tracker.Observe(context.Background(), observability.Observation{Component: observability.ComponentEvaluation,
					Stage: observability.StageEvaluationCompleted, Result: observability.ResultSuccess, OutputWireFormat: format,
					Trace: observability.TraceFields{QueryGroupKey: "qg", EvaluationTime: 60, StrategyID: strategy, BusinessID: "2"}})
				bundle.updateReadiness()
			}
			bundle.outputSinkChanged(outputSinkState{Ready: true, Protocol: old})
			evaluated("41", contract.WireFormatPythonCompatible)
			if len(said) != 0 || asked != 0 {
				t.Fatalf("said %q and asked %d times with every strategy published the compatible way, want neither", said, asked)
			}
			evaluated("42", contract.WireFormatStandardRawEvent)
			bundle.updateReadiness()
			if protocol == config.OutputProtocolLegacy {
				if len(said) != 0 || asked != 0 {
					t.Fatalf("said %q and asked %d times where nothing is published the standard way, want neither", said, asked)
				}
				return
			}
			if len(said) != 1 || asked != 2 || !strings.HasPrefix(said[0], "degraded: ") ||
				!strings.Contains(said[0], "upgrade it to 0.11 or later") || !strings.Contains(said[0], "b1:9092") {
				t.Fatalf("said %q and asked %d times, want it said once, naming the broker and the version, and asked at each look", said, asked)
			}
			bundle.outputSinkChanged(outputSinkState{Ready: true, Protocol: upgraded})
			bundle.updateReadiness()
			if len(said) != 2 || said[1] != "success: <nil>" || asked != 2 {
				t.Fatalf("said %q and asked %d times, want it said over and nobody asked", said, asked)
			}
		})
	}
}

// A replica whose output sink is not open stays up, reports not ready under
// the dependency's name with output_sink_ready false, and registers as
// starting so the rendezvous hands it no Query Groups; when the sink opens
// it reports ready and the next registration is ready. The two places that
// wrote output_sink_ready as a constant true are gone: this is the one test
// that reads it false.
func TestPhaseTwoWorkerBundleWaitsForTheOutputSinkInsteadOfExiting(t *testing.T) {
	queryGroup := execution.QueryGroupIdentity("query-group-1")
	health := newPhaseTwoApplicationHealth()
	runner := newFakePhaseTwoQueryGroup()
	control := &fakePhaseTwoControl{queryGroups: []execution.QueryGroupIdentity{queryGroup}}
	owner := &fakePhaseTwoOwnership{follower: true, assigned: []execution.QueryGroupIdentity{queryGroup}, runner: runner}
	bundle, _ := newBundleWithRecorder(t, health, control, owner)

	inner := &configuringPhaseTwoEventSink{}
	opener := &failingThenOpeningOpener{failures: 1, sink: inner}
	sink, err := newLazyOutputSink(opener, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	released := make(chan struct{})
	sink.sleep = func(ctx context.Context, _ time.Duration) bool {
		select {
		case <-ctx.Done():
			return false
		case <-released:
			return true
		}
	}
	sink.SetOnChange(bundle.outputSinkChanged)
	sink.Start()
	defer func() { _ = sink.Close() }()

	if err := bundle.Start(context.Background()); err != nil {
		t.Fatalf("Start(output sink closed) error = %v, want the replica to wait rather than exit", err)
	}
	defer func() { _ = bundle.Shutdown(context.Background()) }()
	snapshot := health.HealthSnapshot()
	if snapshot.State != observability.HealthNotReady || snapshot.Ready || snapshot.OutputSinkReady ||
		!reflect.DeepEqual(snapshot.Reasons, []observability.ReasonCode{phaseTwoOutputSinkReason}) {
		t.Fatalf("health with the sink closed = %+v, want not_ready under KAFKA_UNAVAILABLE with output_sink_ready false", snapshot)
	}
	if got := lastRegistration(owner); got != ownership.WorkerStarting {
		t.Fatalf("registration with the sink closed = %s, want STARTING: a replica that cannot publish must not be placed onto", got)
	}
	// A renewal while the sink is closed still registers starting.
	if err := bundle.register(context.Background(), ownership.WorkerReady); err != nil {
		t.Fatal(err)
	}
	if got := lastRegistration(owner); got != ownership.WorkerStarting {
		t.Fatalf("renewal with the sink closed registered %s, want STARTING", got)
	}

	close(released)
	sink.retrying.Wait()
	if state := sink.State(); !state.Ready || state.Attempts != 2 {
		t.Fatalf("sink after the retry = %+v, want open on the second attempt", state)
	}
	snapshot = health.HealthSnapshot()
	if snapshot.State != observability.HealthReady || !snapshot.Ready || !snapshot.OutputSinkReady {
		t.Fatalf("health after the sink opened = %+v, want ready with output_sink_ready true", snapshot)
	}
	// The next renewal registers ready: the renewal loop does this within
	// one interval; here it is called directly.
	if err := bundle.register(context.Background(), ownership.WorkerReady); err != nil {
		t.Fatal(err)
	}
	if got := lastRegistration(owner); got != ownership.WorkerReady {
		t.Fatalf("renewal after the sink opened registered %s, want READY", got)
	}
}

// The configuration half still refuses to start: a coordinate the client
// configuration cannot be built from is an error at prepare time, before
// any network, and is not retried.
func TestPrepareTriggerEventSinkRefusesBadCoordinatesWithoutDialing(t *testing.T) {
	coordinates := validGoAccessRuntimeConfig().Kafka.TriggerEventCoordinates()
	coordinates.BrokerVersion = "not-a-version"
	if _, err := enginekafka.PrepareTriggerEventSink(coordinates); err == nil || !strings.Contains(err.Error(), "broker_version") {
		t.Fatalf("PrepareTriggerEventSink(bad version) error = %v, want a broker_version refusal", err)
	}
	external := defaultPhaseTwoProductionExternalDependencies()
	if _, err := external.PrepareEvents(coordinates); err == nil {
		t.Fatal("the production hook prepared a sink from coordinates the client configuration refuses")
	}
	// Good coordinates prepare without touching the network; only Open does.
	good := validGoAccessRuntimeConfig().Kafka.TriggerEventCoordinates()
	if _, err := external.PrepareEvents(good); err != nil {
		t.Fatalf("PrepareEvents(good) error = %v", err)
	}
	// The tests' hook refuses the same coordinates: it is the production
	// hook with only the connection stood in.
	if _, err := preparedEvents(nil)(coordinates); err == nil {
		t.Fatal("the tests' hook prepared a sink from coordinates production refuses")
	}
}

// Production always sets the output hook. A bundle assembled without one is
// refused before anything is read or opened, not left to fail at its first
// write.
func TestABundleWithoutTheOutputHookIsRefusedAtAssembly(t *testing.T) {
	external := defaultPhaseTwoProductionExternalDependencies()
	external.PrepareEvents = nil
	_, err := openProductionPhaseTwoBundleWithDependencies(context.Background(), validGoAccessRuntimeConfig(),
		metric.NewRecorder(metric.BuildInfo{}), observability.New("test", io.Discard), newPhaseTwoApplicationHealth(),
		func(redis.Cmdable, string) (controlplane.StrategySource, error) {
			t.Fatal("a bundle without its output hook read the strategy source")
			return nil, nil
		}, external)
	if err == nil || !strings.Contains(err.Error(), "dependencies are incomplete") {
		t.Fatalf("assembly without PrepareEvents = %v, want it refused as incomplete", err)
	}
}

// preparedEvents is the production PrepareEvents hook with the connection
// stood in: the coordinates are prepared as production prepares them, and
// the opener returns open's sink instead of dialling the brokers.
func preparedEvents(
	open func(enginekafka.DecisionSinkConfig) (productionPhaseTwoEventSink, error),
) func(enginekafka.DecisionSinkConfig) (outputSinkOpener, error) {
	return func(coordinates enginekafka.DecisionSinkConfig) (outputSinkOpener, error) {
		if _, err := enginekafka.PrepareTriggerEventSink(coordinates); err != nil {
			return nil, err
		}
		return outputSinkOpenerFunc(func() (productionPhaseTwoEventSink, error) { return open(coordinates) }), nil
	}
}
