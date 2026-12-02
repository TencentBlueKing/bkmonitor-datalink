// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package suppressioncheck

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
)

func BenchmarkSuppressionCheckJournalLifecycle(b *testing.B) {
	ctx := context.Background()
	now := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	windowID := strings.Repeat("a", 64)
	docs := newDocs()
	journal, err := NewJournal(docs)
	if err != nil {
		b.Fatal(err)
	}
	i := 0
	b.ReportAllocs()
	for b.Loop() {
		i++
		cmd := Command{
			TenantID:      "tenant-1",
			Kind:          "aggregation",
			WindowID:      windowID,
			ExpectedEpoch: "event-owner-1",
			ExpectedOwner: "alert-owner-1",
			OperationID:   fmt.Sprintf("op-%d", i),
			OperatorID:    "operator-1",
			Reason:        "reconcile suppression window",
		}
		saved, err := journal.Enqueue(ctx, cmd, now)
		if err != nil {
			b.Fatal(err)
		}
		started, err := journal.Start(ctx, saved, now.Add(time.Second))
		if err != nil {
			b.Fatal(err)
		}
		res := Check{
			Outcome:   "absent",
			Reason:    "window_missing",
			CheckedAt: now.Add(2 * time.Second),
		}
		if _, err := journal.Finish(ctx, started, res); err != nil {
			b.Fatal(err)
		}
		key := "suppression_requests" + recordKey(saved.Request)
		delete(docs.rows, key)
		delete(docs.versions, key)
	}
}
