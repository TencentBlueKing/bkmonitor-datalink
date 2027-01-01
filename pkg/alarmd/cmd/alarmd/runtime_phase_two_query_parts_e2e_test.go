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
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/go-redis/redis/v8"

	accessuq "github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/access/uq"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/config"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// rankedWorld is a strategy of the three highest hosts whose storage reads
// points at most, a host's value at a minute being one, for a query of a Slot.
type rankedWorld struct {
	hosts map[string]func(slot int64) float64
	most  func(slot int64) int
	end   int64
	// restarts has another worker take the Query Group over, new to it, at
	// that Slot.
	restarts int64
	// silent has the storage not answer in time what it would refuse.
	silent bool
}

// rankedQuery is one query of the strategy as the storage was asked it: for
// the Slots first to last, of every host or a part of them, and whether it was
// refused.
type rankedQuery struct {
	first, last    int64
	whole, refused bool
}

// serve is the query service: the highest three of the hosts a query's
// conditions take, at each of its minutes, or the refusal of one that takes
// more points than it may.
func (world rankedWorld) serve(t *testing.T, origin *atomic.Int64) (string, func() []rankedQuery) {
	t.Helper()
	names := make([]string, 0, len(world.hosts))
	for name := range world.hosts {
		names = append(names, name)
	}
	sort.Strings(names)
	var mu sync.Mutex
	var asked []rankedQuery
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		body, _ := io.ReadAll(request.Body)
		writer.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(request.URL.Path, "/tag_values") {
			_ = json.NewEncoder(writer).Encode(map[string]any{"values": map[string][]string{"host": names}})
			return
		}
		var payload struct {
			QueryList []struct {
				Conditions struct {
					Fields []struct {
						Field    string   `json:"field_name"`
						Operator string   `json:"op"`
						Values   []string `json:"value"`
					} `json:"field_list"`
				} `json:"conditions"`
			} `json:"query_list"`
			Start string `json:"start_time"`
			End   string `json:"end_time"`
		}
		_ = json.Unmarshal(body, &payload)
		start, _ := strconv.ParseInt(payload.Start, 10, 64)
		end, _ := strconv.ParseInt(payload.End, 10, 64)
		end = askedWindowEnd(end, false)
		first := (start + 59) / 60 * 60
		slotOf := func(minute int64) int64 { return (minute + 60 - origin.Load()) / 60 }
		ranks, taken := strings.Contains(string(body), "topk"), slices.Clone(names)
		if len(payload.QueryList) == 0 {
			http.Error(writer, "no query", http.StatusBadRequest)
			return
		}
		conditions := payload.QueryList[0].Conditions.Fields
		for _, condition := range conditions {
			pattern := regexp.MustCompile(condition.Values[0])
			taken = slices.DeleteFunc(taken, func(name string) bool { return pattern.MatchString(name) != (condition.Operator == "req") })
		}
		query := rankedQuery{first: slotOf(first), last: slotOf((end - 1) / 60 * 60), whole: len(conditions) == 0}
		// The fixture's own Slots, before the case's, are read whole.
		counts := ranks && origin.Load() != 0
		query.refused = counts && int64(len(taken))*(query.last-query.first+1) > int64(world.most(slotOf((end-1)/60*60)))
		if counts {
			mu.Lock()
			asked = append(asked, query)
			mu.Unlock()
		}
		if query.refused && world.silent {
			writer.WriteHeader(http.StatusGatewayTimeout)
			return
		}
		if query.refused {
			writer.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(writer, `{"error":"cannot select more than -search.maxSamplesPerQuery=1000000000 samples; possible solutions: to reduce time range"}`)
			return
		}
		points := map[string][]string{}
		for minute := first; minute < end; minute += 60 {
			slot, highest := slotOf(minute), slices.Clone(taken)
			slices.SortFunc(highest, func(one, other string) int {
				if a, b := world.hosts[one](slot), world.hosts[other](slot); a != b {
					return map[bool]int{true: -1, false: 1}[a > b]
				}
				return strings.Compare(one, other)
			})
			if ranks {
				highest = highest[:min(3, len(highest))]
			}
			for _, name := range highest {
				points[name] = append(points[name], fmt.Sprintf("[%d,%v]", minute*1000, world.hosts[name](slot)))
			}
		}
		var series []string
		for _, name := range names {
			if len(points[name]) > 0 {
				series = append(series, `{"name":"_result0","columns":["_time","_result"],"types":["int64","float64"],"group_keys":["host"],"group_values":["`+
					name+`"],"values":[`+strings.Join(points[name], ",")+`]}`)
			}
		}
		_, _ = io.WriteString(writer, `{"series":[`+strings.Join(series, ",")+`],"status":null,"trace_id":"ranked","is_partial":false,"result_table_id":["system.cpu"]}`)
	}))
	t.Cleanup(server.Close)
	return server.URL, func() []rankedQuery {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(asked)
	}
}

