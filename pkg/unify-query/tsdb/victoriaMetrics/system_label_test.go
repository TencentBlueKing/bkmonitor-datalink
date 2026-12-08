// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package victoriaMetrics

import (
	"context"
	"encoding/json"
	"net/http"
	"sort"
	"testing"
	"time"

	"github.com/jarcoal/httpmock"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/promql"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/curl"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/metadata"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/mock"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/query/systemlabel"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/trace"
)

func systemLabelTotal(t *testing.T, action string) float64 {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	require.NoError(t, err)
	total := 0.0
	for _, family := range families {
		if family.GetName() != "unify_query_system_label_total" {
			continue
		}
		for _, sample := range family.GetMetric() {
			for _, label := range sample.GetLabel() {
				if label.GetName() == "action" && label.GetValue() == action {
					total += sample.GetCounter().GetValue()
				}
			}
		}
	}
	return total
}

func vmResponse(t *testing.T, resultType string, series []Series) *VmResponse {
	t.Helper()
	resp := &VmResponse{Result: true, Code: OK}
	raw, err := json.Marshal(map[string]any{"result": true, "code": OK, "data": map[string]any{
		"list": []any{map[string]any{"data": Data{ResultType: resultType, Result: series}}},
	}})
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, resp))
	return resp
}

// The same entity before and after the label started: pod p1 unsalted at t=60,120 and salted at t=120,180; pod p2
// salted only. The query path returns p1 once, with the salted value where both have one.
func switchSeries() []Series {
	return []Series{
		{Metric: Metric{"pod": "p1"}, Values: []Value{{60, "1"}, {120, "20"}}},
		{Metric: Metric{"pod": "p1", "bk_salt": "7"}, Values: []Value{{120, "2"}, {180, "3"}}},
		{Metric: Metric{"pod": "p2", "bk_salt": "9"}, Values: []Value{{60, "5"}}},
	}
}

func TestMatrixFormatStripsAndMergesTheSystemLabel(t *testing.T) {
	switchSystemLabel(t, true)
	ctx, span := trace.NewSpan(metadata.InitHashID(context.Background()), "system-label-matrix")
	var spanErr error
	defer span.End(&spanErr)
	stripped, merged := systemLabelTotal(t, "stripped"), systemLabelTotal(t, "merged")
	collided := systemLabelTotal(t, "salted_collision")

	got, _, err := (&Instance{}).matrixFormat(ctx, vmResponse(t, MatrixType, switchSeries()), span, false, false)
	require.NoError(t, err)
	assert.Equal(t, promql.Matrix{
		{Metric: labels.FromStrings("pod", "p1"), Points: []promql.Point{{T: 60000, V: 1}, {T: 120000, V: 2}, {T: 180000, V: 3}}},
		{Metric: labels.FromStrings("pod", "p2"), Points: []promql.Point{{T: 60000, V: 5}}},
	}, got)
	assert.Equal(t, stripped+1, systemLabelTotal(t, "stripped"))
	assert.Equal(t, merged+1, systemLabelTotal(t, "merged"))
	assert.Equal(t, collided, systemLabelTotal(t, "salted_collision"), "the switch pair is not a collision")

	// Kept when the expression uses the label: three series as VM returned them.
	got, _, err = (&Instance{}).matrixFormat(ctx, vmResponse(t, MatrixType, switchSeries()), span, true, false)
	require.NoError(t, err)
	require.Len(t, got, 3)
	assert.Equal(t, "7", got[1].Metric.Get("bk_salt"))
	assert.Equal(t, stripped+1, systemLabelTotal(t, "stripped"))

	// Data without the label: nothing stripped, nothing counted.
	got, _, err = (&Instance{}).matrixFormat(ctx, vmResponse(t, MatrixType, []Series{
		{Metric: Metric{"pod": "p1"}, Values: []Value{{60, "1"}}},
	}), span, false, false)
	require.NoError(t, err)
	assert.Equal(t, promql.Matrix{{Metric: labels.FromStrings("pod", "p1"), Points: []promql.Point{{T: 60000, V: 1}}}}, got)
	assert.Equal(t, stripped+1, systemLabelTotal(t, "stripped"))
}

