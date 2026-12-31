// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package saltswitch

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/go-redis/redis/v8"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/access"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// fakeHash answers HGETALL with values, or err, counting the reads.
type fakeHash struct {
	values map[string]string
	err    error
	reads  int
}

func (hash *fakeHash) HGetAll(context.Context, string) *redis.StringStringMapCmd {
	hash.reads++
	return redis.NewStringStringMapResult(hash.values, hash.err)
}

// heard is what a reader or a decision said, in order.
type heard struct {
	results []string
	tables  []string
}

func (h *heard) read(result, table string) {
	h.results = append(h.results, result)
	if table != "" {
		h.tables = append(h.tables, table)
	}
}

func readerOf(hash *fakeHash, clock *time.Time, h *heard) *Reader {
	return NewReader(hash, "bk_monitorv3.ce.cache", 10*time.Second, func() time.Time { return *clock }, h.read)
}

// A table's record is the JSON list of its switchovers. An entry of a kind outside the three, a from that is not
// positive, or a to before its from is refused by name and the rest kept; a value that is no list is refused whole. A
// to that is null is a switchover still under way.
func TestARecordKeepsItsGoodEntriesAndRefusesTheRestByName(t *testing.T) {
	windows, refused, whole := parseRecord(`[{"kind":"enable","from":1000,"to":1180,"applied":true},` +
		`{"kind":"rekey","from":2000,"to":null,"applied":false},{"kind":"split","from":3000,"to":3100},` +
		`{"kind":"disable","from":0,"to":10},{"kind":"disable","from":4000,"to":3990}]`)
	want := []Window{{Kind: KindEnable, From: 1000, To: 1180, Applied: true}, {Kind: KindRekey, From: 2000}}
	if !whole || refused != 3 || !reflect.DeepEqual(windows, want) {
		t.Fatalf("read %+v, %d refused, whole %t; want %+v and three refused", windows, refused, whole, want)
	}
	for _, value := range []string{`{"kind":"enable"}`, `null`, `not json`} {
		if _, _, whole := parseRecord(value); whole {
			t.Errorf("%s read as a list", value)
		}
	}
}

// The hash as the reader holds it: none at all is no switchover, as every deployment without salt has, and is said
// absent; a hash of another schema or a read that failed keeps the copy held. A record refused whole keeps that
// table's copy held, one with an entry refused keeps its good entries, and either is said record_malformed with its
// table; no copy held, the table has none. A copy is read again only past the interval.
func TestTheReaderHoldsTheHashAsLastReadAndSaysWhatEachReadCameTo(t *testing.T) {
	clock := time.Unix(1_700_000_000, 0)
	hash := &fakeHash{}
	h := &heard{}
	reader := readerOf(hash, &clock, h)
	ctx := context.Background()
	if got := reader.Windows(ctx); len(got) != 0 || !reflect.DeepEqual(h.results, []string{ReadAbsent}) {
		t.Fatalf("no hash: %v, heard %v; want none, absent", got, h.results)
	}
	hash.values = map[string]string{"__schema__": "1",
		"tenant|system.cpu_summary": `[{"kind":"enable","from":1000,"to":1180,"applied":true}]`,
		"tenant|system.mem":         `[{"kind":"enable","from":1000,"to":null,"applied":false}]`}
	clock = clock.Add(5 * time.Second)
	if got := reader.Windows(ctx); len(got) != 0 || hash.reads != 1 {
		t.Fatalf("within the interval: %v after %d reads; want the copy held, not read again", got, hash.reads)
	}
	clock = clock.Add(10 * time.Second)
	first := reader.Windows(ctx)
	if len(first) != 2 || first["tenant|system.mem"][0].To != 0 {
		t.Fatalf("read %v; want both tables, the memory one still switching", first)
	}
	h.results, h.tables = nil, nil
	hash.values = map[string]string{"__schema__": "1",
		"tenant|system.cpu_summary": `oops`,
		"tenant|system.mem":         `[{"kind":"enable","from":1000,"to":1300,"applied":true},{"kind":"bogus","from":1}]`,
		"tenant|system.disk":        `{"not":"a list"}`,
		"system.net":                `[{"kind":"enable","from":1000,"to":1300,"applied":true}]`}
	clock = clock.Add(10 * time.Second)
	second := reader.Windows(ctx)
	if !reflect.DeepEqual(second["tenant|system.cpu_summary"], first["tenant|system.cpu_summary"]) ||
		len(second["tenant|system.mem"]) != 1 || second["tenant|system.mem"][0].To != 1300 || len(second["tenant|system.disk"]) != 0 {
		t.Fatalf("read %v; want the cpu copy held, memory's good entry, nothing for disk", second)
	}
	if len(h.tables) != 4 || h.results[len(h.results)-1] != ReadOK || len(second) != 2 {
		t.Fatalf("heard %v of %v, read %v; want record_malformed for the three tables and the field naming no tenant, "+
			"and the read ok", h.results, h.tables, second)
	}
	for _, change := range []struct {
		name   string
		values map[string]string
		err    error
		result string
	}{
		{"another schema", map[string]string{"__schema__": "2"}, nil, ReadSchemaUnsupported},
		{"a failed read", nil, errors.New("down"), ReadFailed},
	} {
		h.results = nil
		hash.values, hash.err = change.values, change.err
		clock = clock.Add(10 * time.Second)
		if got := reader.Windows(ctx); !reflect.DeepEqual(got, second) || !reflect.DeepEqual(h.results, []string{change.result}) {
			t.Fatalf("%s: %v, heard %v; want the copy held and %s", change.name, got, h.results, change.result)
		}
	}
	h.results = nil
	hash.values, hash.err = nil, nil
	clock = clock.Add(10 * time.Second)
	if got := reader.Windows(ctx); len(got) != 0 || !reflect.DeepEqual(h.results, []string{ReadAbsent}) {
		t.Fatalf("the hash gone: %v, heard %v; want no switchover held, absent", got, h.results)
	}
}

