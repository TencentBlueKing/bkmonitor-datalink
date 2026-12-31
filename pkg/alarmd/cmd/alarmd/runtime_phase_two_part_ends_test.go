// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
)

// roundAnswer is what a storage has of a round: the hosts over the threshold,
// and whether it answers in part or not at all.
type roundAnswer struct {
	hosts      []string
	part, down bool
}

// serveRounds answers each query by the rounds its range covers. now is the
// newest round any query asked for: how the storage is, whichever round it is
// asked for. The table always has data, and says so in part.
func serveRounds(fixture *lifecycleFixture, answer func(now, round int64) roundAnswer) {
	var mu sync.Mutex
	now := int64(0)
	fixture.interceptQueries(func(writer http.ResponseWriter, request *http.Request) bool {
		body, _ := io.ReadAll(request.Body)
		request.Body = io.NopCloser(bytes.NewReader(body))
		var asked struct {
			StartTime    string `json:"start_time"`
			EndTime      string `json:"end_time"`
			NotTimeAlign bool   `json:"not_time_align"`
		}
		_ = json.Unmarshal(body, &asked)
		start, _ := strconv.ParseInt(asked.StartTime, 10, 64)
		end, _ := strconv.ParseInt(asked.EndTime, 10, 64)
		if isSourceProbe(body) {
			fmt.Fprintf(writer, `{"series":[{"name":"_result0","columns":["_time","_result"],"types":["int64","float64"],"group_keys":[],"group_values":[],"values":[[%d,7]]}],"status":null,"trace_id":"probe","is_partial":true,"result_table_id":["system.cpu"]}`, (end-1)*1000)
			return true
		}
		end = askedWindowEnd(end, asked.NotTimeAlign)
		mu.Lock()
		now = max(now, (end-fixture.base)/fixture.interval+1)
		newest := now
		mu.Unlock()
		points, part := map[string][]string{}, false
		for at := end; at-fixture.interval >= start; at -= fixture.interval {
			had := answer(newest, (at-fixture.base)/fixture.interval+1)
			if had.down {
				writer.WriteHeader(http.StatusGatewayTimeout)
				return true
			}
			part = part || had.part
			for _, host := range had.hosts {
				points[host] = append([]string{fmt.Sprintf("[%d,90]", (at-1)*1000)}, points[host]...)
			}
		}
		var series []string
		for _, host := range []string{lifecycleHostA, lifecycleHostB} {
			if len(points[host]) > 0 {
				series = append(series, `{"name":"_result0","columns":["_time","_result"],"types":["int64","float64"],"group_keys":["bk_target_cloud_id","bk_target_ip"],"group_values":["0","`+
					host+`"],"values":[`+strings.Join(points[host], ",")+`]}`)
			}
		}
		fmt.Fprintf(writer, `{"series":[%s],"status":null,"trace_id":"round","is_partial":%v,"result_table_id":["system.cpu"]}`, strings.Join(series, ","), part)
		return true
	})
}

// endOfB opens the alerts of the hosts round 1 has and runs the rounds through
// last. It is the round B's alert ended in, zero for none.
func endOfB(t *testing.T, strategy lifecycleStrategy, last int64, answer func(now, round int64) roundAnswer) int64 {
	t.Helper()
	fixture := startLifecycleFixture(t, strategy, nil)
	serveRounds(fixture, answer)
	fixture.mustAttempt(1)
	for _, host := range answer(1, 1).hosts {
		opened := fixture.thresholdEventsFor(host)
		if len(opened) != 1 || opened[0].EventKind != contract.TriggerEventAbnormal {
			t.Fatalf("round 1 sent %+v of %s, want one ABNORMAL", opened, host)
		}
		fixture.publishOpenAlert(opened[0].DedupeMD5)
	}
	for round := int64(2); round <= last; round++ {
		fixture.waitOpenAlertSetRead(round - 1)
		fixture.activeCopyPort().episodes.Pass(context.Background())
		fixture.runMinute(round)
		if len(recoveriesOf(fixture.thresholdEventsFor(lifecycleHostB))) > 0 {
			return round
		}
	}
	return 0
}

