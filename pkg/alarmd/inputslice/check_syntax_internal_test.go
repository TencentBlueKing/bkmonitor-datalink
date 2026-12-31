// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package inputslice

import (
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// checkedAsWritten is a syntax check in front of the store that reads a matcher's pattern as the query's text has it,
// the string literal's own escapes not taken off first: a backslash of the pattern is two there. One such check
// refused every slice whose class began with an escaped hyphen - `[\\-0-9d]` is a range from a backslash down to 0 to
// it - and answered the same class with the hyphen bare.
func checkedAsWritten(pattern string) error {
	written := strconv.Quote(pattern)
	_, err := regexp.Compile(written[1 : len(written)-1])
	return err
}

// Every class a split of the alphabet writes keeps what it kept apart and nothing else, and is taken by a check that
// reads the query's text as it is written.
func TestAClassWithAHyphenIsTakenByACheckOfTheQuerysText(t *testing.T) {
	if checkedAsWritten(`^1[\-0-9d](?s:.*)$`) == nil || checkedAsWritten(`^1[-0-9d](?s:.*)$`) != nil {
		t.Fatal("the check does not tell the class the store's check refused from the one it answered")
	}
	kept := func(characters string) string { return exceptOf(strings.Split(characters, "")) }
	for _, segmentOf := range []segment{
		{byPrefix: true, prefix: "1", except: kept("-0123456789d")},
		{byPrefix: true, prefix: "57", except: kept("-01234568" + "9")},
		{byPrefix: true, except: kept(alphabet)},
		{byPrefix: true, except: kept("-")},
		{byPrefix: true, except: kept("-.")},
		{byPrefix: true, prefix: "a-b.c", except: kept("-:_")},
		{byPrefix: true, prefix: "a.", except: exceptOf([]string{"-x", ".y", "z"})},
	} {
		patterns := segmentOf.prefixPatterns()
		for _, condition := range patterns {
			if err := checkedAsWritten(condition.Pattern); err != nil {
				t.Errorf("%s is refused by a check of the query's text: %v", condition.Pattern, err)
			}
		}
		excepted := regexp.MustCompile(patterns[len(patterns)-1].Pattern)
		for _, next := range literal + "/ \\" {
			for _, tail := range []string{"x", "y", "z"} {
				rest, apart := string(next)+tail, false
				for _, each := range segmentOf.excepted() {
					apart = apart || strings.HasPrefix(rest, each)
				}
				if got := excepted.MatchString(segmentOf.prefix + rest); got != apart {
					t.Errorf("%s matches %q: %v, want %v", patterns[len(patterns)-1].Pattern, segmentOf.prefix+rest, got, apart)
				}
			}
		}
	}
}

// A class of a split by the next character from the end is taken by the same
// check, whatever characters the sample showed, and holds the characters it
// was given and no other. Runs of characters next to each other, which are
// written as ranges, are what the check misreads when an end of one is
// escaped: `\x{2d}-/` is a range down from a closing brace to it.
func TestAClassOfTheNextCharacterIsTakenByACheckOfTheQuerysText(t *testing.T) {
	if checkedAsWritten(`^(?s:.*)[\x{2d}-/]$`) == nil {
		t.Fatal("the check answers a range whose end is escaped")
	}
	const last = 0x180
	for first := rune(0); first < last; first++ {
		for _, length := range []rune{1, 2, 3, 4, 7, 30} {
			set := make([]rune, 0, length)
			for r := first; r < first+length; r++ {
				set = append(set, r)
			}
			for _, each := range []class{{set: set}, {set: set, negated: true}, {set: append([]rune{'\t'}, 'A'+first)}} {
				pattern := "^(?s:.*)" + each.render() + "$"
				if err := checkedAsWritten(pattern); err != nil {
					t.Fatalf("%q is refused by a check of the query's text: %v", pattern, err)
				}
				compiled := regexp.MustCompile(pattern)
				for r := rune(0); r < last+40; r++ {
					if got := compiled.MatchString("value" + string(r)); got != each.contains(r) {
						t.Fatalf("%q matches a value ending in %q: %v, want %v", pattern, r, got, each.contains(r))
					}
				}
			}
		}
	}
}

// Every class a split from the end of the values writes, of any three characters in a row and of any one, is taken by
// a check of the query's text and holds what it held: a character written escaped at the end of a range is there a
// range from the escape's last brace.
func TestAClassFromTheEndIsTakenByACheckOfTheQuerysText(t *testing.T) {
	for _, first := range classRunes {
		for _, set := range [][]rune{{first}, {first, first + 1, first + 2}, {first, first + 1, first + 2, first + 3, first + 9}} {
			for _, negated := range []bool{false, true} {
				made := class{set: set, negated: negated}
				if err := checkedAsWritten("^(?s:.*)" + made.render() + "$"); err != nil {
					t.Errorf("%s of %q is refused by a check of the query's text: %v", made.render(), string(set), err)
					continue
				}
				read := regexp.MustCompile("^(?s:.*)" + made.render() + "$")
				for next := first - 2; next <= first+11; next++ {
					if next < 0 {
						continue
					}
					if got := read.MatchString("a" + string(next)); got != made.contains(next) {
						t.Errorf("%s matches %q: %v, want %v", made.render(), next, got, made.contains(next))
					}
				}
			}
		}
	}
}

// classRunes is every ASCII character, and past it a space that does not print, one of no width and a letter.
var classRunes = func() []rune {
	runes := []rune{0x00a0, 0x200b, '\u4e2d'}
	for each := rune(0); each < 0x7f; each++ {
		runes = append(runes, each)
	}
	return runes
}()
