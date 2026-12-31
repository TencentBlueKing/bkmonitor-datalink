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
	"fmt"
	"math/rand"
	"strings"
	"testing"
)

// Whatever a query is cut by, every series it has is in one of its parts and
// in no other: one with a value the listing left out, with no value, without
// the label.
func TestEverySeriesIsInOnePart(t *testing.T) {
	random := rand.New(rand.NewSource(7))
	alphabet := []rune("0123456789abzAZ-_./:é世 \"\\]^$")
	value := func() string {
		text := make([]rune, random.Intn(6))
		for index := range text {
			text[index] = alphabet[random.Intn(len(alphabet))]
		}
		return string(text)
	}
	for world := range 400 {
		var values []string
		// In every other world most values end the same.
		tail := strings.Repeat(value(), world%2)
		for range random.Intn(60) {
			if values = append(values, value()+tail); random.Intn(8) == 0 {
				values = append(values, value())
			}
		}
		parts := queryPart{dimension: "channel"}.cut(values, partsMost)
		for range random.Intn(3) {
			at := random.Intn(len(parts))
			parts = append(parts[:at:at], append(parts[at].cut(values, partsMost), parts[at+1:]...)...)
		}
		series := []map[string]string{{}, {"channel": ""}, {"other": "7"}}
		for _, held := range values {
			series = append(series, map[string]string{"channel": held})
		}
		for range 60 {
			series = append(series, map[string]string{"channel": value()}, map[string]string{"channel": value() + tail})
		}
		for _, dimensions := range series {
			var in []int
			for index, part := range parts {
				slice := part.slice()
				if err := slice.Validate(); err != nil {
					t.Fatalf("world %d, part %d: %v", world, index, err)
				}
				if matches, err := slice.Matches(dimensions); err != nil {
					t.Fatal(err)
				} else if matches {
					in = append(in, index)
				}
			}
			if len(in) != 1 {
				t.Fatalf("world %d: %q is in parts %v of %+v, want one", world, dimensions, in, parts)
			}
		}
	}
}

// A cut is even by the values listed, a digit a part with none listed, and
// one part's own again by the character before.
func TestACutIsEvenByTheValues(t *testing.T) {
	var values []string
	for index := range 5000 {
		values = append(values, fmt.Sprint(1000000+index))
	}
	largest := func(parts []queryPart) (most int) {
		for _, part := range parts {
			held := 0
			for _, value := range values {
				if in, _ := part.slice().Matches(map[string]string{"channel": value}); in {
					held++
				}
			}
			most = max(most, held)
		}
		return most
	}
	whole := queryPart{dimension: "channel"}
	digits := whole.cut(values, partsMost)
	if len(digits) != 11 || largest(digits) != 500 {
		t.Errorf("ten last digits are cut into %d parts, the largest %d; want eleven, of 500 at most", len(digits), largest(digits))
	}
	if unlisted := whole.cut(nil, partsMost); fmt.Sprint(unlisted) != fmt.Sprint(digits) {
		t.Errorf("with none listed %v, want a digit each", unlisted)
	}
	if again := digits[3].cut(values, partsMost); len(again) != 11 || largest(again) != 50 || again[0].slice().Conditions[0].Pattern != "^.*[0][3]$" {
		t.Errorf("a part cut again is %d parts, the largest %d, the first %+v", len(again), largest(again), again[0].slice())
	}
	if letters := digits[10].cut(nil, partsMost); len(letters) != 11 || letters[0].ends[0] != "abcdef" || letters[9].ends[0] != "./:_-" {
		t.Errorf("what is left of the digits is cut into %+v, want the letters", letters)
	}

	// Nine in ten end the same; that character has a part of its own.
	values = values[:0]
	for index := range 1000 {
		tail := "x"
		if index%10 == 0 {
			tail = string(partCharacters[index/10%26])
		}
		values = append(values, fmt.Sprintf("pod-%d%s", index, tail))
	}
	uneven := whole.cut(values, partsMost)
	alone := false
	for _, part := range uneven {
		alone = alone || len(part.ends) == 1 && part.ends[0] == "x"
	}
	if !alone || len(uneven) > partsACut+1 {
		t.Errorf("cut into %+v, want x alone in at most eleven", uneven)
	}

	// Every value ends in the port, or nearly every one: what they share is
	// taken at once.
	values = values[:0]
	for index := range 1000 {
		values = append(values, fmt.Sprintf("10.0.%d.%d:9100", index/250, index%250))
	}
	if ports := whole.cut(values, partsMost); len(ports) != 12 || largest(ports) != 100 || ports[3].slice().Conditions[0].Pattern != "^.*[3][:][9][1][0][0]$" {
		t.Errorf("addresses of one port are cut into %d parts, the largest %d, the fourth %+v; want twelve, of 100 at most", len(ports), largest(ports), ports[3].slice())
	}
	for index := range 10 {
		values = append(values, fmt.Sprintf("10.0.9.%d:8080", index), fmt.Sprintf("10.0.9.%d:8081", index))
	}
	mixed := whole.cut(values, partsMost)
	if again := mixed[0].cut(values, partsMost); largest(mixed) != 1010 || largest(again) > 1000 || largest(again[1].cut(values, partsMost)) > 100 {
		t.Errorf("addresses of three ports are cut into %+v, then %+v", mixed, again)
	}
}

func TestAQueryIsCutOnTheDimensionOfMostValues(t *testing.T) {
	values := map[string][]string{"cluster": {"a", "b"}, "channel": {"1", "2", "3"}, "module": {"x", "y", "z"}}
	for _, test := range []struct {
		dimensions []string
		values     map[string][]string
		want       string
	}{
		{[]string{"cluster", "channel", "module"}, values, "channel"}, {[]string{"cluster", "module", "channel"}, values, "module"},
		{[]string{"cluster", "channel"}, nil, "cluster"}, {[]string{"cluster"}, values, "cluster"},
	} {
		if got := partDimension(test.dimensions, test.values); got != test.want {
			t.Errorf("%v: cut on %s, want %s", test.dimensions, got, test.want)
		}
	}
}
