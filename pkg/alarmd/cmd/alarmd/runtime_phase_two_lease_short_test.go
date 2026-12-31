// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2025 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package main

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
)

// Every write held back for a short lease is counted by its cause, and the
// first of a Query Group and cause in a minute is written, with what the
// lease was short of and why, from the production session on.
func TestAWriteHeldBackForAShortLeaseIsCountedAndSaysWhy(t *testing.T) {
	fixture := startLeasedSharedGroupFixture(t)
	lines := func() []observability.Observation {
		var found []observability.Observation
		for _, observation := range fixture.observed() {
			if observation.Stage == observability.StageLeaseShort {
				found = append(found, observation)
			}
		}
		return found
	}
	counted := func(cause string) float64 {
		families, err := fixture.recorder.Gatherer().Gather()
		if err != nil {
			t.Fatal(err)
		}
		for _, family := range families {
			if family.GetName() != "alarmd_lease_short_total" {
				continue
			}
			for _, sample := range family.Metric {
				if sampleHasLabels(sample, map[string]string{"cause": cause}) {
					return sample.Counter.GetValue()
				}
			}
		}
		t.Fatalf("alarmd_lease_short_total{cause=%q} not served", cause)
		return 0
	}
	hold := func() {
		fixture.clock.Add(1)
		if short := execution.HoldLease(context.Background(), fixture.session, fixture.now, 24*time.Hour); short == nil {
			t.Fatal("a write that needs a day fits the lease")
		}
	}
	hold()
	hold()
	if got := counted(execution.LeaseShortTTL); got != 2 {
		t.Fatalf("counted %v, want both", got)
	}
	written := lines()
	if len(written) != 1 || written[0].Trace.QueryGroupKey != string(fixture.queryGroup) || written[0].Err == nil ||
		!strings.Contains(written[0].Err.Error(), "24h0m0s is needed: ttl") {
		t.Fatalf("lines %+v, want one of the Query Group saying what it needed and why it was short", written)
	}
	fixture.clock.Add(leaseShortLineEvery.Milliseconds())
	hold()
	if got := len(lines()); got != 2 {
		t.Fatalf("%d lines after a minute, want the next written", got)
	}
}
