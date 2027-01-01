// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package activecopy

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/linkdmanage"
)

const source = "built_in_bk"

func fp(n int) string {
	sum := md5.Sum([]byte(fmt.Sprintf("series-%d", n)))
	return hex.EncodeToString(sum[:])
}

// fakeSearch is the link's search over a set of active alerts, by the
// query's own clauses: it refuses a query without the read scope, and
// answers only the alerts of the query's source and fingerprints.
type fakeSearch struct {
	t       *testing.T
	active  map[string]linkdmanage.Alert
	queries []map[string]any
	tenants []string
	errs    []error
	// during runs once, while a search is at the link: after it was answered there, before the copy has the answer.
	during func()
}

func newFakeSearch(t *testing.T) *fakeSearch {
	return &fakeSearch{t: t, active: map[string]linkdmanage.Alert{}}
}

func (f *fakeSearch) open(tenant, strategy, fingerprint string) {
	labels := map[string]json.RawMessage{"strategy_id": json.RawMessage(`"` + strategy + `"`)}
	f.active[fingerprint] = linkdmanage.Alert{AlertID: "a-" + fingerprint, TenantID: tenant, EventSourceID: source, Fingerprint: fingerprint,
		Status: "active", Labels: labels}
}

func (f *fakeSearch) Search(_ context.Context, tenant string, query json.RawMessage, after string, limit int) (linkdmanage.SearchPage, error) {
	var q map[string]any
	if err := json.Unmarshal(query, &q); err != nil {
		f.t.Fatalf("query not an object: %v", err)
	}
	f.queries = append(f.queries, q)
	f.tenants = append(f.tenants, tenant)
	if len(f.errs) > 0 {
		err := f.errs[0]
		f.errs = f.errs[1:]
		if err != nil {
			return linkdmanage.SearchPage{}, err
		}
	}
	filter := q["bool"].(map[string]any)["filter"].([]any)
	var sourceSeen, activeSeen bool
	wanted := map[string]bool{}
	for _, clause := range filter {
		c := clause.(map[string]any)
		if term, ok := c["term"].(map[string]any); ok {
			for field, value := range term {
				switch {
				case field == "event_source_id" && value == source:
					sourceSeen = true
				case field == "status" && value == "active":
					activeSeen = true
				default:
					f.t.Fatalf("unexpected term %s=%v", field, value)
				}
			}
		}
		if terms, ok := c["terms"].(map[string]any); ok {
			for field, values := range terms {
				if field != "fingerprint" {
					f.t.Fatalf("unexpected terms on %s", field)
				}
				if len(values.([]any)) > BatchSize {
					f.t.Fatalf("%d fingerprints in one request", len(values.([]any)))
				}
				for _, v := range values.([]any) {
					wanted[v.(string)] = true
				}
			}
		}
	}
	if !sourceSeen || !activeSeen || len(wanted) == 0 {
		f.t.Fatalf("read without its scope: %s", query)
	}
	page := linkdmanage.SearchPage{}
	for value := range wanted {
		if alert, ok := f.active[value]; ok && alert.TenantID == tenant {
			page.Items = append(page.Items, alert)
		}
	}
	if during := f.during; during != nil {
		f.during = nil
		during()
	}
	return page, nil
}

type clock struct{ at time.Time }

func (c *clock) now() time.Time { return c.at }

