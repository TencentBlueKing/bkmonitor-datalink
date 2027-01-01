// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2025 Tencent. All rights reserved.
// Licensed under the MIT License.

package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/access"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/fleet"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
)

// sampleLimitAnswer is what UQ answers, with status 400, when the storage
// refuses a query past -search.maxSamplesPerQuery: VictoriaMetrics' own
// sentence, behind the prefixes the layers in front of it put there. Taken
// from a deployment, its addresses replaced.
const sampleLimitAnswer = `{"trace_id":"4bf92f3577b34da6a3ce929d0e0e4736","error":"查询异常 VictoriaMetrics服务端samples超限，请减少查询的时间范围: ` +
	`error occured during search: cannot fetch query results from vmstorage nodes: cannot perform search on vmstorage ` +
	`vmstorage-3.vm.svc.example.test.:8401: cannot execute funcName=\"search_v7\" on vmstorage \"192.0.2.6:8401\": ` +
	`cannot process MetricBlock #12372: cannot select more than -search.maxSamplesPerQuery=1000000000 samples; possible solutions: ` +
	`increase the -search.maxSamplesPerQuery; reduce time range for the query; ` +
	`use more specific label filters in order to select fewer series"}`

// A year-on-year strategy whose own window is read and whose window a week
// back is refused by the storage for the samples it would read. The strategy
// is not decided, and that is told as what it is: the read's failure carries
// the class, the query is counted a sample limit and not one more refusal,
// and the fleet's row says the strategy's query is past the storage's limit.
func TestAHistoryReadPastTheStoragesSampleLimitIsNamedAsThat(t *testing.T) {
	const week = 7 * 24 * 3600
	fixture := startLifecycleFixture(t, lifecycleStrategy{revision: 7, noDataOff: true, edit: func(item map[string]any) {
		item["algorithms"] = []any{map[string]any{"level": 1, "type": "SimpleYearRound", "config": map[string]any{"floor": 50, "ceil": nil}}}
	}}, nil)
	fixture.serve(false, 5, lifecycleHostA)
	var refused atomic.Int64
	fixture.interceptQueries(func(writer http.ResponseWriter, request *http.Request) bool {
		if queryEnd(t, request) > fixture.clock.Load()/1000-week/2 {
			return false
		}
		refused.Add(1)
		writer.WriteHeader(http.StatusBadRequest)
		_, _ = writer.Write([]byte(sampleLimitAnswer))
		return true
	})

	for round := int64(1); round <= fleet.DefaultDegradedRounds+1; round++ {
		fixture.mustAttempt(round)
	}
	if refused.Load() == 0 {
		t.Fatal("setup: the window a week back was never asked for")
	}
	if events := fixture.thresholdEventsFor(lifecycleHostA); len(events) != 0 {
		t.Fatalf("a series was decided against a week it could not read: %+v", events)
	}

	var failures []observability.QueryFailureFacts
	fixture.observationsMu.Lock()
	for _, observation := range fixture.observations {
		if observation.QueryFailure != nil && observation.QueryFailure.HTTPStatus == http.StatusBadRequest {
			failures = append(failures, *observation.QueryFailure)
		}
	}
	fixture.observationsMu.Unlock()
	if len(failures) == 0 {
		t.Fatal("no observation carries the refused read")
	}
	for _, failure := range failures {
		if failure.Rejection == nil || failure.Rejection.Class != execution.RejectionClassVMSampleLimit {
			t.Fatalf("the refused read is filed %+v, want the class %s", failure.Rejection, execution.RejectionClassVMSampleLimit)
		}
	}

	counted := fixture.bundle.dependencies.Recorder.FlowCounters().QueryFailures
	if counted[access.QueryFailureSampleLimit] != uint64(refused.Load()) || counted[access.QueryFailureRefused] != 0 {
		t.Errorf("query failures counted %v, want %d under %s and none under %s",
			counted, refused.Load(), access.QueryFailureSampleLimit, access.QueryFailureRefused)
	}

	recorder := fixture.bundle.dependencies.Recorder
	for _, class := range execution.QueryRefusals {
		want := float64(0)
		if class == execution.RejectionClassVMSampleLimit {
			want = float64(refused.Load())
		}
		if got := counterValue(t, recorder, "alarmd_access_query_refusal_total", map[string]string{"class": class}); got != want {
			t.Errorf("refusals counted for %s = %v, want %v", class, got, want)
		}
	}

	rows := fixture.tracker.Anomalies()
	fleet.Attribute(rows, time.UnixMilli(fixture.clock.Load()))
	if len(rows) != 1 || rows[0].Finding.Check != fleet.CheckPlanUnevaluable {
		t.Fatalf("rows = %+v, want the one Query Group under %s", rows, fleet.CheckPlanUnevaluable)
	}
	if failure := rows[0].Failure; failure == nil || failure.Rejection == nil || failure.Rejection.Class != execution.RejectionClassVMSampleLimit ||
		strings.Contains(failure.Text, "vmstorage") {
		t.Fatalf("the row's failure = %+v, want the class and none of the provider's words", failure)
	}
}