// run runs the Slots 1 to end and returns what was said of the hosts, how each
// Slot ended, and what the storage was asked.
func (world rankedWorld) run(t *testing.T) (said []string, endings map[int64]string, asked []rankedQuery) {
	t.Helper()
	origin := &atomic.Int64{}
	url, queries := world.serve(t, origin)
	fixture := startTwoWorkerFixtureWith(t, func(cfg *config.Config) { cfg.PhaseTwo.Access.UQEndpoint = url },
		func(ctx context.Context, client *redis.Client, _ config.Config) {
			installSharedGroup(t, ctx, client, map[int64][]byte{1001: sharedGroupStrategy(t, 1001, 1725000000, func(strategy map[string]any) {
				strategy["items"].([]any)[0].(map[string]any)["query_configs"].([]any)[0].(map[string]any)["functions"] =
					[]any{map[string]any{"id": "topk", "params": []any{map[string]any{"id": "k", "value": 3}}}}
			})})
		}, 1)
	origin.Store(fixture.base)
	group, holder := fixture.queryGroup, fixture.a
	endings = map[int64]string{}
	for slot := int64(1); slot <= world.end; slot++ {
		if world.restarts == slot {
			fixture.placement.pin(fixture.b.id, group)
			fixture.reconcile("the takeover", func() bool { return fixture.b.holds()[group] && settledRunner(t, fixture.b.bundle, group) != nil })
			holder = fixture.b
		}
		endings[slot] = fixture.runMinute(holder, group, execution.EvaluationTime(fixture.base+slot*60))
		// A query refused has its values listed beside the rounds, a minute
		// apart in production and not at all here.
		accessuq.AwaitPartsBesideForTest()
	}
	var events []contract.TriggerEventV1
	for _, worker := range []*workerOfTwo{fixture.a, fixture.b} {
		events = append(events, worker.events.snapshot()...)
		if held := worker.bundle.dependencies.Flights.QueryPermitOccupancy(); held.LookbackInflight != 0 || held.MissedInflight != 0 {
			t.Errorf("%s holds permits with nothing being read: %+v", worker.id, held)
		}
	}
	return saidEvents(t, fixture.base, events), endings, queries()
}

// rankedHosts is count hosts under the threshold, each a little higher than
// the one before it, named by name, but for those that burst.
func rankedHosts(count int, name func(int) string, bursts map[int]func(int64) float64) map[string]func(int64) float64 {
	hosts := map[string]func(int64) float64{}
	for index := range count {
		hosts[name(index)] = func(int64) float64 { return float64(index) / 1000 }
		if burst := bursts[index]; burst != nil {
			hosts[name(index)] = burst
		}
	}
	return hosts
}

