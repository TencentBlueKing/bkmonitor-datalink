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
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

const (
	earlierMetricConfig  = `{"data_source_label":"bk_monitor","data_type_label":"time_series","metric_field":"usage","result_table_id":"system.cpu","agg_method":"AVG","agg_interval":60,"agg_dimension":["target"],"agg_condition":[],"alias":"a"}`
	earlierEventConfig   = `{"data_source_label":"custom","data_type_label":"event","result_table_id":"k8s_event","custom_event_name":"OOMKilled","agg_interval":60,"alias":"a","agg_dimension":["target"],"agg_condition":[]}`
	earlierLogConfig     = `{"data_source_label":"bk_log_search","data_type_label":"log","index_set_id":"71","query_string":"error","agg_interval":60,"alias":"a","agg_dimension":["target"]}`
	earlierLogOneConfig  = `{"data_source_label":"bk_log_search","data_type_label":"log","index_set_id":"71","query_string":"error","agg_interval":60,"alias":"a","agg_dimension":[]}`
	earlierLogMaxConfig  = `{"data_source_label":"bk_log_search","data_type_label":"time_series","index_set_id":"71","metric_field":"latency","agg_method":"MAX","agg_interval":60,"alias":"a","agg_dimension":["target"]}`
	earlierEvaluation    = int64(1_700_124_000)
	earlierPointsPerSpec = 3
)

// earlierStore answers /query/ts as the storages do: a point of a series for
// every step it has one, and, where fill is set, a zero for every other step
// of a series with a point anywhere in the range asked for, or of the one
// series of a query of no groups whatever it has (unify-query
// tsdb/elasticsearch/format.go: MinDocCount(0) with ExtendedBounds). At most
// cap series.
type earlierStore struct {
	points map[string]map[int64]string
	fill   bool
	one    bool
	cap    int
	shared bool
	asked  []string
}

func (store *earlierStore) serve(t *testing.T) *Client {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		body, _ := io.ReadAll(request.Body)
		var asked struct {
			Start string `json:"start_time"`
			End   string `json:"end_time"`
		}
		_ = json.Unmarshal(body, &asked)
		store.asked = append(store.asked, asked.Start)
		start, _ := strconv.ParseInt(asked.Start, 10, 64)
		end, _ := strconv.ParseInt(asked.End, 10, 64)
		series := []responseSeries{}
		for index := range len(store.points) {
			name := fmt.Sprintf("t%03d", index)
			points, any := store.points[name], store.one
			values := [][]json.RawMessage{}
			for at := start - start%60; at <= end; at += 60 {
				value, found := points[at]
				any = any || found
				if !found && !store.fill {
					continue
				}
				if !found {
					value = "0"
				}
				values = append(values, []json.RawMessage{json.RawMessage(strconv.FormatInt(at*1000, 10)), json.RawMessage(value)})
			}
			if !any || store.cap > 0 && len(series) == store.cap {
				continue
			}
			series = append(series, responseSeries{Columns: []string{"_time", "_value"}, Types: []string{"float", "float"},
				GroupKeys: []string{"target"}, GroupValues: []json.RawMessage{json.RawMessage(strconv.Quote(name))}, Values: values})
		}
		if store.shared {
			writer.Header().Set("Content-Type", SharedSchemaMediaType)
			_, _ = io.WriteString(writer, sharedTestBody(t, series, map[string]any{"is_partial": false}))
			return
		}
		writer.Header().Set("Content-Type", "application/json")
		encoded, _ := json.Marshal(map[string]any{"series": series, "is_partial": false})
		_, _ = writer.Write(encoded)
	}))
	t.Cleanup(server.Close)
	client, err := NewClient(server.URL, "alarmd", server.Client())
	if err != nil {
		t.Fatal(err)
	}
	return client.WithNow(func() time.Time { return time.Unix(earlierEvaluation+30, 0) })
}

// earlierSpec is the query of config at the round rounds before the Slot,
// its window earlierPointsPerSpec points and read a point ahead of it.
func earlierSpec(t *testing.T, config string, rounds int64) execution.PhysicalQuerySpec {
	t.Helper()
	spec := compiledSpec(t, config)
	end := earlierEvaluation - rounds*60
	accepted := execution.QueryWindow{Start: end - earlierPointsPerSpec*60, End: end}
	spec, err := execution.BuildPhysicalQuerySpec(execution.PhysicalQuerySpec{PlanFacts: spec.PlanFacts, LogicalWindow: accepted,
		ProviderRange: execution.QueryWindow{Start: accepted.Start - 60, End: end}, AcceptedRange: accepted, RequiredColumns: spec.RequiredColumns})
	if err != nil {
		t.Fatal(err)
	}
	return spec
}

