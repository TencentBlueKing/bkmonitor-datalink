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
	"errors"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/inputslice"
)

// A tree cut by prefix three levels down to "hos" - the root's split, h's,
// ho's, 121 leaves - every slice read empty but "hos", which the provider
// timed out: its next read splits "hos" by prefix. Compacted for a Slot that
// completes (room for none) it fits as it is, nothing folded, and the split
// passes the leaves a tree may have. Compacted for a failed Slot, with room
// for the split its next read makes, it folds down to the leaves a Slot
// starts in less a split by prefix's fan-out - PrefixSplitChildren-1 leaves,
// the alphabet's characters kept apart - and the split fits, the tree within
// the leaves a Slot starts in. The bounds are the constants', not numbers of
// this alphabet: a fan-out grown, the room grows with it (015 C2 section 4.9).
func TestAFailedSlotsShapeLeavesRoomForTheSplitByPrefixItsNextReadMakes(t *testing.T) {
	for _, cell := range []struct {
		name     string
		children int
		fits     bool
	}{
		{"room for none", 1, false},
		{"room for a split by prefix", inputslice.PrefixSplitChildren, true},
	} {
		tree, timedOut := chainToHos(t)
		reads := map[int]inputslice.LeafRead{}
		for _, leaf := range tree.Pending() {
			if leaf.ID == timedOut.ID {
				continue
			}
			if err := tree.Land(leaf.ID); err != nil {
				t.Fatal(err)
			}
			reads[leaf.ID] = inputslice.LeafRead{Millis: 300}
		}
		if _, fits := tree.CompactForNext(reads, cell.children); !fits {
			t.Fatalf("%s: the tree does not fit compacted", cell.name)
		}
		if cell.fits && tree.Leaves() > inputslice.MaxLeaves-3-(inputslice.PrefixSplitChildren-1) {
			t.Fatalf("%s: compacted to %d leaves, past the %d a Slot starts in less a split by prefix's fan-out %d",
				cell.name, tree.Leaves(), inputslice.MaxLeaves-3, inputslice.PrefixSplitChildren-1)
		}
		_, err := tree.SplitKept(timedOut.ID, nil)
		var concentrated *inputslice.ValueConcentratedError
		refused := errors.As(err, &concentrated) && concentrated.Reason == inputslice.ReasonMaxLeaves
		if cell.fits && (err != nil || tree.Leaves() > inputslice.MaxLeaves-3) {
			t.Fatalf("%s: the split of hos: %v, %d leaves; want it made within the %d a Slot starts in", cell.name, err,
				tree.Leaves(), inputslice.MaxLeaves-3)
		}
		if !cell.fits && !refused {
			t.Fatalf("%s: the split of hos: %v; want it refused for the leaves a tree may have", cell.name, err)
		}
	}
}

// chainToHos is the tree cut by prefix on host down to "hos": the root's
// split by the alphabet, then h's, then ho's, 121 leaves, and the leaf of
// "hos".
func chainToHos(t *testing.T) (*inputslice.Tree, inputslice.Leaf) {
	t.Helper()
	tree, err := inputslice.NewCut([]string{"host"}, 2, inputslice.FixedCut("host"))
	if err != nil {
		t.Fatal(err)
	}
	var hos inputslice.Leaf
	for _, prefix := range []string{"^h(?s:.*)$", "^ho(?s:.*)$", "^hos(?s:.*)$"} {
		found := false
		for _, leaf := range tree.Pending() {
			if len(leaf.Slice.Conditions) == 1 && leaf.Slice.Conditions[0].Pattern == prefix {
				found, hos = true, leaf
				break
			}
		}
		if !found {
			t.Fatalf("no slice of %s", prefix)
		}
		if prefix == "^hos(?s:.*)$" {
			break
		}
		if _, err := tree.SplitKept(hos.ID, nil); err != nil {
			t.Fatal(err)
		}
	}
	if tree.Leaves() != 121 {
		t.Fatalf("the chain has %d leaves, want 121", tree.Leaves())
	}
	return tree, hos
}
