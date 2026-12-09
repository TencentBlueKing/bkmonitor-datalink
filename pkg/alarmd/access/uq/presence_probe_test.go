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
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

const (
	presenceWithPoints = `{"series":[{"name":"_result0","columns":["_time","_value"],"types":["float","float"],"group_keys":[],"group_values":[],"values":[[1700000000000,0],[1700000060000,3]]}],"status":null,"is_partial":false}`
	presenceEmpty      = `{"series":[],"status":null,"is_partial":false}`
	presenceZeros      = `{"series":[{"name":"_result0","columns":["_time","_value"],"types":["float","float"],"group_keys":[],"group_values":[],"values":[[1700000000000,0]]}],"status":null,"is_partial":false}`
	presencePartial    = `{"series":[],"status":null,"is_partial":true}`
	presencePartialPts = `{"series":[{"name":"_result0","columns":["_time","_value"],"types":["float","float"],"group_keys":[],"group_values":[],"values":[[1700000000000,2]]}],"status":null,"is_partial":true}`
	presenceNoPartial  = `{"series":[],"status":null}`
)

func presenceProbe() PresenceProbe {
	return PresenceProbe{TenantID: "tenant-a", SpaceScope: "bkcc__2", Timezone: "Asia/Shanghai", TableID: "system.cpu",
		Metrics: []string{"usage", "idle"}, Start: 1700000040, End: 1700000100}
}

// The probe is one structured query: a clause per metric counting its points
// over the period at a single grid point, the second before its end, the
// clauses joined by or so the answer is empty only when none had a point,
// under the tenant's space.
func TestAPresenceProbeIsOneQueryWithAClausePerMetric(t *testing.T) {
	var path string
	var headers http.Header
	var body request
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		path, headers = r.URL.Path, r.Header.Clone()
		_ = json.Unmarshal(raw, &body)
		_, _ = writer.Write([]byte(presenceEmpty))
	}))
	t.Cleanup(server.Close)
	client, err := NewClient(server.URL, "alarmd", server.Client())
	if err != nil {
		t.Fatal(err)
	}
	client.ProbePresence(context.Background(), presenceProbe())
	if path != "/query/ts" || headers.Get(headerTenant) != "tenant-a" || headers.Get(headerSpace) != "bkcc__2" {
		t.Fatalf("path %q tenant %q space %q", path, headers.Get(headerTenant), headers.Get(headerSpace))
	}
	if len(body.QueryList) != 2 || body.MetricMerge != "m0 or m1" || body.StartTime != "1700000099" || body.EndTime != "1700000099" ||
		body.Step != "60s" || !body.NotTimeAlign || body.SpaceUID != "bkcc__2" {
		t.Fatalf("body %+v", body)
	}
	for index, metric := range []string{"usage", "idle"} {
		clause := body.QueryList[index]
		if clause.TableID != "system.cpu" || clause.FieldName != metric || clause.ReferenceName != []string{"m0", "m1"}[index] ||
			clause.Driver != "influxdb" || clause.TimeField != "time" || len(clause.Functions) != 1 || clause.Functions[0].Method != "sum" ||
			clause.TimeAggregation.Function != "count_over_time" || clause.TimeAggregation.Window != "60s" || len(clause.Conditions.Fields) != 0 {
			t.Fatalf("clause %d: %+v", index, clause)
		}
	}
	global := presenceProbe()
	global.GlobalBusiness, global.SpaceScope = true, ""
	client.ProbePresence(context.Background(), global)
	if headers.Get(headerSkipSpace) == "" || headers.Get(headerSpace) != "" || body.SpaceUID != "" {
		t.Fatalf("a global business probe: skip %q space %q body space %q", headers.Get(headerSkipSpace), headers.Get(headerSpace), body.SpaceUID)
	}
}

