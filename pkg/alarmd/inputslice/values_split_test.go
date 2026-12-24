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
	"fmt"
	"strings"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/inputslice"
)

// A slice cut by prefix on a dimension its provider listed is split by the
// listed values it holds, as a tree's root is cut by them (015 C2 section
// 4.10): 24 hosts cut past 198.51.100.0, the slice of 198.51.100.01 holding
// ten of them, is split at that prefix by the ten characters after it, one
// host to each child and none to the rest. Every listed value is held by
// exactly one leaf after it, the split is in the tree's shape - which builds
// - and a slice holding one listed value has nothing to split.
func TestASliceCutByPrefixIsSplitByTheValuesListedInIt(t *testing.T) {
	hosts := make([]string, 24)
	for index := range hosts {
		hosts[index] = fmt.Sprintf("198.51.100.%03d", index)
	}
	dimensions := []string{"cloud", "host"}
	cut, ok := inputslice.ValuesCut(dimensions, map[string][]string{"cloud": {"0"}, "host": hosts}, nil)
	if !ok {
		t.Fatal("the listing cut nothing")
	}
	tree, err := inputslice.NewCut(dimensions, 4, cut)
	if err != nil {
		t.Fatal(err)
	}
	ten := -1
	for _, leaf := range tree.Pending() {
		if held := tree.ValuesIn(leaf.ID, "host", hosts); len(held) == 10 && strings.HasPrefix(held[0], "198.51.100.01") {
			ten = leaf.ID
		}
	}
	if ten < 0 {
		t.Fatal("no slice holds the ten hosts of 198.51.100.01")
	}
	children, err := tree.SplitByValues(ten, "host", hosts)
	if err != nil {
		t.Fatalf("the split of 198.51.100.01: %v", err)
	}
	if len(children) != 11 {
		t.Fatalf("the split made %d slices, want one for each of the ten hosts and the rest", len(children))
	}
	held := map[string]int{}
	for _, leaf := range tree.Pending() {
		for _, host := range tree.ValuesIn(leaf.ID, "host", hosts) {
			held[host]++
		}
	}
	for _, host := range hosts {
		if held[host] != 1 {
			t.Fatalf("host %s is held by %d slices, want one", host, held[host])
		}
	}
	if _, err := inputslice.FromShape(dimensions, tree.Shape()); err != nil {
		t.Fatalf("the shape with the split does not build: %v", err)
	}
	var concentrated *inputslice.ValueConcentratedError
	for _, child := range children {
		if len(tree.ValuesIn(child.ID, "host", hosts)) != 1 {
			continue
		}
		if _, err := tree.SplitByValues(child.ID, "host", hosts); !errors.As(err, &concentrated) || concentrated.Reason != inputslice.ReasonSingleValue {
			t.Fatalf("the split of a slice of one host: %v, want it refused for its single value", err)
		}
		break
	}
}
