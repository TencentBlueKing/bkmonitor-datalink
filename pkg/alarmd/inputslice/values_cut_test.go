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
	"reflect"
	"slices"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/inputslice"
)

// A host-shaped Query Group's values as the provider lists them - cloud of
// one value, 256 addresses under 198.51.100. - start its tree past cloud,
// on host at the addresses' common prefix, the three characters that follow
// it in some address kept apart: three slices and the rest, where the fixed
// alphabet on cloud would have cut 41 slices of which one holds every series
// (015 C2 section 4.9, (d)). Whatever the list does not show - an address it
// left out, another range, a value ending at the prefix, a series without
// the label, an upper-case character after the prefix - is in the rest: the
// cut is a partition of any Query Group.
func TestAQueryGroupsListedValuesCutItsRootPastADimensionOfOneValue(t *testing.T) {
	dimensions := []string{"cloud", "host"}
	var hosts []string
	population := []series{}
	for index := 0; index < 256; index++ {
		host := fmt.Sprintf("198.51.100.%03d", index)
		hosts = append(hosts, host)
		population = append(population, series{"cloud": "0", "host": host})
	}
	cut, ok := inputslice.ValuesCut(dimensions, map[string][]string{"cloud": {"0"}, "host": hosts}, nil)
	if !ok || cut.Dimension != "host" || !cut.ByPrefix() {
		t.Fatalf("ValuesCut = %+v, %v; want host cut by prefix", cut, ok)
	}
	tree, err := inputslice.NewCut(dimensions, 2, cut)
	if err != nil {
		t.Fatal(err)
	}
	leaves := leavesOf(tree)
	if len(leaves) != 4 {
		t.Fatalf("the tree starts in %d slices, want 198.51.100.0, .1, .2 and the rest", len(leaves))
	}
	var prefixes []string
	for _, leaf := range leaves {
		if len(leaf.Conditions) != 1 || leaf.Conditions[0].Dimension != "host" {
			t.Fatalf("slice %v, want one condition on host alone", leaf.Conditions)
		}
		if !leaf.Conditions[0].Negated {
			prefixes = append(prefixes, leaf.Conditions[0].Pattern)
		}
	}
	slices.Sort(prefixes)
	if want := []string{`^198\.51\.100\.0(?s:.*)$`, `^198\.51\.100\.1(?s:.*)$`, `^198\.51\.100\.2(?s:.*)$`}; !slices.Equal(prefixes, want) {
		t.Fatalf("slices kept apart %v, want %v", prefixes, want)
	}
	probe := append(slices.Clone(population),
		series{"cloud": "0", "host": "198.51.100."}, series{"cloud": "0", "host": "198.51.100.9"},
		series{"cloud": "0", "host": "203.0.113.7"}, series{"cloud": "0", "host": "198.51.100.A"}, series{"cloud": "0"})
	probe = append(probe, awkward("host")...)
	assertPartition(t, leaves, probe)
}

// The first dimension, in order, that tells two values apart is the one cut:
// a dimension listed whole with one value or none is passed over wherever it
// is, and a list where every dimension holds one value or none - nothing to
// tell apart - cuts nothing, the fixed alphabet left to cut it. A dimension
// whose values differ only past a character no prefix may hold, nothing of
// the alphabet after their common prefix, is passed over too. A dimension
// cut short is one whose values are unknown: the first such, the dimensions
// before it passed over, is cut at its root by the fixed alphabet - a host
// metric's cloud id of one value, its hosts past the limit, is cut on host,
// not on cloud (015 C2 section 4.9, (d)).
func TestValuesCutTakesTheFirstDimensionThatTellsValuesApart(t *testing.T) {
	for _, cell := range []struct {
		name     string
		values   map[string][]string
		cutShort map[string]bool
		want     string
		fixed    bool
	}{
		{"the first", map[string][]string{"cloud": {"1", "2"}, "host": {"a", "b"}}, nil, "cloud", false},
		{"the second past one value", map[string][]string{"cloud": {"0", "0"}, "host": {"a", "b"}}, nil, "host", false},
		{"none of two values", map[string][]string{"cloud": {"0"}, "host": {"a"}}, nil, "", false},
		{"none listed", map[string][]string{}, nil, "", false},
		{"no alphabet character after the prefix", map[string][]string{"cloud": {"x/1", "x/2"}, "host": {"A", "B"}}, nil, "", false},
		{"cut short past one value", map[string][]string{"cloud": {"0"}, "host": {"a", "b"}}, map[string]bool{"host": true}, "host", true},
		{"cut short first", map[string][]string{"host": {"a", "b"}}, map[string]bool{"cloud": true}, "cloud", true},
		{"listed whole before one cut short", map[string][]string{"cloud": {"1", "2"}}, map[string]bool{"host": true}, "cloud", false},
	} {
		cut, ok := inputslice.ValuesCut([]string{"cloud", "host"}, cell.values, cell.cutShort)
		if got := cut.Dimension; ok != (cell.want != "") || got != cell.want {
			t.Fatalf("%s: ValuesCut = %+v, %v; want %q", cell.name, cut, ok, cell.want)
		}
		if ok && cell.fixed != reflect.DeepEqual(cut, inputslice.FixedCut(cell.want)) {
			t.Fatalf("%s: ValuesCut = %+v, want it the fixed alphabet on %s: %v", cell.name, cut, cell.want, cell.fixed)
		}
	}
}