func TestVectorFormatStripsAndMergesTheSystemLabel(t *testing.T) {
	switchSystemLabel(t, true)
	ctx, span := trace.NewSpan(metadata.InitHashID(context.Background()), "system-label-vector")
	var spanErr error
	defer span.End(&spanErr)
	stripped, merged := systemLabelTotal(t, "stripped"), systemLabelTotal(t, "merged")

	series := []Series{
		{Metric: Metric{"pod": "p1"}, Value: Value{180, "20"}},
		{Metric: Metric{"pod": "p1", "bk_salt": "7"}, Value: Value{180, "3"}},
		{Metric: Metric{"pod": "p2", "bk_salt": "9"}, Value: Value{180, "5"}},
	}
	got, err := (&Instance{}).vectorFormat(ctx, vmResponse(t, VectorType, series), span, false, false)
	require.NoError(t, err)
	sort.Slice(got, func(i, j int) bool { return labels.Compare(got[i].Metric, got[j].Metric) < 0 })
	assert.Equal(t, promql.Vector{
		{Metric: labels.FromStrings("pod", "p1"), Point: promql.Point{T: 180000, V: 3}},
		{Metric: labels.FromStrings("pod", "p2"), Point: promql.Point{T: 180000, V: 5}},
	}, got)
	assert.Equal(t, stripped+1, systemLabelTotal(t, "stripped"))
	assert.Equal(t, merged+1, systemLabelTotal(t, "merged"))

	got, err = (&Instance{}).vectorFormat(ctx, vmResponse(t, VectorType, series), span, true, false)
	require.NoError(t, err)
	assert.Len(t, got, 3)
}

// serveVM answers every query_sync call on a URL of its own with body and records the request's sql parameter. The
// package's tests run with httpmock active (mock.Init), so the answer is registered there.
func serveVM(t *testing.T, name string, body any) (*Instance, *[]string) {
	t.Helper()
	mock.Init()
	var sqls []string
	target := "http://system-label-" + name + ".test/query_sync"
	httpmock.RegisterResponder(http.MethodPost, target, func(r *http.Request) (*http.Response, error) {
		var params map[string]string
		_ = json.NewDecoder(r.Body).Decode(&params)
		sqls = append(sqls, params["sql"])
		return httpmock.NewJsonResponse(http.StatusOK, body)
	})
	return &Instance{url: target, timeout: 5 * time.Second, curl: &curl.HttpCurl{}}, &sqls
}

func TestQueryLabelNamesLeavesOutTheSystemLabel(t *testing.T) {
	switchSystemLabel(t, true)
	instance, _ := serveVM(t, "names", map[string]any{"result": true, "code": OK, "data": map[string]any{
		"list": []any{map[string]any{"data": []string{"__name__", "bk_salt", "namespace"}}},
	}})
	ctx := metadata.InitHashID(context.Background())
	names, err := instance.QueryLabelNames(ctx, &metadata.Query{VmRt: "2_rt", VmCondition: `__name__="m_value"`, SaltSwitchovers: saltedFromStart}, time.Unix(0, 0), time.Unix(600, 0))
	require.NoError(t, err)
	assert.Equal(t, []string{"__name__", "namespace"}, names)
}

// saltedFromStart is a table that has had Salt since before the tests' time ranges (Unix 0 on).
var saltedFromStart = []metadata.SaltSwitchover{{Kind: "enable", From: -86400, Applied: true}}

