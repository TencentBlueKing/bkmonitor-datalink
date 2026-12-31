// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2025 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package execution

import (
	"context"
	"errors"
	"testing"
	"time"
)

// A round's missed rounds are judged on one of its goroutines as another
// writes the round itself. Whichever of the two leaves the commit boundary
// first, the execution is not declined while the other is still writing; once
// neither is, it is again - stuck, it would hold its Query Group for good -
// in the stage the last of them left it in, and neither may write after.
func TestAnExecutionIsInsideItsCommitWhileEitherOfItsRoundsIs(t *testing.T) {
	deadline := time.Unix(1_000, 0)
	late := deadline.Add(time.Minute)
	for _, order := range []string{"the round last", "the missed round last"} {
		t.Run(order, func(t *testing.T) {
			marker := &StageMarker{}
			marker.Begin(SlotStageExecute)
			marker.Extend(deadline, deadline.Add(-time.Second))
			round := WithStageMarker(context.Background(), marker)
			missed := WithCommitBeside(round)
			first, last := missed, round
			if order == "the missed round last" {
				first, last = round, missed
			}
			for _, ctx := range []context.Context{first, last} {
				if err := EnterCommit(ctx, SlotStageOutput); err != nil {
					t.Fatal(err)
				}
			}
			if !LeaveCommit(first, SlotStageEvaluate) || LeaveCommit(first, SlotStageEvaluate) {
				t.Fatal("the first to leave was not inside once")
			}
			if stage, _, declined := marker.Decline(late, 0); declined {
				t.Fatalf("declined in %q as one of its rounds was being written", stage)
			}
			if err := EnterCommit(last, SlotStageState); err != nil {
				t.Fatalf("the round being written may not go on: %v", err)
			}
			if !LeaveCommit(last, SlotStageEvaluate) {
				t.Fatal("the last to leave was not inside")
			}
			if stage, _, declined := marker.Decline(late, 0); !declined || stage != SlotStageEvaluate {
				t.Fatalf("with neither being written: declined %t in %q, want it declined in %q", declined, stage, SlotStageEvaluate)
			}
			for _, ctx := range []context.Context{round, missed} {
				if err := EnterCommit(ctx, SlotStageOutput); !errors.Is(err, ErrExecutionDeclined) {
					t.Fatalf("a declined execution was let write: %v", err)
				}
			}
		})
	}
}