func newCopy(t *testing.T, link Searcher, clk *clock) *Copy {
	t.Helper()
	c, err := New(Options{Link: link, EventSourceID: source, Now: clk.now})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestGateHoldsOneRoundThenAnswersFromTheSearch(t *testing.T) {
	link := newFakeSearch(t)
	link.open("t", "1", fp(1))
	clk := &clock{at: time.Unix(1_800_000_000, 0)}
	c := newCopy(t, link, clk)
	if c.Contains("t", "1", fp(1)) || c.Contains("t", "1", fp(2)) {
		t.Fatal("a fingerprint the copy has no word on passed")
	}
	if len(link.queries) != 0 {
		t.Fatal("the gate asked the link inside the lookup")
	}
	c.Pass(context.Background())
	if len(link.queries) != 1 {
		t.Fatalf("requests = %d, want one batch", len(link.queries))
	}
	if !c.Contains("t", "1", fp(1)) {
		t.Fatal("an active alert found by the search did not pass")
	}
	if c.Contains("t", "1", fp(2)) {
		t.Fatal("a miss passed")
	}
	stats := c.Stats()
	if stats.Answers[AnswerUnknown] != 2 || stats.Answers[AnswerSearchHit] != 1 || stats.Outcomes[OutcomeHit] != 1 || stats.Outcomes[OutcomeMiss] != 1 {
		t.Fatalf("stats = %+v", stats)
	}
}

func TestReadsBatchAcrossStrategiesWithoutAStrategyTerm(t *testing.T) {
	link := newFakeSearch(t)
	clk := &clock{at: time.Unix(1_800_000_000, 0)}
	c := newCopy(t, link, clk)
	for n := 0; n < 1100; n++ {
		c.Contains("t", fmt.Sprint(n%7), fp(n))
	}
	c.Contains("u", "1", fp(5000))
	c.Pass(context.Background())
	if len(link.queries) != 4 {
		t.Fatalf("requests = %d, want ceil(1100/500) for one tenant and one for the other", len(link.queries))
	}
	for i, q := range link.queries {
		body, _ := json.Marshal(q)
		if json.Valid(body) && contains(string(body), "strategy_id") {
			t.Fatalf("request %d names a strategy: %s", i, body)
		}
	}
	if link.tenants[3] != "u" {
		t.Fatalf("tenants = %v", link.tenants)
	}
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

func TestBusyOrFailedReadHoldsAndCounts(t *testing.T) {
	for _, tc := range []struct {
		name    string
		err     error
		outcome string
	}{
		{"429", &linkdmanage.StatusError{Route: "search", Status: 429}, OutcomeLinkBusy},
		{"500", &linkdmanage.StatusError{Route: "search", Status: 500}, OutcomeReadFailed},
		{"transport", errors.New("connection reset"), OutcomeReadFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			link := newFakeSearch(t)
			link.open("t", "1", fp(1))
			clk := &clock{at: time.Unix(1_800_000_000, 0)}
			c := newCopy(t, link, clk)
			for n := 0; n < 600; n++ {
				c.Contains("t", "1", fp(n+1))
			}
			link.errs = []error{tc.err}
			c.Pass(context.Background())
			if len(link.queries) != 1 {
				t.Fatalf("requests = %d: the pass went on after a failed read", len(link.queries))
			}
			if c.Contains("t", "1", fp(1)) {
				t.Fatal("held through a failed read, the gate passed")
			}
			if held, judged := c.Holds("t", "1", fp(2)); held || judged {
				t.Fatal("a failed read judged")
			}
			stats := c.Stats()
			if stats.Outcomes[tc.outcome] != 1 || stats.Queued != 600 {
				t.Fatalf("stats = %+v", stats)
			}
			c.Pass(context.Background())
			if !c.Contains("t", "1", fp(1)) {
				t.Fatal("the next pass did not answer what the failed one kept")
			}
		})
	}
}

// A link that answers it cannot search is asked again after a bounded,
// doubling wait, never given up on; the gate holds meanwhile under its own
// answer, and the copy is warned once an episode.
func TestUnsupportedLinkIsRetriedOnABoundedBackoff(t *testing.T) {
	link := newFakeSearch(t)
	clk := &clock{at: time.Unix(1_800_000_000, 0)}
	warned := 0
	c, err := New(Options{Link: link, EventSourceID: source, Now: clk.now, Warn: func(error) { warned++ }})
	if err != nil {
		t.Fatal(err)
	}
	link.open("t", "1", fp(1))
	unsupported := &linkdmanage.StatusError{Route: "search", Status: 404}
	link.errs = []error{unsupported, unsupported, unsupported, unsupported, unsupported, unsupported}
	c.Contains("t", "1", fp(1))
	first := clk.at
	c.Pass(context.Background())
	if len(link.queries) != 1 || warned != 1 || !c.Stats().Unsupported {
		t.Fatalf("queries %d, warned %d, stats %+v", len(link.queries), warned, c.Stats())
	}
	// Held, under its own answer, and not asked before the wait ends.
	if c.Contains("t", "1", fp(1)) || c.Stats().Answers[AnswerLinkUnsupported] != 1 {
		t.Fatalf("gate while unsupported: %+v", c.Stats().Answers)
	}
	clk.at = clk.at.Add(UnsupportedRetryMin - time.Second)
	c.Pass(context.Background())
	if len(link.queries) != 1 {
		t.Fatalf("asked again before the wait: %d", len(link.queries))
	}
	// The wait doubles while the link keeps answering so, up to its bound.
	waits := []time.Duration{}
	last := first
	for asked, tick := 1, 0; asked < 6; tick++ {
		if tick > 3600 {
			t.Fatalf("not asked again within an hour: waits %v", waits)
		}
		clk.at = clk.at.Add(time.Second)
		c.Pass(context.Background())
		if len(link.queries) > asked {
			asked = len(link.queries)
			waits = append(waits, clk.at.Sub(last))
			last = clk.at
		}
	}
	want := []time.Duration{UnsupportedRetryMin, 2 * UnsupportedRetryMin, 4 * UnsupportedRetryMin, 8 * UnsupportedRetryMin, UnsupportedRetryMax}
	for i, wait := range waits {
		if wait != want[i] {
			t.Fatalf("waits %v, want %v", waits, want)
		}
	}
	if warned != 1 || c.Stats().Outcomes[OutcomeLinkUnsupported] != 6 {
		t.Fatalf("warned %d, stats %+v", warned, c.Stats())
	}
	// The link serves its search again: the next retry answers, the episode
	// ends, and a later 501 is a new episode, warned again.
	clk.at = clk.at.Add(UnsupportedRetryMax)
	c.Pass(context.Background())
	if !c.Contains("t", "1", fp(1)) || c.Stats().Unsupported {
		t.Fatalf("after the link came back: %+v", c.Stats())
	}
	link.errs = []error{&linkdmanage.StatusError{Route: "search", Status: 501}}
	c.Holds("t", "1", fp(2))
	c.Pass(context.Background())
	if warned != 2 || !c.Stats().Unsupported {
		t.Fatalf("second episode: warned %d, stats %+v", warned, c.Stats())
	}
	clk.at = clk.at.Add(UnsupportedRetryMin)
	c.Pass(context.Background())
	if c.Stats().Unsupported {
		t.Fatal("the second episode started from the long wait")
	}
}

// A fingerprint the read cannot name is taken out of its batch and
// counted; the rest of the batch is asked in the same pass.
func TestANonNativeFingerprintDoesNotHoldUpItsBatch(t *testing.T) {
	link := newFakeSearch(t)
	clk := &clock{at: time.Unix(1_800_000_000, 0)}
	c := newCopy(t, link, clk)
	link.open("t", "1", fp(1))
	c.Contains("t", "1", fp(1))
	c.Contains("t", "1", "not-a-native-fingerprint")
	c.Contains("t", "1", "0123456789ABCDEF0123456789ABCDEF")
	c.Pass(context.Background())
	stats := c.Stats()
	if len(link.queries) != 1 || !c.Contains("t", "1", fp(1)) || stats.Outcomes[OutcomeFingerprintRefused] != 2 ||
		stats.Outcomes[OutcomeReadFailed] != 0 || stats.Queued != 0 {
		t.Fatalf("queries %d, stats %+v", len(link.queries), stats)
	}
	wanted := link.queries[0]["bool"].(map[string]any)["filter"].([]any)[2].(map[string]any)["terms"].(map[string]any)["fingerprint"].([]any)
	if len(wanted) != 1 || wanted[0] != fp(1) {
		t.Fatalf("asked %v", wanted)
	}
	// A batch of nothing but refused fingerprints sends nothing.
	c.Contains("t", "1", "still-not-native")
	c.Pass(context.Background())
	if len(link.queries) != 1 || c.Stats().Outcomes[OutcomeFingerprintRefused] != 3 {
		t.Fatalf("queries %d, stats %+v", len(link.queries), c.Stats())
	}
}

func TestAMissYoungerThanTheMinimumAgeIsNotJudged(t *testing.T) {
	link := newFakeSearch(t)
	clk := &clock{at: time.Unix(1_800_000_000, 0)}
	c := newCopy(t, link, clk)
	c.Holds("t", "1", fp(1))
	c.Pass(context.Background())
	if held, judged := c.Holds("t", "1", fp(1)); held || judged {
		t.Fatal("one miss judged the alert not open")
	}
	// Not asked again before a search could see what the first could not.
	clk.at = clk.at.Add(MissMinAge / 2)
	c.Holds("t", "1", fp(1))
	c.Pass(context.Background())
	if len(link.queries) != 1 {
		t.Fatalf("requests = %d", len(link.queries))
	}
	// The alert becomes visible: the second search finds it.
	link.open("t", "1", fp(1))
	clk.at = clk.at.Add(MissMinAge)
	c.Holds("t", "1", fp(1))
	c.Pass(context.Background())
	if held, judged := c.Holds("t", "1", fp(1)); !held || !judged {
		t.Fatal("the alert the first search could not see was not found")
	}
	// A run of two misses MissMinAge apart is the link's word.
	c.Holds("t", "1", fp(2))
	c.Pass(context.Background())
	clk.at = clk.at.Add(MissMinAge)
	c.Holds("t", "1", fp(2))
	c.Pass(context.Background())
	if held, judged := c.Holds("t", "1", fp(2)); held || !judged {
		t.Fatal("two misses MissMinAge apart were not judged not open")
	}
}

func TestOwnSendPassesWithoutARequestAndARecoveryForgetsIt(t *testing.T) {
	link := newFakeSearch(t)
	clk := &clock{at: time.Unix(1_800_000_000, 0)}
	c := newCopy(t, link, clk)
	ref := &contract.StrategySnapshotRef{TenantID: "t", StrategyID: 1, Revision: 1}
	abnormal := contract.TriggerEventV1{TenantID: "t", DedupeMD5: fp(1), StrategyRef: ref, EventKind: contract.TriggerEventAbnormal}
	abnormal.PlanRef.StrategyID = "1"
	c.Acknowledged([]contract.TriggerEventV1{abnormal})
	if !c.Contains("t", "1", fp(1)) || !c.KnowsOpen("t", "1") {
		t.Fatal("this process's own ABNORMAL did not pass")
	}
	if held, judged := c.Known("t", "1", fp(1)); !held || !judged {
		t.Fatal("Known does not carry the own send")
	}
	recovery := abnormal
	recovery.EventKind = contract.TriggerEventRecovery
	c.Acknowledged([]contract.TriggerEventV1{recovery})
	if c.Contains("t", "1", fp(1)) || c.KnowsOpen("t", "1") {
		t.Fatal("after its RECOVERY the fingerprint still passed")
	}
	if held, judged := c.Known("t", "1", fp(2)); held || judged {
		t.Fatal("Known judged a fingerprint it has no word on")
	}
	c.Pass(context.Background())
	if len(link.queries) != 1 {
		t.Fatalf("requests = %d: Known queued", len(link.queries))
	}
}

func TestAPassSendsAtMostItsBudget(t *testing.T) {
	link := newFakeSearch(t)
	clk := &clock{at: time.Unix(1_800_000_000, 0)}
	c := newCopy(t, link, clk)
	for n := 0; n < (RequestsPerPass+3)*BatchSize; n++ {
		c.Contains("t", "1", fp(n))
	}
	c.Pass(context.Background())
	if len(link.queries) != RequestsPerPass {
		t.Fatalf("requests = %d, want %d", len(link.queries), RequestsPerPass)
	}
	if got := c.Stats().Queued; got != 3*BatchSize {
		t.Fatalf("queued = %d", got)
	}
}

func TestAnItemOfAnotherStrategyOrSourceIsNotAHit(t *testing.T) {
	link := newFakeSearch(t)
	link.open("t", "2", fp(1))
	clk := &clock{at: time.Unix(1_800_000_000, 0)}
	c := newCopy(t, link, clk)
	c.Contains("t", "1", fp(1))
	c.Pass(context.Background())
	if c.Contains("t", "1", fp(1)) || c.Stats().Outcomes[OutcomeForeignItem] != 1 {
		t.Fatalf("stats = %+v", c.Stats())
	}
}

// Another owner may have ended or opened the alerts of a strategy back after the gap: a miss is let go of, and a hit
// answers the one question that has the link asked again.
func TestAStrategyTrackedAgainAfterAGapAsksTheLinkAgain(t *testing.T) {
	link := newFakeSearch(t)
	link.open("t", "1", fp(1))
	clk := &clock{at: time.Unix(1_800_000_000, 0)}
	c := newCopy(t, link, clk)
	key := StrategyKey{TenantID: "t", StrategyID: "1"}
	c.Track(time.Minute, key)
	for ask := 0; ask < 2; ask++ {
		c.Contains("t", "1", fp(1))
		c.Holds("t", "1", fp(2))
		c.Pass(context.Background())
		clk.at = clk.at.Add(MissMinAge)
	}
	if held, judged := c.Holds("t", "1", fp(2)); held || !judged || !c.Contains("t", "1", fp(1)) {
		t.Fatalf("inside the gap: the one not open held %t judged %t, or the open one held back", held, judged)
	}
	// Away past the gap, the other owner ends one alert and opens the other.
	delete(link.active, fp(1))
	link.open("t", "1", fp(2))
	clk.at = clk.at.Add(untrackedGap + time.Second)
	c.Track(time.Minute, key)
	if _, judged := c.Holds("t", "1", fp(2)); judged {
		t.Fatal("judged by a miss of before the gap")
	}
	c.Contains("t", "1", fp(1))
	c.Pass(context.Background())
	if held, judged := c.Holds("t", "1", fp(2)); !held || !judged {
		t.Fatalf("after the link was asked again: held %t judged %t, want the alert opened meanwhile", held, judged)
	}
	if c.Contains("t", "1", fp(1)) {
		t.Fatal("passed a second time for an alert that ended meanwhile")
	}
}

func TestA502CutsTheBatch(t *testing.T) {
	link := newFakeSearch(t)
	clk := &clock{at: time.Unix(1_800_000_000, 0)}
	c := newCopy(t, link, clk)
	for n := 0; n < BatchSize; n++ {
		c.Contains("t", "1", fp(n))
	}
	link.errs = []error{&linkdmanage.StatusError{Route: "search", Status: 502}}
	c.Pass(context.Background())
	c.Pass(context.Background())
	if len(link.queries) != 3 {
		t.Fatalf("requests = %d, want the failed one then two halves", len(link.queries))
	}
}

func TestReadQueryRefusesOutsideItsScope(t *testing.T) {
	if _, err := ReadQuery("", []string{fp(1)}); err == nil {
		t.Fatal("no source accepted")
	}
	if _, err := ReadQuery(source, nil); err == nil {
		t.Fatal("no fingerprint accepted")
	}
	if _, err := ReadQuery(source, []string{"not-a-fingerprint"}); err == nil {
		t.Fatal("a foreign value accepted")
	}
	many := make([]string, BatchSize+1)
	for i := range many {
		many[i] = fp(i)
	}
	if _, err := ReadQuery(source, many); err == nil {
		t.Fatal("more than a batch accepted")
	}
}

// Acknowledged hands the episode record the envelopes that change it: an
// ABNORMAL the copy held no own send of - a search hit is not one - and
// every RECOVERY; the repeat of an own ABNORMAL changes nothing, and a
// compatibility-protocol envelope never reaches the link.
func TestAcknowledgedReturnsWhatChangesTheEpisodeRecord(t *testing.T) {
	link := newFakeSearch(t)
	clk := &clock{at: time.Unix(1_800_000_000, 0)}
	c := newCopy(t, link, clk)
	ref := &contract.StrategySnapshotRef{TenantID: "t", StrategyID: 1, Revision: 1}
	event := func(kind string, n int) contract.TriggerEventV1 {
		e := contract.TriggerEventV1{TenantID: "t", DedupeMD5: fp(n), StrategyRef: ref, EventKind: kind}
		e.PlanRef.StrategyID = "1"
		return e
	}
	legacy := event(contract.TriggerEventAbnormal, 9)
	legacy.LegacyOutput = &contract.LegacyEventContext{}
	if changed := c.Acknowledged([]contract.TriggerEventV1{event(contract.TriggerEventAbnormal, 1), legacy}); len(changed) != 1 ||
		changed[0].DedupeMD5 != fp(1) {
		t.Fatalf("first ABNORMAL: %v", changed)
	}
	if changed := c.Acknowledged([]contract.TriggerEventV1{event(contract.TriggerEventAbnormal, 1)}); len(changed) != 0 {
		t.Fatalf("a repeated own ABNORMAL changed %v", changed)
	}
	// fp(2) known as a search hit: its first own ABNORMAL is a change.
	link.open("t", "1", fp(2))
	c.Holds("t", "1", fp(2))
	c.Pass(context.Background())
	if held, judged := c.Holds("t", "1", fp(2)); !held || !judged {
		t.Fatal("the hit was not taken")
	}
	if changed := c.Acknowledged([]contract.TriggerEventV1{event(contract.TriggerEventAbnormal, 2)}); len(changed) != 1 {
		t.Fatalf("the first own ABNORMAL of a hit changed %v", changed)
	}
	// fp(1)'s RECOVERY empties the Levels its ABNORMAL opened (none named,
	// so none open): the episode ends. fp(3) was never sent by this process,
	// so which of its Levels are open is not known: its entry, if any, stays,
	// the direction the record may err in.
	if changed := c.Acknowledged([]contract.TriggerEventV1{event(contract.TriggerEventRecovery, 1), event(contract.TriggerEventRecovery, 3)}); len(changed) != 1 ||
		changed[0].DedupeMD5 != fp(1) {
		t.Fatalf("RECOVERY changed %v, want fp(1)'s alone", changed)
	}
	if changed := c.Acknowledged([]contract.TriggerEventV1{event(contract.TriggerEventAbnormal, 1)}); len(changed) != 1 {
		t.Fatalf("an ABNORMAL after the RECOVERY changed %v", changed)
	}
	// A close for its series' absence ends the alert at every Level, so
	// what the copy knows of its Levels does not matter: fp(3), never sent,
	// and fp(2), a search hit the copy then holds no more.
	link.active = map[string]linkdmanage.Alert{}
	for _, n := range []int{3, 2} {
		gone := event(contract.TriggerEventRecovery, n)
		gone.LevelResults = []contract.LevelResultV1{{LevelID: 5, Result: contract.LevelResultRecovery}}
		gone.LevelResults[0].DecisionWindow.Recovery.EndedBy = contract.RecoveryEndedBySeriesAbsent
		if changed := c.Acknowledged([]contract.TriggerEventV1{gone}); len(changed) != 1 || changed[0].DedupeMD5 != fp(n) {
			t.Fatalf("fp(%d)'s close for its series' absence changed %v, want it", n, changed)
		}
		if held, _ := c.Holds("t", "1", fp(n)); held {
			t.Fatalf("the copy holds fp(%d) after its close", n)
		}
	}
}

// A question first asked while the link is unsupported is queued all the
// same: the retry after the wait asks it, and the answer clears the
// unsupported state. Were it not queued, the retry would ask nothing and
// the copy would stay down.
func TestALookupWhileUnsupportedIsQueuedForTheRetry(t *testing.T) {
	link := newFakeSearch(t)
	clk := &clock{at: time.Unix(1_800_000_000, 0)}
	c, err := New(Options{Link: link, EventSourceID: source, Now: clk.now})
	if err != nil {
		t.Fatal(err)
	}
	link.open("t", "1", fp(2))
	link.errs = []error{&linkdmanage.StatusError{Route: "search", Status: 501}}
	c.Contains("t", "1", fp(1))
	c.Pass(context.Background())
	if !c.Stats().Unsupported {
		t.Fatalf("stats %+v", c.Stats())
	}
	if c.Contains("t", "1", fp(2)) {
		t.Fatal("answered while unsupported")
	}
	clk.at = clk.at.Add(UnsupportedRetryMin)
	c.Pass(context.Background())
	if c.Stats().Unsupported || !c.Contains("t", "1", fp(2)) {
		t.Fatalf("after the retry: stats %+v, queries %d", c.Stats(), len(link.queries))
	}
}

// A link that refuses the credential (401, 403) is counted link_refused,
// not read_failed: the fingerprints stay queued and held, and it is told
// once a run, again only after a search is answered. A 500 stays
// read_failed and tells nothing.
func TestARefusedCredentialIsItsOwnOutcome(t *testing.T) {
	link := newFakeSearch(t)
	clk := &clock{at: time.Unix(1_800_000_000, 0)}
	told := 0
	c, err := New(Options{Link: link, EventSourceID: source, Now: clk.now, Refused: func(error) { told++ }})
	if err != nil {
		t.Fatal(err)
	}
	link.open("t", "1", fp(1))
	link.errs = []error{&linkdmanage.StatusError{Route: "search", Status: 401}, &linkdmanage.StatusError{Route: "search", Status: 403},
		nil, &linkdmanage.StatusError{Route: "search", Status: 401}, &linkdmanage.StatusError{Route: "search", Status: 500}}
	c.Contains("t", "1", fp(1))
	for range 2 {
		c.Pass(context.Background())
	}
	if c.Stats().Outcomes[OutcomeLinkRefused] != 2 || c.Stats().Outcomes[OutcomeReadFailed] != 0 || told != 1 {
		t.Fatalf("after 401 and 403: told %d, stats %+v", told, c.Stats().Outcomes)
	}
	if c.Contains("t", "1", fp(1)) || c.Stats().Queued != 1 {
		t.Fatalf("a refused fingerprint was not held and queued: %+v", c.Stats())
	}
	c.Pass(context.Background())
	if !c.Contains("t", "1", fp(1)) {
		t.Fatalf("the answered search did not answer the fingerprint: %+v", c.Stats())
	}
	c.Contains("t", "1", fp(2))
	c.Pass(context.Background())
	if told != 2 || c.Stats().Outcomes[OutcomeLinkRefused] != 3 {
		t.Fatalf("a refusal after an answered search: told %d, stats %+v", told, c.Stats().Outcomes)
	}
	c.Pass(context.Background())
	if c.Stats().Outcomes[OutcomeReadFailed] != 1 || c.Stats().Outcomes[OutcomeLinkRefused] != 3 || told != 2 {
		t.Fatalf("a 500: told %d, stats %+v", told, c.Stats().Outcomes)
	}
}

// A strategy that returns after the gap opens its episodes anew, even when a
// pass ran while it was away. The pass lets an untracked strategy's tracked
// moment go; it used to keep the strategy's own sends, so Track saw a new
// strategy rather than a returning one and the own sends of the absence
// survived it: the returning ABNORMALs read as repeats and the episode record
// was never written for them. Inside the gap the
// own sends stand, pass or no pass.
func TestAStrategyBackAfterTheGapOpensItsEpisodesAnewThoughAPassRan(t *testing.T) {
	for _, test := range []struct {
		name    string
		away    time.Duration
		reopens bool
	}{
		{name: "back after the gap", away: untrackedGap + time.Minute, reopens: true},
		{name: "back inside the gap", away: untrackedGap / 2, reopens: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			link := newFakeSearch(t)
			clk := &clock{at: time.Unix(1_800_000_000, 0)}
			c := newCopy(t, link, clk)
			key := StrategyKey{TenantID: "t", StrategyID: "1"}
			ref := &contract.StrategySnapshotRef{TenantID: "t", StrategyID: 1, Revision: 1}
			abnormal := contract.TriggerEventV1{TenantID: "t", DedupeMD5: fp(1), StrategyRef: ref, EventKind: contract.TriggerEventAbnormal}
			abnormal.PlanRef.StrategyID = "1"
			c.Track(time.Minute, key)
			if changed := c.Acknowledged([]contract.TriggerEventV1{abnormal}); len(changed) != 1 {
				t.Fatalf("the first ABNORMAL changed %v", changed)
			}
			clk.at = clk.at.Add(test.away)
			// The pass of the absence: the strategy is not tracked while it runs.
			c.Pass(context.Background())
			c.Track(time.Minute, key)
			changed := c.Acknowledged([]contract.TriggerEventV1{abnormal})
			if got := len(changed) == 1; got != test.reopens {
				t.Fatalf("the ABNORMAL on return changed %v, want a new episode %t", changed, test.reopens)
			}
		})
	}
}

