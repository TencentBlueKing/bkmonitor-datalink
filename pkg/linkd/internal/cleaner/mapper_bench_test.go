// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package cleaner

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"linkd/internal/config"
	"linkd/internal/consume"
)

func BenchmarkMapperMapMessage(b *testing.B) {
	mapper, err := NewMapper(testSource(), config.SeverityConfig{})
	if err != nil {
		b.Fatal(err)
	}
	var payload map[string]any
	if err := json.Unmarshal(validPayload(), &payload); err != nil {
		b.Fatal(err)
	}
	payload["extra_data"] = map[string]any{
		"bk_biz_id":    2,
		"metric_query": strings.Repeat("x", 2048),
		"strategy":     map[string]any{"id": 1001, "name": "CPU 使用率告警", "labels": []string{"prod", "core"}},
		"origin_alarm": map[string]any{"trigger": map[string]any{"level": "2", "anomaly": map[string]any{"val": 98.5}}},
	}
	body, err := json.Marshal(payload)
	if err != nil {
		b.Fatal(err)
	}
	msg := consume.Message{
		ID:         "topic/0/1001",
		TenantID:   "tenant-1",
		Body:       body,
		EnqueuedAt: time.Date(2026, 9, 1, 0, 0, 2, 0, time.UTC),
	}
	ctx := context.Background()
	b.ReportAllocs()
	for b.Loop() {
		event, err := mapper.MapMessage(ctx, msg)
		if err != nil || event.EventID == "" {
			b.Fatalf("event=%#v err=%v", event, err)
		}
	}
}
