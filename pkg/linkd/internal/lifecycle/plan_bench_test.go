// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package lifecycle

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"linkd/internal/domain"
	"linkd/internal/store"
	"linkd/internal/store/memory"
)

func newBenchProcessor(b *testing.B, repo store.Repository) *Processor {
	b.Helper()
	processor, err := NewProcessor(repo, NoopRecentAlertCache{}, DeterministicAlertIDGenerator{}, testNoopEnricher{}, []NamedFinalHook{{Name: "test", Hook: NoopFinalHook{}}}, testSeverity{}, fixedClock{time.Date(2026, 9, 1, 0, 10, 0, 0, time.UTC)}, discardLogger{})
	if err != nil {
		b.Fatal(err)
	}
	return processor
}

func BenchmarkLifecyclePlanAndExecute(b *testing.B) {
	ctx := context.Background()
	baseEvent := testEvent("bench-event", "warning")
	baseEvent.ExtraData = domain.JSONObject{
		"metric": json.RawMessage(`{"query":"` + strings.Repeat("x", 2048) + `","bk_biz_id":2}`),
		"origin": json.RawMessage(`{"bk_target_ip":"10.0.0.1","cluster":"cls-01"}`),
	}
	baseEvent.SourceRawData = domain.JSONObject{
		"raw": json.RawMessage(`{"payload":"` + strings.Repeat("z", 2048) + `"}`),
	}
	enrichedAt := baseEvent.ReceivedAt.Add(time.Millisecond)
	baseEvent.EnrichStatus = domain.EnrichStatusSucceeded
	baseEvent.EnrichedAt = &enrichedAt
	baseEvent.EnrichConfigDigest = "bench-enrich-digest"
	baseEvent.Enrich = domain.EventEnrichData{
		Evaluations: []domain.EvaluationEnrich{{
			Severity: "warning",
			Status:   domain.EnrichStatusSucceeded,
			Data: domain.JSONObject{
				"processors": json.RawMessage(`[{"metric":{"status":"succeeded","value":{"detail":"` + strings.Repeat("y", 2048) + `"}}}]`),
			},
		}},
	}
	normalized, err := baseEvent.Normalize()
	if err != nil {
		b.Fatal(err)
	}

	b.Run("prepare_plan_create", func(b *testing.B) {
		repo := memory.New()
		processor := newBenchProcessor(b, repo)
		b.ReportAllocs()
		for b.Loop() {
			plan, err := processor.preparePlan(ctx, normalized, nil, store.StoredAlert{})
			if err != nil || len(plan.Mutations) != 1 {
				b.Fatalf("plan=%#v err=%v", plan, err)
			}
		}
	})

	b.Run("plan_and_execute_create", func(b *testing.B) {
		repo := memory.New()
		processor := newBenchProcessor(b, repo)
		i := 0
		b.ReportAllocs()
		for b.Loop() {
			i++
			ev := normalized.Clone()
			ev.EventID = fmt.Sprintf("bench-event-%d", i)
			ev.Fingerprint = fmt.Sprintf("bench-fp-%d", i)
			stored := store.StoredEvent{
				Event:      ev,
				Processing: store.NewUnprocessedEventProcessing(),
				Version:    store.NewVersionToken("v1"),
			}
			plan, err := processor.preparePlan(ctx, stored.Event, nil, store.StoredAlert{})
			if err != nil {
				b.Fatal(err)
			}
			if err := store.ValidateEventPlan(stored.Event, plan); err != nil {
				b.Fatal(err)
			}
		}
	})
}
