// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2026 Tencent. All rights reserved.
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
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

const rankedConfig = `{"data_source_label":"custom","data_type_label":"time_series","result_table_id":"flow.base","metric_field":"bytes","agg_method":"SUM","agg_interval":60,"alias":"a","agg_dimension":["target"]}`

// rankedSpec is the three highest targets, doubled, that come to forty and
// more, at the round rounds before the Slot.
func rankedSpec(t *testing.T, rounds int64) execution.PhysicalQuerySpec {
	return rebuiltSpec(t, earlierSpec(t, rankedConfig, rounds), func(facts *execution.QueryPlanFacts) {
		clause := &facts.QueryList[0]
		clause.Functions = append(slices.Clone(clause.Functions), execution.QueryFunction{Method: "topk",
			Arguments: []execution.QueryScalar{{Kind: execution.QueryScalarNumber, NumberValue: "3"}}})
		facts.MetricMerge = "a * 2 >= 40"
	})
}

// rankingStore answers rankedSpec from the values of its targets, and refuses
// a request that takes more than samples points.
type rankingStore struct {
	values  map[string]func(at int64) (int, bool)
	samples int
	// refuse is asked before each request with its conditions, and answers in
	// the store's place when it says so.
	refuse   func(conditions string) (status int, body string, wait time.Duration)
	listless bool
	// weigh is how many points a target takes at each time, nil for one.
	weigh func(name string) int
	// listAfter is waited for before the values are listed, and by no round.
	listAfter chan struct{}
	// listings is how many times they were asked for, and listingAsked, when it
	// is not nil, is told of each as it comes.
	listings     int
	listingAsked chan struct{}

	mu                  sync.Mutex
	bodies              []string
	running, mostAtOnce int
	// busy is the connections a request is on, and idle is told when one's is
	// over: a request given up is still the store's to end.
	busy map[net.Conn]struct{}
	idle *sync.Cond
}

func (store *rankingStore) serve(t *testing.T) *Client {
	t.Helper()
	store.busy, store.idle = map[net.Conn]struct{}{}, sync.NewCond(&store.mu)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		body, _ := io.ReadAll(request.Body)
		if request.URL.Path == tagValuesPath {
			store.mu.Lock()
			store.listings++
			store.mu.Unlock()
			if store.listingAsked != nil {
				store.listingAsked <- struct{}{}
			}
			if store.listAfter != nil {
				select {
				case <-store.listAfter:
				case <-request.Context().Done():
					return
				}
			}
			if store.listless {
				writer.WriteHeader(http.StatusInternalServerError)
				return
			}
			var names []string
			for name := range store.values {
				names = append(names, name)
			}
			_ = json.NewEncoder(writer).Encode(map[string]any{"values": map[string][]string{"target": names}})
			return
		}
		store.mu.Lock()
		store.bodies = append(store.bodies, string(body))
		store.running++
		store.mostAtOnce = max(store.mostAtOnce, store.running)
		store.mu.Unlock()
		defer func() {
			store.mu.Lock()
			store.running--
			store.mu.Unlock()
		}()
		var asked struct {
			QueryList []struct {
				Conditions struct {
					Fields []struct {
						Field    string   `json:"field_name"`
						Operator string   `json:"op"`
						Values   []string `json:"value"`
					} `json:"field_list"`
				} `json:"conditions"`
			} `json:"query_list"`
			Merge string `json:"metric_merge"`
			Start string `json:"start_time"`
			End   string `json:"end_time"`
		}
		_ = json.Unmarshal(body, &asked)
		start, _ := strconv.ParseInt(asked.Start, 10, 64)
		end, _ := strconv.ParseInt(asked.End, 10, 64)
		said := ""
		matches := func(name string) bool { return true }
		for _, field := range asked.QueryList[0].Conditions.Fields {
			said += field.Operator + field.Values[0] + " "
			before, pattern := matches, regexp.MustCompile(field.Values[0])
			matches = func(name string) bool { return before(name) && pattern.MatchString(name) == (field.Operator == "req") }
		}
		if store.refuse != nil {
			status, answer, wait := store.refuse(said)
			select {
			case <-time.After(wait): // fixed-wait: how long the storage takes to answer
			case <-request.Context().Done():
				return
			}
			if status != 0 {
				writer.WriteHeader(status)
				_, _ = io.WriteString(writer, answer)
				return
			}
		}
		world, taken := rankedWorld{}, 0
		for name, value := range store.values {
			if !matches(name) {
				continue
			}
			weight := 1
			if store.weigh != nil {
				weight = store.weigh(name)
			}
			for at := start - start%60; at <= end; at += 60 {
				taken += weight
				if number, some := value(at); some {
					if world[name] == nil {
						world[name] = map[int64]float64{}
					}
					world[name][at/60] = float64(number)
				}
			}
		}
		if taken > store.samples {
			writer.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(writer, samplesRefused)
			return
		}
		highest, series := world.highestOver(3, start/60, end/60), []responseSeries{}
		var names []string
		for name := range highest {
			names = append(names, name)
		}
		slices.Sort(names)
		for _, name := range names {
			points := map[int64]float64{}
			for at, value := range highest[name] {
				switch {
				case asked.Merge == "a":
					points[at] = value
				case value*2 >= 40:
					points[at] = value * 2
				}
			}
			if len(points) > 0 {
				one := seriesOfPoints(name, points)
				one.GroupKeys = []string{"target"}
				series = append(series, one)
			}
		}
		writer.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(writer).Encode(map[string]any{"series": series, "is_partial": false, "result_table_id": []string{"flow.base"}})
	}))
	server.Config.ConnState = func(connection net.Conn, state http.ConnState) {
		store.mu.Lock()
		defer store.mu.Unlock()
		if state == http.StateActive {
			store.busy[connection] = struct{}{}
			return
		}
		delete(store.busy, connection)
		store.idle.Broadcast()
	}
	server.Start()
	t.Cleanup(server.Close)
	client, err := NewClient(server.URL, "alarmd", server.Client())
	if err != nil {
		t.Fatal(err)
	}
	return client.WithNow(func() time.Time { return time.Unix(earlierEvaluation+30, 0) })
}