const tenant = "tenant"

var (
	planA = execution.PlanIdentity{TenantID: tenant, BusinessID: "2", StrategyID: "1"}
	planB = execution.PlanIdentity{TenantID: tenant, BusinessID: "2", StrategyID: "2"}
)

// frozenOf is a Slot's frozen facts: each Plan reading one requirement of its own over the query given, its window
// [start, end] before the Slot.
func frozenOf(inputs map[execution.PlanIdentity]struct {
	query      execution.QueryPlanFacts
	start, end int64
}) access.FrozenPlan {
	frozen := access.FrozenPlan{QueryFacts: map[execution.LogicalQueryRef]execution.QueryPlanFacts{}}
	for plan, input := range inputs {
		ref := execution.LogicalQueryRef("query-" + plan.StrategyID)
		frozen.DuePlans = append(frozen.DuePlans, execution.DuePlan{Identity: plan})
		frozen.QueryFacts[ref] = input.query
		frozen.Requirements = append(frozen.Requirements, execution.DataRequirement{RequirementID: execution.RequirementID(ref),
			LogicalQueryRef: ref, RelativeWindow: execution.RelativeQueryWindow{StartOffsetSeconds: input.start, EndOffsetSeconds: input.end},
			Consumers: []execution.DataRequirementConsumer{{Consumer: execution.ConsumerRef{Plan: plan}}}})
	}
	return frozen
}

func table(name string) execution.QueryPlanFacts {
	return execution.QueryPlanFacts{QueryList: []execution.QueryClause{{TableID: name}}}
}

func skipsOver(t *testing.T, values map[string]string, h *heard) *Skips {
	t.Helper()
	clock := time.Unix(1_700_000_000, 0)
	values["__schema__"] = "1"
	return &Skips{Reader: readerOf(&fakeHash{values: values}, &clock, &heard{}), Observe: func(result string) {
		h.results = append(h.results, result)
	}}
}