// A listing decides by its own table alone: a table without a switchover lists bk_salt as an ordinary label, with the
// switch on; a table with any switchover - later than the range, or long disabled - hides it whatever the range, as
// VM's indexes reach outside it; the switch off, every label is listed.
func TestQueryLabelNamesDecidePerTable(t *testing.T) {
	switchSystemLabel(t, true)
	instance, _ := serveVM(t, "names-per-table", map[string]any{"result": true, "code": OK, "data": map[string]any{
		"list": []any{map[string]any{"data": []string{"__name__", "bk_salt", "namespace"}}},
	}})
	names := func(switchovers []metadata.SaltSwitchover, start, end time.Time) []string {
		got, err := instance.QueryLabelNames(metadata.InitHashID(context.Background()),
			&metadata.Query{VmRt: "2_rt", VmCondition: `__name__="m_value"`, SaltSwitchovers: switchovers}, start, end)
		require.NoError(t, err)
		return got
	}
	all, hidden := []string{"__name__", "bk_salt", "namespace"}, []string{"__name__", "namespace"}
	disabledAt := int64(86400 + 600)
	later := []metadata.SaltSwitchover{{Kind: "enable", From: 30 * 86400}}
	disabled := []metadata.SaltSwitchover{
		{Kind: "enable", From: -86400, Applied: true},
		{Kind: "disable", From: 86400, To: &disabledAt, Applied: true},
	}
	assert.Equal(t, all, names(nil, time.Unix(0, 0), time.Unix(600, 0)))
	assert.Equal(t, hidden, names(later, time.Unix(0, 0), time.Unix(600, 0)), "a switchover after the range")
	assert.Equal(t, hidden, names(disabled, time.Unix(10*86400, 0), time.Unix(10*86400+600, 0)), "long disabled")
	switchSystemLabel(t, false)
	assert.Equal(t, all, names(saltedFromStart, time.Unix(0, 0), time.Unix(600, 0)), "the switch is the emergency stop")
}

func TestQueryLabelValuesOfTheSystemLabel(t *testing.T) {
	switchSystemLabel(t, true)
	// count(...) by (bk_salt): asking for the label's values is an explicit use and gets them.
	resp := map[string]any{"result": true, "code": OK, "data": map[string]any{"list": []any{map[string]any{"data": Data{
		ResultType: MatrixType,
		Result: []Series{
			{Metric: Metric{"bk_salt": "3"}, Values: []Value{{60, "4"}}},
			{Metric: Metric{"bk_salt": "7"}, Values: []Value{{60, "2"}}},
		},
	}}}}}
	instance, sqls := serveVM(t, "values", resp)
	ctx := metadata.InitHashID(context.Background())
	values, err := instance.QueryLabelValues(ctx, &metadata.Query{VmRt: "2_rt", VmCondition: `__name__="m_value"`}, "bk_salt", time.Unix(0, 0), time.Unix(600, 0))
	require.NoError(t, err)
	sort.Strings(values)
	assert.Equal(t, []string{"3", "7"}, values)
	require.Len(t, *sqls, 1)
	assert.Contains(t, (*sqls)[0], `by (bk_salt)`)
}