const samplesRefused = `{"error":"cannot select more than -search.maxSamplesPerQuery=1000000000 samples; possible solutions: to reduce time range"}`

// flows are count targets, each of a value of its own at each time.
func flows(count int) map[string]func(int64) (int, bool) {
	values := map[string]func(int64) (int, bool){}
	for index := range count {
		values[fmt.Sprint(7000+index)] = func(at int64) (int, bool) {
			return (index*37 + int(at/60)*11) % 101, (index+int(at/60))%7 != 0
		}
	}
	return values
}

type partPermits struct {
	free   chan struct{}
	yields chan struct{}
}

func permitsOf(count int) *partPermits {
	permits := &partPermits{free: make(chan struct{}, count), yields: make(chan struct{})}
	for range count {
		permits.free <- struct{}{}
	}
	return permits
}

// take gives a permit when one is free and nobody waits for it, as WithParts
// asks for.
func (permits *partPermits) take() (PartPermit, bool) {
	select {
	case <-permits.yields:
		return nil, false
	default:
	}
	select {
	case <-permits.free:
		return onePart{permits}, true
	default:
		return nil, false
	}
}

type onePart struct{ of *partPermits }

func (one onePart) Yield() <-chan struct{} { return one.of.yields }

func (one onePart) Release() { one.of.free <- struct{}{} }

