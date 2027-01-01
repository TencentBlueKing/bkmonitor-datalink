// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2025 Tencent. All rights reserved.
// Licensed under the MIT License.

package worker_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/ownership"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/worker"
)

func observationsAt(observations *[]observability.Observation, stage observability.Stage) []observability.Observation {
	var found []observability.Observation
	for _, observation := range *observations {
		if observation.Stage == stage {
			found = append(found, observation)
		}
	}
	return found
}

// A Slot whose events the broker acknowledged and whose State the ownership
// store then refused is the duplicate a handover exists to avoid: the next
// owner redoes the Slot from Progress and sends those events again. It is
// named once, by the store's word, with how many events it had sent.
func TestASlotWhoseStateIsRefusedAfterItsEventsWereAckedIsNamedOnce(t *testing.T) {
	for _, test := range []struct {
		refusal error
		want    string
	}{
		{ownership.ErrStaleFence, contract.ReasonOwnershipStaleFence},
		{ownership.ErrNotDesired, contract.ReasonOwnershipNotDesired},
		{ownership.ErrContentScopeMoved, contract.ReasonContentScopeMoved},
	} {
		t.Run(test.want, func(t *testing.T) {
			fixture, fenced := newFencedFixture(t, false)
			fenced.refusal = test.refusal
			_, err := fixture.coordinator.Execute(context.Background(), slotRequest(execution.OperationNormal))
			if !errors.Is(err, test.refusal) {
				t.Fatalf("Execute() error = %v, want %v wrapped", err, test.refusal)
			}
			if fixture.ports.eventCount == 0 {
				t.Fatal("the Slot sent no events before its State write; this test needs it to")
			}
			unapplied := observationsAt(fixture.observations, observability.StageOutputUnapplied)
			if len(unapplied) != 1 || string(unapplied[0].ReasonCode) != test.want ||
				unapplied[0].Counts.Events != int64(fixture.ports.eventCount) {
				t.Fatalf("output_unapplied lines = %+v, want one under %s with %d events", unapplied, test.want, fixture.ports.eventCount)
			}
		})
	}
}

// cutPorts are a Slot's ports where it is cancelled from above as it writes:
// at says where.
type cutPorts struct {
	*fencedStatePorts
	at     string
	cancel context.CancelFunc
	sent   int
}

const (
	cutBeforeSending  = "before the brokers are asked"
	cutUnacknowledged = "while sending, no acknowledgement"
	cutAcknowledged   = "while sending, acknowledged all the same"
	cutAtState        = "as its State is written"
)

// ackUnknown is the sink's error for a batch whose context ended while it was
// being sent (kafka.TriggerEventSink).
type ackUnknown struct{ error }

func (ackUnknown) OutputFailureKind() string { return observability.OutputFailureAckUnknown }

func (err ackUnknown) Unwrap() error { return err.error }

func (ports *cutPorts) WriteBatch(ctx context.Context, events []contract.TriggerEventV1) error {
	if ports.at != cutAtState {
		ports.cancel()
	}
	if ports.at == cutBeforeSending {
		return ctx.Err()
	}
	ports.sent += len(events)
	if ports.at == cutUnacknowledged {
		return ackUnknown{ctx.Err()}
	}
	return nil
}

func (ports *cutPorts) ApplyRuntimeFenced(ctx context.Context, _ execution.StateApplyRequest, _ execution.StateApplyFence) (execution.StateApplyResult, error) {
	ports.cancel()
	return execution.StateApplyResult{}, ctx.Err()
}

// A Slot cancelled from above - its process stopping, its Query Group leaving
// - once its events were on their way leaves its State as it was too, and the
// next owner sends them again: it is named as cancelled, with how many it had
// sent. One cancelled before the brokers were asked sent nothing.
func TestASlotCancelledOnceItsEventsWereOnTheirWayIsNamedOnce(t *testing.T) {
	for _, at := range []string{cutBeforeSending, cutUnacknowledged, cutAcknowledged, cutAtState} {
		for _, supplement := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, supplement %t", at, supplement), func(t *testing.T) {
				ports, evaluator, _ := workerG4Coordinator(t)
				ports.gapMissing = true
				header := supplementHeader(t)
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				cut := &cutPorts{fencedStatePorts: &fencedStatePorts{recordingPorts: ports}, at: at, cancel: cancel}
				var observations []observability.Observation
				coordinator, err := worker.NewSlotExecutionCoordinator(worker.Ports{OpenAlerts: ports,
					Finalization: ports, Activation: ports, Query: ports, Sequencer: ports, Evaluator: evaluator,
					Admission: ports, GapGuard: ports, NoData: worker.SharedNoDataStore, Hosts: worker.SharedHostBusiness,
					Events: cut, State: cut, Progress: ports,
					Observer: observability.ObserverFunc(func(_ context.Context, observation observability.Observation) {
						observations = append(observations, observability.NormalizeObservation(observation))
					}),
				}, worker.ProvisionalBudget{MaxSeries: 100, MaxRetainedBytes: 1 << 20, MaxStateMutations: 100, MaxEvents: 100, MaxGapMutations: 10})
				if err != nil {
					t.Fatal(err)
				}
				batches, completion := supplementRead(t, header, map[execution.SeriesIdentityDigest]string{hotSeries: "80"})
				ports.executeOverride = streamExecution(header, batches, completion)
				request := supplementRequest(header.Contract, hotSeries)
				if !supplement {
					request.Operation, request.Supplement = execution.OperationNormal, nil
				}
				if _, err := coordinator.Execute(ctx, request); !errors.Is(err, context.Canceled) {
					t.Fatalf("Execute() error = %v, want its cancellation", err)
				}
				unapplied := observationsAt(&observations, observability.StageOutputUnapplied)
				if at == cutBeforeSending {
					if len(unapplied) != 0 {
						t.Fatalf("output_unapplied lines = %+v, want none: nothing was sent", unapplied)
					}
					return
				}
				if cut.sent == 0 || len(unapplied) != 1 || unapplied[0].ReasonCode != observability.ReasonSlotCancelled ||
					unapplied[0].Counts.Events != int64(cut.sent) {
					t.Fatalf("output_unapplied lines = %+v, want one under %s with %d events", unapplied, observability.ReasonSlotCancelled, cut.sent)
				}
			})
		}
	}
}

// A State write that failed for any other reason is retried by the same
// owner, whose replay finds the events already sent; it is not this.
func TestAStateWriteThatFailsForAnotherReasonIsNotOutputUnapplied(t *testing.T) {
	fixture, fenced := newFencedFixture(t, false)
	fenced.refusal = errors.New("redis: connection refused")
	if _, err := fixture.coordinator.Execute(context.Background(), slotRequest(execution.OperationNormal)); err == nil {
		t.Fatal("the injected State failure did not fail the Slot")
	}
	if unapplied := observationsAt(fixture.observations, observability.StageOutputUnapplied); len(unapplied) != 0 {
		t.Fatalf("output_unapplied lines = %+v, want none for a failure that is not an ownership refusal", unapplied)
	}
}