// Two salted series that end up with the same labels: the label comes from the series' own dimensions, so this is a
// defect where the label is written. Both are returned as they are and each such series is counted once.
func TestSaltedCollisionIsCountedOnBothPaths(t *testing.T) {
	switchSystemLabel(t, true)
	ctx, span := trace.NewSpan(metadata.InitHashID(context.Background()), "system-label-collision")
	var spanErr error
	defer span.End(&spanErr)

	collided, merged := systemLabelTotal(t, "salted_collision"), systemLabelTotal(t, "merged")
	got, _, err := (&Instance{}).matrixFormat(ctx, vmResponse(t, MatrixType, []Series{
		{Metric: Metric{"pod": "p1", "bk_salt": "7"}, Values: []Value{{60, "1"}}},
		{Metric: Metric{"pod": "p1", "bk_salt": "8"}, Values: []Value{{60, "2"}}},
		{Metric: Metric{"pod": "p2", "bk_salt": "9"}, Values: []Value{{60, "3"}}},
		{Metric: Metric{"pod": "p2", "bk_salt": "10"}, Values: []Value{{60, "4"}}},
	}), span, false, false)
	require.NoError(t, err)
	assert.Len(t, got, 4, "kept apart, not merged")
	assert.Equal(t, collided+2, systemLabelTotal(t, "salted_collision"))
	assert.Equal(t, merged, systemLabelTotal(t, "merged"))

	vec, err := (&Instance{}).vectorFormat(ctx, vmResponse(t, VectorType, []Series{
		{Metric: Metric{"pod": "p1", "bk_salt": "7"}, Value: Value{60, "1"}},
		{Metric: Metric{"pod": "p1", "bk_salt": "8"}, Value: Value{60, "2"}},
	}), span, false, false)
	require.NoError(t, err)
	assert.Len(t, vec, 2)
	assert.Equal(t, collided+3, systemLabelTotal(t, "salted_collision"))

	// Kept when the expression uses the label: nothing is stripped, nothing collides.
	_, _, err = (&Instance{}).matrixFormat(ctx, vmResponse(t, MatrixType, []Series{
		{Metric: Metric{"pod": "p1", "bk_salt": "7"}, Values: []Value{{60, "1"}}},
		{Metric: Metric{"pod": "p1", "bk_salt": "8"}, Values: []Value{{60, "2"}}},
	}), span, true, false)
	require.NoError(t, err)
	assert.Equal(t, collided+3, systemLabelTotal(t, "salted_collision"))
}

// When the expression rewrote labels itself, a collision of salted series is reported apart: it can be the
// expression's doing (for example label_replace folding Pod names into a workload), not the ingestion's.
func TestSaltedCollisionAfterRelabelIsReportedApart(t *testing.T) {
	switchSystemLabel(t, true)
	ctx, span := trace.NewSpan(metadata.InitHashID(context.Background()), "system-label-collision-relabel")
	var spanErr error
	defer span.End(&spanErr)

	plain, relabel := systemLabelTotal(t, "salted_collision"), systemLabelTotal(t, "salted_collision_relabel")
	series := []Series{
		{Metric: Metric{"pod": "w", "bk_salt": "7"}, Values: []Value{{60, "1"}}},
		{Metric: Metric{"pod": "w", "bk_salt": "8"}, Values: []Value{{60, "2"}}},
	}
	got, _, err := (&Instance{}).matrixFormat(ctx, vmResponse(t, MatrixType, series), span, false, true)
	require.NoError(t, err)
	assert.Len(t, got, 2)
	assert.Equal(t, relabel+1, systemLabelTotal(t, "salted_collision_relabel"))
	assert.Equal(t, plain, systemLabelTotal(t, "salted_collision"))

	vec, err := (&Instance{}).vectorFormat(ctx, vmResponse(t, VectorType, []Series{
		{Metric: Metric{"pod": "w", "bk_salt": "7"}, Value: Value{60, "1"}},
		{Metric: Metric{"pod": "w", "bk_salt": "8"}, Value: Value{60, "2"}},
	}), span, false, true)
	require.NoError(t, err)
	assert.Len(t, vec, 2)
	assert.Equal(t, relabel+2, systemLabelTotal(t, "salted_collision_relabel"))
	assert.Equal(t, plain, systemLabelTotal(t, "salted_collision"))
}

// switchSystemLabel sets the system label switch for one test and restores it afterwards. The package mock is
// initialised first: its one-time configuration load sets the switch from the configuration (off), and would undo a
// switch set before it.
func switchSystemLabel(t *testing.T, on bool) {
	t.Helper()
	mock.Init()
	old := systemlabel.Enabled()
	systemlabel.SetEnabled(on)
	t.Cleanup(func() { systemlabel.SetEnabled(old) })
}

func allSystemLabelCounts(t *testing.T) map[string]float64 {
	out := map[string]float64{}
	for _, action := range []string{"without_added", "ignoring_added", "stripped", "merged", "explicit", "salted_collision", "salted_collision_relabel", "other"} {
		out[action] = systemLabelTotal(t, action)
	}
	return out
}

