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
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
)

func periodRead() PeriodRead {
	return PeriodRead{TenantID: "tenant-a", SpaceScope: "bkcc__2", Timezone: "UTC", TableID: "2_bkmonitor_time_series_1.__default__",
		Metric: "probe_value", Start: 1700000040}
}

// periodServer answers every period read with answer and keeps the last body it was sent.
func periodServer(t *testing.T, answer string) (*Client, *request, *http.Header) {
	t.Helper()
	var body request
	var headers http.Header
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		headers = r.Header.Clone()
		body = request{}
		_ = json.Unmarshal(raw, &body)
		_, _ = writer.Write([]byte(answer))
	}))
	t.Cleanup(server.Close)
	client, err := NewClient(server.URL, "alarmd", server.Client())
	if err != nil {
		t.Fatal(err)
	}
	return client, &body, &headers
}

// A period read is one structured query of the metric with no function - each series keeps its labels - its value at
// each grid point the last over the second before it, from the period's start to its 59th second, a second apart, not
// aligned to the step: a point at a whole second is read at that second, once, and no grid point reads another
// period's (016 B13 section 5).
func TestAPeriodReadAsksEachSecondOfThePeriodOverTheSecondBeforeIt(t *testing.T) {
	client, body, headers := periodServer(t, `{"series":[],"status":null,"is_partial":false}`)
	client.ReadPeriod(context.Background(), periodRead(), keepAll(nil))
	if headers.Get(headerTenant) != "tenant-a" || headers.Get(headerSpace) != "bkcc__2" {
		t.Fatalf("tenant %q space %q", headers.Get(headerTenant), headers.Get(headerSpace))
	}
	if len(body.QueryList) != 1 || body.MetricMerge != "a" || body.StartTime != "1700000040" || body.EndTime != "1700000099" ||
		body.Step != "1s" || !body.NotTimeAlign || body.SpaceUID != "bkcc__2" || body.Timezone != "UTC" {
		t.Fatalf("body %+v", *body)
	}
	clause := body.QueryList[0]
	if clause.TableID != "2_bkmonitor_time_series_1.__default__" || clause.FieldName != "probe_value" || clause.ReferenceName != "a" ||
		len(clause.Functions) != 0 || len(clause.Dimensions) != 0 || clause.TimeAggregation.Function != "last_over_time" ||
		clause.TimeAggregation.Window != "1s" || len(clause.Conditions.Fields) != 0 {
		t.Fatalf("clause %+v", clause)
	}
}

// The conditions are asked as the polled read of the same item asks them (controlplane metricConditions), so the
// aggregation link matches them as it does for the polled read, and as the stream judges them: eq and neq as contains
// and ncontains of their values, which the provider matches whole; include and reg as req, exclude and nreg as nreq,
// their values as written - the provider joins them by | and the computing platform rewrites the joined text by its
// anchors - never anchored here; the groups joined by or, their conditions by and; and a piece's salts, matched
// whole, in every group.
func TestAPeriodReadAsksTheConditionsAsThePolledReadAsksThem(t *testing.T) {
	client, body, _ := periodServer(t, `{"series":[],"status":null,"is_partial":false}`)
	read := periodRead()
	read.Conditions = [][]contract.RealtimeConditionV2{
		{{Key: "host", Method: contract.RealtimeConditionEq, Values: []string{"a", "b"}},
			{Key: "pod", Method: contract.RealtimeConditionReg, Values: []string{"web-.*", "api"}}},
		{{Key: "host", Method: contract.RealtimeConditionNeq, Values: []string{"c"}},
			{Key: "zone", Method: contract.RealtimeConditionInclude, Values: []string{"8"}},
			{Key: "rack", Method: contract.RealtimeConditionExclude, Values: []string{"r1"}},
			{Key: "env", Method: contract.RealtimeConditionNreg, Values: []string{"dev|test"}}},
	}
	read.Salts = []int{0, 5}
	client.ReadPeriod(context.Background(), read, keepAll(nil))
	salt := conditionField{Field: "bk_salt", Operator: "eq", Values: []string{"0", "5"}}
	want := conditions{
		Fields: []conditionField{
			{Field: "host", Operator: "contains", Values: []string{"a", "b"}},
			{Field: "pod", Operator: "req", Values: []string{"web-.*", "api"}},
			salt,
			{Field: "host", Operator: "ncontains", Values: []string{"c"}},
			{Field: "zone", Operator: "req", Values: []string{"8"}},
			{Field: "rack", Operator: "nreq", Values: []string{"r1"}},
			{Field: "env", Operator: "nreq", Values: []string{"dev|test"}},
			salt,
		},
		Connectors: []string{"and", "and", "or", "and", "and", "and", "and"},
	}
	if got := body.QueryList[0].Conditions; !reflect.DeepEqual(got, want) {
		t.Fatalf("conditions\n got %+v\nwant %+v", got, want)
	}
	every := periodRead()
	every.Salts = []int{3}
	client.ReadPeriod(context.Background(), every, keepAll(nil))
	if got := body.QueryList[0].Conditions; !reflect.DeepEqual(got, conditions{Fields: []conditionField{
		{Field: "bk_salt", Operator: "eq", Values: []string{"3"}}}}) {
		t.Fatalf("every series of one salt: %+v", got)
	}
}

