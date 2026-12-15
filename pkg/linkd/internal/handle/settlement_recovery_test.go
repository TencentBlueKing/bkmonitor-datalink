package handle

import (
	"context"
	"errors"
	"testing"
	"time"

	"linkd/internal/handle/storage"
)

type cr469Store struct {
	*storage.MemoryStore
	failDecision bool
	failFinish   bool
}

func (s *cr469Store) GetDecision(ctx context.Context, tenant, id string) (storage.ExecuteDecisionRecord, bool, error) {
	if s.failDecision {
		s.failDecision = false
		return storage.ExecuteDecisionRecord{}, false, errors.New("decision read unavailable")
	}
	return s.MemoryStore.GetDecision(ctx, tenant, id)
}
func (s *cr469Store) EnqueueNotification(ctx context.Context, n storage.NotificationRecord) (storage.NotificationRecord, bool, error) {
	if s.failFinish && (n.Scene == "self_heal_finish" || n.Scene == "work_order_finish") {
		s.failFinish = false
		return n, false, errors.New("enqueue unavailable")
	}
	return s.MemoryStore.EnqueueNotification(ctx, n)
}
func TestCR469(t *testing.T) {
	for _, scenario := range []string{"newDispatch", "ticketThenDispatch", "decisionRead", "retryDecisionRead", "approvalAfterFailure"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := t.Context()
			db := &cr469Store{MemoryStore: storage.NewMemoryStore()}
			alerts := newFakeAlertStore(AlertView{BKTenantID: "t", AlertID: "a", Status: "active"})
			starts := 0
			executor := &fakeActionExecutor{fn: func(req ActionExecuteRequest) (ActionExecuteResponse, error) {
				status := "running"
				switch req.Capability {
				case CapabilityCreateTicket:
					return ActionExecuteResponse{Outcome: OutcomeAccepted, ExternalRef: &ExternalTaskRef{Provider: "itsm", ExternalID: "ticket", Status: "running"}}, nil
				case CapabilityTicketClosePolicy:
					return ActionExecuteResponse{Outcome: OutcomeSucceeded, AnalysisResult: map[string]any{"close_on_finish": false}}, nil
				case CapabilityStartHeal:
					starts++
					if req.HealFlowID != "7" {
						t.Errorf("start with invalid flow %q, operation %q", req.HealFlowID, req.OperationID)
						return ActionExecuteResponse{Outcome: OutcomeUnknown}, nil
					}
					if scenario == "approvalAfterFailure" {
						return ActionExecuteResponse{Outcome: OutcomeUnknown}, nil
					}
				case CapabilityQueryHeal:
					status = "succeeded"
					if scenario == "approvalAfterFailure" {
						status = "failed"
					}
				default:
					t.Fatalf("unexpected capability %v", req.Capability)
				}
				return ActionExecuteResponse{Outcome: OutcomeAccepted, ExternalRef: &ExternalTaskRef{Provider: "sops", ExternalID: "task", Status: status}}, nil
			}}
			o, err := NewOrchestrator(OrchestratorDependencies{Store: db, Alerts: alerts, Updater: alerts, Executor: executor})
			if err != nil {
				t.Fatal(err)
			}
			yes := true
			req := DispositionOperationRequest{BKTenantID: "t", AlertID: "a", OperationID: "heal", Operator: "alice", Action: ManualActionManualHeal, HealFlowID: "7", NeedNotify: &yes, NotifyRecipients: []NotifyRecipient{{Username: "bob", Channel: "email"}}}
			if scenario == "approvalAfterFailure" {
				o.evaluator = &fakeEvaluator{rules: []MatchedHandleRule{{Action: ActionAutoHeal, NeedApproval: true, Approvers: AssigneeSelector{Users: []string{"alice"}}, HealFlowID: "7"}}}
				if _, err = o.HandleTrigger(ctx, TriggerRequest{BKTenantID: "t", AlertID: "a", ActionID: "policy"}); err != nil {
					t.Fatal(err)
				}
				req = DispositionOperationRequest{BKTenantID: "t", AlertID: "a", OperationID: "approval", Operator: "alice", Action: ManualActionApprove, ApprovalRecordID: alerts.get("t", "a").Disposal.ApprovalRecordID, RequireCurrentAssignee: true}
				if _, err = o.ApplyDispositionOperation(ctx, req); !errors.Is(err, ErrOperationPending) {
					t.Fatal(err)
				}
				if _, err = NewHealingWorker(o, time.Second, 10).RunOnce(ctx, o.now().Add(time.Hour)); err != nil {
					t.Fatal(err)
				}
				steps, err := db.ListStepsByAlert(ctx, "t", "a")
				if err != nil || steps[0].Status != StepStatusFailed || steps[0].ExternalID != "task" {
					t.Fatal(steps, err)
				}
				req.ConfirmedOnly = true
				if res, err := o.ApplyDispositionOperation(ctx, req); err != nil || !res.Confirmed {
					t.Errorf("approval replay after verified failed external task=%s, step=%s result=%+v error=%v", steps[0].ExternalID, steps[0].Status, res, err)
				}
				return
			}
			if scenario == "ticketThenDispatch" {
				req.Action, req.OperationID, req.HealFlowID = ManualActionManualTicket, "create-ticket", ""
				req.TicketSystemID, req.TicketFlowID = "itsm", "workflow"
			}
			if scenario == "retryDecisionRead" {
				req.RetryTimes = 1
			}
			if res, err := o.ApplyDispositionOperation(ctx, req); err != nil || !res.Confirmed {
				t.Fatalf("start %+v %v", res, err)
			}
			if scenario == "newDispatch" || scenario == "ticketThenDispatch" {
				db.failFinish = true
				evt := CallbackEvent{BKTenantID: "t", Provider: "sops", ExternalID: "task", EventID: "finished", Status: "succeeded"}
				if scenario == "ticketThenDispatch" {
					evt.Provider, evt.ExternalID = "itsm", "ticket"
				}
				if _, err = o.HandleCallback(ctx, evt); err == nil || db.failFinish {
					t.Fatal("expected enqueue error")
				}
				res, err := o.ApplyDispositionOperation(ctx, DispositionOperationRequest{BKTenantID: "t", AlertID: "a", OperationID: "dispatch", Operator: "alice", Action: ManualActionManualDispatch, Assignees: []string{"bob"}})
				if err != nil || !res.Confirmed {
					t.Fatalf("dispatch %+v %v", res, err)
				}
				t.Logf("confirmed dispatch %+v", alerts.get("t", "a").Disposal)
				if _, err = o.HandleCallback(ctx, evt); err != nil {
					t.Fatal(err)
				}
				if got := alerts.get("t", "a").Disposal; got.OperationID != "dispatch" || got.Status != DisposalStatusWaiting {
					t.Errorf("dispatch overwritten %+v", got)
				}
			} else {
				if scenario == "retryDecisionRead" {
					evt := CallbackEvent{BKTenantID: "t", Provider: "sops", ExternalID: "task", EventID: "failure", Status: "failed"}
					if _, err = o.HandleCallback(ctx, evt); err != nil {
						t.Fatal(err)
					}
					db.failDecision = true
					worker := NewHealingWorker(o, time.Second, 10)
					if n, err := worker.RunOnce(ctx, o.now().Add(time.Hour)); err != nil || n != 0 || starts != 1 {
						t.Fatalf("failed read triggered an attempt: count=%d starts=%d err=%v", n, starts, err)
					}
					if n, err := worker.RunOnce(ctx, o.now().Add(2*time.Hour)); err != nil || n != 1 || starts != 2 {
						t.Fatalf("original flow did not resume: count=%d starts=%d err=%v", n, starts, err)
					}
					return
				}
				db.failDecision = true
				worker := NewHealingWorker(o, time.Second, 10)
				for i := 1; i <= 2; i++ {
					n, err := worker.RunOnce(ctx, o.now().Add(time.Duration(i)*time.Hour))
					t.Logf("run %d count %d err %v", i, n, err)
				}
				rows, err := db.ListNotificationsByAlert(ctx, "t", "a")
				if err != nil {
					t.Fatal(err)
				}
				steps, err := db.ListStepsByAlert(ctx, "t", "a")
				if err != nil {
					t.Fatal(err)
				}
				got := alerts.get("t", "a").Disposal
				if got.OperationID != "heal" || len(rows) != 2 {
					t.Errorf("after recovery step=%s operation=%q notifications=%d", steps[0].Status, got.OperationID, len(rows))
				}
			}
		})
	}
}
