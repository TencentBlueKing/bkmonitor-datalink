// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package suppressioncleanup

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"linkd/internal/domain"
)

func BenchmarkSuppressionCleanupJournal(b *testing.B) {
	ctx := context.Background()
	now := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	windowID := strings.Repeat("a", 64)
	sampleResult := Result{
		Clip:        Confirmed([]Window{{ID: windowID + ":" + windowID, Epoch: "ev-1"}}),
		Aggregation: Confirmed([]Window{{ID: windowID, Epoch: "ev-1"}}),
	}

	b.Run("single", func(b *testing.B) {
		docs := newDocs()
		journal, err := NewJournal(docs, func() time.Time { return now })
		if err != nil {
			b.Fatal(err)
		}
		i := 0
		b.ReportAllocs()
		for b.Loop() {
			i++
			c := Cause{
				TenantID:    "tenant-1",
				SourceID:    "source-1",
				Fingerprint: fmt.Sprintf("fp-%d", i),
				Trigger:     "alert_terminal",
				AlertID:     fmt.Sprintf("alert-%d", i),
				Status:      domain.AlertStatusRecovered,
				Revision:    2,
			}
			if err := journal.Run(ctx, c, func(context.Context) (Result, error) {
				return sampleResult, nil
			}); err != nil {
				b.Fatal(err)
			}
			key := "suppression_cleanups" + prefix(c.TenantID) + c.ID()
			delete(docs.rows, key)
			delete(docs.versions, key)
		}
	})

	b.Run("batch16", func(b *testing.B) {
		docs := &cleanupBatchDocs{memoryDocs: newDocs()}
		journal, err := NewJournal(docs, func() time.Time { return now })
		if err != nil {
			b.Fatal(err)
		}
		causes := make([]Cause, 16)
		results := make([]Result, 16)
		errs := make([]error, 16)
		for i := range causes {
			causes[i] = Cause{
				TenantID:    "tenant-1",
				SourceID:    "source-1",
				Fingerprint: fmt.Sprintf("fp-%04d", i),
				Trigger:     "alert_terminal",
				AlertID:     fmt.Sprintf("alert-%04d", i),
				Status:      domain.AlertStatusRecovered,
				Revision:    2,
			}
			results[i] = sampleResult
		}
		b.ReportAllocs()
		for b.Loop() {
			clear(docs.rows)
			clear(docs.versions)
			out := journal.RunBatch(ctx, causes, func(context.Context, []Cause) ([]Result, []error) {
				return results, errs
			})
			for _, err := range out {
				if err != nil {
					b.Fatal(err)
				}
			}
		}
	})
}
