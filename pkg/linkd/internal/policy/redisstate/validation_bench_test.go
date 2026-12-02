// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package redisstate

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"linkd/internal/domain"
)

func BenchmarkRedisStateValidation(b *testing.B) {
	digestHex := strings.Repeat("a", 64)
	groupKey := strings.Repeat("b", 64)
	policyVer := domain.PolicyVersion{ID: "agg-policy-1", Version: 1, Digest: digestHex}
	windowID := digest("aggregation", policyVer.ID, fmt.Sprint(policyVer.Version), policyVer.Digest, groupKey)
	startMs := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
	decision := AggregationDecision{
		Role:             "owner",
		WindowID:         windowID,
		Epoch:            "event-owner-1",
		OwnerAlertID:     "alert-owner-1",
		OwnerEventID:     "event-owner-1",
		OwnerSourceID:    "source-1",
		OwnerFingerprint: "fingerprint-1",
		StartedAtMillis:  startMs,
		ExpiresAtMillis:  startMs + 60_000,
	}

	b.Run("aggregation_decision_validate", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if err := decision.validate(); err != nil {
				b.Fatal(err)
			}
		}
	})

	wirePayload, err := json.Marshal(struct {
		Descriptor suppressionDescriptor `json:"descriptor"`
		SuppressionWindow
	}{
		Descriptor: suppressionDescriptor{
			Policy:          policyVer,
			GroupKey:        groupKey,
			DurationSeconds: 60,
		},
		SuppressionWindow: SuppressionWindow{
			Epoch:            "event-owner-1",
			OwnerAlertID:     "alert-owner-1",
			OwnerEventID:     "event-owner-1",
			OwnerSourceID:    "source-1",
			OwnerFingerprint: "fingerprint-1",
			State:            "admitted",
			ObservedAtMillis: startMs + 5_000,
			RetentionMillis:  55_000,
			MemberCount:      10,
			StartedAtMillis:  startMs,
			ExpiresAtMillis:  startMs + 60_000,
		},
	})
	if err != nil {
		b.Fatal(err)
	}
	rawStr := string(wirePayload)

	b.Run("decode_suppression_window", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			v, err := decodeSuppressionWindow("aggregation", "tenant-1", windowID, rawStr)
			if err != nil || v.ID != windowID {
				b.Fatalf("v=%#v err=%v", v, err)
			}
		}
	})
}