func earlierAttempt(spec execution.PhysicalQuerySpec) execution.QueryAttempt {
	return execution.QueryAttempt{Spec: spec, Slot: execution.SlotIdentity{QueryGroup: "group", EvaluationTime: execution.EvaluationTime(earlierEvaluation)},
		Operation: execution.OperationNormal, AttemptNo: 1, DeadlineUnixMilli: time.Now().Add(time.Hour).UnixMilli()}
}

// earlierSharesSink takes a query's own series and its rounds' shares.
type earlierSharesSink struct {
	collectingSink
	shares []*earlierCollector
}

func (sink *earlierSharesSink) EarlierSink(round int) execution.EarlierSink {
	for len(sink.shares) <= round {
		sink.shares = append(sink.shares, &earlierCollector{})
	}
	return sink.shares[round]
}

// earlierCollector keeps a round's share as a KeptRead does.
type earlierCollector struct {
	collectingSink
	begun      int
	completion *execution.ProviderCompletion
}

func (sink *earlierCollector) BeginEarlier() { sink.batches, sink.completion = nil, nil; sink.begun++ }

func (sink *earlierCollector) CompleteEarlier(completion execution.ProviderCompletion) {
	sink.completion = &completion
}

// answered is what a read handed on, by series: every record's time and
// value, and how the read completed. How many points it let go is not in it:
// a round's share ends where its range does, and an answer to the round's own
// query may hold the point at its end, which no window of it accepts.
func answered(t *testing.T, batches []execution.ProviderSeriesBatch, completion execution.ProviderCompletion) map[string]string {
	t.Helper()
	read := map[string]string{"completed": fmt.Sprintf("%s %s of %s: %d series %d records %s", completion.Completeness, completion.DataState,
		completion.PhysicalQuery, completion.Delivery.Series, completion.Delivery.Records, completion.Delivery.Digest)}
	for _, batch := range batches {
		var points strings.Builder
		record, _ := batch.Dataset.Record(0)
		for _, record := range batch.Dataset.Records() {
			fmt.Fprintf(&points, "%d=%s %s;", record.SourceTime, record.Values["value"], record.RecordID)
		}
		key := string(record.Dimensions()["target"])
		if _, again := read[key]; again {
			t.Fatalf("series %s was handed on twice", key)
		}
		read[key] = string(batch.PhysicalQuery) + " " + points.String()
	}
	return read
}

