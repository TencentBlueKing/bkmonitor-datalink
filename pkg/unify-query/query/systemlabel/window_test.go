// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package systemlabel

import (
	"fmt"
	"testing"
	"time"

	"github.com/prometheus/prometheus/promql/parser"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The expectations below are written out by hand from the rules (start taken down to the step and one step back,
// reaches added up through subqueries, the lookback delta on top), not computed with the code under test.

const lookback = 5 * time.Minute

func at(clock string) time.Time {
	t, err := time.Parse(time.RFC3339, "2026-01-01T"+clock+"Z")
	if err != nil {
		panic(err)
	}
	return t
}

func secs(t time.Time) int64 { return t.Unix() }

func ptr(v int64) *int64 { return &v }

func window(t *testing.T, q string, start, end time.Time, step time.Duration) Window {
	t.Helper()
	expr, err := parser.ParseExpr(q)
	require.NoError(t, err, q)
	return ReadWindow(expr, start, end, step, lookback)
}

func TestReadWindowReachesBack(t *testing.T) {
	for _, c := range []struct {
		name, q    string
		start, end time.Time
		step       time.Duration
		want       time.Time
	}{
		{"instant selector", `x`, at("12:00:00"), at("12:00:00"), 0, at("11:55:00")},
		{"range query start down to the step and one step back", `x`, at("12:00:30"), at("13:00:00"), time.Minute, at("11:54:00")},
		{"range selector", `rate(x[1h])`, at("12:00:00"), at("12:00:00"), 0, at("10:55:00")},
		{"subquery reaches add up, not the largest", `max_over_time(rate(x[1h])[1d:5m])`, at("12:00:00"), at("12:00:00"), 0, at("10:55:00").AddDate(0, 0, -1)},
		{"selector offset", `x offset 1d`, at("12:00:00"), at("12:00:00"), 0, at("11:55:00").AddDate(0, 0, -1)},
		{"range selector offset", `rate(x[5m] offset 1d)`, at("12:00:00"), at("12:00:00"), 0, at("11:50:00").AddDate(0, 0, -1)},
		{"subquery offset", `max_over_time(x[1h:5m] offset 2h)`, at("12:00:00"), at("12:00:00"), 0, at("08:55:00")},
		{"deepest selector", `rate(a[5m]) + rate(b[2h])`, at("12:00:00"), at("12:00:00"), 0, at("09:55:00")},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := window(t, c.q, c.start, c.end, c.step)
			assert.False(t, w.Unbounded)
			assert.Equal(t, c.want, w.Start)
			assert.Equal(t, c.end, w.End)
		})
	}
}

// An @ modifier or a negative offset can read before the start or after the end, so the window is unbounded.
func TestReadWindowUnboundedByAtAndNegativeOffset(t *testing.T) {
	for _, q := range []string{
		`x offset -1h`, `x @ end()`, `x @ start()`, `x @ 1767261600`, `rate(x[5m] @ end())`,
		`max_over_time(x[1h:] @ end())`, `max_over_time(x[1h:5m] offset -5m)`, `sum(x) + y @ 1767261600`,
	} {
		w := window(t, q, at("12:00:00"), at("13:00:00"), time.Minute)
		assert.True(t, w.Unbounded, q)
	}
}

// One table: enabled at 10:00 (closed 10:05, applied). L is 1h, S 10m.
func enabledAt10() []Switchover {
	return []Switchover{{Kind: "enable", From: secs(at("10:00:00")), To: ptr(secs(at("10:05:00"))), Applied: true}}
}

// Enabled at 10:00, disabled at 12:00 (closed 12:05); applied tells whether the disable took effect.
func disabledAt12(applied bool) []Switchover {
	return append(enabledAt10(), Switchover{Kind: KindDisable, From: secs(at("12:00:00")), To: ptr(secs(at("12:05:00"))), Applied: applied})
}

