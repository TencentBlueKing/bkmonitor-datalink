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
	"fmt"
	"testing"
	"time"

	model "github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
)

// Several tables can fail on the same worker. A full heartbeat still
// refreshes its oldest entry and admits another piece after handoff.
func TestOutputEvidenceFitsOneFullySplitTablePerFormat(t *testing.T) {
	r := newUnwrittenRounds(t)
	piece := func(o *observability.Observation) { o.OutputSeriesHashPiece = true }
	fail := func(group, format string) {
		r.write(group, 60, "41", format, 1, observability.OutputFailureAckUnknown, brokersGone, piece)
	}
	owned := map[string]struct{}{}
	for i := 0; i < model.MaxSeriesHashPieces; i++ {
		group := fmt.Sprintf("piece-%d", i)
		owned[group] = struct{}{}
		fail(group, standardEvent)
	}
	fail("other", standardEvent)
	fail("other", compatibleEvent)
	first := r.at.at.Unix()
	r.at.at = r.at.at.Add(time.Second)
	fail("piece-0", standardEvent)
	paths := r.tracker.OutputPaths()
	groups := paths[standardEvent].FailedGroups
	if len(groups) != model.MaxSeriesHashPieces || groups["piece-0"].Since != first || groups["piece-0"].Failed != first+1 {
		t.Fatalf("tracked %d pieces, first %+v", len(groups), groups["piece-0"])
	}
	if _, ok := groups["other"]; ok || paths[compatibleEvent].FailedGroups["other"].Since != first {
		t.Fatal("formats did not keep independent budgets")
	}
	delete(owned, "piece-0")
	owned["other"] = struct{}{}
	r.tracker.Forget(owned)
	fail("other", standardEvent)
	if got := r.tracker.OutputPaths()[standardEvent].FailedGroups; len(got) != model.MaxSeriesHashPieces || got["other"].Since != first+1 {
		t.Fatal("handoff did not free a place for the next table")
	}
}
