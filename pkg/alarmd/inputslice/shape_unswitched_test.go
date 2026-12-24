// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package inputslice_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/inputslice"
)

// A tree cut by prefix that split a slice a level deeper for its time, and
// then switched a slice under it for its size, leaves no Shape - its Query
// Group's next completed Slot is cut from the end - but its ShapeUnswitched
// is the split for the time alone: the root's 41 slices and the 40 of the
// split, cut by prefix only, the slice switched a leaf again as it was, and
// FromShape builds it (015 C2 section 4.9). A tree that did not switch has
// its Shape.
func TestATreeThatSwitchedLeavesItsSplitForTimeUnswitched(t *testing.T) {
	dimensions := []string{"device"}
	var population []series
	for index := 0; index < 2_000; index++ {
		population = append(population, series{"device": fmt.Sprintf("device-%025d", index)})
	}
	tree, err := inputslice.NewCut(dimensions, 2, inputslice.FixedCut("device"))
	if err != nil {
		t.Fatal(err)
	}
	holding := func(leaves []inputslice.Leaf) inputslice.Leaf {
		t.Helper()
		for _, leaf := range leaves {
			if len(members(t, leaf.Slice, population)) > 0 {
				return leaf
			}
		}
		t.Fatal("no slice holds the population")
		return inputslice.Leaf{}
	}
	children, err := tree.SplitKept(holding(tree.Pending()).ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if unswitched := tree.ShapeUnswitched(); unswitched.Leaves() != tree.Shape().Leaves() || unswitched.Leaves() != 81 {
		t.Fatalf("not switched, its shapes hold %d and %d leaves, want the same 81", unswitched.Leaves(), tree.Shape().Leaves())
	}
	switching := holding(children)
	if _, err := tree.Split(switching.ID, sampleOf(dimensions, members(t, switching.Slice, population)[:300])); err != nil {
		t.Fatal(err)
	}
	if !tree.Switched() || !tree.Shape().IsZero() {
		t.Fatalf("switched %v, shape of %d leaves; want switched and no shape", tree.Switched(), tree.Shape().Leaves())
	}
	shape := tree.ShapeUnswitched()
	rebuilt, err := inputslice.FromShape(dimensions, shape)
	if err != nil {
		t.Fatalf("the unswitched shape does not build: %v", err)
	}
	if rebuilt.Leaves() != 81 {
		t.Fatalf("the unswitched shape holds %d leaves, want the root's 41 and the split's 40", rebuilt.Leaves())
	}
	found := false
	for _, leaf := range rebuilt.Pending() {
		found = found || leaf.Slice.Digest() == switching.Slice.Digest()
		for _, condition := range leaf.Slice.Conditions {
			if strings.HasPrefix(condition.Pattern, "^(?s:.*)") {
				t.Fatalf("leaf %v is cut from the end, want leaves cut by prefix alone", leaf.Slice.Conditions)
			}
		}
	}
	if !found {
		t.Fatalf("the slice switched, %v, is no leaf of the unswitched shape", switching.Slice.Conditions)
	}
}

// A slice switched for its size whose switched slice then ran out of time
// and was split for it (SplitKept) leaves, unswitched, neither: the split
// for the time beneath the switch cuts a slice cut from the end, a leaf of
// the other kind, which no shape of prefixes holds. Its ShapeUnswitched is
// the root's 41 slices and the 40 of the split for time above the switch,
// cut by prefix alone, and FromShape builds it (015 C2 section 4.9).
func TestATreeThatSwitchedLeavesNoSplitBeneathTheSwitch(t *testing.T) {
	dimensions := []string{"device"}
	var population []series
	for index := 0; index < 2_000; index++ {
		population = append(population, series{"device": fmt.Sprintf("device-%025d", index)})
	}
	tree, err := inputslice.NewCut(dimensions, 2, inputslice.FixedCut("device"))
	if err != nil {
		t.Fatal(err)
	}
	holding := func(leaves []inputslice.Leaf) inputslice.Leaf {
		t.Helper()
		for _, leaf := range leaves {
			if len(members(t, leaf.Slice, population)) > 0 {
				return leaf
			}
		}
		t.Fatal("no slice holds the population")
		return inputslice.Leaf{}
	}
	children, err := tree.SplitKept(holding(tree.Pending()).ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	switching := holding(children)
	switched, err := tree.Split(switching.ID, sampleOf(dimensions, members(t, switching.Slice, population)[:300]))
	if err != nil {
		t.Fatal(err)
	}
	if !tree.Switched() {
		t.Fatal("the split of the slice holding the population did not switch")
	}
	beneath := holding(switched)
	if _, err := tree.SplitKept(beneath.ID, nil); err != nil {
		t.Fatalf("the switched slice %v split for its time: %v", beneath.Slice.Conditions, err)
	}
	rebuilt, err := inputslice.FromShape(dimensions, tree.ShapeUnswitched())
	if err != nil {
		t.Fatalf("the unswitched shape does not build: %v", err)
	}
	if rebuilt.Leaves() != 81 {
		t.Fatalf("the unswitched shape holds %d leaves, want the root's 41 and the split's 40", rebuilt.Leaves())
	}
	for _, leaf := range rebuilt.Pending() {
		for _, condition := range leaf.Slice.Conditions {
			if strings.HasPrefix(condition.Pattern, "^(?s:.*)") {
				t.Fatalf("leaf %v is cut from the end, want leaves cut by prefix alone", leaf.Slice.Conditions)
			}
		}
	}
}
