// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package elasticsearchstore

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"linkd/internal/domain"
	"linkd/internal/store/storetest"
)

func BenchmarkPrepareNormalizedBulkEvent(b *testing.B) {
	router, err := NewStaticRouter("linkd-test")
	if err != nil {
		b.Fatal(err)
	}
	repo, err := New(transportFunc(func(*http.Request) (*http.Response, error) {
		return nil, fmt.Errorf("unexpected http call")
	}), router, DefaultConfig())
	if err != nil {
		b.Fatal(err)
	}
	const batchSize = 32
	events := make([]domain.Event, 0, batchSize)
	for i := range batchSize {
		e := storetest.Event("tenant-1", fmt.Sprintf("event-%04d", i), fmt.Sprintf("fp-%04d", i), "warning")
		e.ReceivedAt = time.Date(2026, 9, 1, 0, 0, i, 0, time.UTC)
		e.OccurredAt = e.ReceivedAt
		e.ProducedAt = e.ReceivedAt
		e.CreateAt = e.ReceivedAt
		e.ExtraData = domain.JSONObject{
			"metric": json.RawMessage(`{"query":"` + strings.Repeat("x", 1024) + `","bk_biz_id":2}`),
		}
		e.SourceRawData = domain.JSONObject{
			"raw": json.RawMessage(`{"payload":"` + strings.Repeat("z", 1024) + `"}`),
		}
		normalized, err := e.Normalize()
		if err != nil {
			b.Fatal(err)
		}
		events = append(events, normalized)
	}
	ctx := context.Background()
	b.ReportAllocs()
	for b.Loop() {
		for _, event := range events {
			item, err := repo.prepareNormalizedBulkEvent(ctx, event)
			if err != nil || len(item.body) == 0 {
				b.Fatalf("item=%#v err=%v", item, err)
			}
		}
	}
}