// A Plan whose input reads across a switchover of its table is skipped, SALT_SWITCHOVER, whichever way the switchover
// biases what it reads - salt turned on reads high, a rekey reads low where old and new meet - and one whose read
// starts after it ends, or ends before it begins, is not. The read reaches back from the provider window's start by
// VM's lookback, five minutes. A switchover still under way reaches every read after its from.
func TestAPlanIsSkippedWhereItsReadCrossesASwitchoverOfItsTable(t *testing.T) {
	const slot = int64(10_000)
	skip := execution.ReasonCode(contract.ReasonSaltSwitchover)
	for _, test := range []struct {
		name   string
		record string
		skip   bool
	}{
		{"salt turned on inside the read", `[{"kind":"enable","from":9900,"to":9960,"applied":true}]`, true},
		{"a rekey across the read's end", `[{"kind":"rekey","from":9930,"to":10100,"applied":true}]`, true},
		{"a switchover the lookback reaches", `[{"kind":"disable","from":9500,"to":9600,"applied":true}]`, true},
		{"one ended before the lookback", `[{"kind":"enable","from":9000,"to":9579,"applied":true}]`, false},
		{"one begun a second after the read", `[{"kind":"enable","from":9941,"to":10100,"applied":true}]`, false},
		{"one ending as the lookback begins", `[{"kind":"enable","from":9000,"to":9580,"applied":true}]`, true},
		{"one beginning as the read ends", `[{"kind":"disable","from":9940,"to":10100,"applied":true}]`, true},
		{"one still under way, begun before", `[{"kind":"enable","from":5000,"to":null,"applied":false}]`, true},
		{"one still under way, begun after", `[{"kind":"enable","from":10500,"to":null,"applied":false}]`, false},
	} {
		h := &heard{}
		skips := skipsOver(t, map[string]string{"tenant|system.cpu_summary": test.record}, h)
		frozen := frozenOf(map[execution.PlanIdentity]struct {
			query      execution.QueryPlanFacts
			start, end int64
		}{planA: {table("system.cpu_summary"), -120, -60}, planB: {table("system.mem"), -120, -60}})
		got := skips.PlanSkips(context.Background(), execution.EvaluationTime(slot), frozen, true)
		want := map[execution.PlanIdentity]execution.ReasonCode(nil)
		if test.skip {
			want = map[execution.PlanIdentity]execution.ReasonCode{planA: skip}
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s: skipped %v, want %v", test.name, got, want)
		}
	}
}

// An algorithm comparing with a day before reads a window that far back, so a switchover is read across again on each
// day after it the algorithm reaches: the Plan is skipped at the switchover's time a day later, a third day later where
// it reads three days back - and not where its farthest day does not reach.
func TestAHistoryReadIsSkippedOnEachDayItReachesBackToTheSwitchover(t *testing.T) {
	const to, day = int64(100_060), int64(86_400)
	record := `[{"kind":"enable","from":100000,"to":100060,"applied":true}]`
	history := func(days int64) access.FrozenPlan {
		return frozenOf(map[execution.PlanIdentity]struct {
			query      execution.QueryPlanFacts
			start, end int64
		}{planA: {table("system.cpu_summary"), -(days*day + 120), -days * day}})
	}
	for _, test := range []struct {
		name string
		slot int64
		days int64
		skip bool
	}{
		{"a day after, reading a day back", to + day + 60, 1, true},
		{"three days after, reading three days back", to + 3*day + 60, 3, true},
		{"eight days after, reading seven back", to + 8*day + 60, 7, false},
		{"a day after, reading the Slot's own period", to + day + 60, 0, false},
	} {
		h := &heard{}
		got := skipsOver(t, map[string]string{"tenant|system.cpu_summary": record}, h).PlanSkips(context.Background(),
			execution.EvaluationTime(test.slot), history(test.days), true)
		if skipped := got[planA] != ""; skipped != test.skip {
			t.Errorf("%s: skipped %t, want %t", test.name, skipped, test.skip)
		}
	}
}

