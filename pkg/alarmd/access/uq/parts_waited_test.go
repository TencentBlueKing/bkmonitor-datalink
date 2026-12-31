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
	"encoding/json"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/internal/racedetector"
)

const storageRanOut = `{"error":"elastic: Error 500: [receive_timeout_transport_exception] [node][indices:data/read/search] request_id [7] timed out"}`

// roundsClient is store's client on a clock that runs, with free permits for
// parts read side by side.
func roundsClient(t *testing.T, store *rankingStore, free int) *Client {
	began := time.Now()
	return store.serve(t).WithNow(func() time.Time { return time.Unix(earlierEvaluation+30, 0).Add(time.Since(began)) }).
		WithParts(permitsOf(free).take, nil)
}

// roundBack is the formal read of the round back rounds before the Slot, given
// within for it all, of which late was gone before it was asked.
func (store *rankingStore) roundBack(t *testing.T, client *Client, back int64, late, within time.Duration, change func(*execution.QueryAttempt)) (map[string]string, execution.ProviderCompletion, []string) {
	got, completion, asked := store.round(t, client, func(attempt *execution.QueryAttempt) {
		attempt.Spec = rankedSpec(t, back)
		attempt.BudgetStartUnixMilli = client.now().Add(-late).UnixMilli()
		attempt.ReadyAtUnixMilli = attempt.BudgetStartUnixMilli
		attempt.DeadlineUnixMilli = time.Now().Add(within).UnixMilli()
		if change != nil {
			change(attempt)
		}
	})
	return timeless(got), completion, asked
}

// timeless is an answer without its digest, which has in it the second it came.
func timeless(answer map[string]string) map[string]string {
	answer["completed"], _, _ = strings.Cut(answer["completed"], " records")
	return answer
}

// answeredWhole is what a storage that answers any query answers that round's.
func answeredWhole(t *testing.T, store *rankingStore, back int64) map[string]string {
	whole := &rankingStore{values: store.values, samples: 1 << 30}
	want, _, asked := whole.round(t, whole.serve(t), func(attempt *execution.QueryAttempt) { attempt.Spec = rankedSpec(t, back) })
	if len(asked) != 1 || len(want) < 2 {
		t.Fatalf("the whole answer is %v of %d requests", want, len(asked))
	}
	return timeless(want)
}

// A query waited out in two rounds in a row is answered in parts by the third,
// as a storage that answers it whole does, and by those after it: whichever way
// it is waited out, and where the round asks it a second time too late.
func TestAQueryWaitedOutInTwoRoundsIsReadInPartsByTheThird(t *testing.T) {
	for name, test := range map[string]struct {
		status int
		body   string
		wait   time.Duration
		again  bool
	}{
		"504":                  {status: http.StatusGatewayTimeout},
		"408":                  {status: http.StatusRequestTimeout},
		"the storage's own":    {status: http.StatusBadRequest, body: storageRanOut},
		"to alarmd's deadline": {wait: time.Minute},
		"504, then cut short":  {status: http.StatusGatewayTimeout, again: true},
	} {
		t.Run(name, func(t *testing.T) {
			store := &rankingStore{values: flows(400), samples: 1 << 30}
			client := roundsClient(t, store, 3)
			store.refuse = func(conditions string) (int, string, time.Duration) {
				if conditions == "" {
					return test.status, test.body, test.wait
				}
				return 0, "", 0
			}
			within := time.Hour
			if test.wait > 0 {
				within = 200 * time.Millisecond
			}
			for _, back := range []int64{3, 2} {
				if _, completion, asked := store.roundBack(t, client, back, 0, within, nil); len(asked) != 1 || completion.Completeness != execution.CompletenessUnavailable {
					t.Fatalf("round -%d asked %d and came to %s", back, len(asked), completion.Completeness)
				}
				if test.again {
					answer := store.refuse
					store.refuse = func(string) (int, string, time.Duration) { return 0, "", time.Minute }
					store.roundBack(t, client, back, 10*time.Second, 50*time.Millisecond, nil)
					store.refuse = answer
				}
			}
			if reading, want := client.PartsReadings()["group"], (PartsReading{Of: 11}); reading != want {
				t.Errorf("waited out twice, the object's reading is %+v, want %+v", reading, want)
			}
			store.refuse = func(conditions string) (int, string, time.Duration) {
				if conditions == "" {
					return http.StatusGatewayTimeout, "", 0
				}
				return 0, "", 0
			}
			// Beside the first round read in parts the query is asked whole once.
			for index, requests := range []int{12, 11} {
				back := int64(1 - index)
				got, completion, asked := store.roundBack(t, client, back, 0, time.Hour, nil)
				if want := answeredWhole(t, store, back); !reflect.DeepEqual(got, want) || len(asked) != requests || completion.RouteFacts.Parts == nil {
					t.Errorf("round -%d asked %d times:\n got %v\nwant %v", back, len(asked), got, want)
				}
			}
		})
	}
}