// keepAll is a sink keeping every series it is handed in kept.
func keepAll(kept *[]PeriodSeries) func(context.Context, PeriodSeries) error {
	return func(_ context.Context, series PeriodSeries) error {
		if kept != nil {
			*kept = append(*kept, series)
		}
		return nil
	}
}

// What comes back: each series' labels as stored and its points, a grid point no point fell before left out, handed to
// the sink as it is decoded; the answer whole, counted.
func TestAPeriodReadHandsOnEachSeriesOfAWholeAnswer(t *testing.T) {
	whole := `{"series":[{"name":"_result0","columns":["_time","_value"],"types":["float","float"],` +
		`"group_keys":["__name__","host","bk_salt"],"group_values":["probe_value_value","a","5"],` +
		`"values":[[1700000040000,null],[1700000074000,95.5]]}],"status":null,"is_partial":false}`
	client, _, _ := periodServer(t, whole)
	var kept []PeriodSeries
	answer := client.ReadPeriod(context.Background(), periodRead(), keepAll(&kept))
	want := []PeriodSeries{{Labels: map[string]string{"__name__": "probe_value_value", "host": "a", "bk_salt": "5"},
		Points: []PeriodPoint{{TimeMs: 1700000074000, Value: 95.5}}}}
	if answer.Err != nil || !answer.Complete || answer.Failure != "" || answer.Series != 1 || answer.Records != 2 ||
		!reflect.DeepEqual(kept, want) {
		t.Fatalf("answer %+v kept %+v, want %+v whole", answer, kept, want)
	}
}

// seriesStream is an answer of count series, each of host i and one point, written as it is read: the answer is never
// held whole on either side.
func seriesStream(count int) io.Reader {
	reader, writer := io.Pipe()
	go func() {
		_, _ = io.WriteString(writer, `{"series":[`)
		for index := 0; index < count; index++ {
			if index > 0 {
				_, _ = io.WriteString(writer, ",")
			}
			_, _ = fmt.Fprintf(writer, `{"name":"_result0","columns":["_time","_value"],"group_keys":["host","pad"],`+
				`"group_values":["h%d","%s"],"values":[[1700000074000,1]]}`, index, strings.Repeat("p", 900))
		}
		_, _ = io.WriteString(writer, `],"status":null,"is_partial":false}`)
		_ = writer.Close()
	}()
	return reader
}

// A period read is bounded as a Slot's query is, series by series (Limits), not as a whole: an answer past 64 MiB whose
// every series is in bounds reads whole, each series handed on as it is read. A series past MaxSeriesBytes, an answer
// past MaxSeries or past MaxRecords is not read on: response_limit.
func TestAPeriodReadIsBoundedSeriesBySeriesNotAsAWhole(t *testing.T) {
	const many = 75_000 // about 1 KiB each: some 73 MiB
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		_, _ = io.Copy(writer, seriesStream(many))
	}))
	t.Cleanup(server.Close)
	client, err := NewClient(server.URL, "alarmd", server.Client())
	if err != nil {
		t.Fatal(err)
	}
	handed := 0
	answer := client.ReadPeriod(context.Background(), periodRead(), func(context.Context, PeriodSeries) error {
		handed++
		return nil
	})
	if !answer.Complete || answer.Series != many || handed != many {
		t.Fatalf("an answer of %d series in bounds: %+v, %d handed on, want it whole", many, answer, handed)
	}
	for name, limits := range map[string]Limits{
		"a series past its bytes":  {MaxSeriesBytes: 512, MaxSeries: 100_000, MaxRecords: 1_000_000},
		"the answer past series":   {MaxSeriesBytes: 8 << 20, MaxSeries: 10, MaxRecords: 1_000_000},
		"the answer past records":  {MaxSeriesBytes: 8 << 20, MaxSeries: 100_000, MaxRecords: 10},
		"within every bound, kept": {MaxSeriesBytes: 8 << 20, MaxSeries: 100_000, MaxRecords: 1_000_000},
	} {
		bounded := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
			_, _ = io.Copy(writer, seriesStream(20))
		}))
		client, err := NewClientWithLimits(bounded.URL, "alarmd", bounded.Client(), limits)
		if err != nil {
			t.Fatal(err)
		}
		answer := client.ReadPeriod(context.Background(), periodRead(), keepAll(nil))
		bounded.Close()
		if within := strings.HasPrefix(name, "within"); within != answer.Complete ||
			!within && (answer.Failure != PeriodReadLimit || answer.Err == nil) {
			t.Fatalf("%s: %+v", name, answer)
		}
	}
}