// A PromQL Plan is held to the tables its selectors name, bkmonitor:<db>:<table>:<metric>; one whose expression names a
// data label or no table for some selector, as one whose query clause names a data label, is held to every switchover
// of its tenant - skipped_tenant where one is read across, unresolved where none is - and to no other tenant's. Each
// round decided is heard, and a Plan nothing is held against is not. A table is matched whatever its case.
func TestAPlanIsHeldToItsTablesOrWhereTheyAreNotAllKnownToItsTenant(t *testing.T) {
	promql := func(expression string) execution.QueryPlanFacts {
		return execution.QueryPlanFacts{PromQL: &execution.PromQLQuery{Expression: expression}}
	}
	record := `[{"kind":"enable","from":9900,"to":9960,"applied":true}]`
	for _, test := range []struct {
		name   string
		query  execution.QueryPlanFacts
		values map[string]string
		skip   bool
		heard  []string
	}{
		{"names the table switching", promql(`sum(rate(bkmonitor:system:cpu_summary:usage[1m]))`),
			map[string]string{"tenant|system.cpu_summary": record}, true, []string{RoundSkipped}},
		{"names another table", promql(`sum(rate(bkmonitor:system:mem:used[1m]))`),
			map[string]string{"tenant|system.cpu_summary": record}, false, nil},
		{"names a data label: its tenant switching", promql(`sum(rate(bkmonitor:mylabel:usage[1m]))`),
			map[string]string{"tenant|system.cpu_summary": record}, true, []string{RoundSkippedTenant}},
		{"names a data label: its tenant switching outside the read", promql(`sum(rate(bkmonitor:mylabel:usage[1m]))`),
			map[string]string{"tenant|system.cpu_summary": `[{"kind":"enable","from":1,"to":2,"applied":true}]`}, false,
			[]string{RoundUnresolved}},
		{"names a data label: another tenant switching", promql(`sum(rate(bkmonitor:mylabel:usage[1m]))`),
			map[string]string{"other|system.cpu_summary": record}, false, nil},
		{"a query clause on a data label: its tenant switching", table("mylabel"),
			map[string]string{"tenant|system.cpu_summary": record}, true, []string{RoundSkippedTenant}},
		{"a query clause on the table switching, cased otherwise", table("System.CPU_Summary"),
			map[string]string{"tenant|system.CPU_summary": record}, true, []string{RoundSkipped}},
	} {
		h := &heard{}
		frozen := frozenOf(map[execution.PlanIdentity]struct {
			query      execution.QueryPlanFacts
			start, end int64
		}{planA: {test.query, -120, -60}})
		got := skipsOver(t, test.values, h).PlanSkips(context.Background(), execution.EvaluationTime(10_000), frozen, true)
		if skipped := got[planA] != ""; skipped != test.skip || !reflect.DeepEqual(h.results, test.heard) {
			t.Errorf("%s: skipped %t, heard %v; want %t, %v", test.name, skipped, h.results, test.skip, test.heard)
		}
	}
}

// No hash, or a hash with no record of any table, skips nothing and decides nothing.
func TestNoSwitchoverHeldSkipsNothing(t *testing.T) {
	clock := time.Unix(1_700_000_000, 0)
	h := &heard{}
	skips := &Skips{Reader: readerOf(&fakeHash{}, &clock, &heard{}), Observe: func(result string) {
		h.results = append(h.results, result)
	}}
	frozen := frozenOf(map[execution.PlanIdentity]struct {
		query      execution.QueryPlanFacts
		start, end int64
	}{planA: {table("system.cpu_summary"), -120, -60}})
	if got := skips.PlanSkips(context.Background(), execution.EvaluationTime(10_000), frozen, true); got != nil || len(h.results) != 0 {
		t.Fatalf("skipped %v, heard %v; want nothing", got, h.results)
	}
}