// A query asked from earlier hands on, for its own range and for each missed
// round's, what a query of that range alone does (018 section 11, 5 and 16):
// the same series, the same points and the same completion, whichever source
// answers and however it fills the range. The store is made up afresh each
// time: series with points in some rounds and not in others.
func TestAQueryAskedFromEarlierAnswersEachRoundAsOneAskedAlone(t *testing.T) {
	for _, test := range []struct {
		name, config string
		fill, shared bool
	}{
		{"a metric", earlierMetricConfig, false, false},
		{"a metric in the shared format", earlierMetricConfig, false, true},
		{"an event count", earlierEventConfig, true, false},
		{"a log count", earlierLogConfig, true, false},
		{"a log count of no groups", earlierLogOneConfig, true, false},
		{"a most over a log field", earlierLogMaxConfig, false, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			own := earlierSpec(t, test.config, 0)
			shape, ok := execution.ShapeAskedFromEarlier(own.PlanFacts)
			if !ok {
				t.Fatal("the query is not asked from earlier at all")
			}
			for seed := range int64(40) {
				random := rand.New(rand.NewSource(seed))
				store := &earlierStore{points: map[string]map[int64]string{}, fill: test.fill, shared: test.shared,
					one: test.config == earlierLogOneConfig}
				series := 1 + random.Intn(40)
				if test.config == earlierLogOneConfig {
					series = 1
				}
				for index := range series {
					points := map[int64]string{}
					from, length := random.Intn(12), 1+random.Intn(8)
					for back := from; back < from+length; back++ {
						if random.Intn(4) > 0 {
							value := strconv.Itoa(1 + random.Intn(9))
							if !test.fill && random.Intn(4) == 0 {
								value = "0"
							}
							points[earlierEvaluation-int64(back)*60] = value
						}
					}
					store.points[fmt.Sprintf("t%03d", index)] = points
				}
				client := store.serve(t)
				alone := func(spec execution.PhysicalQuerySpec) map[string]string {
					sink := &collectingSink{}
					completion, err := client.Execute(context.Background(), earlierAttempt(spec), sink)
					if err != nil {
						t.Fatal(err)
					}
					return answered(t, sink.batches, completion)
				}
				rounds := []int64{4, 3, 1}
				attempt := earlierAttempt(own)
				attempt.Earlier = &execution.EarlierReads{Shape: shape}
				for _, back := range rounds {
					attempt.Earlier.Reads = append(attempt.Earlier.Reads, earlierSpec(t, test.config, back))
				}
				sink := &earlierSharesSink{}
				completion, err := client.Execute(context.Background(), attempt, sink)
				if err != nil {
					t.Fatal(err)
				}
				if len(store.asked) != 1 || store.asked[0] != strconv.FormatInt(own.ProviderRange.Start-4*60, 10) {
					t.Fatalf("asked from %v, want one request from the first round's start", store.asked)
				}
				same := func(round string, got, want map[string]string) {
					if test.fill && test.config != earlierLogOneConfig {
						// A group whose only event is at the end asked for, the
						// next round's, comes back in zeros: not judged when
						// asked from earlier.
						for key, points := range want {
							if _, found := got[key]; !found && !strings.Contains(strings.ReplaceAll(points, "=0 ", ""), "=") {
								delete(want, key)
								delete(want, "completed")
								delete(got, "completed")
							}
						}
					}
					if !reflect.DeepEqual(got, want) {
						t.Fatalf("seed %d, %s:\n got %v\nwant %v", seed, round, got, want)
					}
				}
				got, want := answered(t, sink.batches, completion), alone(own)
				same("its own range", got, want)
				for index, back := range rounds {
					if sink.shares[index].completion == nil {
						t.Fatalf("seed %d: the round %d before was not completed", seed, back)
					}
					same(fmt.Sprintf("the round %d before", back), answered(t, sink.shares[index].batches, *sink.shares[index].completion), alone(earlierSpec(t, test.config, back)))
				}
			}
		})
	}
}

// A grouped query of a source that answers only so many groups is refused
// when, asked from earlier, it comes back with that many (018 section 5): the
// groups of its own range may be among the ones left out. One fewer, and one
// asked alone, are answered.
func TestAnAnswerAtItsSourcesGroupCapIsRefusedWhenAskedFromEarlier(t *testing.T) {
	store := &earlierStore{points: map[string]map[int64]string{}, fill: true, cap: 10}
	for index := range 12 {
		at := earlierEvaluation - 60
		if index < 6 {
			at -= 5 * 60
		}
		store.points[fmt.Sprintf("t%03d", index)] = map[int64]string{at: "1"}
	}
	client := store.serve(t)
	own := earlierSpec(t, earlierLogConfig, 0)
	for _, test := range []struct {
		groupCap uint64
		earlier  bool
		refused  bool
	}{{10, true, true}, {11, true, false}, {10, false, false}} {
		attempt := earlierAttempt(own)
		sink := &earlierSharesSink{}
		share := sink.EarlierSink(0).(*earlierCollector)
		if test.earlier {
			attempt.Earlier = &execution.EarlierReads{Shape: execution.EarlierShape{GroupCap: test.groupCap, ZeroFilledGroups: true},
				Reads: []execution.PhysicalQuerySpec{earlierSpec(t, earlierLogConfig, 5)}}
		}
		completion, err := client.Execute(context.Background(), attempt, sink)
		if err != nil {
			t.Fatal(err)
		}
		if refused := completion.Completeness == execution.CompletenessUnavailable; refused != test.refused || test.earlier && refused != (share.completion == nil) {
			t.Errorf("cap %d, asked from earlier %t: completed %s with the round's share %v, want refused %t",
				test.groupCap, test.earlier, completion.Completeness, share.completion, test.refused)
		}
		if test.refused {
			failed := completion.RouteFacts.Attempts[0]
			if failed.Detail != execution.ResponseRouteDetail(execution.ResponseFailureLimitEarlierGroups) || execution.TransientAttempt(failed) {
				t.Errorf("refused as %q (worth asking again %t), want the group cap by name", failed.Detail, execution.TransientAttempt(failed))
			}
		}
	}
}