// A read that did not answer whole names why, from its closed set; what it handed on before is of no answer.
func TestAPeriodReadThatDidNotAnswerWholeNamesWhy(t *testing.T) {
	for _, tc := range []struct {
		name    string
		status  int
		body    string
		failure string
	}{
		{"partial", 200, `{"series":[],"status":null,"is_partial":true}`, PeriodReadPartial},
		{"no is_partial", 200, `{"series":[],"status":null}`, PeriodReadPartial},
		{"status", 200, `{"series":[],"status":{"code":"TABLE_NOT_FOUND","message":"x"},"is_partial":false}`, PeriodReadStatus},
		{"unpaired labels", 200, `{"series":[{"columns":["_time","_value"],"group_keys":["host"],"group_values":[],"values":[]}],` +
			`"status":null,"is_partial":false}`, PeriodReadMalformed},
		{"not an answer", 200, `[1,2]`, PeriodReadMalformed},
		{"cut short", 200, `{"series":[`, PeriodReadMalformed},
		{"bad gateway", http.StatusBadGateway, ``, PeriodReadUnavailable},
		{"too many requests", http.StatusTooManyRequests, ``, PeriodReadUnavailable},
		{"bad request", http.StatusBadRequest, ``, PeriodReadRejected},
		{"gateway timeout", http.StatusGatewayTimeout, ``, PeriodReadTimeout},
	} {
		server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
			writer.WriteHeader(tc.status)
			_, _ = writer.Write([]byte(tc.body))
		}))
		client, err := NewClient(server.URL, "alarmd", server.Client())
		if err != nil {
			t.Fatal(err)
		}
		answer := client.ReadPeriod(context.Background(), periodRead(), keepAll(nil))
		server.Close()
		if answer.Complete || answer.Failure != tc.failure || answer.Err == nil {
			t.Fatalf("%s: %+v, want %s", tc.name, answer, tc.failure)
		}
		if !slices.Contains(PeriodReadFailures(), answer.Failure) {
			t.Fatalf("%s: %q is not of the closed set", tc.name, answer.Failure)
		}
	}
}

// The read's own deadline passing - before the answer begins, or while its body is read - is a timeout; the body
// breaking under it is the query service unavailable.
func TestAPeriodReadOutOfTimeIsATimeoutAndABrokenBodyIsUnavailable(t *testing.T) {
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	slow := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, r *http.Request) {
		_, _ = writer.Write([]byte(`{"series":[`))
		writer.(http.Flusher).Flush()
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(slow.Close)
	client, err := NewClient(slow.URL, "alarmd", slow.Client())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond) // fixed-wait: the read's deadline running out is the case; the server never answers
	defer cancel()
	if answer := client.ReadPeriod(ctx, periodRead(), keepAll(nil)); answer.Complete || answer.Failure != PeriodReadTimeout {
		t.Fatalf("out of time in the body: %+v", answer)
	}
	broken := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Content-Length", "4096")
		_, _ = writer.Write([]byte(`{"series":[{"name":"_result0"`))
		writer.(http.Flusher).Flush()
		connection, _, err := writer.(http.Hijacker).Hijack()
		if err == nil {
			_ = connection.Close()
		}
	}))
	t.Cleanup(broken.Close)
	client, err = NewClient(broken.URL, "alarmd", broken.Client())
	if err != nil {
		t.Fatal(err)
	}
	if answer := client.ReadPeriod(context.Background(), periodRead(), keepAll(nil)); answer.Complete || answer.Failure != PeriodReadUnavailable {
		t.Fatalf("a body broken in transport: %+v", answer)
	}
}

// A series the sink refuses ends the read: sink_refused, no series after it handed on.
func TestASeriesTheSinkRefusesEndsThePeriodRead(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		_, _ = io.Copy(writer, seriesStream(5))
	}))
	t.Cleanup(server.Close)
	client, err := NewClient(server.URL, "alarmd", server.Client())
	if err != nil {
		t.Fatal(err)
	}
	handed := 0
	answer := client.ReadPeriod(context.Background(), periodRead(), func(context.Context, PeriodSeries) error {
		handed++
		if handed == 2 {
			return errors.New("no room")
		}
		return nil
	})
	if answer.Complete || answer.Failure != PeriodReadRefused || handed != 2 || answer.Series != 1 {
		t.Fatalf("%+v after %d handed on, want refused at the second", answer, handed)
	}
}