// The open Levels of a series are known only from this process's own sends:
// an ABNORMAL opens its Levels, a RECOVERY closes them, and the last RECOVERY
// forgets the series; a series learned of by a search, or never seen, is not
// known.
func TestOpenLevelsAreKnownOnlyFromOwnSends(t *testing.T) {
	link := newFakeSearch(t)
	clk := &clock{at: time.Unix(1_800_000_000, 0)}
	c := newCopy(t, link, clk)
	ref := &contract.StrategySnapshotRef{TenantID: "t", StrategyID: 1, Revision: 1}
	event := func(kind string, n int, results ...contract.LevelResultV1) contract.TriggerEventV1 {
		e := contract.TriggerEventV1{TenantID: "t", DedupeMD5: fp(n), StrategyRef: ref, EventKind: kind, LevelResults: results}
		e.PlanRef.StrategyID = "1"
		return e
	}
	// The Level's priority is its id: warning (2) is more severe than info (3).
	result := func(id uint32, value string) contract.LevelResultV1 {
		return contract.LevelResultV1{LevelID: id, Priority: id, Result: value}
	}
	if _, known := c.OpenLevels("t", "1", fp(1)); known {
		t.Fatal("a series never seen has known open Levels")
	}
	c.Acknowledged([]contract.TriggerEventV1{event(contract.TriggerEventAbnormal, 1, result(3, contract.LevelResultAbnormal))})
	c.Acknowledged([]contract.TriggerEventV1{event(contract.TriggerEventAbnormal, 1, result(2, contract.LevelResultAbnormal), result(3, contract.LevelResultAbnormal))})
	if open, known := c.OpenLevels("t", "1", fp(1)); !known || !slices.Equal(open, []uint32{3, 2}) {
		t.Fatalf("after info then warning: %v %t", open, known)
	}
	if changed := c.Acknowledged([]contract.TriggerEventV1{event(contract.TriggerEventRecovery, 1, result(3, contract.LevelResultRecovery))}); len(changed) != 0 {
		t.Fatalf("info's RECOVERY beside open warning changed %v", changed)
	}
	if open, known := c.OpenLevels("t", "1", fp(1)); !known || !slices.Equal(open, []uint32{2}) {
		t.Fatalf("after info recovered: %v %t", open, known)
	}
	if changed := c.Acknowledged([]contract.TriggerEventV1{event(contract.TriggerEventRecovery, 1, result(2, contract.LevelResultRecovery))}); len(changed) != 1 {
		t.Fatalf("the last RECOVERY changed %v, want the episode ended", changed)
	}
	if _, known := c.OpenLevels("t", "1", fp(1)); known {
		t.Fatal("a forgotten series has known open Levels")
	}
	// The link resolves the alert on its standing Level's RECOVERY, the most
	// severe open one, whatever less severe Levels the copy still lists.
	c.Acknowledged([]contract.TriggerEventV1{event(contract.TriggerEventAbnormal, 3, result(3, contract.LevelResultAbnormal))})
	c.Acknowledged([]contract.TriggerEventV1{event(contract.TriggerEventAbnormal, 3, result(2, contract.LevelResultAbnormal))})
	if changed := c.Acknowledged([]contract.TriggerEventV1{event(contract.TriggerEventRecovery, 3, result(2, contract.LevelResultRecovery))}); len(changed) != 1 {
		t.Fatalf("the standing Level's RECOVERY beside open info changed %v, want the episode ended", changed)
	}
	if _, known := c.OpenLevels("t", "1", fp(3)); known {
		t.Fatal("the standing Level's RECOVERY left the series known")
	}
	// A detect priority set against the Level ids does not move the Level
	// the link keeps the alert at: the lowest id, as its severity table and
	// Python rank them. Level 2's RECOVERY, the lower priority, leaves the
	// alert at Level 1 open; Level 1's ends it.
	inverted := func(id uint32, value string) contract.LevelResultV1 {
		return contract.LevelResultV1{LevelID: id, Priority: 3 - id, Result: value}
	}
	c.Acknowledged([]contract.TriggerEventV1{event(contract.TriggerEventAbnormal, 4, inverted(1, contract.LevelResultAbnormal), inverted(2, contract.LevelResultAbnormal))})
	if changed := c.Acknowledged([]contract.TriggerEventV1{event(contract.TriggerEventRecovery, 4, inverted(2, contract.LevelResultRecovery))}); len(changed) != 0 {
		t.Fatalf("Level 2's RECOVERY under Level 1, its priority inverted, changed %v", changed)
	}
	if changed := c.Acknowledged([]contract.TriggerEventV1{event(contract.TriggerEventRecovery, 4, inverted(1, contract.LevelResultRecovery))}); len(changed) != 1 {
		t.Fatalf("Level 1's RECOVERY, its priority inverted, changed %v, want the episode ended", changed)
	}
	link.open("t", "1", fp(2))
	c.Holds("t", "1", fp(2))
	c.Pass(context.Background())
	if _, known := c.OpenLevels("t", "1", fp(2)); known {
		t.Fatal("a series learned of by a search has known open Levels")
	}
}