// A Plan skipped for one input stays skipped whatever another of its inputs comes to: here its own period reads across
// the switchover of its table, and its history read of a data label a day back, held to its tenant, reads across none.
func TestAPlanSkippedForOneInputIsSkippedWhateverItsOthersComeTo(t *testing.T) {
	const day = int64(86_400)
	h := &heard{}
	skips := skipsOver(t, map[string]string{"tenant|system.cpu_summary": `[{"kind":"enable","from":9900,"to":9960,"applied":true}]`}, h)
	frozen := access.FrozenPlan{QueryFacts: map[execution.LogicalQueryRef]execution.QueryPlanFacts{
		"own": table("system.cpu_summary"), "history": table("mylabel"),
	}, DuePlans: []execution.DuePlan{{Identity: planA}}}
	for _, input := range []struct {
		ref        execution.LogicalQueryRef
		start, end int64
	}{{"own", -120, -60}, {"history", -(day + 120), -day}} {
		frozen.Requirements = append(frozen.Requirements, execution.DataRequirement{RequirementID: execution.RequirementID(input.ref),
			LogicalQueryRef: input.ref, RelativeWindow: execution.RelativeQueryWindow{StartOffsetSeconds: input.start, EndOffsetSeconds: input.end},
			Consumers: []execution.DataRequirementConsumer{{Consumer: execution.ConsumerRef{Plan: planA}}}})
	}
	got := skips.PlanSkips(context.Background(), execution.EvaluationTime(10_000), frozen, true)
	if got[planA] != execution.ReasonCode(contract.ReasonSaltSwitchover) || !reflect.DeepEqual(h.results, []string{RoundSkipped}) {
		t.Fatalf("skipped %v, heard %v; want the Plan skipped, heard once", got, h.results)
	}
}

// A Plan whose input names a data label - a query clause's table id with no database, or a PromQL metric named
// bkmonitor:<data label>:<metric> - is held to the switchovers of the tables it resolves to where the publisher lists
// the label (__data_labels__, its field <tenant>|<data label> the union of those tables' switchovers): skipped where its
// read crosses one, by the label's field; read as any other where the label is listed with no field of its own - it
// resolves to tables with none. A label the publisher does not list for the Plan's tenant, or a hash of a publisher
// that lists none, holds the Plan to every switchover of its tenant as before. A label is matched whatever its case.
func TestAPlanNamingADataLabelIsHeldToTheTablesItResolvesTo(t *testing.T) {
	promql := func(expression string) execution.QueryPlanFacts {
		return execution.QueryPlanFacts{PromQL: &execution.PromQLQuery{Expression: expression}}
	}
	enable := `[{"applied":true,"from":1795759200,"kind":"enable","to":1795759320}]`
	published := map[string]string{
		"__data_labels__": `["tenant|k8s","tenant|quiet","tenant|shared","other|elsewhere"]`,
		"tenant|2_a.base": enable,
		"tenant|2_b.base": `[{"applied":false,"from":1795759500,"kind":"rekey","to":null}]`,
		"tenant|k8s":      enable,
		"tenant|shared":   `[{"applied":true,"from":1795759200,"kind":"enable","to":1795759320},{"applied":false,"from":1795759500,"kind":"rekey","to":null}]`,
	}
	unlisted := map[string]string{}
	for field, value := range published {
		if field != "__data_labels__" {
			unlisted[field] = value
		}
	}
	for _, test := range []struct {
		name   string
		query  execution.QueryPlanFacts
		values map[string]string
		table  string
		heard  []string
	}{
		{"a clause on a label switching", table("k8s"), published, "tenant|k8s", []string{RoundSkipped}},
		{"a clause on a label switching, cased otherwise", table("K8S"), published, "tenant|k8s", []string{RoundSkipped}},
		{"a selector of a label switching", promql(`sum(rate(bkmonitor:k8s:usage[1m]))`), published, "tenant|k8s", []string{RoundSkipped}},
		{"a clause on a label listed with no field", table("quiet"), published, "", nil},
		{"a selector of a label listed with no field", promql(`sum(rate(bkmonitor:quiet:usage[1m]))`), published, "", nil},
		{"a clause on a label not listed", table("unlisted"), published, "tenant|2_a.base", []string{RoundSkippedTenant}},
		{"a clause on a label of another tenant's list", table("elsewhere"), published, "tenant|2_a.base", []string{RoundSkippedTenant}},
		{"a clause on a label, the hash listing none", table("k8s"), unlisted, "tenant|2_a.base", []string{RoundSkippedTenant}},
	} {
		h := &heard{}
		frozen := frozenOf(map[execution.PlanIdentity]struct {
			query      execution.QueryPlanFacts
			start, end int64
		}{planA: {test.query, -120, -60}})
		values := map[string]string{}
		for field, value := range test.values {
			values[field] = value
		}
		skips := skipsOver(t, values, h)
		var said []Skip
		skips.Skipped = func(skip Skip) { said = append(said, skip) }
		got := skips.PlanSkips(context.Background(), execution.EvaluationTime(1_795_759_300), frozen, true)
		if skipped := got[planA] != ""; skipped != (test.table != "") || !reflect.DeepEqual(h.results, test.heard) {
			t.Errorf("%s: skipped %t, heard %v; want %t, %v", test.name, skipped, h.results, test.table != "", test.heard)
			continue
		}
		if test.table != "" && (len(said) != 1 || said[0].Table != test.table) {
			t.Errorf("%s: said %+v, want skipped for %s", test.name, said, test.table)
		}
	}
}