// conditionsOf is what a request asks of the targets, as refuse is told it.
func conditionsOf(t *testing.T, body string) string {
	t.Helper()
	var asked struct {
		QueryList []struct {
			Conditions struct {
				Fields []struct {
					Operator string   `json:"op"`
					Values   []string `json:"value"`
				} `json:"field_list"`
			} `json:"conditions"`
		} `json:"query_list"`
	}
	if err := json.Unmarshal([]byte(body), &asked); err != nil {
		t.Fatal(err)
	}
	said := ""
	for _, field := range asked.QueryList[0].Conditions.Fields {
		said += field.Operator + field.Values[0] + " "
	}
	return said
}

// What is not two rounds in a row waited out leaves the query read whole.
func TestAQueryNotWaitedOutInTwoRoundsIsReadWhole(t *testing.T) {
	timeout := func(string) (int, string, time.Duration) { return http.StatusGatewayTimeout, "", 0 }
	answers := func(string) (int, string, time.Duration) { return 0, "", 0 }
	status := func(status int) func(string) (int, string, time.Duration) {
		return func(string) (int, string, time.Duration) { return status, "", 0 }
	}
	held := func(string) (int, string, time.Duration) { return 0, "", time.Minute }
	for name, rounds := range map[string][]struct {
		back   int64
		refuse func(string) (int, string, time.Duration)
		late   time.Duration
		change func(*execution.QueryAttempt)
	}{
		"one round":               {{back: 2, refuse: timeout}},
		"an answer between":       {{back: 4, refuse: timeout}, {back: 3, refuse: answers}, {back: 2, refuse: timeout}},
		"one round asked again":   {{back: 2, refuse: timeout}, {back: 2, refuse: timeout}},
		"two Query Groups' round": {{back: 2, refuse: timeout}, {back: 2, refuse: timeout, change: func(attempt *execution.QueryAttempt) { attempt.Slot.QueryGroup = "another" }}},
		"sent late":               {{back: 3, refuse: held, late: time.Minute}, {back: 2, refuse: held, late: time.Minute}},
		"502s":                    {{back: 4, refuse: status(502)}, {back: 3, refuse: status(502)}, {back: 2, refuse: status(502)}},
		"a comparison's own": {{back: 3, refuse: timeout, change: func(attempt *execution.QueryAttempt) { attempt.Primary = false }},
			{back: 2, refuse: timeout, change: func(attempt *execution.QueryAttempt) { attempt.Primary = false }}},
	} {
		t.Run(name, func(t *testing.T) {
			store := &rankingStore{values: flows(400), samples: 1 << 30}
			client := roundsClient(t, store, 3)
			for _, round := range rounds {
				store.refuse = round.refuse
				within := time.Hour
				if round.late > 0 {
					within = 50 * time.Millisecond
				}
				store.roundBack(t, client, round.back, round.late, within, round.change)
			}
			store.refuse = nil
			if got, _, asked := store.roundBack(t, client, 1, 0, time.Hour, nil); len(asked) != 1 || !reflect.DeepEqual(got, answeredWhole(t, store, 1)) {
				t.Errorf("the next round asked %d times and came to %v, want the whole query's one answer", len(asked), got)
			}
		})
	}
}

