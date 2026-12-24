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
	"errors"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// A Slot whose input its share refuses tells what a series of it needs: the
// input it held per series × Plan. The group's bound comes down to what that
// leaves room for, from the bound it started with (016 B9 3).
func TestARefusalByTheShareBringsTheBoundDownToWhatASeriesNeeds(t *testing.T) {
	fixture := newWindowedFixture(t)
	coordinator := fixture.stream.coordinator
	group := fixture.stream.request.Contract.Slot.QueryGroup
	share := coordinator.qgShareBytes()
	const perSeries = uint64(100 << 10)
	initial := SeriesPlanBound(coordinator, group)
	statePeak := min(uint64(initialStatePeakBytes), share/4)
	if want := (share/2 - statePeak) / initialInputBytesPerSeriesPlan; initial != want {
		t.Fatalf("bound %d before any Slot, want %d from the initial values under the share %d", initial, want, share)
	}
	refused := false
	for index := 0; index < 20 && !refused; index++ {
		// As a series streams in: its input reserved, then the series counted.
		err := fixture.stream.reserveProvisional(context.Background(), 1, perSeries)
		var exceeded *provisionalBudgetExceededError
		switch {
		case err == nil:
			fixture.stream.addSeries(1)
		case errors.As(err, &exceeded) && exceeded.share:
			refused = true
		default:
			t.Fatalf("series %d: %v, want the share to refuse it", index, err)
		}
	}
	if !refused {
		t.Fatalf("20 series of %d bytes under the share %d were never refused: the case starts nowhere", perSeries, share)
	}
	if got, want := SeriesPlanBound(coordinator, group), (share/2-statePeak)/perSeries; got != want || got >= initial {
		t.Fatalf("bound %d after the share refused a series of %d bytes, want %d (from %d)", got, perSeries, want, initial)
	}
}

// A group whose series need more than its starting bound assumes is refused
// once, and within a period or two its bound comes down below what was
// refused and holds: each period admits as many series as the bound allows,
// as the buckets do; a period whose input passes the share is refused as the
// share refuses it, telling what it held per series, and one that fits runs
// whole and reports its highs (016 B9 3).
func TestABoundThatStartsLowComesDownAfterOneRefusalAndHolds(t *testing.T) {
	const share, perSeries, statePeak, wanted = uint64(1_572_864), uint64(100 << 10), uint64(6_000), uint64(20)
	group := execution.QueryGroupIdentity("group")
	var estimates seriesPlanEstimates
	bounds := make([]uint64, 0, 5)
	for period := range 5 {
		perSeriesPlan, state := estimates.estimate(group, share)
		bound := seriesPlanBoundOf(share, state, perSeriesPlan)
		bounds = append(bounds, bound)
		admitted := min(wanted, bound)
		if admitted == 0 {
			t.Fatalf("period %d: the bound admits nothing (bounds %v)", period, bounds)
		}
		// The share refuses the series whose input would take the Slot past
		// it, the ones before held.
		held := uint64(0)
		refused := false
		for range admitted {
			if held+statePeak+perSeries > share {
				refused = true
				break
			}
			held += perSeries
		}
		switch {
		case refused:
			estimates.observeRefused(group, held, held/perSeries)
		default:
			estimates.observeCompleted(group, execution.SlotBudgetUsage{Series: admitted,
				RetainedInputPeakBytes: held, RetainedStatePeakBytes: statePeak})
		}
		if period == 0 && !refused {
			t.Fatalf("period 0 admitted %d series of %d bytes under the share %d and was not refused: the case starts nowhere",
				admitted, perSeries, share)
		}
		if period > 0 && refused {
			t.Fatalf("period %d admitted %d series under the bound %d and was refused again (bounds %v)", period, admitted, bound, bounds)
		}
	}
	if bounds[1] >= bounds[0] {
		t.Fatalf("bounds %v: the refusal did not bring the bound down", bounds)
	}
	if want := (share/2 - statePeak) / perSeries; bounds[2] != want {
		t.Fatalf("bounds %v: once a Slot ran whole the bound is %d, want %d from its highs", bounds, bounds[2], want)
	}
	for period := 3; period < len(bounds); period++ {
		if bounds[period] != bounds[2] {
			t.Fatalf("bounds %v: the bound does not hold once the Slots succeed", bounds)
		}
	}
}

// A refusal before the Slot held any series says only that one reservation was
// more than the share - a whole frame or slice, not what a series × Plan needs
// - and the bound stays where it was: taken as one series' need, it would
// bring the bound to nothing, and a bound of nothing never lets the group
// fill a Slot that could tell it otherwise (016 B9 3).
func TestARefusalBeforeAnySeriesWasHeldLeavesTheBoundWhereItWas(t *testing.T) {
	fixture := newWindowedFixture(t)
	coordinator := fixture.stream.coordinator
	group := fixture.stream.request.Contract.Slot.QueryGroup
	share := coordinator.qgShareBytes()
	before := SeriesPlanBound(coordinator, group)
	err := fixture.stream.reserveProvisional(context.Background(), 1, share+1)
	var exceeded *provisionalBudgetExceededError
	if !errors.As(err, &exceeded) || !exceeded.share {
		t.Fatalf("a reservation of %d under the share %d: %v, want the share to refuse it", share+1, share, err)
	}
	if got := SeriesPlanBound(coordinator, group); got != before {
		t.Fatalf("a refusal with no series held moved the bound from %d to %d", before, got)
	}
}

// A State that held half the share or more leaves no room by the bound's own
// line, and a bound of nothing never lets the group fill a Slot that could
// read otherwise. The State is then taken at the most the initial values
// allow it, a quarter of the share, and some series still come in (016 B9 3).
func TestAStateOverHalfTheShareStillLeavesTheGroupABound(t *testing.T) {
	const share, perSeries = uint64(1_572_864), uint64(2_000)
	group := execution.QueryGroupIdentity("group")
	var estimates seriesPlanEstimates
	estimates.observeCompleted(group, execution.SlotBudgetUsage{Series: 10, RetainedInputPeakBytes: 10 * perSeries,
		RetainedStatePeakBytes: share/2 + 1})
	perSeriesPlan, statePeak := estimates.estimate(group, share)
	if want := (share/2 - share/4) / perSeries; seriesPlanBoundOf(share, statePeak, perSeriesPlan) != want {
		t.Fatalf("a State of %d over half the share %d leaves the bound %d, want %d with the State taken at a quarter",
			statePeak, share, seriesPlanBoundOf(share, statePeak, perSeriesPlan), want)
	}
}

// A deployment that caps a piece's records holds each realtime group's bound at the cap where the share would hold
// more, and leaves one the share holds fewer of where it was; no cap leaves every bound to the share (016 B9 section
// 11, item 4).
func TestACapHoldsTheBoundBelowWhatTheShareWould(t *testing.T) {
	fixture := newWindowedFixture(t)
	coordinator := fixture.stream.coordinator
	group := fixture.stream.request.Contract.Slot.QueryGroup
	uncapped := SeriesPlanBound(coordinator, group)
	if uncapped < 2 {
		t.Fatalf("the fixture's bound %d leaves no room to cap below it", uncapped)
	}
	for _, test := range []struct {
		cap  uint64
		want uint64
	}{{0, uncapped}, {uncapped / 2, uncapped / 2}, {uncapped + 1, uncapped}} {
		coordinator.budget.PieceSeriesPlansCap = test.cap
		if got := SeriesPlanBound(coordinator, group); got != test.want {
			t.Errorf("cap %d: bound %d, want %d (the share's %d)", test.cap, got, test.want, uncapped)
		}
	}
}