// A strategy of the three highest hosts, of more than its storage reads in one
// query, is judged as one whose storage reads any number: from its second
// round on, the first being judged late by it, and so after another worker
// takes it over, which reads it in parts from its own first round. The storage
// is asked for all the hosts once. One that does not answer in time rather than
// refuse is asked for them twice, and once more beside the first round read in
// parts, to know that it was not slow in those two alone.
func TestTheHighestOfMoreThanTheStorageReadsAreJudgedInParts(t *testing.T) {
	hosts := rankedHosts(40, func(index int) string { return fmt.Sprintf("host-%02d", index) },
		map[int]func(int64) float64{7: abnormalAt(1, 2, 6), 31: abnormalAt(5, 6, 9)})
	const end = 10
	unlimited := func(int64) int { return 1 << 30 }
	want, _, _ := rankedWorld{hosts: hosts, most: unlimited, end: end}.run(t)
	if len(want) == 0 {
		t.Fatal("the storage that reads any number raised nothing: the case tests nothing")
	}
	for name, test := range map[string]struct {
		restarts int64
		silent   bool
		// refused is the Slots every host is asked for in, the first judged in
		// parts among them (beside it), and lost those of them not judged.
		refused, lost []int64
	}{
		"one worker":                    {refused: []int64{1, 2}, lost: []int64{1}},
		"taken over at the fifth round": {restarts: 5, refused: []int64{1, 2}, lost: []int64{1}},
		"not answered":                  {silent: true, refused: []int64{1, 2, 3}, lost: []int64{1, 2}},
		"not answered, taken over at the fifth round":    {restarts: 5, silent: true, refused: []int64{1, 2, 3}, lost: []int64{1, 2}},
		"not answered, taken over before it is in parts": {restarts: 2, silent: true, refused: []int64{1, 2, 3, 4}, lost: []int64{1, 2, 3}},
	} {
		t.Run(name, func(t *testing.T) {
			said, endings, asked := rankedWorld{hosts: hosts, most: func(int64) int { return 15 }, end: end, restarts: test.restarts, silent: test.silent}.run(t)
			if !reflect.DeepEqual(said, want) {
				t.Errorf("read in parts:\n%s\nwant what one read of them all says:\n%s", strings.Join(said, "\n"), strings.Join(want, "\n"))
			}
			var refused []int64
			for _, query := range asked {
				if query.whole || query.refused {
					refused = append(refused, query.last)
				}
			}
			if !slices.Equal(refused, test.refused) {
				t.Errorf("the storage was asked for every host, or refused a query, in the Slots %v, want %v; endings %v", refused, test.refused, endings)
			}
			for slot := int64(1); slot <= end; slot++ {
				if lost := slices.Contains(test.lost, slot); (endings[slot] == fullEnding) == lost {
					t.Errorf("Slot %d ended %q, refused %t", slot, endings[slot], lost)
				}
			}
		})
	}
}

// Nine in ten hosts named with one ending: the part of theirs is refused too,
// and the third round is judged.
func TestTheHighestOfHostsNamedAlikeAreJudgedByTheThirdRound(t *testing.T) {
	name := func(index int) string {
		if index%10 == 0 {
			return fmt.Sprintf("host-%02d", index)
		}
		return fmt.Sprintf("host-%02d-x", index)
	}
	hosts := rankedHosts(40, name, map[int]func(int64) float64{7: abnormalAt(1, 3, 5)})
	want, _, _ := rankedWorld{hosts: hosts, most: func(int64) int { return 1 << 30 }, end: 6}.run(t)
	said, endings, asked := rankedWorld{hosts: hosts, most: func(int64) int { return 15 }, end: 6}.run(t)
	if len(want) == 0 || !reflect.DeepEqual(said, want) {
		t.Errorf("read in parts:\n%s\nwant what one read of them all says:\n%s", strings.Join(said, "\n"), strings.Join(want, "\n"))
	}
	for slot := int64(1); slot <= 6; slot++ {
		if (endings[slot] == fullEnding) != (slot > 2) {
			t.Errorf("Slot %d ended %q; want those from the third on judged; asked %+v", slot, endings[slot], asked)
		}
	}
}

// A Query Group in the cooldown its refused rounds put it in, on a worker
// that has not read it before: its first probe is read in the parts the last
// worker kept, and judged.
func TestTheHighestAreJudgedByTheFirstProbeOfACooldown(t *testing.T) {
	const back, end = 8, 14
	hosts := rankedHosts(40, func(index int) string { return fmt.Sprintf("host-%02d", index) }, nil)
	_, endings, _ := rankedWorld{hosts: hosts, end: end, restarts: back, most: func(slot int64) int {
		if slot < back {
			return 0
		}
		return 15
	}}.run(t)
	// A Slot the cooldown holds does not end in its own minute.
	held, probes := 0, []string(nil)
	for slot := int64(1); slot <= end; slot++ {
		switch {
		case endings[slot] == "":
			held++
		case slot >= back:
			probes = append(probes, endings[slot])
		}
	}
	if held == 0 || len(probes) < 2 || slices.ContainsFunc(probes, func(ending string) bool { return ending != fullEnding }) {
		t.Errorf("Slots held %d, and those that ran from the takeover on ended %v; want some held and all of these judged", held, probes)
	}
}