// A storage that answers nothing in time is asked for no more than the parts
// read side by side twice over, and has the query whole again: read so once it
// answers.
func TestASlowStorageHasTheQueryWholeAgainAfterOneRound(t *testing.T) {
	const limit = 200 * time.Millisecond
	store := &rankingStore{values: flows(400), samples: 1 << 30}
	client := roundsClient(t, store, 9)
	store.refuse = func(string) (int, string, time.Duration) { return http.StatusGatewayTimeout, "", limit }
	for _, back := range []int64{5, 4} {
		store.roundBack(t, client, back, 0, limit+limit/2, nil)
	}
	if _, completion, asked := store.roundBack(t, client, 3, 0, limit+limit/2, nil); completion.RouteFacts.Parts == nil || len(asked) > 2*partsSideBySide {
		t.Errorf("the round after asked %d times, want it read in parts, and at most %d of them", len(asked), 2*partsSideBySide)
	}
	if _, _, asked := store.roundBack(t, client, 2, 0, limit+limit/2, nil); len(asked) != 1 {
		t.Errorf("the next asked %d times, want the query whole", len(asked))
	}
	store.refuse = nil
	if got, _, asked := store.roundBack(t, client, 1, 0, time.Hour, nil); len(asked) != 1 || !reflect.DeepEqual(got, answeredWhole(t, store, 1)) {
		t.Errorf("once it answers it is asked %d times for %v", len(asked), got)
	}
}

// A storage that answers one part in all that time, or none to a query read one
// part after another, has the query whole again too: in two rounds at most.
func TestAStorageThatAnswersHardlyAnyPartHasTheQueryWholeAgain(t *testing.T) {
	const limit = 200 * time.Millisecond
	for name, test := range map[string]struct {
		free    int
		answers string
	}{"one part of eleven": {3, "req^.*[0]$ "}, "none, alone": {0, "none"}} {
		t.Run(name, func(t *testing.T) {
			store := &rankingStore{values: flows(400), samples: 1 << 30, listless: true}
			client := roundsClient(t, store, test.free)
			store.refuse = func(conditions string) (int, string, time.Duration) {
				if conditions == test.answers {
					return 0, "", 0
				}
				return 0, "", time.Minute
			}
			for _, back := range []int64{7, 6, 5, 4} {
				store.roundBack(t, client, back, 0, limit, nil)
			}
			if _, _, asked := store.roundBack(t, client, 3, 0, limit, nil); len(asked) != 1 || conditionsOf(t, asked[0]) != "" {
				t.Errorf("the third round from the first in parts asked %d times, first for %q, want the query whole", len(asked), conditionsOf(t, asked[0]))
			}
		})
	}
}

// The others take all of the round the large part did not take the round
// before, alone: it is still the one that is cut.
func TestAPartWaitedOutAloneIsCutThoughTheOthersTakeTheNextRound(t *testing.T) {
	const within, large = 600 * time.Millisecond, "req^.*[0]$ "
	store := &rankingStore{values: flows(400), samples: 1 << 30, listless: true}
	client := roundsClient(t, store, 0)
	store.refuse = func(conditions string) (int, string, time.Duration) {
		if conditions == "" || conditions == large {
			return 0, "", time.Minute
		}
		return 0, "", 90 * time.Millisecond
	}
	for _, back := range []int64{7, 6, 5, 4} {
		store.roundBack(t, client, back, 0, within, nil)
	}
	_, _, asked := store.roundBack(t, client, 3, 0, time.Second, nil)
	if slices.ContainsFunc(asked, func(body string) bool { return conditionsOf(t, body) == large }) {
		t.Error("the part waited out alone is read again as it was, want it cut")
	}
}