// A name the publisher could not resolve as a data label it lists under __data_labels_refused__ (two spellings that
// differ only in case, a dotless label named like a dotless table, a first segment empty). The query service reads a
// dotted name as the label's tables and the table its first two segments name, and the publisher writes a dotted label
// it resolves under the same field as that table, the union of both: such a name is read by its field like a table. A
// refused one is held to every switchover of its tenant, as a dotless label not listed is - not read as a table with no
// switchover. A refused name of another tenant's list changes nothing; a list that does not read is refused by name.
func TestADottedNameThePublisherRefusesAsALabelIsHeldToItsTenant(t *testing.T) {
	enable := `[{"applied":true,"from":1795759200,"kind":"enable","to":1795759320}]`
	published := map[string]string{
		"__data_labels__":                  `["tenant|k8s_cluster.bcs_k8s_00000"]`,
		"__data_labels_refused__":          `["tenant|x.dup","tenant|.hidden","other|y.dup"]`,
		"tenant|2_a.base":                  enable,
		"tenant|k8s_cluster.bcs_k8s_00000": enable,
	}
	for _, test := range []struct {
		name   string
		query  execution.QueryPlanFacts
		values map[string]string
		table  string
		heard  []string
	}{
		{"a dotted label listed, by its field", table("k8s_cluster.bcs_k8s_00000"), published, "tenant|k8s_cluster.bcs_k8s_00000", []string{RoundSkipped}},
		{"a dotted name refused", table("x.dup"), published, "tenant|2_a.base", []string{RoundSkippedTenant}},
		{"a dotted name refused, cased otherwise", table("X.Dup"), published, "tenant|2_a.base", []string{RoundSkippedTenant}},
		{"a name refused with its first segment empty", table(".hidden"), published, "tenant|2_a.base", []string{RoundSkippedTenant}},
		{"a dotted name another tenant's list refuses", table("y.dup"), published, "", nil},
		{"a dotted table with no switchover", table("2_c.base"), published, "", nil},
	} {
		h := &heard{}
		frozen := frozenOf(map[execution.PlanIdentity]struct {
			query      execution.QueryPlanFacts
			start, end int64
		}{planA: {test.query, -120, -60}})
		values := map[string]string{}
		for field, value := range test.values {
			values[field] = value
		}
		skips := skipsOver(t, values, h)
		var said []Skip
		skips.Skipped = func(skip Skip) { said = append(said, skip) }
		got := skips.PlanSkips(context.Background(), execution.EvaluationTime(1_795_759_300), frozen, true)
		if skipped := got[planA] != ""; skipped != (test.table != "") || !reflect.DeepEqual(h.results, test.heard) {
			t.Errorf("%s: skipped %t, heard %v; want %t, %v", test.name, skipped, h.results, test.table != "", test.heard)
			continue
		}
		if test.table != "" && (len(said) != 1 || said[0].Table != test.table) {
			t.Errorf("%s: said %+v, want skipped for %s", test.name, said, test.table)
		}
	}

	// A refused list that does not read is refused by name, and, none held before it, refuses nothing.
	values := map[string]string{"__data_labels_refused__": `not a list`, "tenant|2_a.base": enable}
	h := &heard{}
	skips := skipsOver(t, values, h)
	frozen := frozenOf(map[execution.PlanIdentity]struct {
		query      execution.QueryPlanFacts
		start, end int64
	}{planA: {table("x.dup"), -120, -60}})
	if got := skips.PlanSkips(context.Background(), execution.EvaluationTime(1_795_759_300), frozen, true); len(got) != 0 {
		t.Errorf("a refused list that does not read: skipped %v, want nothing", got)
	}
	if health := skips.Reader.Health(context.Background(), time.Unix(1_795_759_300, 0)); !slices.Contains(health.Malformed, "__data_labels_refused__") {
		t.Errorf("a refused list that does not read: malformed %v, want __data_labels_refused__ named", health.Malformed)
	}
}