// The only series of a strategy is gone from round 3 on, its alert written to
// end on no data after three periods. The alert ends whatever came before: a
// round the storage did not answer leaves a marker, under which nothing ends,
// and a storage that answers in part for good, with nothing in the part, takes
// it down as a whole answer does.
func TestTheAlertOfAStrategyWithNothingLeftEndsOnAStorageThatAnswersInPart(t *testing.T) {
	for name, test := range map[string]struct{ down, part, beside bool }{
		"in part from round 3":                                {part: true},
		"round 2 not answered, then in part":                  {down: true, part: true},
		"round 2 not answered, then in part, another in it":   {down: true, part: true, beside: true},
		"round 2 not answered, then whole with nothing in it": {down: true},
	} {
		t.Run(name, func(t *testing.T) {
			ended := endOfB(t, lifecycleStrategy{revision: 7, noDataOff: true, statusSetter: "recovery-nodata"}, 10,
				func(now, round int64) roundAnswer {
					had := roundAnswer{part: test.part && now > 2, down: test.down && now == 2}
					switch {
					case round <= 2:
						had.hosts = []string{lifecycleHostB}
					case test.beside:
						had.hosts = []string{lifecycleHostA}
					}
					return had
				})
			if ended < 4 || ended > 7 {
				t.Errorf("B's alert ended in round %d, want one from 4 to 7", ended)
			}
		})
	}
}

// B is over the threshold in every round and left out of those from 2 to left,
// answered in part or not at all. Asked for again once the storage answers
// whole - after rounds in part the last of them alone - it has B. Missing then
// from fewer rounds than an end on no data takes, B keeps its alert: it is
// timed from the last round B came in, judged in its own time or late.
func TestAnEndOnNoDataIsTimedFromTheRoundsJudgedLate(t *testing.T) {
	for name, test := range map[string]struct {
		part, down    bool
		window        int
		left, missing int64
	}{
		"answered whole, five to recover":        {window: 5, left: 8, missing: 2},
		"in part, five to recover":               {part: true, window: 5, left: 6, missing: 2},
		"not answered, five to recover":          {down: true, window: 5, left: 8, missing: 2},
		"in part, one to recover, one missing":   {part: true, window: 1, left: 3, missing: 1},
		"in part, one to recover, two missing":   {part: true, window: 1, left: 3, missing: 2},
		"not answered, one to recover, two gone": {down: true, window: 1, left: 4, missing: 2},
	} {
		t.Run(name, func(t *testing.T) {
			strategy := lifecycleStrategy{revision: 7, noDataOff: true, statusSetter: "recovery-nodata", recoveryWindow: test.window}
			ended := endOfB(t, strategy, test.left+test.missing+3, func(now, round int64) roundAnswer {
				short := now >= 2 && now <= test.left
				had := roundAnswer{hosts: []string{lifecycleHostA}, part: short && test.part, down: short && test.down}
				if gone := round > test.left && round <= test.left+test.missing; !gone && !had.part {
					had.hosts = append(had.hosts, lifecycleHostB)
				}
				return had
			})
			if ended != 0 {
				t.Errorf("B's alert ended in round %d, B missing from the %d rounds after round %d alone; an end on no data takes %d",
					ended, test.missing, test.left, test.window+2)
			}
		})
	}
}