// Of the parts only the one waited out is cut, by the second round it is read
// in at the latest: wherever it is among them, and with no permit but the
// query's own, when it takes the whole of a round. The others are read as they
// were.
func TestOnlyThePartWaitedOutIsCut(t *testing.T) {
	within := 400 * time.Millisecond
	if racedetector.Enabled {
		// Alone, the nine others are read before the last: slowed down by the
		// race detector they would leave it no time to be waited out in.
		within = 2 * time.Second
	}
	for name, test := range map[string]struct {
		heavy string
		free  int
	}{"first, side by side": {"0", 3}, "last, side by side": {"9", 3}, "first, alone": {"0", 0}, "last, alone": {"9", 0}} {
		t.Run(name, func(t *testing.T) {
			store := &rankingStore{values: flows(400), samples: 1 << 30, listless: true}
			client := roundsClient(t, store, test.free)
			large := "req^.*[" + test.heavy + "]$ "
			whole := func() (int, string, time.Duration) { return 0, "", time.Minute }
			store.refuse = func(conditions string) (int, string, time.Duration) {
				switch conditions {
				case "":
					return whole()
				case large:
					return 0, "", time.Minute
				default:
					return 0, "", 2 * time.Millisecond
				}
			}
			for _, back := range []int64{7, 6} {
				store.roundBack(t, client, back, 0, within, nil)
			}
			// Beside the rounds, where it has longer than here to wait for.
			whole = func() (int, string, time.Duration) { return http.StatusGatewayTimeout, "", 0 }
			said := func(bodies []string) (parts []string) {
				for _, body := range bodies {
					parts = append(parts, conditionsOf(t, body))
				}
				slices.Sort(parts)
				return slices.Compact(parts)
			}
			var before []string
			for back := int64(5); back > 1; back-- {
				got, completion, asked := store.roundBack(t, client, back, 0, within, nil)
				if completion.Completeness == execution.CompletenessUnavailable {
					if reason := completion.RouteFacts.Attempts[0].ReasonCode; reason != execution.ReasonCode(contract.ReasonQueryTimeout) {
						t.Fatalf("round -%d failed for %s", back, reason)
					}
					before = slices.Compact(slices.Sorted(slices.Values(slices.Concat(before, said(asked)))))
					continue
				}
				if want := answeredWhole(t, store, back); !reflect.DeepEqual(got, want) {
					t.Errorf("round -%d:\n got %v\nwant %v", back, got, want)
				}
				now := said(asked)
				for _, part := range before {
					if part != large && !slices.Contains(now, part) {
						t.Errorf("%q is no more read as it was, of %v", part, now)
					}
				}
				if slices.Contains(now, large) || !slices.ContainsFunc(now, func(part string) bool { return strings.Contains(part, "]["+test.heavy+"]$") }) {
					t.Errorf("the large part is not cut: %v", now)
				}
				if rounds := 5 - back; rounds > 2 {
					t.Errorf("answered after %d rounds, want two at most", rounds)
				}
				return
			}
			t.Error("not answered in four rounds")
		})
	}
}

// A round waited out and then answered whole says the query is not too large:
// the next is read whole, in the first round of the two and in the second.
func TestAWholeAnswerEndsTheTrial(t *testing.T) {
	store := &rankingStore{values: flows(400), samples: 1 << 30}
	client := roundsClient(t, store, 3)
	timeout := func(string) (int, string, time.Duration) { return http.StatusGatewayTimeout, "", 0 }
	store.refuse = timeout
	store.roundBack(t, client, 3, 0, time.Hour, nil)
	store.roundBack(t, client, 2, 0, time.Hour, nil)
	store.refuse = nil
	if _, completion, asked := store.roundBack(t, client, 2, 0, time.Hour, nil); len(asked) != 1 || completion.Completeness == execution.CompletenessUnavailable {
		t.Fatalf("asked again round -2 asked %d and came to %s", len(asked), completion.Completeness)
	}
	for _, back := range []int64{1, 0} {
		if _, _, asked := store.roundBack(t, client, back, 0, time.Hour, nil); len(asked) != 1 {
			t.Errorf("round -%d, after a whole answer, asked %d times, want 1", back, len(asked))
		}
	}
}