// A request that did not decide on the label (no table it reads may hold it, or the switch is off) keeps a bk_salt label
// as an ordinary label - a customer's own report may carry one - even with the switch on: every series comes back as
// VM returned it, nothing is merged and nothing is counted, on both result paths and the label-name path.
func TestUndecidedRequestLeavesVMResultsAsBefore(t *testing.T) {
	switchSystemLabel(t, true)
	ctx, span := trace.NewSpan(metadata.InitHashID(context.Background()), "system-label-undecided")
	var spanErr error
	defer span.End(&spanErr)
	counts := allSystemLabelCounts(t)
	require.True(t, keepSystemLabels(ctx), "undecided")
	metadata.GetQueryParams(ctx).SetSystemLabelActive(true)
	require.False(t, keepSystemLabels(ctx), "decided on the label")
	metadata.GetQueryParams(ctx).SetSystemLabelActive(false)

	for _, keep := range []bool{keepSystemLabels(ctx)} {
		got, _, err := (&Instance{}).matrixFormat(ctx, vmResponse(t, MatrixType, switchSeries()), span, keep, false)
		require.NoError(t, err)
		require.Len(t, got, 3, "keep=%v", keep)
		for i, s := range switchSeries() {
			assert.Equal(t, labels.FromMap(map[string]string(s.Metric)), labels.New(got[i].Metric...), "keep=%v", keep)
			assert.Len(t, got[i].Points, len(s.Values))
		}
	}
	series := []Series{
		{Metric: Metric{"pod": "p1"}, Value: Value{180, "20"}},
		{Metric: Metric{"pod": "p1", "bk_salt": "7"}, Value: Value{180, "3"}},
	}
	vec, err := (&Instance{}).vectorFormat(ctx, vmResponse(t, VectorType, series), span, keepSystemLabels(ctx), false)
	require.NoError(t, err)
	require.Len(t, vec, 2)
	assert.Equal(t, "7", labels.New(vec[1].Metric...).Get("bk_salt"))

	// Two salted series with the same labels apart from bk_salt: not a collision for such a request.
	_, _, err = (&Instance{}).matrixFormat(ctx, vmResponse(t, MatrixType, []Series{
		{Metric: Metric{"pod": "w", "bk_salt": "3"}, Values: []Value{{60, "1"}}},
		{Metric: Metric{"pod": "w", "bk_salt": "4"}, Values: []Value{{60, "2"}}},
	}), span, keepSystemLabels(ctx), true)
	require.NoError(t, err)
	assert.Equal(t, counts, allSystemLabelCounts(t), "nothing is counted")

	instance, _ := serveVM(t, "names-off", map[string]any{"result": true, "code": OK, "data": map[string]any{
		"list": []any{map[string]any{"data": []string{"__name__", "bk_salt", "namespace"}}},
	}})
	names, err := instance.QueryLabelNames(metadata.InitHashID(context.Background()), &metadata.Query{VmRt: "2_rt", VmCondition: `__name__="m_value"`}, time.Unix(0, 0), time.Unix(600, 0))
	require.NoError(t, err)
	assert.Equal(t, []string{"__name__", "bk_salt", "namespace"}, names)
}

