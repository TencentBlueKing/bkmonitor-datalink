// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package domain_test

import (
	"encoding/json"
	"strings"
	"testing"

	"linkd/internal/domain"
	"linkd/internal/store/storetest"
)

func sizedPayloadAlert(tb testing.TB, bytes int) domain.Alert {
	tb.Helper()
	a := storetest.Alert("tenant", "payload-alert", "event", "fingerprint", "warning")
	a.ExtraData = domain.JSONObject{
		"metric_query": json.RawMessage(`{"expression":"a","payload":"` + strings.Repeat("x", bytes/2) + `","bk_biz_id":2}`),
		"dimensions":   json.RawMessage(`{"bk_target_ip":"10.0.0.1","bk_cloud_id":0,"cluster":"cls-01"}`),
	}
	a.EnrichStatus = domain.EnrichStatusSucceeded
	a.Enrich = domain.JSONObject{
		"processors": json.RawMessage(`[{"metric":{"status":"succeeded","value":{"detail":"` + strings.Repeat("y", bytes/2) + `"}}}]`),
	}
	normalized, err := a.Normalize()
	if err != nil {
		tb.Fatal(err)
	}
	return normalized
}

func BenchmarkAlertValidate(b *testing.B) {
	for _, tc := range []struct {
		name  string
		bytes int
	}{
		{name: "4KB", bytes: 4 << 10},
		{name: "64KB", bytes: 64 << 10},
	} {
		alert := sizedPayloadAlert(b, tc.bytes)
		b.Run(tc.name+"/full", func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if err := alert.Validate(); err != nil {
					b.Fatal(err)
				}
			}
		})
		b.Run(tc.name+"/state", func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if err := alert.ValidateState(); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
