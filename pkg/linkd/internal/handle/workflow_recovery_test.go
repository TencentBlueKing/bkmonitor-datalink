package handle

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"linkd/internal/handle/storage"
)

type interruptedWorkflowProjection struct {
	*fakeAlertStore
	interrupt bool
}

func (p *interruptedWorkflowProjection) UpdateAlertDisposal(ctx context.Context, tenant, alert string, d AlertDisposal) error {
	if p.interrupt {
		p.interrupt = false
		return errors.New("projection unavailable")
	}
	return p.fakeAlertStore.UpdateAlertDisposal(ctx, tenant, alert, d)
}

type interruptedFinishNotifications struct {
	*storage.MemoryStore
	interrupt bool
}

func (s *interruptedFinishNotifications) EnqueueNotification(ctx context.Context, n storage.NotificationRecord) (storage.NotificationRecord, bool, error) {
	if s.interrupt && n.Scene == "self_heal_finish" && n.Channel == "sms" {
		s.interrupt = false
		return n, false, errors.New("enqueue unavailable")
	}
	return s.MemoryStore.EnqueueNotification(ctx, n)
}

// TestCR464 keeps the independent review's three fault-injection cases in the suite.
func TestCR464(t *testing.T) {
	for _, scenario := range []string{"secondIntent", "unknownThenFailed", "finishNotification"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := t.Context()
			alerts := &interruptedWorkflowProjection{newFakeAlertStore(AlertView{BKTenantID: "t", AlertID: "a", Status: "active"}), scenario == "secondIntent"}
			db := &interruptedFinishNotifications{storage.NewMemoryStore(), scenario == "finishNotification"}
			starts := 0
			executor := &fakeActionExecutor{fn: func(req ActionExecuteRequest) (ActionExecuteResponse, error) {
				switch req.Capability {
				case CapabilityStartHeal:
					starts++
					if scenario == "unknownThenFailed" && starts == 1 {
						return ActionExecuteResponse{Outcome: OutcomeUnknown}, nil
					}
					return ActionExecuteResponse{Outcome: OutcomeAccepted, ExternalRef: &ExternalTaskRef{Provider: "sops", ExternalID: fmt.Sprint(starts), Status: "running"}}, nil
				case CapabilityQueryHeal:
					return ActionExecuteResponse{Outcome: OutcomeAccepted, ExternalRef: &ExternalTaskRef{Provider: "sops", ExternalID: "1", Status: "failed"}}, nil
				default:
					return ActionExecuteResponse{}, fmt.Errorf("unexpected request %v", req.Capability)
				}
			}}
			o, err := NewOrchestrator(OrchestratorDependencies{Store: db, Alerts: alerts, Updater: alerts, Executor: executor})
			if err != nil {
				t.Fatal(err)
			}
			yes := true
			req := DispositionOperationRequest{BKTenantID: "t", AlertID: "a", Action: ManualActionManualHeal, HealFlowID: "7", OperationID: "one", Operator: "alice", NeedNotify: &yes, NotifyRecipients: []NotifyRecipient{{Username: "bob", Channel: "email"}, {Username: "bob", Channel: "sms"}}}
			_, err = o.ApplyDispositionOperation(ctx, req)
			switch scenario {
			case "secondIntent":
				if err == nil {
					t.Fatal("missing injected failure")
				}
				overlap := req
				overlap.OperationID = "two"
				if _, err := o.ApplyDispositionOperation(ctx, overlap); !errors.Is(err, ErrOperationPending) {
					t.Fatalf("overlapping heal: %v", err)
				}
				overlap.Action, overlap.OperationID, overlap.TicketSystemID, overlap.TicketFlowID = ManualActionManualTicket, "ticket", "system", "flow"
				if _, err := o.ApplyDispositionOperation(ctx, overlap); !errors.Is(err, ErrOperationPending) {
					t.Fatalf("overlapping ticket: %v", err)
				}
				res, err := o.ApplyDispositionOperation(ctx, req)
				steps, readErr := db.ListStepsByAlert(ctx, "t", "a")
				if err != nil || readErr != nil || !res.Confirmed || starts != 1 || len(steps) != 1 {
					t.Fatalf("original intent: result=%+v starts=%d steps=%d err=%v readErr=%v", res, starts, len(steps), err, readErr)
				}
			case "unknownThenFailed":
				if !errors.Is(err, ErrOperationPending) {
					t.Fatal(err)
				}
				if _, err := NewHealingWorker(o, time.Second, 10).RunOnce(ctx, o.now().Add(time.Hour)); err != nil {
					t.Fatal(err)
				}
				res, err := o.ApplyDispositionOperation(ctx, req)
				if err != nil || !res.Confirmed || res.DisposalStatus != DisposalStatusHealFailed || starts != 1 {
					t.Fatalf("known failure replay: result=%+v starts=%d err=%v", res, starts, err)
				}
				req.OperationID = "manual-retry"
				if res, err := o.ApplyDispositionOperation(ctx, req); err != nil || !res.Confirmed || starts != 2 {
					t.Fatalf("explicit retry: result=%+v starts=%d err=%v", res, starts, err)
				}
			case "finishNotification":
				if err != nil {
					t.Fatal(err)
				}
				evt := CallbackEvent{BKTenantID: "t", Provider: "sops", ExternalID: "1", EventID: "done", Status: "succeeded"}
				if first, err := o.HandleCallback(ctx, evt); err == nil || first.OK {
					t.Fatalf("incomplete notification confirmed: %+v %v", first, err)
				}
				before, err := db.ListNotificationsByAlert(ctx, "t", "a")
				if err != nil || len(before) != 3 || before[2].Scene != "self_heal_finish" || before[2].Channel != "email" {
					t.Fatalf("partial notification rows=%+v err=%v", before, err)
				}
				if second, err := o.HandleCallback(ctx, evt); err != nil || !second.OK || second.Duplicate {
					t.Fatalf("retry settlement: %+v %v", second, err)
				}
				after, err := db.ListNotificationsByAlert(ctx, "t", "a")
				if err != nil || len(after) != 4 || after[2].ID != before[2].ID || after[3].Channel != "sms" {
					t.Fatalf("recovered notification rows=%+v err=%v", after, err)
				}
			}
		})
	}
}
