// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package realtimeperiod_test

import (
	"context"
	"testing"

	accessuq "github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/access/uq"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimecrosscheck"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeperiod"
)

type splitAnswer []accessuq.PeriodSeries

func (series splitAnswer) ReadPeriod(ctx context.Context, _ accessuq.PeriodRead,
	sink func(context.Context, accessuq.PeriodSeries) error) accessuq.PeriodAnswer {
	for _, one := range series {
		if err := sink(ctx, one); err != nil {
			return accessuq.PeriodAnswer{Failure: accessuq.PeriodReadRefused, Err: err}
		}
	}
	return accessuq.PeriodAnswer{Complete: true}
}

// The same full VM answer must fit the small piece, but the large piece
// must still respect the allowance. Only the held samples cost this budget.
func TestAMissedPeriodReservesOnlyItsPiece(t *testing.T) {
	hosts := map[string]float64{"a": 40, "b": 40, "c": 40, "d": 40, "e": 40, "f": 40}
	var data splitAnswer
	for _, point := range hostsAt(hosts, startOf(1), 30) {
		digest, err := realtimeperiod.PointSeriesDigest(pieceFacts(t, execution.SeriesHashShard(0, 2)), point)
		if err != nil {
			t.Fatal(err)
		}
		count := 1
		if execution.SeriesHashPiece(digest, 2) == 1 {
			count = 512
		}
		samples := make([]accessuq.PeriodPoint, count)
		for i := range samples {
			samples[i] = accessuq.PeriodPoint{TimeMs: point.EventTimeMs + int64(i), Value: 40}
		}
		data = append(data, accessuq.PeriodSeries{Labels: map[string]string{"host": point.Labels[0].Value}, Points: samples})
	}
	for _, index := range []int{0, 1} {
		r := newChannelRig(t, false, nil, func(c *realtimeperiod.SourceConfig) { c.VMReader = realtimecrosscheck.NewVMReader(data, nil) })
		r.now = startOf(6)
		ref := r.slot(1)
		frozen := r.plans[ref.Slot.EvaluationTime]
		for key := range frozen.QueryFacts {
			frozen.QueryFacts[key] = pieceFacts(t, execution.SeriesHashShard(index, 2))
		}
		room := &countingRoom{most: 4096}
		read := r.missedRead(room, startOf(6)+60, 1)
		round := read.Rounds[0]
		if index == 0 {
			if round.Read == nil || room.held == 0 || read.Failure != "" {
				t.Fatalf("small piece: %+v held %d", read, room.held)
			}
			round.Release()
		} else if round.Outcome != execution.ReaskNoRoom || round.Read != nil {
			t.Fatalf("large piece: %+v", read)
		}
		if room.held != 0 {
			t.Fatalf("piece %d leaked %d bytes", index, room.held)
		}
	}
}
