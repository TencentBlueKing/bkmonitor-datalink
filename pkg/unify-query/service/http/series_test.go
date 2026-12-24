// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package http

import (
	"bytes"
	"context"
	stdjson "encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/influxdb"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/influxdb/decoder"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/internal/json"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/metadata"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/mock"
)

var seriesWindow = struct{ start, end time.Time }{time.Unix(1729950000, 0), time.Unix(1729953600, 0)}

// influxSeriesRows answers every InfluxDB query of the test with one row per tag set.
func influxSeriesRows(t *testing.T, tags ...map[string]string) *atomic.Int64 {
	t.Helper()
	rows := make([]*decoder.Row, 0, len(tags))
	for _, tg := range tags {
		rows = append(rows, &decoder.Row{
			Name:    "influxdb",
			Tags:    tg,
			Columns: []string{influxdb.TimeColumnName, influxdb.ResultColumnName},
			Values:  [][]any{{seriesWindow.start.Add(time.Minute).UnixNano(), 1}},
		})
	}
	answer := &decoder.Response{Results: []decoder.Result{{Series: rows}}}
	var asked atomic.Int64
	mock.InfluxDB.SetFallback(func(string) (any, bool) {
		asked.Add(1)
		return answer, true
	})
	t.Cleanup(func() { mock.InfluxDB.SetFallback(nil) })
	return &asked
}

// bksqlSeriesRows answers every BkSQL schema query with a table holding the given text fields, and every other query
// with the rows.
func bksqlSeriesRows(t *testing.T, fields []string, rows []map[string]any) *atomic.Int64 {
	t.Helper()
	schema := []map[string]any{
		{"Field": "thedate", "Type": "int", "Null": "NO", "Key": "", "Default": nil, "Extra": ""},
		{"Field": "dtEventTime", "Type": "varchar(32)", "Null": "NO", "Key": "", "Default": nil, "Extra": ""},
		{"Field": "dtEventTimeStamp", "Type": "bigint", "Null": "NO", "Key": "", "Default": nil, "Extra": ""},
		{"Field": "localTime", "Type": "varchar(32)", "Null": "YES", "Key": "", "Default": nil, "Extra": ""},
		{"Field": "value", "Type": "double", "Null": "YES", "Key": "", "Default": nil, "Extra": ""},
	}
	for _, f := range fields {
		schema = append(schema, map[string]any{"Field": f, "Type": "text", "Null": "YES", "Key": "", "Default": nil, "Extra": ""})
	}
	answer := func(list any, order []string) string {
		b, err := json.Marshal(map[string]any{"result": true, "message": "成功", "code": "00", "errors": nil,
			"data": map[string]any{"list": list, "select_fields_order": order}})
		require.NoError(t, err)
		return string(b)
	}
	schemaAnswer := answer(schema, []string{"Field", "Type", "Null", "Key", "Default", "Extra"})
	rowsAnswer := answer(rows, fields)
	var asked atomic.Int64
	mock.BkSQL.SetFallback(func(sql string) (any, bool) {
		if strings.HasPrefix(sql, "SHOW CREATE TABLE") {
			return schemaAnswer, true
		}
		asked.Add(1)
		return rowsAnswer, true
	})
	t.Cleanup(func() { mock.BkSQL.SetFallback(nil) })
	return &asked
}

type seriesAnswer struct {
	Measurement string     `json:"measurement"`
	Keys        []string   `json:"keys"`
	Series      [][]string `json:"series"`
}

func runSeries(t *testing.T, params *Params) (string, seriesAnswer) {
	t.Helper()
	ctx := metadata.InitHashID(context.Background())
	influxdb.MockSpaceRouter(ctx)
	ctx = metadata.InitHashID(ctx)
	metadata.SetUser(ctx, &metadata.User{SpaceUID: influxdb.SpaceUid})
	if params.Start == "" {
		params.Start, params.End = fmt.Sprintf("%d", seriesWindow.start.Unix()), fmt.Sprintf("%d", seriesWindow.end.Unix())
	}
	body, _ := json.Marshal(params)
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "http://127.0.0.1/", bytes.NewReader(body))
	w := &Writer{}
	HandlerSeries(&gin.Context{Request: req, Writer: w})
	var got seriesAnswer
	require.NoError(t, json.Unmarshal([]byte(w.body()), &got), w.body())
	return w.body(), got
}

// Two routes answer at the same time and write the shared columns and rows (run with -race: before, they wrote them
// without a lock).
func TestSeriesRoutesAreMergedAfterAllAnswer(t *testing.T) {
	mock.Init()
	asked := bksqlSeriesRows(t, []string{"namespace", "pod"}, []map[string]any{
		{"namespace": "default", "pod": "p1"},
		{"namespace": "default", "pod": "p2"},
	})
	_, got := runSeries(t, &Params{DataSource: "bklog", TableID: "multi_doris", Metric: "value", Keys: []string{"namespace", "pod"}})
	assert.Equal(t, int64(2), asked.Load(), "both routes asked")
	assert.Equal(t, []string{"namespace", "pod"}, got.Keys)
	assert.Equal(t, [][]string{{"default", "p1"}, {"default", "p2"}}, got.Series)
}