// What came back: a point counted is present, whole or partial; an answer
// with none is absent only when it is whole and says so; anything else -
// partial, no is_partial, an HTTP error, the deadline - is a failure.
func TestAPresenceProbeReadsWhatTheQueryServiceAnswers(t *testing.T) {
	for _, cell := range []struct {
		name, body    string
		status        int
		hang          bool
		present, fail bool
	}{
		{name: "points", body: presenceWithPoints, present: true},
		{name: "points in a partial answer", body: presencePartialPts, present: true},
		{name: "no series", body: presenceEmpty},
		{name: "zero counts", body: presenceZeros},
		{name: "partial without points", body: presencePartial, fail: true},
		{name: "without is_partial", body: presenceNoPartial, fail: true},
		{name: "a status instead of an answer", body: `{"series":[],"status":{"code":"SPACE_TABLE_ID_FIELD_IS_NOT_EXISTS","message":"x"},"is_partial":false}`, fail: true},
		{name: "HTTP 500", body: `{}`, status: http.StatusInternalServerError, fail: true},
		{name: "no answer in time", hang: true, fail: true},
	} {
		// A hanging answer returns when the client gives up or the cell is
		// over, whichever is first, so closing the server never waits on it.
		release := make(chan struct{})
		server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, r *http.Request) {
			if cell.hang {
				select {
				case <-r.Context().Done():
				case <-release:
				}
				return
			}
			if cell.status != 0 {
				writer.WriteHeader(cell.status)
			}
			_, _ = writer.Write([]byte(cell.body))
		}))
		client, err := NewClient(server.URL, "alarmd", server.Client())
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond) // fixed-wait: the deadline is what the hanging cell tests; the other cells answer at once
		answer := client.ProbePresence(ctx, presenceProbe())
		cancel()
		close(release)
		server.Close()
		if answer.Present != cell.present || (answer.Err != nil) != cell.fail || (cell.hang && !answer.Timeout) {
			t.Errorf("%s: %+v, want present %v failed %v", cell.name, answer, cell.present, cell.fail)
		}
	}
}

// provider answers a probe as the query service does, as measured against
// unify-query v3.9.4316 (the grid as requestEnd reads it in v3.9.4910 and
// v3.9.4892): the grid points run from the start, a step apart, up to and
// including the end; each counts the points in its own look-back
// (t - window, t]; a grid point with none is left out, and an answer with
// none has no series.
func provider(t *testing.T, points []int64) http.HandlerFunc {
	seconds := func(value string) int64 {
		n, err := strconv.ParseInt(strings.TrimSuffix(value, "s"), 10, 64)
		if err != nil || n <= 0 || !strings.HasSuffix(value, "s") {
			t.Errorf("a duration of %q, want whole seconds", value)
			return 0
		}
		return n
	}
	return func(writer http.ResponseWriter, r *http.Request) {
		var body request
		raw, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(raw, &body); err != nil || !body.NotTimeAlign || len(body.QueryList) == 0 {
			t.Errorf("a probe the provider would align or could not read: %s", raw)
			writer.WriteHeader(http.StatusBadRequest)
			return
		}
		start, errStart := strconv.ParseInt(body.StartTime, 10, 64)
		end, errEnd := strconv.ParseInt(body.EndTime, 10, 64)
		step, window := seconds(body.Step), seconds(body.QueryList[0].TimeAggregation.Window)
		if errStart != nil || errEnd != nil || step == 0 || window == 0 {
			writer.WriteHeader(http.StatusBadRequest)
			return
		}
		values := [][2]float64{}
		for at := start; at <= end; at += step {
			count := 0
			for _, point := range points {
				if point > at-window && point <= at {
					count++
				}
			}
			if count > 0 {
				values = append(values, [2]float64{float64(at * 1000), float64(count)})
			}
		}
		series := []map[string]any{}
		if len(values) > 0 {
			series = append(series, map[string]any{"name": "_result0", "columns": []string{"_time", "_value"},
				"types": []string{"float", "float"}, "group_keys": []string{}, "group_values": []string{}, "values": values})
		}
		_ = json.NewEncoder(writer).Encode(map[string]any{"series": series, "status": nil, "is_partial": false})
	}
}

// Only the period's own points are counted, as the provider evaluates the
// probe: [Start, End) for points at whole seconds. The minute before - a
// source reporting at its 56th second, the last second before the period -
// and the next period's first second are not.
func TestAPresenceProbeCountsOnlyThePeriodsOwnPoints(t *testing.T) {
	probe := presenceProbe()
	start := probe.Start
	for _, cell := range []struct {
		name    string
		points  []int64
		present bool
	}{
		{"none", nil, false},
		{"the minute before only, a source reporting at 56 s", []int64{start - 4}, false},
		{"the second before the period", []int64{start - 1}, false},
		{"the next period's first second", []int64{start + 60}, false},
		{"the period's first second", []int64{start}, true},
		{"the period's last whole second", []int64{start + 59}, true},
		{"a point each minute at 56 s", []int64{start - 4, start + 56}, true},
	} {
		server := httptest.NewServer(provider(t, cell.points))
		client, err := NewClient(server.URL, "alarmd", server.Client())
		if err != nil {
			t.Fatal(err)
		}
		answer := client.ProbePresence(context.Background(), probe)
		server.Close()
		if answer.Err != nil || answer.Present != cell.present {
			t.Errorf("%s: %+v, want present %v", cell.name, answer, cell.present)
		}
	}
}
