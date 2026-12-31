// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package uq

import (
	"slices"
	"strings"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

const (
	// partsACut is how many parts a cut makes, beside what is left of what it
	// cuts, and partsMost how many a query is read in at most.
	partsACut = 10
	partsMost = 40
	// partCharacters are what values are told apart by: digits, letters, and
	// what names are joined with that a class in this order needs no escape for,
	// the hyphen being its last. Any other character, and a value or a label
	// that is not there, is in what is left.
	partCharacters = partDigits + "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ" + "./:_-"
	partDigits     = "0123456789"
)

// queryPart is the series whose value of dimension ends in one character of
// each of ends, the last of them the value's last, and in none of but, each
// as ends is. The one of no ends and no but is all of them.
type queryPart struct {
	dimension string
	ends      []string
	but       [][]string
}

// slice is the part as the request's conditions: what it ends in, and not
// what the parts cut from it do.
func (part queryPart) slice() execution.InputSlice {
	pattern := func(ends []string) string { return "^.*[" + strings.Join(ends, "][") + "]$" }
	var slice execution.InputSlice
	if len(part.ends) > 0 {
		slice.Conditions = append(slice.Conditions, execution.InputSliceCondition{Dimension: part.dimension, Pattern: pattern(part.ends)})
	}
	for _, but := range part.but {
		slice.Conditions = append(slice.Conditions, execution.InputSliceCondition{Dimension: part.dimension, Negated: true, Pattern: pattern(but)})
	}
	return slice
}

// endsIn is whether value ends in one character of each of ends.
func endsIn(value string, ends []string) bool {
	at := len(value) - len(ends)
	for index := range ends {
		if at < 0 || strings.IndexByte(ends[index], value[at+index]) < 0 {
			return false
		}
	}
	return true
}

// before is how many of values are in the part by the character before its
// ends, those with none that values are told apart by as zero.
func (part queryPart) before(values []string) map[byte]int {
	held := map[byte]int{}
	for _, value := range values {
		if !endsIn(value, part.ends) || slices.ContainsFunc(part.but, func(but []string) bool { return endsIn(value, but) }) {
			continue
		}
		character := byte(0)
		if at := len(value) - len(part.ends) - 1; at >= 0 && strings.IndexByte(partCharacters, value[at]) >= 0 {
			character = value[at]
		}
		held[character]++
	}
	return held
}

// ending is the part's values that end in ends, which are its own and more
// before them: without what of but none of those can end in.
func (part queryPart) ending(ends []string) queryPart {
	but := slices.DeleteFunc(slices.Clone(part.but), func(but []string) bool {
		for back := 1; back <= min(len(but), len(ends)); back++ {
			if !strings.ContainsAny(but[len(but)-back], ends[len(ends)-back]) {
				return true
			}
		}
		return false
	})
	return queryPart{dimension: part.dimension, ends: ends, but: but}
}

// without is the part's values that do not end in ends.
func (part queryPart) without(ends []string) queryPart {
	return queryPart{dimension: part.dimension, ends: part.ends, but: append(slices.Clone(part.but), ends)}
}

// cut is the part as up to partsACut others and what is left of it, by the
// character before its ends: as many of values each, as near as whole
// characters come to it, or with none in it a digit each, and once those are
// cut the other characters. Where all of values in it end the same for longer
// than it does, the characters they share are taken at once, and what does not
// end in them is one part more. It is the part itself where most, how many it
// may be at most, leaves no two of them.
func (part queryPart) cut(values []string, most int) []queryPart {
	shared := part
	for {
		held := shared.before(values)
		if len(held) != 1 || held[0] > 0 {
			break
		}
		var next byte
		for next = range held {
		}
		if held[next] == 1 {
			break
		}
		shared = shared.ending(append([]string{string(next)}, shared.ends...))
	}
	if len(shared.ends) == len(part.ends) {
		return part.cutBefore(values, most)
	}
	parts := shared.cutBefore(values, most-1)
	if len(parts) == 1 {
		return []queryPart{part}
	}
	return append(parts, part.without(shared.ends))
}

// cutBefore is cut by the character before the part's ends.
func (part queryPart) cutBefore(values []string, most int) []queryPart {
	cuts := min(partsACut, most-1)
	if cuts < 2 {
		return []queryPart{part}
	}
	held := part.before(values)
	delete(held, 0)
	total := 0
	for _, of := range held {
		total += of
	}
	if total == 0 {
		cut := ""
		for _, but := range part.but {
			if slices.Equal(but[1:], part.ends) {
				cut += but[0]
			}
		}
		for index := range len(partCharacters) {
			if character := partCharacters[index]; strings.IndexByte(cut, character) < 0 && (index < len(partDigits) || cut != "") {
				held[character], total = 1, total+1
			}
		}
	}
	if total == 0 {
		return []queryPart{part}
	}
	characters := make([]byte, 0, len(held))
	for index := range len(partCharacters) {
		if held[partCharacters[index]] > 0 {
			characters = append(characters, partCharacters[index])
		}
	}
	var parts []queryPart
	for taken, from := 0, 0; from < len(characters); {
		// Of what is not taken yet, an equal share to each part not cut yet.
		share, to, holds := (total-taken+cuts-len(parts)-1)/(cuts-len(parts)), from, 0
		for to < len(characters) && (to == from || holds+held[characters[to]] <= share) {
			holds += held[characters[to]]
			to++
		}
		if len(parts) == cuts-1 {
			to = len(characters)
		}
		parts = append(parts, part.ending(append([]string{string(characters[from:to])}, part.ends...)))
		taken, from = taken+holds, to
	}
	return append(parts, part.without(append([]string{string(characters)}, part.ends...)))
}

// partDimension is the one of dimensions a query is cut on: the one with the
// most values, the first of those with as many, and with none listed the
// first.
func partDimension(dimensions []string, values map[string][]string) string {
	best := dimensions[0]
	for _, dimension := range dimensions[1:] {
		if len(values[dimension]) > len(values[best]) {
			best = dimension
		}
	}
	return best
}