// Let go of for a Query Group's strategies, the copy's misses of them -
// judged and young - are asked of the link again, so an alert another owner
// opened meanwhile is found rather than read as missed for MissLife: its
// RECOVERY passes once the search finds it. Their hits stay, and another
// strategy's misses stay judged. The count says how many were let go of.
func TestTheMissesOfAStrategyLetGoOfAreAskedAgain(t *testing.T) {
	link := newFakeSearch(t)
	link.open("t", "1", fp(3))
	clk := &clock{at: time.Unix(1_800_000_000, 0)}
	c := newCopy(t, link, clk)
	judge := func(strategy string, n int) {
		c.Holds("t", strategy, fp(n))
		c.Pass(context.Background())
	}
	// Judged misses of strategies 1 and 2, a young miss and a hit of 1.
	judge("1", 1)
	judge("2", 2)
	clk.at = clk.at.Add(MissMinAge)
	judge("1", 1)
	judge("2", 2)
	judge("1", 4)
	judge("1", 3)
	if held, judged := c.Holds("t", "1", fp(1)); held || !judged {
		t.Fatal("strategy 1's miss is not judged before it is let go of")
	}
	// Another owner opens strategy 1's alert of fp(1) while the Query Group
	// is away.
	link.open("t", "1", fp(1))
	if forgotten := c.ForgetMisses([]string{"1", "absent"}); forgotten != 2 || c.Stats().MissesForgotten != 2 {
		t.Fatalf("let go of %d misses (counted %d), want strategy 1's judged and young ones", forgotten, c.Stats().MissesForgotten)
	}
	if held, judged := c.Holds("t", "1", fp(3)); !held || !judged {
		t.Fatal("strategy 1's hit was let go of")
	}
	if held, judged := c.Holds("t", "2", fp(2)); held || !judged {
		t.Fatal("strategy 2's judged miss was let go of")
	}
	if c.Contains("t", "1", fp(1)) {
		t.Fatal("the alert opened meanwhile passed its RECOVERY before the link was asked")
	}
	c.Pass(context.Background())
	if !c.Contains("t", "1", fp(1)) {
		t.Fatal("the alert opened meanwhile is still read as missed")
	}
	if forgotten := c.ForgetMisses(nil); forgotten != 0 {
		t.Fatalf("no strategies let go of %d misses", forgotten)
	}
	var none *Copy
	if none.ForgetMisses([]string{"1"}) != 0 {
		t.Fatal("no copy let go of misses")
	}
}

