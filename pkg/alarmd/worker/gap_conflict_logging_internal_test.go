// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2025 Tencent. All rights reserved.
// Licensed under the MIT License.

package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
)

func TestGapConflictLogsBothSidesBeyondErrorTextLimit(t *testing.T) {
	var output bytes.Buffer
	limiter, err := observability.NewScopedLogLimiter(observability.ScopedLogLimiterConfig{Window: time.Hour, MaxEvents: 10, MaxScopes: 1024})
	if err != nil {
		t.Fatal(err)
	}
	policy, err := observability.NewScopedBoundedLogPolicy(limiter)
	if err != nil {
		t.Fatal(err)
	}
	logger := observability.NewLoggingObserver(observability.New("alarmd", &output), policy)
	conflict := &GapGuardConflictError{Persisted: GapGuardProtection{MarkerRevision: 6}}
	for i := uint32(1); i <= 8; i++ {
		conflict.Persisted.ScopeDetails = append(conflict.Persisted.ScopeDetails, execution.GapScopeState{
			Scope: execution.GapScope{HasLevel: true, LevelID: i}, Status: execution.GapStatusGapped,
			ReasonCode: "HISTORY_GAPPED", RequiredFullSlots: 9, ObservedFullSlots: 1})
	}
	conflict.Proposed.MutationScopes = []execution.GapScopeMutation{{Kind: execution.GapOpen, ReasonCode: "SNAPSHOT_UNAVAILABLE", RequiredFullSlots: 9}}
	// The scheduler logs Execute's returned error directly; it does not pass
	// through the coordinator's internal stage observation helper.
	logger.Observe(context.Background(), observability.Observation{Component: observability.ComponentScheduler,
		Stage: observability.StageSlotCompleted, Result: observability.ResultFailed, ReasonCode: "GAP_GUARD_CONFLICT", Err: fmt.Errorf("finalization: %w", conflict)})
	var event struct {
		GapConflict observability.GapExtensionFacts `json:"gap_conflict"`
	}
	if err := json.Unmarshal(output.Bytes(), &event); err != nil {
		t.Fatal(err)
	}
	facts := event.GapConflict
	if facts.MarkerRevision != 6 || len(facts.Persisted) != 8 || len(facts.Proposed) != 1 || facts.Persisted[7].Observed != 1 || facts.Proposed[0].Reason != "SNAPSHOT_UNAVAILABLE" || facts.Proposed[0].Kind != string(execution.GapOpen) {
		t.Fatalf("comparison evidence truncated: %s", output.Bytes())
	}
}

// A conflict on a piece of a split strategy names the piece, in its text and its evidence: two pieces of one strategy
// are two markers (016 B9). A Plan not split names none.
func TestAGapConflictOnAPieceNamesThePiece(t *testing.T) {
	plan := execution.PlanIdentity{TenantID: "tenant", BusinessID: "2", StrategyID: "32"}
	piece := &GapGuardConflictError{Plan: plan, Shard: execution.ShardRef{Dimension: execution.SeriesHashDimension, Index: 1, Count: 2}}
	if text := piece.Error(); !strings.Contains(text, "piece=series_hash:1/2]") {
		t.Fatalf("text %q, want the piece named", text)
	}
	if evidence := piece.GapConflictEvidence(); evidence.Piece != "series_hash:1/2" || evidence.StrategyID != "32" {
		t.Fatalf("evidence %+v, want the piece named", evidence)
	}
	whole := &GapGuardConflictError{Plan: plan}
	if text := whole.Error(); strings.Contains(text, "piece=") || whole.GapConflictEvidence().Piece != "" {
		t.Fatalf("a Plan not split names a piece: %q", text)
	}
}