// B is over the threshold in rounds 2 to 4 alone, and gone from round 5 on. Its
// alert ends on no data three periods after round 4 whichever round opened it:
// its own, or the first answered whole, that judges those lost late, of rounds
// in part the last - when no round after ever has B to keep its alert by.
func TestAnAlertOpenedByARoundJudgedLateEnds(t *testing.T) {
	for name, test := range map[string]struct{ part, down bool }{
		"answered whole": {}, "in part": {part: true}, "not answered": {down: true},
	} {
		t.Run(name, func(t *testing.T) {
			fixture := startLifecycleFixture(t, lifecycleStrategy{revision: 7, noDataOff: true, statusSetter: "recovery-nodata"}, nil)
			serveRounds(fixture, func(now, round int64) roundAnswer {
				over, short := round >= 2 && round <= 4, now >= 2 && now <= 4
				had := roundAnswer{hosts: []string{lifecycleHostA}, part: short && test.part, down: short && test.down}
				if over && !had.part {
					had.hosts = append(had.hosts, lifecycleHostB)
				}
				return had
			})
			fixture.mustAttempt(1)
			fixture.publishOpenAlert(fixture.thresholdEventsFor(lifecycleHostA)[0].DedupeMD5)
			opened, ended := false, int64(0)
			for round := int64(2); round <= 12 && ended == 0; round++ {
				fixture.waitOpenAlertSetRead(round - 1)
				fixture.activeCopyPort().episodes.Pass(context.Background())
				fixture.runMinute(round)
				events := fixture.thresholdEventsFor(lifecycleHostB)
				if !opened && len(events) > 0 && events[0].EventKind == contract.TriggerEventAbnormal {
					opened = true
					fixture.publishOpenAlert(events[0].DedupeMD5)
				}
				if len(recoveriesOf(events)) > 0 {
					ended = round
				}
			}
			if !opened || ended < 7 || ended > 9 {
				t.Errorf("B's alert was opened %t and ended in round %d, want it opened and ended from 7 to 9; ends %v", opened, ended, fixture.noDataEndOutcomes())
			}
		})
	}
}

// An alert whose series is still over the threshold and only left out of what
// the storage answers, written to end on no data after three periods. Left out
// for fewer it is not ended. For more nothing tells the series from one that is
// gone: it is ended, once, and opened again, once, when it comes.
func TestAnAlertWhoseSeriesTheStorageLeavesOut(t *testing.T) {
	abnormal, recovery := string(contract.TriggerEventAbnormal), string(contract.TriggerEventRecovery)
	for name, test := range map[string]struct {
		rounds int64
		want   []string
	}{
		"for two rounds": {2, []string{abnormal}},
		"for six rounds": {6, []string{abnormal, recovery, abnormal}},
	} {
		t.Run(name, func(t *testing.T) {
			fixture := startLifecycleFixture(t, lifecycleStrategy{revision: 7, noDataOff: true, statusSetter: "recovery-nodata"}, nil)
			fixture.serve(false, 90, lifecycleHostA, lifecycleHostB)
			fixture.mustAttempt(1)
			opened := fixture.thresholdEventsFor(lifecycleHostB)
			if len(opened) != 1 || opened[0].EventKind != abnormal {
				t.Fatalf("round 1 sent B %+v, want one ABNORMAL", opened)
			}
			fixture.publishOpenAlert(opened[0].DedupeMD5)
			for round := int64(2); round <= 1+test.rounds+5; round++ {
				fixture.waitOpenAlertSetRead(round - 1)
				fixture.activeCopyPort().episodes.Pass(context.Background())
				fixture.serve(true, 90, lifecycleHostA)
				if round > 1+test.rounds {
					fixture.serve(false, 90, lifecycleHostA, lifecycleHostB)
				}
				fixture.mustAttempt(round)
			}
			var told []string
			for _, event := range fixture.thresholdEventsFor(lifecycleHostB) {
				if len(told) == 0 || told[len(told)-1] != string(event.EventKind) {
					told = append(told, string(event.EventKind))
				}
			}
			if !slices.Equal(told, test.want) {
				t.Errorf("B, over the threshold throughout and left out of %d rounds, was told %v, want %v", test.rounds, told, test.want)
			}
		})
	}
}
