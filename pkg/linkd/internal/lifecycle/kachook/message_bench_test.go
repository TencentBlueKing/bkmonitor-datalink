// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package kachook

import (
	"encoding/json"
	"strings"
	"testing"

	"linkd/internal/domain"
	"linkd/internal/lifecycle"
)

func BenchmarkConvertKACMessage(b *testing.B) {
	alert := testAlert()
	alert.ExtraData["metric_detail"] = json.RawMessage(`{"query":"` + strings.Repeat("x", 2048) + `","bk_biz_id":2}`)
	alert.EnrichStatus = domain.EnrichStatusSucceeded
	alert.Enrich = domain.JSONObject{
		"processors": json.RawMessage(`[{"metric":{"status":"succeeded","value":{"detail":"` + strings.Repeat("y", 2048) + `"}}}]`),
	}
	normalized, err := alert.Normalize()
	if err != nil {
		b.Fatal(err)
	}
	input := lifecycle.FinalHookInput{
		Cause:   lifecycle.AlertChangeCause{Type: lifecycle.AlertChangeCauseSourceEvent, ID: normalized.TriggerEventID},
		Alert:   normalized,
		Outcome: lifecycle.OutcomeAlertCreated,
	}
	b.ReportAllocs()
	for b.Loop() {
		msg, err := convertMessage(input)
		if err != nil || msg.AlarmID == "" {
			b.Fatalf("msg=%#v err=%v", msg, err)
		}
	}
}
