// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package fleet

import (
	"strings"
	"testing"
	"time"
)

// A replica whose gate has held recoveries past their round for ten minutes says so, with the strategies and since
// when; one that holds them for their round, or for a few minutes of a link that does not answer, does not.
func TestRecoveriesHeldPastTheirRoundAreAStanding(t *testing.T) {
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	samples := []RecoveriesHeldSample{{TenantID: "tenant-a", StrategyID: "41", Fingerprint: "fp-1", Since: at.Add(-2 * time.Hour), Rounds: 3, LinkActive: true},
		{TenantID: "tenant-a", StrategyID: "42", Fingerprint: "fp-2", Since: at.Add(-time.Hour), Rounds: 2}}
	for _, test := range []struct {
		name string
		held *RecoveriesHeldFacts
		want []string
	}{
		{name: "a build that does not say"},
		{name: "held for their round, however long that is", held: &RecoveriesHeldFacts{Held: 12}},
		{name: "a few minutes past it", held: &RecoveriesHeldFacts{Held: 2, Again: 2, OldestSeconds: 599, Samples: samples}},
		{name: "ten minutes and more", held: &RecoveriesHeldFacts{Held: 9, Again: 5, LinkActive: 1, OldestSeconds: 7200, Samples: samples},
			want: []string{"5 recoveries", "2h", "has 1 of their alerts active", "not said of the others", "strategy 41, alert fp-1 since 2026-01-02T01:04:05Z, 3 rounds",
				"strategy 42", "and 3 more"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			snapshots := healthySnapshots()
			snapshots[1].ActiveCopy = &ActiveCopyFacts{Configured: true, RecoveriesHeld: test.held}
			view := Aggregate(Expectation{QueryGroups: 949, Known: true}, snapshots, replicas(), now, freshness)
			var found []Degradation
			for _, degradation := range view.Degradations {
				if degradation.Kind == DegradationRecoveriesHeld {
					found = append(found, degradation)
				}
			}
			if len(test.want) == 0 {
				if len(found) != 0 || view.Health != HealthHealthy {
					t.Fatalf("health %s, standing = %+v, want none", view.Health, found)
				}
				return
			}
			if view.Health != HealthDegraded || len(found) != 1 || found[0].Replica != "pod-b" || found[0].AgeSeconds == nil || *found[0].AgeSeconds != 7200 {
				t.Fatalf("health %s, standing = %+v, want one of pod-b, two hours old", view.Health, found)
			}
			for _, words := range test.want {
				if !strings.Contains(found[0].Text, words) {
					t.Errorf("text %q does not say %q", found[0].Text, words)
				}
			}
		})
	}
}