// The refused list is the publisher's latest: a name it no longer lists - the hash read again without the field, which
// the publisher leaves out when it refuses none - is read by its field again, as a table. A list that does not read keeps
// the one held, as a table's record that does not read keeps its own, and is refused by name: a name the publisher
// refused is not let through for a read that went wrong.
func TestTheRefusedListHeldIsTheLatestThatReads(t *testing.T) {
	enable := `[{"applied":true,"from":1795759200,"kind":"enable","to":1795759320}]`
	hash := &fakeHash{values: map[string]string{
		"__schema__": "1", "__data_labels_refused__": `["tenant|x.dup"]`, "tenant|2_a.base": enable,
	}}
	clock := time.Unix(1_700_000_000, 0)
	skips := &Skips{Reader: readerOf(hash, &clock, &heard{})}
	frozen := frozenOf(map[execution.PlanIdentity]struct {
		query      execution.QueryPlanFacts
		start, end int64
	}{planA: {table("x.dup"), -120, -60}})
	heldToTenant := func() bool {
		return skips.PlanSkips(context.Background(), execution.EvaluationTime(1_795_759_300), frozen, true)[planA] != ""
	}
	if !heldToTenant() {
		t.Fatalf("listed refused: want x.dup held to its tenant's switchovers")
	}

	hash.values["__data_labels_refused__"] = `not a list`
	clock = clock.Add(11 * time.Second)
	if !heldToTenant() {
		t.Errorf("a refused list that does not read: want the list held kept, x.dup still held to its tenant")
	}
	if health := skips.Reader.Health(context.Background(), clock); !slices.Contains(health.Malformed, "__data_labels_refused__") {
		t.Errorf("a refused list that does not read: malformed %v, want __data_labels_refused__ named", health.Malformed)
	}

	delete(hash.values, "__data_labels_refused__")
	clock = clock.Add(11 * time.Second)
	if heldToTenant() {
		t.Errorf("no longer refused: want x.dup read by its field again, a table with no switchover")
	}
}

// A decision taken uncounted - a Slot planned again within its attempt, or supplemented - skips what the counted one
// skips and says nothing: no round result is heard and no skipped line is written, so an attempt of a polled round is
// counted once however often it is planned (016 section 5.7).
func TestADecisionTakenUncountedSkipsAlikeAndSaysNothing(t *testing.T) {
	h := &heard{}
	skips := skipsOver(t, map[string]string{"tenant|system.cpu_summary": `[{"kind":"enable","from":9900,"to":9960,"applied":true}]`}, h)
	lines := 0
	skips.Skipped = func(Skip) { lines++ }
	frozen := frozenOf(map[execution.PlanIdentity]struct {
		query      execution.QueryPlanFacts
		start, end int64
	}{planA: {table("system.cpu_summary"), -120, -60}})
	uncounted := skips.PlanSkips(context.Background(), execution.EvaluationTime(10_000), frozen, false)
	if len(h.results) != 0 || lines != 0 {
		t.Fatalf("uncounted: heard %v and %d lines; want nothing said", h.results, lines)
	}
	counted := skips.PlanSkips(context.Background(), execution.EvaluationTime(10_000), frozen, true)
	if !reflect.DeepEqual(uncounted, counted) || len(counted) != 1 || len(h.results) != 1 || lines != 1 {
		t.Fatalf("uncounted %v, counted %v, heard %v, %d lines; want the same skip, said once by the counted one",
			uncounted, counted, h.results, lines)
	}
}