// round is one formal read of the query, and what it came to.
func (store *rankingStore) round(t *testing.T, client *Client, change func(*execution.QueryAttempt)) (map[string]string, execution.ProviderCompletion, []string) {
	t.Helper()
	store.mu.Lock()
	store.bodies, store.mostAtOnce = nil, 0
	store.mu.Unlock()
	attempt := earlierAttempt(rankedSpec(t, 0))
	attempt.Primary = true
	if change != nil {
		change(&attempt)
	}
	sink := &collectingSink{}
	completion, err := client.Execute(context.Background(), attempt, sink)
	if err != nil {
		t.Fatal(err)
	}
	if store.listAfter == nil {
		AwaitPartsBesideForTest()
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if store.listAfter == nil {
		// The requests given up when another part was refused, too.
		for len(store.busy) > 0 {
			store.idle.Wait()
		}
	}
	return answered(t, sink.batches, completion), completion, slices.Clone(store.bodies)
}

// A query refused for its samples is read in parts by the next round, and
// answers then what a storage that takes any number of them does: the same
// series, points, record ids and completion.
func TestAQueryRefusedForItsSamplesIsAnsweredInPartsByTheNextRound(t *testing.T) {
	for _, listless := range []bool{false, true} {
		whole := &rankingStore{values: flows(400), samples: 1 << 30}
		want, _, _ := whole.round(t, whole.serve(t), nil)
		if len(want) < 4 {
			t.Fatalf("the storage answers %v, want a few series", want)
		}
		store := &rankingStore{values: flows(400), samples: 400, listless: listless}
		var read []PartsRead
		client := store.serve(t).WithParts(permitsOf(9).take, func(one PartsRead) { read = append(read, one) })
		_, refused, asked := store.round(t, client, nil)
		if len(asked) != 1 || refused.Completeness != execution.CompletenessUnavailable || !execution.TransientAttempt(refused.RouteFacts.Attempts[0]) {
			t.Fatalf("the first round asked %d times and came to %+v, want one refusal a later read may not meet", len(asked), refused)
		}
		got, completion, asked := store.round(t, client, nil)
		if !reflect.DeepEqual(got, want) {
			t.Errorf("listless %t: read in parts\n got %v\nwant %v", listless, got, want)
		}
		// The first round it is answered in is followed by the query whole, once.
		asked = slices.DeleteFunc(asked, func(body string) bool { return conditionsOf(t, body) == "" })
		if len(asked) != 11 || store.mostAtOnce > partsSideBySide {
			t.Errorf("asked for %d parts, %d at once; want eleven and at most four", len(asked), store.mostAtOnce)
		}
		if parts := completion.RouteFacts.Parts; parts == nil || parts.Of != 11 || parts.Read != 11 || parts.Failed != "" {
			t.Errorf("the completion says %+v of its parts, want all eleven read", parts)
		}
		if len(read) != 1 || read[0].Of != 11 || len(read[0].Results) != 11 || slices.ContainsFunc(read[0].Results, func(result string) bool { return result != PartAnswered }) {
			t.Errorf("observed %+v, want one read of eleven parts answered", read)
		}
		for _, body := range asked {
			if !strings.Contains(body, `"metric_merge":"a"`) {
				t.Errorf("a part is asked merged: %s", body)
			}
		}
	}
}

// Until its own points are refused for their samples a query is asked as it
// always was: whatever else it is refused for, and whatever the reads of its
// history or of its missed rounds are.
func TestOnlyTheFormalReadsOwnRefusalHasAQueryReadInParts(t *testing.T) {
	plain := &rankingStore{values: flows(10), samples: 1 << 30}
	_, _, want := plain.round(t, plain.serve(t), nil)
	for name, test := range map[string]struct {
		status int
		body   string
		change func(*execution.QueryAttempt)
	}{
		"a history":   {status: http.StatusBadRequest, body: samplesRefused, change: func(attempt *execution.QueryAttempt) { attempt.Primary = false }},
		"a timeout":   {status: http.StatusGatewayTimeout, body: "{}"},
		"a bad query": {status: http.StatusBadRequest, body: `{"error":"1:41: parse error: unexpected identifier"}`},
	} {
		store := &rankingStore{values: flows(10), samples: 1 << 30}
		client := store.serve(t).WithParts(permitsOf(9).take, nil)
		store.refuse = func(string) (int, string, time.Duration) { return test.status, test.body, 0 }
		store.round(t, client, test.change)
		store.refuse = nil
		if _, _, asked := store.round(t, client, nil); !slices.Equal(asked, want) {
			t.Errorf("after %s was refused the query is asked %v, want %v", name, asked, want)
		}
	}
	// A query that cannot be read in parts is asked the same again, and its
	// refusal is one a later read meets too.
	store := &rankingStore{values: flows(10), samples: 1}
	client := store.serve(t).WithParts(permitsOf(9).take, nil)
	for range 2 {
		_, completion, asked := store.round(t, client, func(attempt *execution.QueryAttempt) { attempt.Spec = earlierSpec(t, rankedConfig, 0) })
		if len(asked) != 1 || execution.TransientAttempt(completion.RouteFacts.Attempts[0]) {
			t.Errorf("a sum by target is asked %d times and may be answered later: %+v", len(asked), completion.RouteFacts.Attempts[0])
		}
	}
	// Read in parts, its points of a day ago are asked for whole.
	store = &rankingStore{values: flows(400), samples: 400}
	client = store.serve(t).WithParts(permitsOf(9).take, nil)
	store.round(t, client, nil)
	if _, _, asked := store.round(t, client, func(attempt *execution.QueryAttempt) {
		attempt.Spec, attempt.Primary = rankedSpec(t, 24*60), false
	}); len(asked) != 1 {
		t.Errorf("a day ago is asked for in %d requests, want one", len(asked))
	}
}

// Nine in ten targets end the same: the part of theirs is refused, cut by the
// character before, and answered by the round after.
func TestAPartRefusedIsCutAgainForTheNextRound(t *testing.T) {
	values := map[string]func(int64) (int, bool){}
	for name, value := range flows(400) {
		values[name+"x"] = value
	}
	values["odd1"] = func(int64) (int, bool) { return 100, true }
	whole := &rankingStore{values: values, samples: 1 << 30}
	want, _, _ := whole.round(t, whole.serve(t), nil)
	store := &rankingStore{values: values, samples: 400}
	client := store.serve(t).WithParts(permitsOf(9).take, nil)
	store.round(t, client, nil)
	_, refused, _ := store.round(t, client, nil)
	if parts := refused.RouteFacts.Parts; refused.Completeness != execution.CompletenessUnavailable || parts == nil || !strings.Contains(parts.Failed, "[x]$") ||
		!execution.TransientAttempt(refused.RouteFacts.Attempts[0]) || refused.RouteFacts.Attempts[0].Rejection.Class != execution.RejectionClassVMSampleLimit {
		t.Fatalf("the second round came to %+v of %+v, want the part that ends in x refused", refused.RouteFacts.Attempts, parts)
	}
	reading := func() PartsReading { return client.PartsReadings()["group"] }
	if now := reading(); now.ReadAt.IsZero() || !strings.Contains(now.NotRead, "[x]$") || now.AtMost || now.Of <= refused.RouteFacts.Parts.Of {
		t.Errorf("the object's reading is %+v, want the part refused and more parts than %d", now, refused.RouteFacts.Parts.Of)
	}
	// Another reader's refusal cuts nothing.
	before := client.InParts(rankedSpec(t, 0).PlanFacts)
	if got, _, _ := store.round(t, client, nil); !reflect.DeepEqual(got, want) {
		t.Errorf("the third round\n got %v\nwant %v", got, want)
	}
	if now := reading(); now.NotRead != "" || now.AtMost || now.Of != before {
		t.Errorf("answered, the object's reading is %+v, want none of its %d parts not read", now, before)
	}
	store.samples = 1
	_, completion, _ := store.round(t, client, func(attempt *execution.QueryAttempt) { attempt.Primary = false })
	if after := client.InParts(rankedSpec(t, 0).PlanFacts); after != before || execution.TransientAttempt(completion.RouteFacts.Attempts[0]) {
		t.Errorf("a read of missed rounds refused has the query in %d parts, want %d still", after, before)
	}
	if now := reading(); now.NotRead != "" {
		t.Errorf("a read of missed rounds is taken for the object's round: %+v", now)
	}
	// Refused however small its parts are, it stops at so many.
	for range 12 {
		_, completion, _ = store.round(t, client, nil)
	}
	if of := client.InParts(rankedSpec(t, 0).PlanFacts); of > partsMost || !completion.RouteFacts.Parts.Most || execution.TransientAttempt(completion.RouteFacts.Attempts[0]) {
		t.Errorf("refused at every size the query is in %d parts and says %+v", of, completion.RouteFacts.Parts)
	}
	if now := reading(); !now.AtMost || now.NotRead == "" {
		t.Errorf("refused at every size, the object's reading is %+v", now)
	}
}

// addresses are count hosts of one port.
func addresses(count int) map[string]func(int64) (int, bool) {
	values := map[string]func(int64) (int, bool){}
	for index := range count {
		values[fmt.Sprintf("10.0.%d.%d:9100", index/250, index%250)] = func(at int64) (int, bool) { return (index*37 + int(at/60)*11) % 101, true }
	}
	return values
}

// Hosts of one port are cut by digit to no end; listed only after such a part
// was refused, or at the second time of asking, they are cut by their values.
func TestAQueryIsCutByItsValuesHoweverLateTheyAreListed(t *testing.T) {
	whole := &rankingStore{values: addresses(400), samples: 1 << 30}
	want, _, _ := whole.round(t, whole.serve(t), nil)
	for name, test := range map[string]struct {
		before, after func(store *rankingStore, client *Client)
	}{
		"after a part was refused": {
			before: func(store *rankingStore, _ *Client) { store.listAfter = make(chan struct{}) },
			after: func(store *rankingStore, client *Client) {
				close(store.listAfter)
				AwaitPartsBesideForTest()
			},
		},
		"refused the first two times": {
			before: func(store *rankingStore, _ *Client) { store.listless = true },
			after:  func(store *rankingStore, _ *Client) { store.listless = false },
		},
	} {
		t.Run(name, func(t *testing.T) {
			store := &rankingStore{values: addresses(400), samples: 200}
			client := store.serve(t).WithParts(permitsOf(9).take, nil)
			test.before(store, client)
			for range 2 {
				if got, completion, _ := store.round(t, client, nil); completion.Completeness != execution.CompletenessUnavailable || !execution.TransientAttempt(completion.RouteFacts.Attempts[0]) {
					t.Fatalf("with no values listed it came to %v of %+v, want it refused and read otherwise next", got, completion.RouteFacts)
				}
			}
			test.after(store, client)
			for range 2 {
				if got, _, _ := store.round(t, client, nil); reflect.DeepEqual(got, want) {
					return
				}
			}
			t.Errorf("not answered by the second round after its values could be listed; it is read in %d parts", client.InParts(rankedSpec(t, 0).PlanFacts))
		})
	}
}

// Never listed, a query that no more digits cut says so.
func TestAQueryOfNoValuesListedStopsAtTheMostParts(t *testing.T) {
	store := &rankingStore{values: addresses(400), samples: 200, listless: true}
	client := store.serve(t).WithParts(permitsOf(9).take, nil)
	var last execution.ProviderCompletion
	for range 14 {
		_, last, _ = store.round(t, client, nil)
	}
	if parts := last.RouteFacts.Parts; parts == nil || !parts.Most || parts.Of > partsMost || execution.TransientAttempt(last.RouteFacts.Attempts[0]) {
		t.Errorf("in the end it says %+v of its parts, want at most forty and no smaller", parts)
	}
}

// Four parts are refused in one round: all four are cut, as evenly as the parts
// left allow, and the round after is answered.
func TestPartsRefusedInOneRoundAreCutTogether(t *testing.T) {
	values := map[string]func(int64) (int, bool){}
	for index := range 4000 {
		values[fmt.Sprintf("%04d%c", index, "wxyz"[index%4])] = func(int64) (int, bool) { return index % 97, true }
	}
	for index := range 10 {
		values[fmt.Sprintf("n%d", index)] = func(int64) (int, bool) { return 1, true }
	}
	whole := &rankingStore{values: values, samples: 1 << 30}
	want, _, _ := whole.round(t, whole.serve(t), nil)
	store := &rankingStore{values: values, samples: 1200}
	client := store.serve(t).WithParts(permitsOf(9).take, nil)
	store.round(t, client, nil)
	if _, refused, _ := store.round(t, client, nil); refused.Completeness != execution.CompletenessUnavailable {
		t.Fatalf("a thousand values a part are answered: %+v", refused.RouteFacts.Parts)
	}
	if got, completion, _ := store.round(t, client, nil); !reflect.DeepEqual(got, want) || completion.RouteFacts.Parts.Of > partsMost {
		t.Errorf("the third round read %+v\n got %v\nwant %v", completion.RouteFacts.Parts, got, want)
	}
}

// Parts of as many values are not of as many points. Whichever ending holds
// more, a query that forty parts can answer comes to be, within the rounds a
// refusal of the next smaller parts takes: only what was refused is cut.
func TestAQueryWhosePointsAreUnevenIsAnswered(t *testing.T) {
	const minutes = earlierPointsPerSpec + 1
	for name, test := range map[string]struct {
		weigh func(name string) int
		// samples is what one part may take, in values of weight one.
		samples, rounds int
	}{
		"the first of ten endings, three times": {weigh: heavier("0", 3), samples: 150, rounds: 3},
		"one of ten endings, six times":         {weigh: heavier("3", 6), samples: 150, rounds: 3},
		"the last of ten endings, nine times":   {weigh: heavier("9", 9), samples: 150, rounds: 3},
		"three of ten endings, four times":      {weigh: heavier("258", 4), samples: 150, rounds: 3},
		"ten values of one ending, sixty times": {weigh: func(name string) int {
			if strings.HasSuffix(name, "13") {
				return 60
			}
			return 1
		}, samples: 610, rounds: 3},
		"even, and each of ten half too many": {samples: 67, rounds: 3},
	} {
		for _, permits := range []int{0, 9} {
			t.Run(fmt.Sprintf("%s, %d permits", name, permits), func(t *testing.T) {
				values := map[string]func(int64) (int, bool){}
				for index := range 1000 {
					values[fmt.Sprintf("%04d", index)] = func(int64) (int, bool) { return index % 97, true }
				}
				whole := &rankingStore{values: values, samples: 1 << 30}
				want, _, _ := whole.round(t, whole.serve(t), nil)
				store := &rankingStore{values: values, weigh: test.weigh, samples: test.samples * minutes}
				client := store.serve(t).WithParts(permitsOf(permits).take, nil)
				for round := 1; round < test.rounds; round++ {
					if _, completion, _ := store.round(t, client, nil); completion.Completeness != execution.CompletenessUnavailable || !execution.TransientAttempt(completion.RouteFacts.Attempts[0]) {
						t.Fatalf("round %d came to %+v, want it refused and cut", round, completion.RouteFacts)
					}
				}
				if got, completion, _ := store.round(t, client, nil); !reflect.DeepEqual(got, want) {
					t.Errorf("round %d read %+v:\n got %v\nwant %v", test.rounds, completion.RouteFacts.Parts, got, want)
				}
			})
		}
	}
}

// A query no forty parts can be answered in asks for the part it is refused by,
// round after round, and not for all of them; and for all, and is answered, once
// what they hold is less.
func TestAQueryRefusedForGoodAsksForNoMoreThanThePartRefused(t *testing.T) {
	for name, weigh := range map[string]func(name string) int{
		"one value more than a part may take": func(name string) int {
			if name == "0999" {
				return 1000
			}
			return 1
		},
		"every part more than it may take": func(string) int { return 100 },
	} {
		t.Run(name, func(t *testing.T) {
			values := map[string]func(int64) (int, bool){}
			for index := range 1000 {
				values[fmt.Sprintf("%04d", index)] = func(int64) (int, bool) { return index % 97, true }
			}
			whole := &rankingStore{values: values, samples: 1 << 30}
			want, _, _ := whole.round(t, whole.serve(t), nil)
			store := &rankingStore{values: values, weigh: weigh, samples: 150 * (earlierPointsPerSpec + 1)}
			client := store.serve(t).WithParts(nil, nil)
			var completion execution.ProviderCompletion
			for round := 1; completion.RouteFacts.Parts == nil || !completion.RouteFacts.Parts.Most; round++ {
				if round > 10 {
					t.Fatalf("after ten rounds it says %+v, want its parts cut no smaller", completion.RouteFacts.Parts)
				}
				_, completion, _ = store.round(t, client, nil)
			}
			if _, completion, asked := store.round(t, client, nil); len(asked) != 1 || !completion.RouteFacts.Parts.Most {
				t.Errorf("the round after asked %d times and says %+v; want once, for the part refused", len(asked), completion.RouteFacts.Parts)
			}
			store.weigh = nil
			if got, completion, _ := store.round(t, client, nil); !reflect.DeepEqual(got, want) {
				t.Errorf("with less in it, it read %+v:\n got %v\nwant %v", completion.RouteFacts.Parts, got, want)
			}
		})
	}
}

// heavier is weight for the values that end in one of endings, one for others.
func heavier(endings string, weight int) func(string) int {
	return func(name string) int {
		if strings.IndexByte(endings, name[len(name)-1]) >= 0 {
			return weight
		}
		return 1
	}
}

// A round of long ago is read whole, and its refusal is one it meets again.
func TestARoundOfLongAgoIsNotSaidToBeReadInPartsNext(t *testing.T) {
	store := &rankingStore{values: flows(400), samples: 400}
	client := store.serve(t).WithParts(permitsOf(9).take, nil)
	_, completion, _ := store.round(t, client, func(attempt *execution.QueryAttempt) { attempt.Spec = rankedSpec(t, 24*60) })
	if of := client.InParts(rankedSpec(t, 0).PlanFacts); of != 0 || execution.TransientAttempt(completion.RouteFacts.Attempts[0]) {
		t.Errorf("a day ago refused, the query is read in %d parts and says %+v", of, completion.RouteFacts.Attempts[0])
	}
}

// An operator's read asks for the whole query and is refused; it says that a
// round's is read in parts, of a query that can be.
func TestADiagnosticReadRefusedSaysTheRoundsAreReadInParts(t *testing.T) {
	const said = "read_whole_rounds_read_in_parts"
	store := &rankingStore{values: flows(400), samples: 400}
	client := &DiagnosticClient{client: store.serve(t)}
	for name, test := range map[string]struct {
		spec    execution.PhysicalQuerySpec
		samples int
		want    bool
	}{
		"the highest, refused":     {rankedSpec(t, 0), 400, true},
		"the highest, answered":    {rankedSpec(t, 0), 1 << 30, false},
		"a sum by target, refused": {earlierSpec(t, rankedConfig, 0), 1, false},
	} {
		store.samples = test.samples
		result, err := client.Query(context.Background(), test.spec, DiagnosticSelection{}, 0)
		if err != nil || slices.Contains(result.Limitations, said) != test.want {
			t.Errorf("%s: %v, %v; want %s said: %v", name, result.Limitations, err, said, test.want)
		}
	}
}

// A part not answered for a reason of the moment is read once more; twice, or
// refused, it leaves the query without an answer, for that part's reason, and
// the parts after it unasked - but those after one refused for its samples.
func TestAPartNotAnsweredIsReadOnceMoreOrLeavesTheQueryUnanswered(t *testing.T) {
	const failing = "[3]"
	whole := &rankingStore{values: flows(400), samples: 1 << 30}
	want, _, _ := whole.round(t, whole.serve(t), nil)
	for name, test := range map[string]struct {
		times, status int
		body          string
		reason        string
		asked         int
	}{
		"one timeout":    {times: 1, status: http.StatusGatewayTimeout},
		"one 502":        {times: 1, status: http.StatusBadGateway},
		"two timeouts":   {times: 2, status: http.StatusGatewayTimeout, reason: contract.ReasonQueryTimeout, asked: 12},
		"two 502s":       {times: 2, status: http.StatusBadGateway, reason: contract.ReasonQueryUnavailable, asked: 5},
		"a refusal":      {times: 1, status: http.StatusBadRequest, body: `{"error":"1:41: parse error"}`, reason: contract.ReasonQueryRejected, asked: 4},
		"a sample limit": {times: 1, status: http.StatusBadRequest, body: samplesRefused, reason: contract.ReasonQueryRejected, asked: 11},
	} {
		t.Run(name, func(t *testing.T) {
			store := &rankingStore{values: flows(400), samples: 400}
			client := store.serve(t).WithParts(nil, nil)
			store.round(t, client, nil)
			var mu sync.Mutex
			failed := 0
			store.refuse = func(conditions string) (int, string, time.Duration) {
				mu.Lock()
				defer mu.Unlock()
				if strings.HasPrefix(conditions, "req^.*"+failing) && failed < test.times {
					failed++
					return test.status, test.body, 0
				}
				return 0, "", 0
			}
			got, completion, asked := store.round(t, client, nil)
			if test.reason == "" {
				if !reflect.DeepEqual(got, want) || completion.RouteFacts.Parts.Again != 1 || len(asked) != 12 {
					t.Errorf("asked %d times, %+v:\n got %v\nwant %v", len(asked), completion.RouteFacts.Parts, got, want)
				}
				return
			}
			attempt := completion.RouteFacts.Attempts[0]
			if completion.Completeness != execution.CompletenessUnavailable || len(got) != 1 || string(attempt.ReasonCode) != test.reason ||
				!strings.Contains(completion.RouteFacts.Parts.Failed, failing) || attempt.Rejection == nil && attempt.HTTPStatus == 0 {
				t.Errorf("came to %+v and %v, want it unanswered for %s", completion.RouteFacts, got, test.reason)
			}
			if len(asked) != test.asked {
				t.Errorf("asked %d times, want %d", len(asked), test.asked)
			}
		})
	}
}

// Beside the query's own permit its parts take what is free and wait for none:
// with none they are read one after another, and a query that waits is given
// one back after the part it is on.
func TestPartsTakeOnlyPermitsNobodyWaitsFor(t *testing.T) {
	for _, free := range []int{0, 1, 2, 9} {
		store := &rankingStore{values: flows(400), samples: 400}
		permits := permitsOf(free)
		client := store.serve(t).WithParts(permits.take, nil)
		store.round(t, client, nil)
		store.round(t, client, nil)
		store.refuse = func(string) (int, string, time.Duration) { return 0, "", 5 * time.Millisecond }
		_, completion, asked := store.round(t, client, nil)
		if want := min(free+1, partsSideBySide); store.mostAtOnce != want || len(asked) != 11 || len(permits.free) != free ||
			max(completion.RouteFacts.Parts.SideBySide, 1) != want {
			t.Errorf("%d free: %d at once of %d, %d given back; want %d at once of eleven", free, store.mostAtOnce, len(asked), len(permits.free), want)
		}
	}
	store := &rankingStore{values: flows(400), samples: 400}
	permits := permitsOf(3)
	client := store.serve(t).WithParts(permits.take, nil)
	store.round(t, client, nil)
	var once sync.Once
	store.refuse = func(string) (int, string, time.Duration) {
		once.Do(func() {
			close(permits.yields)
			for range 3 {
				select {
				case <-permits.free:
				default:
				}
			}
		})
		return 0, "", 5 * time.Millisecond
	}
	if _, completion, asked := store.round(t, client, nil); completion.Completeness != execution.CompletenessFull || len(asked) != 11 {
		t.Errorf("with a query waiting it is %s after %d parts, want it read by its own permit", completion.Completeness, len(asked))
	}
}

// The values a query is cut by are listed on a permit nobody waits for: with
// none free they are not, and the query is read in parts all the same; they are
// once one is and a part is refused again. A query that waits is given it back.
func TestTheValuesAreListedOnAPermitNobodyWaitsFor(t *testing.T) {
	values := map[string]func(int64) (int, bool){}
	for index := range 1000 {
		values[fmt.Sprintf("%04d", index)] = func(int64) (int, bool) { return index % 97, true }
	}
	whole := &rankingStore{values: values, samples: 1 << 30}
	want, _, _ := whole.round(t, whole.serve(t), nil)
	store := &rankingStore{values: values, samples: 150 * (earlierPointsPerSpec + 1)}
	permits := permitsOf(0)
	client := store.serve(t).WithParts(func() (PartPermit, bool) { return permits.take() }, nil)
	listed := func() int {
		AwaitPartsBesideForTest()
		store.mu.Lock()
		defer store.mu.Unlock()
		return store.listings
	}
	store.round(t, client, nil)
	if got, _, _ := store.round(t, client, nil); listed() != 0 || !reflect.DeepEqual(got, want) {
		t.Fatalf("with no permit free the values were listed %d times, and it read\n got %v\nwant %v", store.listings, got, want)
	}

	// One is free, and a part takes more than it may.
	permits = permitsOf(1)
	store.weigh = heavier("3", 4)
	store.listAfter, store.listingAsked = make(chan struct{}), make(chan struct{}, 1)
	store.round(t, client, nil)
	select {
	case <-store.listingAsked:
	case <-time.After(10 * time.Second): // fixed-wait: how long a listing that never comes is waited for before the case fails
		t.Fatal("with a permit free the values are not listed")
	}
	if len(permits.free) != 0 {
		t.Fatal("the values are being listed on no permit")
	}
	// A query waits.
	close(permits.yields)
	if listed() != 1 || len(permits.free) != 1 {
		t.Errorf("with a query waiting the values were listed %d times and %d permits are back, want 1 and 1", store.listings, len(permits.free))
	}
}

// Ten queries read in parts at once, each on its own permit and one more free
// for them all, are all answered, with no more requests out than permits.
func TestQueriesInPartsAtOnceStayWithinThePermits(t *testing.T) {
	const queries = 10
	store := &rankingStore{values: flows(400), samples: 400}
	permits := permitsOf(1)
	client := store.serve(t).WithParts(permits.take, nil)
	store.round(t, client, nil)
	store.round(t, client, nil)
	store.mu.Lock()
	store.bodies, store.mostAtOnce = nil, 0
	store.mu.Unlock()
	store.refuse = func(string) (int, string, time.Duration) { return 0, "", 5 * time.Millisecond }
	attempt := earlierAttempt(rankedSpec(t, 0))
	attempt.Primary = true
	var running sync.WaitGroup
	for range queries {
		running.Add(1)
		go func() {
			defer running.Done()
			if completion, err := client.Execute(context.Background(), attempt, &collectingSink{}); err != nil || completion.Completeness != execution.CompletenessFull {
				t.Errorf("a query beside the others is %s, %v", completion.Completeness, err)
			}
		}()
	}
	running.Wait()
	if len(store.bodies) != queries*11 || store.mostAtOnce > queries+1 || len(permits.free) != 1 {
		t.Errorf("%d requests, %d at once, %d permits given back; want eleven a query, at most %d at once, and one", len(store.bodies), store.mostAtOnce, len(permits.free), queries+1)
	}
}

// The deadline of the query is that of all its parts: one that holds the last
// of it leaves the query timed out, not judged by the others.
func TestAPartHeldPastTheDeadlineIsTheQuerysTimeout(t *testing.T) {
	store := &rankingStore{values: flows(400), samples: 400}
	client := store.serve(t).WithParts(permitsOf(3).take, nil)
	store.round(t, client, nil)
	store.refuse = func(conditions string) (int, string, time.Duration) {
		if strings.HasPrefix(conditions, "req^.*[3]") {
			return 0, "", time.Minute
		}
		return 0, "", 0
	}
	got, completion, _ := store.round(t, client, func(attempt *execution.QueryAttempt) {
		attempt.DeadlineUnixMilli = time.Now().Add(400 * time.Millisecond).UnixMilli()
	})
	if attempt := completion.RouteFacts.Attempts[0]; completion.Completeness != execution.CompletenessUnavailable || len(got) != 1 ||
		attempt.ReasonCode != execution.ReasonCode(contract.ReasonQueryTimeout) || !execution.TransientAttempt(attempt) {
		t.Errorf("came to %+v and %v, want a timeout", completion.RouteFacts, got)
	}
}

// Whoever reads the query reads the same: a round asked with its missed ones
// gives each what it is given alone, and a later read of the window what the
// round was.
func TestEveryReaderOfAQueryInPartsReadsTheSame(t *testing.T) {
	whole := &rankingStore{values: flows(400), samples: 1 << 30}
	reference := whole.serve(t)
	store := &rankingStore{values: flows(400), samples: 600}
	client := store.serve(t).WithParts(permitsOf(3).take, nil)
	store.round(t, client, nil)

	own := rankedSpec(t, 0)
	shape, ok := execution.ShapeAskedFromEarlier(own.PlanFacts)
	if !ok {
		t.Fatal("the query is not asked from earlier")
	}
	attempt := earlierAttempt(own)
	attempt.Earlier = &execution.EarlierReads{Shape: shape}
	rounds := []int64{3, 2}
	for _, back := range rounds {
		attempt.Earlier.Reads = append(attempt.Earlier.Reads, rankedSpec(t, back))
	}
	sink := &earlierSharesSink{}
	completion, err := client.Execute(context.Background(), attempt, sink)
	if err != nil || completion.RouteFacts.Parts == nil {
		t.Fatalf("%v: %+v, want it read in parts", err, completion.RouteFacts)
	}
	alone := func(back int64) map[string]string {
		got, _, _ := whole.round(t, reference, func(attempt *execution.QueryAttempt) { attempt.Spec = rankedSpec(t, back) })
		return got
	}
	if got := answered(t, sink.batches, completion); !reflect.DeepEqual(got, alone(0)) {
		t.Errorf("its own round\n got %v\nwant %v", got, alone(0))
	}
	for index, back := range rounds {
		share := sink.shares[index]
		if share.begun != 1 || share.completion == nil {
			t.Fatalf("the round %d back was begun %d times and completed %v", back, share.begun, share.completion)
		}
		if got := answered(t, share.batches, *share.completion); !reflect.DeepEqual(got, alone(back)) {
			t.Errorf("the round %d back\n got %v\nwant %v", back, got, alone(back))
		}
	}
	later := &collectingSink{}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute) // fixed-wait: the deadline a later read is given
	defer cancel()
	completion, err = client.Recheck(ctx, own, later)
	if err != nil || completion.RouteFacts.Parts == nil {
		t.Fatalf("%v: %+v, want the later read in parts", err, completion.RouteFacts)
	}
	if got := answered(t, later.batches, completion); !reflect.DeepEqual(got, alone(0)) {
		t.Errorf("read again later\n got %v\nwant %v", got, alone(0))
	}
}