// A year-on-year strategy whose week back was refused for two rounds and is
// read again. Its window is short of those two minutes until they slide out,
// and they are told as minutes not read whole for the refusal: the primary
// had the series in both, so its absence is no reading of them.
func TestMinutesWhoseHistoryWasRefusedAreNotTheSeriesAbsence(t *testing.T) {
	const week, firstRefused, lastRefused = 7 * 24 * 3600, 8, 9
	fixture := startLifecycleFixture(t, lifecycleStrategy{revision: 7, noDataOff: true, checkWindow: 5, edit: func(item map[string]any) {
		item["algorithms"] = []any{map[string]any{"level": 1, "type": "SimpleYearRound", "config": map[string]any{"floor": 50, "ceil": nil}}}
	}}, nil)
	fixture.serve(false, 5, lifecycleHostA)
	var refusing atomic.Bool
	fixture.interceptQueries(func(writer http.ResponseWriter, request *http.Request) bool {
		if !refusing.Load() || queryEnd(t, request) > fixture.clock.Load()/1000-week/2 {
			return false
		}
		writer.WriteHeader(http.StatusBadRequest)
		_, _ = writer.Write([]byte(sampleLimitAnswer))
		return true
	})
	for round := int64(1); round <= lastRefused+1; round++ {
		refusing.Store(round >= firstRefused && round <= lastRefused)
		fixture.mustAttempt(round)
	}
	rows := fixture.tracker.Anomalies()
	if len(rows) != 1 || rows[0].Coverage == nil || len(rows[0].Coverage.Windows) != 1 {
		t.Fatalf("rows = %+v, want the one Query Group with its one short window", rows)
	}
	window := rows[0].Coverage.Windows[0]
	if len(window.Holes) != 2 || window.Verdict != fleet.VerdictInputIncomplete {
		t.Fatalf("window = %+v, want the two refused minutes and the verdict %s", window, fleet.VerdictInputIncomplete)
	}
	for _, hole := range window.Holes {
		if hole.Cause != fleet.HoleInputIncomplete || hole.Reason != "QUERY_REJECTED" {
			t.Errorf("the refused minute %s is %s for %q, want %s for QUERY_REJECTED", hole.At, hole.Cause, hole.Reason, fleet.HoleInputIncomplete)
		}
	}
}

// queryEnd is a query's end_time in seconds, its body left to be read again.
func queryEnd(t *testing.T, request *http.Request) int64 {
	body, err := io.ReadAll(request.Body)
	if err != nil {
		t.Errorf("read a query: %v", err)
	}
	request.Body = io.NopCloser(bytes.NewReader(body))
	var asked struct {
		EndTime string `json:"end_time"`
	}
	if err := json.Unmarshal(body, &asked); err != nil {
		t.Errorf("query %s: %v", body, err)
	}
	end, err := strconv.ParseInt(asked.EndTime, 10, 64)
	if err != nil {
		t.Errorf("end_time %q: %v", asked.EndTime, err)
	}
	if end > 1_000_000_000_000 {
		end /= 1000
	}
	return end
}
