// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package worker

import (
	"context"
	"strings"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/nodata"
)

// A piece of a split strategy judges none of its no-data on a worker that does not judge absence across pieces
// (016 B9 6.2): whatever cuts the strategy, its series' digest or a host key, its round is SKIPPED_PIECE_UNSUPPORTED,
// nothing said and nothing written - a group may have series in pieces this one does not see. The same Plan unsplit,
// over the same memory and the same round, judges and writes as before.
func TestAPieceOfASplitStrategySkipsItsNoDataByName(t *testing.T) {
	plan := noDataWiredPlan(t)
	evaluation := int64(noDataPreflightContract(t, []execution.DuePlan{plan}).Slot.EvaluationTime)
	const groupKey = "bk_target_cloud_id=0,bk_target_ip=192.0.2.30," + contract.NoDataDimensionTag + "=true"
	open := execution.NoDataGroupMemory{GroupKey: groupKey, LastSeen: evaluation - 300, FirstAbsent: evaluation - 240}
	host := execution.ShardRef{Dimension: "bk_host_id", Index: 1, Count: 2, MatcherDigest: strings.Repeat("d", 64)}
	for name, shard := range map[string]execution.ShardRef{
		"unsplit": {}, "cut by its series' digest": execution.SeriesHashShard(1, 2), "cut by its rows' salt": execution.SaltShard(5, 12),
		"cut by a host key": host,
	} {
		due := plan
		due.Shard = shard
		stream := noDataWiredStream(t, due, &horizonNoDataStore{groups: []execution.NoDataGroupMemory{open}, present: open.LastSeen})
		if err := stream.loadNoDataMemory(context.Background()); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		decided, err := stream.noDataRoundFor(due, nil, execution.CompletenessFull)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if shard.IsZero() {
			if decided.outcome != nodata.OutcomeEvaluated || len(decided.series) == 0 || decided.mutation == nil {
				t.Fatalf("%s: %q with %d series and mutation %v; the control has to say and write something", name,
					decided.outcome, len(decided.series), decided.mutation != nil)
			}
			continue
		}
		if decided.outcome != nodata.OutcomeSkippedPieceUnsupported || len(decided.series) != 0 || decided.mutation != nil {
			t.Errorf("%s: %q with %d series and mutation %v, want SKIPPED_PIECE_UNSUPPORTED, nothing said and nothing written",
				name, decided.outcome, len(decided.series), decided.mutation != nil)
		}
	}
	// On a worker keeping the pieces' records, a piece of a split by series hash or by salt remembers and lists its
	// groups and says nothing (016 B9 section 6.2, item 2; 016 section 4): the group absent here is listed; a piece cut
	// by a host key still skips.
	for name, shard := range map[string]execution.ShardRef{"cut by its series' digest": execution.SeriesHashShard(1, 2),
		"cut by its rows' salt": execution.SaltShard(5, 12), "cut by a host key": host} {
		due := plan
		due.Shard = shard
		stream := noDataWiredStream(t, due, &horizonNoDataStore{groups: []execution.NoDataGroupMemory{open}, present: open.LastSeen})
		stream.coordinator.ports.CrossPieces = &orderedCrossPieces{order: &[]string{}}
		if err := stream.loadNoDataMemory(context.Background()); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		decided, err := stream.noDataRoundFor(due, nil, execution.CompletenessFull)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if shard == host {
			if decided.outcome != nodata.OutcomeSkippedPieceUnsupported || decided.cross != nil {
				t.Errorf("%s on a worker keeping the records: %q, cross %v, want SKIPPED_PIECE_UNSUPPORTED", name, decided.outcome, decided.cross)
			}
			continue
		}
		if decided.outcome != nodata.OutcomeEvaluated || len(decided.series) != 0 || decided.cross == nil || decided.cross.Listed != 1 {
			t.Errorf("%s on a worker keeping the records: %q with %d series and cross %+v, want EVALUATED, nothing said, "+
				"the absent group listed", name, decided.outcome, len(decided.series), decided.cross)
		}
	}
}
