// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package uq

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"slices"
	"sort"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

type rankedWorld map[string]map[int64]float64

// highest is what a storage answers of world for its keep highest at a time,
// told as "series@time=value", by ranking every value of a time anew.
func (world rankedWorld) highest(keep int, times int64) (points map[string]map[int64]float64) {
	return world.highestOver(keep, 1, times)
}

func (world rankedWorld) highestOver(keep int, from, to int64) (points map[string]map[int64]float64) {
	points = map[string]map[int64]float64{}
	for time := from; time <= to; time++ {
		var names []string
		for name, values := range world {
			if _, there := values[time]; there {
				names = append(names, name)
			}
		}
		sort.Slice(names, func(left, right int) bool {
			if a, b := world[names[left]][time], world[names[right]][time]; a != b {
				return a > b
			}
			return names[left] < names[right]
		})
		for index := 0; index < min(keep, len(names)); index++ {
			if points[names[index]] == nil {
				points[names[index]] = map[int64]float64{}
			}
			points[names[index]][time] = world[names[index]][time]
		}
	}
	return points
}

func seriesOfPoints(name string, points map[int64]float64) responseSeries {
	var times []int64
	for time := range points {
		times = append(times, time)
	}
	slices.Sort(times)
	series := responseSeries{Name: "_result0", Columns: []string{"_time", "_value"}, Types: []string{"float", "float"},
		GroupKeys: []string{"channel"}, GroupValues: []json.RawMessage{json.RawMessage(fmt.Sprintf("%q", name))}}
	for _, time := range times {
		series.Values = append(series.Values, []json.RawMessage{json.RawMessage(fmt.Sprint(time * 60000)), json.RawMessage(fmt.Sprint(points[time]))})
	}
	return series
}

func mergedPoints(t *testing.T, merge *highestMerge) []string {
	t.Helper()
	var said []string
	names := map[string]bool{}
	if err := merge.whole(func(series responseSeries, size uint64) error {
		if names[series.Name] || size == 0 {
			t.Errorf("series %s again, or of no size", series.Name)
		}
		names[series.Name] = true
		for _, row := range series.Values {
			said = append(said, fmt.Sprintf("%s@%s=%s", series.GroupValues[0], row[0], row[1]))
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	slices.Sort(said)
	return said
}

// The highest of a query's parts, whatever they are, are the highest of the
// query: with fewer series than are kept, with as many of a value, with some
// not there at every time, and with a part empty.
func TestTheHighestOfThePartsAreTheHighestOfAll(t *testing.T) {
	random := rand.New(rand.NewSource(11))
	for round := range 300 {
		world, keep, of := rankedWorld{}, 1+random.Intn(6), 1+random.Intn(5)
		parts := make([]rankedWorld, of)
		for index := range parts {
			parts[index] = rankedWorld{}
		}
		for index := range random.Intn(30) {
			name, values := fmt.Sprintf("channel-%d", index), map[int64]float64{}
			for time := int64(1); time <= 4; time++ {
				if random.Intn(4) > 0 {
					values[time] = float64(random.Intn(12) - 4)
				}
			}
			world[name], parts[random.Intn(of)][name] = values, values
		}
		merge := newHighestMerge(execution.HighestInParts{Keep: keep}, nil)
		for _, index := range random.Perm(of) {
			var answered []partSeries
			for name, points := range parts[index].highest(keep, 4) {
				read, err := readPartSeries(seriesOfPoints(name, points), 100, nil)
				if err != nil {
					t.Fatal(err)
				}
				answered = append(answered, read)
			}
			merge.add(answered)
		}
		var want []string
		for name, points := range world.highest(keep, 4) {
			for time, value := range points {
				want = append(want, fmt.Sprintf("%q@%d=%v", name, time*60000, value))
			}
		}
		slices.Sort(want)
		if got := mergedPoints(t, merge); !slices.Equal(got, want) {
			t.Fatalf("round %d, %d kept of %d parts:\n got %v\nwant %v", round, keep, of, got, want)
		}
	}
}

// What the metric merge does is done to the highest of all: a sign keeps the
// lowest negatives that were the highest, a comparison leaves one of them out
// and lets none below it in.
func TestTheMetricMergeIsDoneToTheHighestOfAll(t *testing.T) {
	values := map[string]float64{"a": 10, "b": 8, "c": 3, "d": 1}
	for _, test := range []struct {
		merge string
		want  []string
	}{
		{"a", []string{`"a"@60000=10`, `"b"@60000=8`}}, {"-a", []string{`"a"@60000=-10`, `"b"@60000=-8`}},
		{"a < 9", []string{`"b"@60000=8`}}, {"a / 4", []string{`"a"@60000=2.5`, `"b"@60000=2`}},
		{"1 / (a - 6)", []string{`"a"@60000=0.25`, `"b"@60000=0.5`}},
	} {
		outside, ok := execution.ParseValueExpression(test.merge, "a")
		if !ok {
			t.Fatalf("%s is not read", test.merge)
		}
		merge := newHighestMerge(execution.HighestInParts{Keep: 2, Outside: outside}, nil)
		for name, value := range values {
			read, err := readPartSeries(seriesOfPoints(name, map[int64]float64{1: value}), 100, nil)
			if err != nil {
				t.Fatal(err)
			}
			merge.add([]partSeries{read})
		}
		if got := mergedPoints(t, merge); !slices.Equal(got, test.want) {
			t.Errorf("%s: got %v, want %v", test.merge, got, test.want)
		}
	}
}

// A row without a number is no point, and takes no place of one; one that is
// no row of the schema is refused, as it is in one answer. An infinite value is
// no answer.
func TestARowWithoutANumberIsNotRanked(t *testing.T) {
	series := func(name, value string) partSeries {
		read, err := readPartSeries(responseSeries{Columns: []string{"_time", "_value"}, GroupKeys: []string{"channel"},
			GroupValues: []json.RawMessage{json.RawMessage(name)}, Values: [][]json.RawMessage{{json.RawMessage("60000"), json.RawMessage(value)}}}, 10, nil)
		if err != nil {
			t.Fatal(err)
		}
		return read
	}
	merge := newHighestMerge(execution.HighestInParts{Keep: 2}, nil)
	merge.add([]partSeries{series(`"a"`, " null"), series(`"b"`, "-5")})
	if got, want := mergedPoints(t, merge), []string{`"b"@60000=-5`}; !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
	inverse, _ := execution.ParseValueExpression("1 / a", "a")
	merge = newHighestMerge(execution.HighestInParts{Keep: 2, Outside: inverse}, nil)
	merge.add([]partSeries{series(`"a"`, "0")})
	if err := merge.whole(func(responseSeries, uint64) error { return nil }); err != errPartsInfinite {
		t.Errorf("one over zero is answered: %v", err)
	}
	for _, series := range []responseSeries{
		{Columns: []string{"_value"}, Values: [][]json.RawMessage{{json.RawMessage("1")}}},
		{Columns: []string{"_time", "_value"}, Values: [][]json.RawMessage{{json.RawMessage("1")}}},
		{Columns: []string{"_time", "_value"}, Values: [][]json.RawMessage{{json.RawMessage("null"), json.RawMessage("1")}}},
		{Columns: []string{"_time", "_value"}, Values: [][]json.RawMessage{{json.RawMessage("1"), json.RawMessage(`"high"`)}}},
	} {
		if _, err := readPartSeries(series, 10, nil); err == nil {
			t.Errorf("%+v is ranked, want it refused", series)
		}
	}
}
