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
	"errors"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/access"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeinput"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeperiod"
)

// holdings is the runtime as the period source tells and asks it: the Slots it was shown, under the mark of the ctx
// each was shown under, and a refusal the case sets.
type holdings struct {
	mu      sync.Mutex
	shown   []execution.FrozenExecutionContractRef
	frozen  []access.FrozenPlan
	marks   []any
	refusal string
}

func (h *holdings) SlotFrozen(ctx context.Context, queryGroup execution.QueryGroupIdentity,
	contractRef execution.FrozenExecutionContractRef, frozen access.FrozenPlan) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if queryGroup == contractRef.Slot.QueryGroup {
		h.shown, h.frozen, h.marks = append(h.shown, contractRef), append(h.frozen, frozen), append(h.marks, ctx.Value(slotMark{}))
	}
}

// slotMark marks the ctx a case reads a Slot under.
type slotMark struct{}

func (h *holdings) Refusal(execution.QueryGroupIdentity) (string, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.refusal, h.refusal != ""
}

// refusedRead reads a Slot of the fixture's group, its buckets not held, at now - before its period would close by
// the clock - by holdings; what it heard as refused and as not held beside.
func refusedRead(t *testing.T, of realtimeperiod.Holdings, now int64) (execution.QueryExecutionCompletion, []string, int, error) {
	t.Helper()
	buckets := realtimeperiod.NewPeriodBuckets(realtimeperiod.BucketsConfig{})
	progress := &topicProgress{known: true, partitions: map[int32]realtimeinput.PartitionProgress{0: idle(time.Unix(periodStart+500, 0))}}
	var refused []string
	notHeld := 0
	contractRef, frozen := realtimeSlot(t, slotAt, "7")
	source, err := realtimeperiod.NewSource(buckets, realtimeperiod.SourceConfig{Plans: frozenPlans{plan: frozen}, Progress: progress,
		Channels: everEffective(), Now: clockAt(now), Holdings: of,
		ObserveRefused: func(queryGroup execution.QueryGroupIdentity, detail string) {
			if queryGroup == group {
				refused = append(refused, detail)
			}
		},
		ObserveNotHeld: func(execution.QueryGroupIdentity) { notHeld++ }})
	if err != nil {
		t.Fatal(err)
	}
	consumer := &recordingConsumer{}
	completion, err := source.Execute(context.WithValue(context.Background(), slotMark{}, "the Slot's"), normalRead(contractRef), consumer)
	if err == nil {
		if verr := completion.Validate(consumer.header, consumer.delivered(t)); verr != nil {
			t.Fatalf("the completion is not one the worker takes: %v", verr)
		}
	}
	return completion, refused, notHeld, err
}

// unavailableBy says every physical query of completion is unavailable under detail, of no backend's kind.
func unavailableBy(t *testing.T, completion execution.QueryExecutionCompletion, detail string) {
	t.Helper()
	if len(completion.PhysicalQueries) == 0 {
		t.Fatal("no physical query delivered")
	}
	for _, query := range completion.PhysicalQueries {
		attempts := query.RouteFacts.Attempts
		if query.Completeness != execution.CompletenessUnavailable || len(attempts) == 0 ||
			attempts[len(attempts)-1].Detail != detail || execution.RouteDetailKind(detail) != "" {
			t.Fatalf("%s %+v, want unavailable under %q, of no backend's kind", query.Completeness, attempts, detail)
		}
	}
}

// A Slot of a group whose holding was refused is read at once, well before its period would close by the clock:
// unavailable under the refusal's detail, heard as refused and not as not held. Waiting would not hold the group,
// and the Slot's line says why (016 B6 section 7b).
func TestASlotOfARefusedGroupIsReadAtOnceByTheRefusal(t *testing.T) {
	completion, refused, notHeld, err := refusedRead(t, &holdings{refusal: realtimeperiod.RealtimeClusterUnconfiguredDetail}, periodStart+91)
	if err != nil {
		t.Fatalf("Execute = %v, want the Slot read at once", err)
	}
	unavailableBy(t, completion, realtimeperiod.RealtimeClusterUnconfiguredDetail)
	if !reflect.DeepEqual(refused, []string{realtimeperiod.RealtimeClusterUnconfiguredDetail}) || notHeld != 0 {
		t.Fatalf("heard refused %v and not held %d times, want refused once by the cluster", refused, notHeld)
	}
}

// A worker configured to read no realtime input reads every realtime Slot at once by that: its holdings refuse every
// group.
func TestAWorkerReadingNoRealtimeInputReadsEachRealtimeSlotAtOnce(t *testing.T) {
	completion, refused, _, err := refusedRead(t, realtimeperiod.InputUnconfigured{}, periodStart+91)
	if err != nil {
		t.Fatalf("Execute = %v, want the Slot read at once", err)
	}
	unavailableBy(t, completion, realtimeperiod.RealtimeInputUnconfiguredDetail)
	if !reflect.DeepEqual(refused, []string{realtimeperiod.RealtimeInputUnconfiguredDetail}) {
		t.Fatalf("heard refused %v, want once as no realtime input", refused)
	}
}

// A Slot of a group not refused, its buckets not held yet, is still deferred as not held: being shown the Slot is
// what holds it again, not reading it.
func TestASlotOfAGroupNotRefusedIsStillDeferredAsNotHeld(t *testing.T) {
	_, refused, _, err := refusedRead(t, &holdings{}, periodStart+91)
	var deferred interface{ ReadinessReadyAt() time.Time }
	if !errors.As(err, &deferred) || len(refused) != 0 {
		t.Fatalf("Execute = %v, refused %v; want deferred as not held", err, refused)
	}
}

// Each realtime Slot's frozen Plan is shown to the holdings as the Slot reads its period, deferred or read, under the
// Slot's own ctx - the lifecycle of its Runner rides on it: the runtime compares it with what its group is held for
// under that lifecycle, without reading a store.
func TestEachRealtimeSlotIsShownToTheHoldings(t *testing.T) {
	shown := &holdings{}
	if _, _, _, err := refusedRead(t, shown, periodStart+91); err == nil {
		t.Fatal("the fixture's Slot was read, want it deferred")
	}
	contractRef, frozen := realtimeSlot(t, slotAt, "7")
	shown.mu.Lock()
	defer shown.mu.Unlock()
	if !reflect.DeepEqual(shown.shown, []execution.FrozenExecutionContractRef{contractRef}) || len(shown.frozen) != 1 ||
		!reflect.DeepEqual(shown.frozen[0].DuePlans[0].Identity, frozen.DuePlans[0].Identity) {
		t.Fatalf("shown %+v, want the Slot's contract and frozen Plan once", shown.shown)
	}
	if !reflect.DeepEqual(shown.marks, []any{"the Slot's"}) {
		t.Fatalf("shown under %v, want the Slot's own ctx", shown.marks)
	}
}