func TestMaySalt(t *testing.T) {
	for _, c := range []struct {
		name        string
		switchovers []Switchover
		w           Window
		want        bool
	}{
		{"no switchover", nil, Window{Start: at("10:00:00"), End: at("11:00:00")}, false},
		{"no switchover, unbounded", nil, Window{Unbounded: true}, false},
		{"unbounded with a switchover", enabledAt10(), Window{Unbounded: true}, true},
		{"ends before the first from less L", enabledAt10(), Window{Start: at("07:00:00"), End: at("08:59:59")}, false},
		{"ends right at the first from less L", enabledAt10(), Window{Start: at("07:00:00"), End: at("09:00:00")}, true},
		{"late points: ends within L before from", enabledAt10(), Window{Start: at("08:30:00"), End: at("09:30:00")}, true},
		{"across from", enabledAt10(), Window{Start: at("09:30:00"), End: at("10:30:00")}, true},
		{"after an enable", enabledAt10(), Window{Start: at("11:00:00"), End: at("12:00:00")}, true},
		{"after an applied disable, from to plus S on", disabledAt12(true), Window{Start: at("12:15:00"), End: at("13:00:00")}, false},
		{"after an applied disable, a millisecond before to plus S", disabledAt12(true), Window{Start: at("12:15:00").Add(-time.Millisecond), End: at("13:00:00")}, true},
		{"a disable that did not take effect", disabledAt12(false), Window{Start: at("15:00:00"), End: at("16:00:00")}, true},
		{"a disable still open", append(enabledAt10(), Switchover{Kind: KindDisable, From: secs(at("12:00:00"))}), Window{Start: at("15:00:00"), End: at("16:00:00")}, true},
		{"an enable that failed still counts", []Switchover{{Kind: "enable", From: secs(at("10:00:00")), To: ptr(secs(at("10:05:00")))}}, Window{Start: at("11:00:00"), End: at("12:00:00")}, true},
		{"enabled again after an applied disable", append(disabledAt12(true), Switchover{Kind: "enable", From: secs(at("14:00:00")), To: ptr(secs(at("14:05:00"))), Applied: true}), Window{Start: at("12:30:00"), End: at("13:00:00")}, true},
		{"the last by from, not by position", []Switchover{disabledAt12(true)[1], enabledAt10()[0]}, Window{Start: at("12:15:00"), End: at("13:00:00")}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.want, MaySalt(c.switchovers, c.w))
		})
	}
}

// The boundary of the disable exception as a query meets it: a range query with a 1m step and a 5m lookback reads from
// its start taken down to the step, one step and the lookback back; an expression reading further back moves it.
func TestMaySaltAtTheDisableBoundary(t *testing.T) {
	// The applied disable closed at 12:05, so reads from 12:15 on are free of Salt.
	for _, c := range []struct {
		q     string
		start time.Time
		want  bool
	}{
		{`x`, at("12:21:00"), false},           // reads from 12:15 exactly
		{`x`, at("12:20:59"), true},            // down to 12:20, reads from 12:14
		{`x`, at("12:20:00"), true},            // one step earlier
		{`x`, at("12:22:00"), false},           // one step later
		{`rate(x[1h])`, at("13:21:00"), false}, // the 1h range moves it: reads from 12:15
		{`rate(x[1h])`, at("13:20:00"), true},
		// 30 minutes past to plus S, an hour-long range still reads salted data.
		{`rate(x[1h])`, at("12:45:00"), true},
	} {
		t.Run(fmt.Sprintf("%s from %s", c.q, c.start.Format("15:04:05")), func(t *testing.T) {
			w := window(t, c.q, c.start, c.start.Add(time.Hour), time.Minute)
			assert.Equal(t, c.want, MaySalt(disabledAt12(true), w))
		})
	}
}

// A read entirely before the first from (less L) is free of Salt as written, but not with an @ after from or a negative
// offset reaching past it.
func TestMaySaltWithAtAndNegativeOffset(t *testing.T) {
	start, end := at("06:00:00"), at("07:00:00")
	assert.False(t, MaySalt(enabledAt10(), window(t, `x`, start, end, time.Minute)))
	assert.True(t, MaySalt(enabledAt10(), window(t, fmt.Sprintf(`x @ %d`, secs(at("10:30:00"))), start, end, time.Minute)))
	assert.True(t, MaySalt(enabledAt10(), window(t, `x offset -4h`, start, end, time.Minute)))
}

// One table of a request that may hold Salt makes the whole request active; none, and it is not.
func TestActiveIsDecidedOverAllTables(t *testing.T) {
	w := Window{Start: at("11:00:00"), End: at("12:00:00")}
	assert.True(t, Active(map[string][]Switchover{"plain": nil, "salted": enabledAt10()}, w))
	assert.False(t, Active(map[string][]Switchover{"plain": nil, "other": nil}, w))
	assert.False(t, Active(map[string][]Switchover{"disabled": disabledAt12(true)}, Window{Start: at("13:00:00"), End: at("14:00:00")}))
	assert.False(t, Active(nil, w))
}
