// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package store_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"linkd/internal/domain"
	"linkd/internal/store"
	"linkd/internal/store/storetest"
)

func BenchmarkMergeWorkPageFromAlerts(b *testing.B) {
	const pageSize = 16
	baseTime := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	windowID := strings.Repeat("a", 64)
	digest := strings.Repeat("b", 64)
	rows := make([]store.StoredAlert, 0, pageSize)
	for i := range pageSize {
		a := storetest.Alert("tenant-1", fmt.Sprintf("alert-%04d", i), fmt.Sprintf("event-%04d", i), fmt.Sprintf("fp-%04d", i), "warning")
		a.ExtraData = domain.JSONObject{
			"metric": json.RawMessage(`{"query":"` + strings.Repeat("x", 2048) + `","bk_biz_id":2}`),
			"origin": json.RawMessage(`{"bk_target_ip":"10.0.0.1","cluster":"cls-01","namespace":"prod"}`),
		}
		a.EnrichStatus = domain.EnrichStatusSucceeded
		a.Enrich = domain.JSONObject{
			"processors": json.RawMessage(`[{"metric":{"status":"succeeded","value":{"summary":"` + strings.Repeat("y", 2048) + `"}}}]`),
		}
		a.Merge = &domain.AlertMerge{
			Role:  "original",
			State: "pending",
			Pending: []domain.MergeWait{{
				Policy:        domain.PolicyVersion{ID: "merge-policy-1", Version: 1, Digest: digest},
				WindowID:      windowID,
				GroupKey:      digest,
				MemberEventID: fmt.Sprintf("event-%04d", i),
				Severity:      "warning",
				Groups:        []int{0},
				StartedAt:     baseTime,
				Deadline:      baseTime.Add(time.Minute),
			}},
		}
		normalized, err := a.Normalize()
		if err != nil {
			b.Fatal(err)
		}
		rows = append(rows, store.StoredAlert{
			Alert:   normalized,
			Version: store.NewVersionToken(fmt.Sprintf("v-%d", i+1)),
		})
	}
	b.ReportAllocs()
	for b.Loop() {
		page, err := store.MergeWorkPageFromAlerts(rows, store.MergeWorkCursor{}, pageSize)
		if err != nil || len(page.Items) != pageSize {
			b.Fatalf("page=%#v err=%v", page, err)
		}
	}
}