// Parts that hold no series are answered at once by a storage that answers no
// other: they do not say that it is well.
func TestPartsWithoutSeriesDoNotSayTheStorageAnswers(t *testing.T) {
	const within = 200 * time.Millisecond
	values := map[string]func(int64) (int, bool){}
	for letter := 'a'; letter <= 'z'; letter++ {
		values["host-"+string(letter)] = flows(1)["7000"]
	}
	store := &rankingStore{values: values, samples: 1 << 30, listless: true}
	client := roundsClient(t, store, 3)
	store.refuse = func(conditions string) (int, string, time.Duration) {
		if strings.HasPrefix(conditions, "req^") {
			return 0, "", 0
		}
		return 0, "", time.Minute
	}
	for _, back := range []int64{5, 4, 3} {
		store.roundBack(t, client, back, 0, within, nil)
	}
	store.refuse = nil
	if _, _, asked := store.roundBack(t, client, 2, 0, time.Hour, nil); len(asked) != 1 {
		t.Errorf("once the storage is well it is asked %d times, want 1", len(asked))
	}
}

// Parts there was no time for are not parts the storage did not answer: with
// no permit but its own, every part it asked for was answered.
func TestPartsThereWasNoTimeForDoNotSayTheStorageIsSlow(t *testing.T) {
	const within = 600 * time.Millisecond
	store := &rankingStore{values: flows(400), samples: 1 << 30, listless: true}
	permits := permitsOf(0)
	client := roundsClient(t, store, 0).WithParts(func() (PartPermit, bool) { return permits.take() }, nil)
	whole := func() (int, string, time.Duration) { return 0, "", time.Minute }
	store.refuse = func(conditions string) (int, string, time.Duration) {
		if conditions == "" {
			return whole()
		}
		return 0, "", 110 * time.Millisecond
	}
	for _, back := range []int64{5, 4, 3} {
		store.roundBack(t, client, back, 0, within, nil)
	}
	permits, whole = permitsOf(3), func() (int, string, time.Duration) { return http.StatusGatewayTimeout, "", 0 }
	if _, completion, asked := store.roundBack(t, client, 2, 0, time.Hour, nil); completion.Completeness == execution.CompletenessUnavailable || len(asked) < 2 {
		t.Errorf("with permits free again the next round asked %d and came to %s, want it answered in parts", len(asked), completion.Completeness)
	}
}

// A storage that answers every part, though none holds a series, answers: the
// query is what it does not read whole in time.
func TestAQueryOfNoSeriesWaitedOutIsReadInParts(t *testing.T) {
	store := &rankingStore{values: map[string]func(int64) (int, bool){}, samples: 1 << 30, listless: true}
	client := roundsClient(t, store, 3)
	store.refuse = func(conditions string) (int, string, time.Duration) {
		if conditions == "" {
			return http.StatusGatewayTimeout, "", 0
		}
		return 0, "", 0
	}
	for _, back := range []int64{4, 3} {
		store.roundBack(t, client, back, 0, time.Hour, nil)
	}
	for _, back := range []int64{2, 1} {
		if _, completion, _ := store.roundBack(t, client, back, 0, time.Hour, nil); completion.Completeness != execution.CompletenessFull {
			t.Errorf("round -%d comes to %s, want it answered in parts", back, completion.Completeness)
		}
	}
}