func TestPriorChecks(t *testing.T) {
	link := newFakeSearch(t)
	clk := &clock{at: time.Unix(1_800_000_000, 0)}
	c := newCopy(t, link, clk)
	ctx := context.Background()
	var ids []string
	for i := 0; i < 501; i++ {
		id := fp(i)
		ids = append(ids, id)
		link.open("t", "21", id)
		a := link.active[id]
		a.BeginAt, _ = json.Marshal(clk.at)
		link.active[id] = a
	}
	delete(link.active, ids[20])
	link.open("t", "22", ids[40])
	if got := c.PriorOpenings(ctx, "t", "21", ids); len(got) != 499 || got[ids[20]] != 0 || got[ids[40]] != 0 || got[ids[500]] != clk.at.Unix() || len(link.queries) != 2 {
		t.Fatalf("reads=%d hits=%d", len(link.queries), len(got))
	}
	if open, known := c.Known("t", "21", ids[500]); open || known {
		t.Fatal("batch result leaked")
	}
	link.errs = []error{errors.New("service unavailable"), errors.New("still unavailable")}
	if got := c.PriorOpenings(ctx, "t", "21", ids[:1]); len(got) != 0 {
		t.Fatal("assumed active on failure")
	}
	for i := 0; i < RequestsPerPass; i++ {
		c.PriorOpenings(ctx, "t", "21", ids[:1])
	}
	if len(link.queries) != RequestsPerPass {
		t.Fatal(len(link.queries))
	}
	clk.at = clk.at.Add(PassInterval)
	if len(c.PriorOpenings(ctx, "t", "21", ids[:1])) != 1 {
		t.Fatal("stuck after limit")
	}
	t.Logf("501 keys, 2 calls, 499 eligible. At limit %d requests, next interval resumes", RequestsPerPass)
}
