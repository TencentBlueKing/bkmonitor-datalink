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
	"strings"
	"testing"
	"time"

	"linkd/internal/domain"
	"linkd/internal/store/storetest"
)

func BenchmarkIdentityAndStateValidation(b *testing.B) {
	b.Run("validate_identity_part", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if err := domain.ValidateIdentityPart("bk_tenant_id", "tenant_prod-01", 64); err != nil {
				b.Fatal(err)
			}
		}
	})

	ev := storetest.Event("tenant_prod-01", "event-20260901000000-abcdef123456", "fp-host-10-0-0-1", "warning")
	b.Run("event_validate_identity", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if err := ev.ValidateIdentity(); err != nil {
				b.Fatal(err)
			}
		}
	})

	baseTime := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	digest := strings.Repeat("a", 64)
	alert := storetest.Alert("tenant_prod-01", "alert-0001", "event-0001", "fp-0001", "warning")
	alert.Merge = &domain.AlertMerge{
		Role:  "original",
		State: "pending",
		Pending: []domain.MergeWait{{
			Policy:        domain.PolicyVersion{ID: "merge-policy-1", Version: 1, Digest: digest},
			WindowID:      digest,
			GroupKey:      digest,
			MemberEventID: "event-0001",
			Severity:      "warning",
			Groups:        []int{0},
			StartedAt:     baseTime,
			Deadline:      baseTime.Add(time.Minute),
		}},
	}
	nextCheck := baseTime.Add(5 * time.Minute)
	alert.Shield = domain.AlertShield{
		Active:      true,
		NextCheckAt: &nextCheck,
		Bindings: []domain.ShieldBinding{{
			BindingID:     digest,
			Policy:        domain.PolicyVersion{ID: "shield-policy-1", Version: 1, Digest: digest},
			Type:          "time_shield",
			ActivationID:  digest,
			BoundAt:       baseTime,
			SourceEventID: "event-0001",
			Severity:      "warning",
			Periods:       []domain.PolicyPeriod{{From: baseTime, Until: nextCheck}},
		}},
	}
	normalized, err := alert.Normalize()
	if err != nil {
		b.Fatal(err)
	}
	b.Run("alert_validate_state_merge_shield", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if err := normalized.ValidateState(); err != nil {
				b.Fatal(err)
			}
		}
	})
}