// A share that does not read as an answer of its round fails alone: the
// query's own range is answered as when asked alone.
func TestAShareThatDoesNotReadLeavesTheQuerysOwnAnswer(t *testing.T) {
	for name, rows := range map[string]string{
		"the round's points out of order": fmt.Sprintf(`[%d000,1],[%d000,2],[%d000,3]`, earlierEvaluation-300-60, earlierEvaluation-300-120, earlierEvaluation-60),
		"a point of the round twice":      fmt.Sprintf(`[%d000,1],[%d000,2],[%d000,3]`, earlierEvaluation-300-60, earlierEvaluation-300-60, earlierEvaluation-60),
		"in order":                        fmt.Sprintf(`[%d000,1],[%d000,2],[%d000,3]`, earlierEvaluation-300-120, earlierEvaluation-300-60, earlierEvaluation-60),
	} {
		client, _ := headerServer(t, http.StatusOK, `{"series":[{"columns":["_time","_value"],"types":["float","float"],"group_keys":["target"],"group_values":["a"],"values":[`+rows+`]}],"is_partial":false}`)
		attempt, sink := earlierAttempt(earlierSpec(t, earlierMetricConfig, 0)), &earlierSharesSink{}
		attempt.Earlier = &execution.EarlierReads{Reads: []execution.PhysicalQuerySpec{earlierSpec(t, earlierMetricConfig, 5)}}
		completion, err := client.Execute(context.Background(), attempt, sink)
		if err != nil || completion.Completeness != execution.CompletenessFull || completion.Delivery.Records != 1 || len(sink.batches) != 1 {
			t.Fatalf("%s: its own range is %s with %+v (%v), want its one point", name, completion.Completeness, completion.Delivery, err)
		}
		if completed := sink.shares[0].completion != nil; completed != (name == "in order") {
			t.Fatalf("%s: the round's share was completed %t", name, completed)
		}
	}
	attempt := earlierAttempt(earlierSpec(t, earlierMetricConfig, 0))
	attempt.Earlier = &execution.EarlierReads{Reads: []execution.PhysicalQuerySpec{earlierSpec(t, earlierMetricConfig, 5)}}
	client, _ := headerServer(t, http.StatusOK, `{"series":[],"is_partial":false}`)
	if _, err := client.Execute(context.Background(), attempt, &collectingSink{}); err == nil {
		t.Fatal("a sink that takes no shares was given a query asked from earlier")
	}
}

// A query whose carried APM application splits a series is asked again
// without it, and each share starts over with it.
func TestAShareStartsOverWhenTheQueryIsAskedAgain(t *testing.T) {
	server, asked := apmServer(t, apmSeries("one", "7")+","+apmSeries("two", "8"), apmSeries("", "7"))
	client, err := NewClient(server.URL, "alarmd", server.Client())
	if err != nil {
		t.Fatal(err)
	}
	spec := compiledSpec(t, apmConfig)
	window := func(start, end int64) execution.PhysicalQuerySpec {
		span := execution.QueryWindow{Start: start, End: end}
		built, err := execution.BuildPhysicalQuerySpec(execution.PhysicalQuerySpec{PlanFacts: spec.PlanFacts, LogicalWindow: span,
			ProviderRange: span, AcceptedRange: span, RequiredColumns: spec.RequiredColumns})
		if err != nil {
			t.Fatal(err)
		}
		return built
	}
	// The point the server answers is the missed round's, not the Slot's.
	attempt, sink := earlierAttempt(window(1_700_123_520, 1_700_123_580)), &earlierSharesSink{}
	attempt.Earlier = &execution.EarlierReads{Reads: []execution.PhysicalQuerySpec{window(1_700_123_460, 1_700_123_520)}}
	if _, err := client.Execute(context.Background(), attempt, sink); err != nil {
		t.Fatal(err)
	}
	share := sink.shares[0]
	if len(*asked) != 2 || (*asked)[1] || share.begun != 2 || len(share.batches) != 1 || len(sink.batches) != 0 || share.completion == nil {
		t.Fatalf("asked %v, the share begun %d times with %d series and the query's own %d, want it asked again without the application and one series",
			*asked, share.begun, len(share.batches), len(sink.batches))
	}
}
