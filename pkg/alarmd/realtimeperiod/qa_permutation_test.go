// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package realtimeperiod

import (
	"context"
	"errors"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

type qaRead struct {
	rows []execution.ProgressLoadResult
	errs []error
}

func (r qaRead) LoadProgressBatch(context.Context, []execution.ProgressIdentity) ([]execution.ProgressLoadResult, []error) {
	return r.rows, r.errs
}

func TestQAPiecePermutations(t *testing.T) {
	ids := []execution.ProgressIdentity{{QueryGroup: "self"}, {QueryGroup: "p1"}, {QueryGroup: "p2"}, {QueryGroup: "p3"}}
	groups := func(execution.QueryPlanFacts) ([]execution.ProgressIdentity, error) { return ids, nil }
	split := execution.SeriesHashShard(0, len(ids))
	facts := execution.QueryPlanFacts{Shard: &split, QueryDelaySeconds: 15}
	buckets := &PeriodBuckets{groups: map[execution.QueryGroupIdentity]*groupBuckets{"self": {}}}
	labels := map[pieceReadiness]string{piecesSupplement: "supplement", piecesUnknown: "unknown", piecesPending: "pending", piecesClosed: "closed"}
	for _, scenario := range []string{"missing", "error", "ahead", "healthy", "pending"} {
		t.Run(scenario, func(t *testing.T) {
			// 1. 本片和已知同伴都需要在 195 补 135。交换已知同伴和另一个同伴的位置。
			for _, other := range []int{1, 2} {
				r := qaRead{make([]execution.ProgressLoadResult, 4), make([]error, 4)}
				for i, id := range ids {
					p := &execution.ScheduleProgress{Identity: id, NextSlot: 195}
					if i == 0 || i == 3-other {
						p.Missed = &execution.MissedRounds{From: 135, Rounds: 1}
					}
					r.rows[i] = execution.ProgressLoadResult{Status: execution.ProgressFound, Progress: p}
				}
				switch scenario {
				case "missing":
					r.rows[other] = execution.ProgressLoadResult{Status: execution.ProgressMissing}
				case "error":
					r.errs[other] = errors.New("single progress unavailable")
					r.rows[other] = execution.ProgressLoadResult{}
				case "ahead":
					p := r.rows[other].Progress
					p.NextSlot = 255
					p.Missed = &execution.MissedRounds{From: 135, Rounds: 2}
				case "pending":
					r.rows[other].Progress.NextSlot = 135
				}
				// 2. 由正式进度契约校验，只有主动模拟单片读失败不带记录。
				for i, id := range ids {
					if r.errs[i] == nil {
						if err := r.rows[i].Validate(id); err != nil {
							t.Fatal(err)
						}
					}
				}
				// 3. 已知同伴仍能补判，常规关窗不可直接放行。优先等待明确积压。
				got := buckets.previousPieces(context.Background(), "self", facts, 120, groups, r, checkRegular)
				want := piecesSupplement
				if scenario == "pending" {
					want = piecesPending
				}
				last := func() pieceReadiness {
					return buckets.previousPieces(context.Background(), "self", facts, 120, groups, r, checkLastReplay)
				}
				if last() != piecesSupplement {
					t.Fatal("lost a live supplement behind another piece on the last replay")
				}
				r.rows[0].Progress.Missed = nil
				if last() != piecesPending {
					t.Fatal("last replay crossed a peer supplement of this Slot")
				}
				if scenario == "pending" {
					r.rows[3-other].Progress.Missed = nil
					if last() != piecesUnknown {
						t.Fatal("an older cursor alone held back the last replay")
					}
				}
				t.Logf("known=%d other=%d scenario=%s got=%s want=%s", 3-other, other, scenario, labels[got], labels[want])
				if got != want {
					t.Errorf("readiness changed with order, known=%d other=%d", 3-other, other)
				}
			}
		})
	}
}
