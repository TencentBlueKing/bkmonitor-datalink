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
	"errors"
	"math"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/strategy"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/worker"
)

// A comparison's series whose room was held first is charged what it is
// charged without, and never more than was held for it: consumed it takes its
// bytes from there, and what was held over is given back. One the Slot has no
// other input of is charged its place among the Slot's series too.
func TestTheRoomHeldForASettledSeriesIsWhatItIsCharged(t *testing.T) {
	header, batches := workerG4StreamFixture(t, strategy.DetectorKindSimpleRingRatio)
	primary, dependency := shareFixtureQueries(t, header)
	enough := errors.New("the series are in")
	const over = 1000
	charge := func(settled, alone bool) (charged uint64) {
		ports, _, coordinator := workerG4Coordinator(t)
		ports.gapMissing = true
		ports.executeOverride = func(ctx context.Context, _ execution.QueryExecutionRequest, consumer execution.QueryExecutionConsumer) (execution.QueryExecutionCompletion, error) {
			if err := consumer.Begin(ctx, header); err != nil {
				return execution.QueryExecutionCompletion{}, err
			}
			if !alone {
				if err := consumer.ConsumeSeries(ctx, batches[primary.index]); err != nil {
					return execution.QueryExecutionCompletion{}, err
				}
			}
			before, held, room := worker.RetainedInputOf(consumer), uint64(0), consumer.(execution.SettledSeriesConsumer)
			if settled {
				held = room.SettledBytes(batches[dependency.index]) + over
				if !room.TakeSettled(held) || worker.RetainedInputOf(consumer) != before+held {
					t.Errorf("holding %d bytes took the input from %d to %d", held, before, worker.RetainedInputOf(consumer))
				}
			}
			if err := consumer.ConsumeSeries(ctx, batches[dependency.index]); err != nil {
				return execution.QueryExecutionCompletion{}, err
			}
			if settled && worker.RetainedInputOf(consumer) != before+held {
				t.Errorf("a series of the %d bytes held took the input from %d to %d", held, before+held, worker.RetainedInputOf(consumer))
			}
			room.GiveSettled(math.MaxUint64)
			charged = worker.RetainedInputOf(consumer) - before
			if peak := worker.RetainedInputPeakOf(consumer); peak < before+charged {
				t.Errorf("the Slot's peak is %d with %d of its input held", peak, before+charged)
			}
			if settled && charged+over > held {
				t.Errorf("%d bytes were charged and %d held for them", charged, held-over)
			}
			return execution.QueryExecutionCompletion{}, enough
		}
		if _, err := coordinator.Execute(context.Background(), workerSlotRequest(header.Contract)); !errors.Is(err, enough) {
			t.Fatalf("the Slot ended %v before its series were in", err)
		}
		return charged
	}
	for _, alone := range []bool{false, true} {
		if read, settled := charge(false, alone), charge(true, alone); read == 0 || settled != read {
			t.Fatalf("alone %t, a settled series is charged %d bytes and the same one read %d", alone, settled, read)
		}
	}
}