// A request naming keys gets exactly those columns, a row without a value has it empty. Before, the columns were the
// requested keys the first row happened to have: a key missing there was dropped for every row.
func TestSeriesColumnsAreTheRequestedKeys(t *testing.T) {
	mock.Init()
	influxSeriesRows(t,
		map[string]string{"namespace": "a"},
		map[string]string{"namespace": "b", "pod": "p"},
	)
	_, got := runSeries(t, &Params{TableID: influxdb.ResultTableInfluxDB, Metric: "kube_pod_info", Limit: 10, Keys: []string{"pod", "namespace"}})
	assert.Equal(t, []string{"namespace", "pod"}, got.Keys)
	assert.Equal(t, [][]string{{"a", ""}, {"b", "p"}}, got.Series)
}

// Rows are told apart by their values, not by the values written one after another: ["a", "bc"] and ["ab", "c"] are
// two rows.
func TestSeriesRowsWithTheSameConcatenationAreTwo(t *testing.T) {
	mock.Init()
	influxSeriesRows(t,
		map[string]string{"x": "a", "y": "bc"},
		map[string]string{"x": "ab", "y": "c"},
	)
	_, got := runSeries(t, &Params{TableID: influxdb.ResultTableInfluxDB, Metric: "kube_pod_info", Limit: 10})
	assert.Equal(t, []string{"__name__", "x", "y"}, got.Keys)
	assert.Equal(t, [][]string{{"kube_pod_info", "a", "bc"}, {"kube_pod_info", "ab", "c"}}, got.Series)
}

// Outside those cases the listing is what it was, byte for byte, switch off: the expected bodies are the base's own
// answers to the same requests.
func TestSeriesUnchangedOutsideTheFixedCases(t *testing.T) {
	mock.Init()
	switchSystemLabel(t, false)
	cases := []struct {
		name   string
		tags   []map[string]string
		params Params
		want   string
	}{
		{
			name:   "keys from the first row",
			tags:   []map[string]string{{"namespace": "a", "pod": "p1"}, {"namespace": "a", "pod": "p2"}, {"namespace": "a", "pod": "p1"}},
			params: Params{TableID: influxdb.ResultTableInfluxDB, Metric: "kube_pod_info", Limit: 10},
			want:   seriesGolden["keys from the first row"],
		},
		{
			name:   "requested keys the first row has",
			tags:   []map[string]string{{"namespace": "a", "pod": "p1", "bk_salt": "3"}, {"namespace": "b", "pod": "p2", "bk_salt": "4"}},
			params: Params{TableID: influxdb.ResultTableInfluxDB, Metric: "kube_pod_info", Limit: 10, Keys: []string{"pod", "namespace", "bk_salt"}},
			want:   seriesGolden["requested keys the first row has"],
		},
		{
			name:   "requested keys a later row lacks",
			tags:   []map[string]string{{"namespace": "a", "pod": "p"}, {"namespace": "b"}},
			params: Params{TableID: influxdb.ResultTableInfluxDB, Metric: "kube_pod_info", Limit: 10, Keys: []string{"pod", "namespace"}},
			want:   seriesGolden["requested keys a later row lacks"],
		},
		{
			name:   "requested keys no row has",
			tags:   []map[string]string{{"namespace": "a"}, {"namespace": "b"}},
			params: Params{TableID: influxdb.ResultTableInfluxDB, Metric: "kube_pod_info", Limit: 10, Keys: []string{"pod"}},
			want:   seriesGolden["requested keys no row has"],
		},
		{
			name:   "a user label named bk_salt",
			tags:   []map[string]string{{"namespace": "a", "bk_salt": "A"}, {"namespace": "a", "bk_salt": "B"}},
			params: Params{TableID: influxdb.ResultTableInfluxDB, Metric: "kube_pod_info", Limit: 10},
			want:   seriesGolden["a user label named bk_salt"],
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			influxSeriesRows(t, c.tags...)
			params := c.params
			body, _ := runSeries(t, &params)
			// The trace id differs per request; it is not part of the comparison.
			var resp map[string]any
			require.NoError(t, json.Unmarshal([]byte(body), &resp))
			delete(resp, "trace_id")
			normalized, err := stdjson.Marshal(resp)
			require.NoError(t, err)
			t.Logf("golden %q: %s", c.name, normalized)
			assert.Equal(t, c.want, string(normalized))
		})
	}
}

// seriesGolden holds the base's answers (switch off) to the requests above, recorded from the code before these fixes.
var seriesGolden = map[string]string{
	"keys from the first row":          `{"keys":["__name__","namespace","pod"],"measurement":"kube_pod_info","series":[["kube_pod_info","a","p1"],["kube_pod_info","a","p2"]]}`,
	"requested keys the first row has": `{"keys":["bk_salt","namespace","pod"],"measurement":"kube_pod_info","series":[["3","a","p1"],["4","b","p2"]]}`,
	"a user label named bk_salt":       `{"keys":["__name__","bk_salt","namespace"],"measurement":"kube_pod_info","series":[["kube_pod_info","A","a"],["kube_pod_info","B","a"]]}`,
	"requested keys a later row lacks": `{"keys":["namespace","pod"],"measurement":"kube_pod_info","series":[["a","p"],["b",""]]}`,
	"requested keys no row has":        `{"keys":[],"measurement":"kube_pod_info","series":[[]]}`,
}
