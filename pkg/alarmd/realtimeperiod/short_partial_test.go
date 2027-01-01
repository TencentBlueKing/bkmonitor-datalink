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
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/detect"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeinput"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeperiod"
)

func TestShortHandoverKeepsPlanPartial(t *testing.T) {
	for _, hasLow := range []bool{true, false} {
		name := "empty"
		if hasLow {
			name = "low"
		}
		t.Run(name, func(t *testing.T) {
			facts := pieceFacts(t, execution.SeriesHashShard(0, 2))
			evaluator, err := detect.NewEvaluator(detect.NewDefaultRegistry())
			if err != nil {
				t.Fatal(err)
			}
			prepare := func(id, metric string) realtimeperiod.HeldPlan {
				h := heldPlan(t, id, metric)
				h.Compiled = realtimePlanOf(t, id, metric, nil)
				h.Revision, err = realtimeperiod.HeldRevision(h.Compiled)
				if err != nil {
					t.Fatal(err)
				}
				h.Facts = facts
				return h
			}
			a, b := prepare("7", "cpu_usage"), prepare("8", "mem_usage")
			old := prepare("8", "other_metric")
			ctx := context.Background()
			makeRig := func(first bool) *rig {
				initial := b
				if first {
					initial = old
				}
				buckets := clocked(t, periodStart+10, 1<<20, a, initial)
				if first {
					if err := buckets.Hold(group, []realtimeperiod.HeldPlan{a, b}, 1<<20, time.Time{}); err != nil {
						t.Fatal(err)
					}
					for _, host := range []string{"a", "b", "c", "d", "e", "f"} {
						pt := at(host, 95, periodStart, 20)
						digest, err := realtimeperiod.PointSeriesDigest(facts, pt)
						if err != nil {
							t.Fatal(err)
						}
						if execution.SeriesHashPiece(digest, 2) != 0 {
							continue
						}
						add(t, buckets, a.Identity, pt)
						if hasLow {
							low := at(host, 10, periodStart, 30)
							low.Metric = b.Metric
							add(t, buckets, b.Identity, low)
						}
						break
					}
				}
				progress := &topicProgress{known: true, partitions: map[int32]realtimeinput.PartitionProgress{0: busy(time.Unix(periodStart+35, 0))}}
				r := newRig(t, buckets, progress, realtimeperiod.SourceConfig{VMReader: &vmReader{answer: holding(nil)}, Permits: anyPermits{}, Detect: evaluator}, "7", "8")
				for _, slot := range []execution.EvaluationTime{slotAt, slotAt + 60} {
					ref, frozen := realtimeSlotReading(t, slot, facts, nil, "7", "8")
					frozen.DuePlans[0].CompiledPlan = a.Compiled
					frozen.DuePlans[1].CompiledPlan = b.Compiled
					ref.DuePlanSetDigest, err = execution.DeriveDuePlanSetDigest(frozen.DuePlans, frozen.Requirements)
					if err != nil {
						t.Fatal(err)
					}
					r.contracts[slot], r.plans[slot] = ref, frozen
				}
				r.now.Store(periodStart + 150 + stagger)
				return r
			}
			var evidence string
			read := func(label string, r *rig, c context.Context, request execution.QueryExecutionRequest) {
				consumer := &recordingConsumer{}
				done, err := r.source.Execute(c, request, consumer)
				if err != nil {
					t.Fatalf("%s: %v", label, err)
				}
				if err := done.Validate(consumer.header, consumer.delivered(t)); err != nil {
					t.Fatal(err)
				}
				if label == "deferred" || label == "next" {
					return
				}
				got := completenessByPlan(done, consumer)
				partial := 0
				for _, q := range done.PhysicalQueries {
					if q.Completeness == execution.CompletenessPartial && q.PartialEvidence != nil && q.PartialEvidence.Validate() == nil {
						partial++
						if evidence == "" {
							evidence = string(q.PartialEvidence.EvidenceDigest)
						}
						if string(q.PartialEvidence.EvidenceDigest) != evidence {
							t.Errorf("%s: the reason for the partial read changed", label)
						}
					}
				}
				values := map[string]string{}
				for _, batch := range consumer.batches {
					values[batch.Inputs[0].Consumer.Plan.StrategyID] = string(batch.Dataset.Records()[0].Values["value"])
				}
				t.Logf("%s values=%v completeness=%v partial=%d", label, values, got, partial)
				if len(done.PhysicalQueries) != 2 || partial != 1 || got["7"] != execution.CompletenessFull || values["7"] != "95" || hasLow && (got["8"] != execution.CompletenessPartial || values["8"] != "10") {
					t.Errorf("%s: want 7 whole and 8 partial", label)
				}
			}
			// Only Plan 8 changes during this period. Plan 7 supplies the high point.
			orig := makeRig(true)
			req := normalRead(orig.contracts[slotAt])
			req.ReaskCount = 1
			read("deferred", orig, ctx, req)
			raw, _, why := orig.source.ExportShort(group)
			if len(raw) == 0 {
				t.Fatalf("missing short read: %s", why)
			}
			req.ReaskCount = 0
			read("retained", orig, ctx, req)
			takeOver := func() *rig {
				r := makeRig(false)
				if !r.source.ImportShort(group, raw) {
					t.Fatal("import failed")
				}
				return r
			}
			read("imported", takeOver(), ctx, req)
			// A deferred answer can also be consumed as the following Slot's supplement.
			pending := makeRig(true)
			first := req
			first.ReaskCount = 1
			read("deferred", pending, ctx, first)
			for label, r := range map[string]*rig{"retained": pending, "imported": takeOver()} {
				r.now.Store(startOf(1) + 150 + stagger)
				read("next", r, ctx, normalRead(r.contracts[slotAt+60]))
				rounds := r.source.ReadMissedRounds(ctx, execution.MissedReadRequest{
					Contract: r.contracts[slotAt+60], AttemptNo: 1, Until: time.Unix(r.now.Load()+60, 0),
					RoundTime: time.Second, Room: &countingRoom{most: 1 << 20}, Rounds: []execution.FrozenExecutionContractRef{req.Contract}})
				round := rounds.Rounds[0]
				if round.Read == nil {
					t.Fatalf("no supplement: %+v", round)
				}
				retry := req
				retry.Operation = execution.OperationSupplement
				read(label+" supplement", r, execution.WithKeptRead(ctx, round.Read), retry)
				round.Release()
			}
		})
	}
}
