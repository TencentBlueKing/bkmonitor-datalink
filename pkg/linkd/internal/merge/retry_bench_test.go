// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package merge

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"linkd/internal/domain"
)

func BenchmarkMergeRetryJournalLifecycle(b *testing.B) {
	ctx := context.Background()
	now := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	windowID := strings.Repeat("a", 64)
	decisionID, err := domain.MergeDecisionID("tenant-1", windowID)
	if err != nil {
		b.Fatal(err)
	}
	digest := strings.Repeat("c", 64)
	rel := domain.MergeRelation{
		ID:                decisionID,
		TenantID:          "tenant-1",
		WindowID:          windowID,
		GroupKey:          digest,
		Policy:            domain.PolicyVersion{ID: "merge-policy-1", Version: 1, Digest: digest},
		ParentAlertID:     "parent-alert-1",
		ParentFingerprint: "parent-fp-1",
		WaitMemberIDs:     []string{"member-1", "member-2"},
		State:             "preparing",
		Members:           []domain.MergeRelationMember{{AlertID: "member-1", State: "pending"}, {AlertID: "member-2", State: "pending"}},
		CreatedAt:         now,
		UpdatedAt:         now,
	}
	relBytes, err := json.Marshal(rel)
	if err != nil {
		b.Fatal(err)
	}
	docs := &memoryDocuments{data: map[string]json.RawMessage{}, versions: map[string]int{}}
	if err := docs.Put(ctx, "merge_relations", prefix("tenant-1")+decisionID, "", relBytes); err != nil {
		b.Fatal(err)
	}
	journal, err := NewJournal(docs)
	if err != nil {
		b.Fatal(err)
	}
	point, err := journal.ReadControlPoint(ctx, "tenant-1", "relations", decisionID)
	if err != nil {
		b.Fatal(err)
	}
	i := 0
	b.ReportAllocs()
	for b.Loop() {
		i++
		// 保持 docs 规模恒定，避免 CountMergeRequests 受历史数量影响。
		opID := fmt.Sprintf("op-%d", i)
		cmd := RetryCommand{
			TenantID:      "tenant-1",
			Kind:          "relations",
			TargetID:      decisionID,
			ExpectedToken: point.Token,
			OperationID:   opID,
			OperatorID:    "operator-1",
			Reason:        "retry merge relation",
		}
		saved, err := journal.EnqueueRetry(ctx, cmd, now)
		if err != nil {
			b.Fatal(err)
		}
		started, err := journal.StartRetry(ctx, saved, now.Add(time.Second))
		if err != nil {
			b.Fatal(err)
		}
		res := RetryResult{
			Outcome:       "unchanged",
			Reason:        "no_progress",
			StepAttempted: true,
			Before:        &point,
			After:         &point,
			CheckedAt:     now.Add(2 * time.Second),
		}
		if _, err := journal.FinishRetry(ctx, started, res); err != nil {
			b.Fatal(err)
		}
		delete(docs.data, "merge_requests/"+saved.Request.Cursor())
		delete(docs.versions, "merge_requests/"+saved.Request.Cursor())
	}
}