// An expression that can make the labels of different entities equal (label_replace folding two pods into one name)
// keeps every series: an unsalted and a salted series left with equal labels are not taken for one entity, and a
// single point each is too little to join them the way VM would (systemlabel TestMergeMatrixJoinsWhereVMWould). Off,
// VM's two series come back as two too.
func TestRelabeledResultIsNotMerged(t *testing.T) {
	ctx, span := trace.NewSpan(metadata.InitHashID(context.Background()), "system-label-relabeled")
	var spanErr error
	defer span.End(&spanErr)
	matrix := []Series{
		{Metric: Metric{"pod": "w"}, Values: []Value{{60, "1"}}},
		{Metric: Metric{"pod": "w", "bk_salt": "5"}, Values: []Value{{60, "2"}}},
	}
	vector := []Series{
		{Metric: Metric{"pod": "w"}, Value: Value{60, "1"}},
		{Metric: Metric{"pod": "w", "bk_salt": "5"}, Value: Value{60, "2"}},
	}
	values := func(m promql.Matrix) []float64 {
		var out []float64
		for _, s := range m {
			for _, p := range s.Points {
				out = append(out, p.V)
			}
		}
		return out
	}
	for _, on := range []bool{false, true} {
		switchSystemLabel(t, on)
		got, _, err := (&Instance{}).matrixFormat(ctx, vmResponse(t, MatrixType, matrix), span, false, true)
		require.NoError(t, err)
		assert.ElementsMatch(t, []float64{1, 2}, values(got), "on=%v: both kept", on)
		vec, err := (&Instance{}).vectorFormat(ctx, vmResponse(t, VectorType, vector), span, false, true)
		require.NoError(t, err)
		assert.Len(t, vec, 2, "on=%v: both kept", on)
	}

	// The same two series from an expression that rewrites no labels are one entity before and after the switch.
	switchSystemLabel(t, true)
	got, _, err := (&Instance{}).matrixFormat(ctx, vmResponse(t, MatrixType, matrix), span, false, false)
	require.NoError(t, err)
	assert.Equal(t, []float64{2}, values(got))
}

// The result paths take the request's decision before the storage call: the query params live in a cache whose entries
// expire after a minute, and a query running longer would read fresh, empty params when VM answers. Here the params are
// emptied while VM answers; the salted series still comes back without the label.
func TestDecisionIsTakenBeforeTheStorageCall(t *testing.T) {
	switchSystemLabel(t, true)
	mock.Init()
	matrix := map[string]any{"result": true, "code": OK, "data": map[string]any{"list": []any{map[string]any{"data": Data{
		ResultType: MatrixType,
		Result:     []Series{{Metric: Metric{"pod": "p1", "bk_salt": "7"}, Values: []Value{{60, "1"}}}},
	}}}}}
	vector := map[string]any{"result": true, "code": OK, "data": map[string]any{"list": []any{map[string]any{"data": Data{
		ResultType: VectorType,
		Result:     []Series{{Metric: Metric{"pod": "p1", "bk_salt": "7"}, Value: Value{60, "1"}}},
	}}}}}
	for name, body := range map[string]any{"range": matrix, "instant": vector} {
		t.Run(name, func(t *testing.T) {
			ctx := metadata.InitHashID(context.Background())
			metadata.SetExpand(ctx, &metadata.VmExpand{ResultTableList: []string{"2_rt"}, MetricFilterCondition: map[string]string{"a": `__name__="a_value"`}})
			metadata.GetQueryParams(ctx).SetSystemLabelActive(true)
			target := "http://system-label-expiry-" + name + ".test/query_sync"
			httpmock.RegisterResponder(http.MethodPost, target, func(*http.Request) (*http.Response, error) {
				metadata.GetQueryParams(ctx).SetSystemLabelActive(false)
				return httpmock.NewJsonResponse(http.StatusOK, body)
			})
			instance := &Instance{url: target, timeout: 5 * time.Second, curl: &curl.HttpCurl{}}
			var ls labels.Labels
			if name == "range" {
				m, _, err := instance.DirectQueryRange(ctx, `a`, time.Unix(0, 0), time.Unix(600, 0), time.Minute)
				require.NoError(t, err)
				require.Len(t, m, 1)
				ls = m[0].Metric
			} else {
				v, _, err := instance.DirectQueryWithPartial(ctx, `a`, time.Unix(60, 0))
				require.NoError(t, err)
				require.Len(t, v, 1)
				ls = v[0].Metric
			}
			assert.Equal(t, "", ls.Get("bk_salt"))
			assert.Equal(t, "p1", ls.Get("pod"))
		})
	}
}
