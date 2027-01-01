// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package worker_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// timedMissedReads is a source of missed rounds that asks for one as
// access.Source does: only when, as long over it as the slice's own read was,
// it is back by the time it is given; its clock is start's.
type timedMissedReads struct {
	start *coldStart
	mu    sync.Mutex
	// read and noTime are how many slices it was asked for in, by what
	// became of the round, and series how many it was told their own reads'
	// primaries had.
	read, noTime int
	series       uint64
}

func (source *timedMissedReads) ReadMissedRounds(_ context.Context, request execution.MissedReadRequest) execution.MissedRead {
	source.mu.Lock()
	defer source.mu.Unlock()
	source.series += request.PrimarySeries
	takes, outcome := time.Duration(request.AnsweredMillis)*time.Millisecond, execution.ReaskReasked
	if source.start.now().Add(takes + time.Duration(len(request.Rounds))*request.RoundTime).After(request.Until) {
		outcome = execution.ReaskNoTime
		source.noTime++
	} else {
		source.start.elapsed.Add(int64(takes))
		source.read++
	}
	read := execution.MissedRead{Rounds: make([]execution.MissedRoundRead, len(request.Rounds))}
	for index := range read.Rounds {
		read.Rounds[index].Outcome = outcome
	}
	return read
}

// The slices of a Query Group take most of its round's window, one after
// another, and each is to ask for a missed round as long over it again. The
// round has no window to begin again, as a retry has: a slice asks in what the
// slices after it leave, and gives the missed round up when that is short of
// it. The round reads every slice in its first attempt all the same.
func TestAMissedRoundLeavesARoundTheTimeOfItsSlices(t *testing.T) {
	// Ten slices of 3.5 s in a window of 40 s: 5 s are left over them all.
	start := tenSlices(t, func(held int) time.Duration { return 100*time.Millisecond + time.Duration(held)*1700*time.Millisecond })
	start.queryPermits = 2
	request, _ := start.missing(windowedRequest(), func(int64) time.Duration { return 0 })
	reads := &timedMissedReads{start: start}
	ports := workerPortsOf(start.slicedFixture)
	ports.MissedRounds = reads
	start.coordinator = start.build(t, ports, 200)
	// The first round reads the Query Group whole, as one is by a replica that
	// remembers nothing of it, and times out.
	if _, asked, err := start.attemptOf(request); err != nil || len(asked) != 1 {
		t.Fatalf("the first round: err=%v, reads %v; want one read whole, timed out", err, asked)
	}
	var marker execution.StageMarker
	ctx := execution.WithStageMarker(context.Background(), &marker)
	began := start.now()
	execution.ExtendDeadline(ctx, began.Add(coldStartWindow), began)
	start.asked = nil
	result, err := start.coordinator.Execute(ctx, request)
	took := start.now().Sub(began)
	if err != nil || !result.Completed || start.source.short(start.asked) || result.Usage.InputSlicesShort != 0 {
		t.Fatalf("the round: completed %t, err=%v, reads %v, %d slices short, in %v; want every series read by its first attempt", result.Completed, err,
			start.asked, result.Usage.InputSlicesShort, took)
	}
	if took > coldStartWindow {
		t.Fatalf("the round took %v, want it within its window of %v", took, coldStartWindow)
	}
	if reads.read == 0 || reads.noTime == 0 {
		t.Fatalf("the missed round was asked for in %d slices and given up for time in %d: the case needs both", reads.read, reads.noTime)
	}
	// Two of each of the ten hosts: a missed round of a source that answers so
	// many at most is asked for by how many the slice has.
	if reads.series != 20 {
		t.Errorf("the slices had %d series between them as the missed round was asked for, want all twenty", reads.series)
	}
	t.Logf("%d slices in %v; the missed round asked for in %d, no time for it in %d", len(start.asked), took, reads.read, reads.noTime)
}
