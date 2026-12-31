// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package controlplane

import (
	"reflect"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
)

// A space's route puts on a table the filter the unified query reads off it; a table it holds no entry for, and a
// filter the realtime point cannot be judged by, are named; a route that does not decode is a read that failed.
func TestASpacesRoutePutsOnATableTheFilterTheUnifiedQueryReads(t *testing.T) {
	route := `{"system.cpu_summary":{"filters":[{"bk_biz_id":"6"},{}]},` +
		`"system.mem":{"filters":[{"dimensions.bk_biz_id":"6"}]},` +
		`"system.disk":{"filters":[{"__bk_db__":"x"}]},` +
		`"system.net":{"filters":[{"bk_biz_id":6}]},` +
		`"system.io":{"filters":[{"bk_biz_id":"","dimensions.x":""}]},` +
		`"system.proc":{}}`
	for table, want := range map[string]realtimeScopeRead{
		"system.cpu_summary": {scope: contract.NormalizeRealtimeScope([]map[string]string{{"bk_biz_id": "6"}})},
		"system.io":          {},
		"system.proc":        {},
		"system.absent":      {reason: ReasonRealtimeSpaceTableAbsent},
		"system.mem":         {reason: ReasonRealtimeSpaceFilterUnsupported},
		"system.disk":        {reason: ReasonRealtimeSpaceFilterUnsupported},
		"system.net":         {reason: ReasonRealtimeSpaceFilterUnsupported},
	} {
		got := RealtimeSpaceRoutes{}.realtimeScopeOf(route, RealtimeTableKey{Tenant: "system", Name: table})
		if got.reason != want.reason || !reflect.DeepEqual(got.scope, want.scope) || got.unreadable {
			t.Fatalf("%s: %+v, want %+v", table, got, want)
		}
	}
	if got := (RealtimeSpaceRoutes{}).realtimeScopeOf(`{"system.cpu_summary":`, RealtimeTableKey{Tenant: "system", Name: "system.cpu_summary"}); !got.unreadable {
		t.Fatalf("a route that does not decode: %+v, want unreadable", got)
	}
}

// The filter an item reads under: none for the global business; the route's, read this round; and where the route
// was not read for it, did not answer or did not decode, the one it was last published with - none counting as one -
// and only an item never published with one is polled for its route, by why: a route that did not answer or did not
// decode read_failed, a space or a name not asked yet not_yet_read. Where no route is rendered at all, every item is polled
// (unconfigured), whatever it was published with: a filter published before the route was read is none. A space the
// route holds nothing of is a table absent.
func TestAnItemReadsUnderTheRoutesFilterOrTheOneItWasPublishedWith(t *testing.T) {
	space := RealtimeSpaceKey{Tenant: "system", Space: "bkcc__6"}
	candidate := &realtimeCandidate{resultTable: "system.cpu_summary", key: contract.RealtimeItemKey{StrategyID: 51, ItemID: 1, QueryMD5: "m"}}
	read := contract.NormalizeRealtimeScope([]map[string]string{{"bk_biz_id": "6"}})
	published := contract.NormalizeRealtimeScope([]map[string]string{{"bk_biz_id": "7"}})
	answered := func(value string, held bool) RealtimeSpaceRoutes {
		routes := RealtimeSpaceRoutes{Rendered: true, Answered: true, Asked: map[RealtimeSpaceKey]struct{}{space: {}}, Values: map[RealtimeSpaceKey]string{},
			TablesAsked: map[RealtimeTableKey]struct{}{{Tenant: "system", Name: "system.cpu_summary"}: {}},
			Tables:      map[RealtimeTableKey]bool{{Tenant: "system", Name: "system.cpu_summary"}: true}}
		if held {
			routes.Values[space] = value
		}
		return routes
	}
	nameNotRead := answered(`{"system.cpu_summary":{"filters":[{"bk_biz_id":"6"}]}}`, true)
	nameNotRead.TablesAsked, nameNotRead.Tables = nil, nil
	withPublished := map[contract.RealtimeItemKey][][]contract.RealtimeConditionV2{candidate.key: published}
	withNone := map[contract.RealtimeItemKey][][]contract.RealtimeConditionV2{candidate.key: nil}
	for name, test := range map[string]struct {
		routes    RealtimeSpaceRoutes
		published map[contract.RealtimeItemKey][][]contract.RealtimeConditionV2
		global    bool
		want      realtimeScopeRead
	}{
		"the global business":           {answered(`{}`, true), nil, true, realtimeScopeRead{}},
		"read this round":               {answered(`{"system.cpu_summary":{"filters":[{"bk_biz_id":"6"}]}}`, true), withPublished, false, realtimeScopeRead{scope: read}},
		"the space not in the route":    {answered("", false), withPublished, false, realtimeScopeRead{reason: ReasonRealtimeSpaceTableAbsent}},
		"did not decode, published":     {answered(`{`, true), withPublished, false, realtimeScopeRead{scope: published}},
		"did not answer, published":     {RealtimeSpaceRoutes{Rendered: true}, withPublished, false, realtimeScopeRead{scope: published}},
		"not asked yet, published none": {RealtimeSpaceRoutes{Rendered: true, Answered: true}, withNone, false, realtimeScopeRead{}},
		"did not answer, never published": {RealtimeSpaceRoutes{Rendered: true}, nil, false,
			realtimeScopeRead{reason: ReasonRealtimeSpaceRouteUnread, detail: realtimeSpaceRouteReadFailed}},
		"a space not read yet, never published": {RealtimeSpaceRoutes{Rendered: true, Answered: true}, nil, false,
			realtimeScopeRead{reason: ReasonRealtimeSpaceRouteUnread, detail: realtimeSpaceRouteNotYetRead}},
		"no route rendered, never published": {RealtimeSpaceRoutes{}, nil, false,
			realtimeScopeRead{reason: ReasonRealtimeSpaceRouteUnread, detail: realtimeSpaceRouteUnconfigured}},
		"no route rendered, published": {RealtimeSpaceRoutes{}, withPublished, false,
			realtimeScopeRead{reason: ReasonRealtimeSpaceRouteUnread, detail: realtimeSpaceRouteUnconfigured}},
		"did not decode, never published": {answered(`{`, true), nil, false,
			realtimeScopeRead{reason: ReasonRealtimeSpaceRouteUnread, detail: realtimeSpaceRouteReadFailed}},
		"a name not read yet, published": {nameNotRead, withPublished, false, realtimeScopeRead{scope: published}},
		"a name not read yet, never published": {nameNotRead, nil, false,
			realtimeScopeRead{reason: ReasonRealtimeSpaceRouteUnread, detail: realtimeSpaceRouteNotYetRead}},
	} {
		input := RealtimeInput{SpaceRoutes: test.routes, publishedScopes: test.published}
		got := input.scopeOf(candidate, space, test.global)
		if got.reason != test.want.reason || !reflect.DeepEqual(got.scope, test.want.scope) ||
			(test.want.reason == ReasonRealtimeSpaceRouteUnread && got.detail != test.want.detail) {
			t.Fatalf("%s: %+v, want %+v", name, got, test.want)
		}
	}
}

// The filter is part of the Plan's meaning: a Plan with none keeps its revision byte for byte, one with a filter has
// another, a route written in another order or with a group repeated reads the same revision, and the candidate's
// Plan, cached with its document, is left as it was.
func TestTheFilterMovesThePlansRevisionWithItsMeaningOnly(t *testing.T) {
	item := &contract.RealtimeItemV2{Item: contract.RealtimeItemKey{StrategyID: 51, ItemID: 1, QueryMD5: "m"}, Metric: "usage"}
	plan := FrozenPlan{Plan: contract.EvaluationPlanV2{Realtime: item}}
	revision, err := contract.DeriveCanonicalDigestV2("alarmd-plan-semantics-v1", plan.Plan)
	if err != nil {
		t.Fatal(err)
	}
	plan.PlanRevision = revision
	unscoped, err := withRealtimeScope(plan, nil)
	if err != nil || unscoped.PlanRevision != revision || unscoped.Plan.Realtime != item {
		t.Fatalf("no filter: %+v, %v; want the Plan as it was", unscoped, err)
	}
	scoped, err := withRealtimeScope(plan, contract.NormalizeRealtimeScope([]map[string]string{{"c": "1", "n": "a"}, {"c": "2", "n": "b"}}))
	if err != nil || scoped.PlanRevision == revision || item.Scope != nil {
		t.Fatalf("a filter: revision %s (was %s), cached item %+v, %v", scoped.PlanRevision, revision, item, err)
	}
	reordered, err := withRealtimeScope(plan, contract.NormalizeRealtimeScope([]map[string]string{{"n": "b", "c": "2"}, {"c": "1", "n": "a"}, {"c": "2", "n": "b"}}))
	if err != nil || reordered.PlanRevision != scoped.PlanRevision {
		t.Fatalf("the same filter written otherwise: revision %s, want %s (%v)", reordered.PlanRevision, scoped.PlanRevision, err)
	}
}

// A route that changed rebuilds the round: its read is part of the round's key, the value each space held with it,
// each name's data label tables and whether a name of two parts is a result table.
func TestARouteThatChangedRebuildsTheRound(t *testing.T) {
	space := RealtimeSpaceKey{Tenant: "system", Space: "bkcc__6"}
	with := func(value string) RealtimeInput {
		return RealtimeInput{SpaceRoutes: RealtimeSpaceRoutes{Rendered: true, Answered: true, Asked: map[RealtimeSpaceKey]struct{}{space: {}},
			Values: map[RealtimeSpaceKey]string{space: value}}}
	}
	if with(`{"a":{}}`).key() == with(`{"b":{}}`).key() || with(`{"a":{}}`).key() != with(`{"a":{}}`).key() {
		t.Fatal("the round key does not follow the route read")
	}
	name := RealtimeTableKey{Tenant: "system", Name: "k8s_cluster.bcs_k8s_00000"}
	named := func(labelled string, isTable bool) RealtimeInput {
		input := with(`{"a":{}}`)
		input.SpaceRoutes.TablesAsked = map[RealtimeTableKey]struct{}{name: {}}
		input.SpaceRoutes.Labels = map[RealtimeTableKey]string{name: labelled}
		input.SpaceRoutes.Tables = map[RealtimeTableKey]bool{name: isTable}
		return input
	}
	if named(`["a"]`, false).key() == named(`["b"]`, false).key() || named(`["a"]`, false).key() == named(`["a"]`, true).key() ||
		named(`["a"]`, false).key() != named(`["a"]`, false).key() || named(`["a"]`, false).key() == with(`{"a":{}}`).key() {
		t.Fatal("the round key does not follow a data label's tables, or whether a name is a result table")
	}
	if (RealtimeInput{SpaceRoutes: RealtimeSpaceRoutes{Rendered: true}}).key() == with(`{"a":{}}`).key() ||
		(RealtimeInput{}).key() == (RealtimeInput{SpaceRoutes: RealtimeSpaceRoutes{Rendered: true}}).key() {
		t.Fatal("an unanswered read keys as an answered one, or an unrendered route as an unanswered read")
	}
}

// A filter introduced, or one that dropped a group the item was published with, narrows; one that only adds, or the
// same filter, does not. A Plan whose no-data groups carry every label of a group of the filter is decided by it; one
// detecting no no-data needs none; one whose groups carry no group's labels is noted.
func TestANarrowedFilterOnNoDataGroupsItCannotDecideIsNoted(t *testing.T) {
	biz := func(values ...string) [][]contract.RealtimeConditionV2 {
		filters := make([]map[string]string, len(values))
		for index, value := range values {
			filters[index] = map[string]string{"bk_biz_id": value}
		}
		return contract.NormalizeRealtimeScope(filters)
	}
	for name, test := range map[string]struct {
		previous  [][]contract.RealtimeConditionV2
		published bool
		scope     [][]contract.RealtimeConditionV2
		want      bool
	}{
		"introduced, never published":     {nil, false, biz("2"), true},
		"introduced, published with none": {nil, true, biz("2"), true},
		"a group dropped":                 {biz("2", "3"), true, biz("2"), true},
		"a group added":                   {biz("2"), true, biz("2", "3"), false},
		"the same":                        {biz("2"), true, biz("2"), false},
		"none now":                        {biz("2"), true, nil, false},
	} {
		if got := realtimeScopeNarrows(test.previous, test.published, test.scope); got != test.want {
			t.Fatalf("%s: narrows %v, want %v", name, got, test.want)
		}
	}
	plan := func(noData *contract.NoDataConfigV1) FrozenPlan {
		return FrozenPlan{Plan: contract.EvaluationPlanV2{NoData: noData}}
	}
	if !realtimeScopeDecidesNoData(plan(nil), biz("2")) {
		t.Fatal("a Plan detecting no no-data is noted")
	}
	if !realtimeScopeDecidesNoData(plan(&contract.NoDataConfigV1{AggDimension: []string{"bk_biz_id", "ip"}}), biz("2")) {
		t.Fatal("no-data groups carrying the filter's label are noted")
	}
	if realtimeScopeDecidesNoData(plan(&contract.NoDataConfigV1{AggDimension: []string{"ip"}}), biz("2")) {
		t.Fatal("no-data groups carrying none of the filter's labels are not noted")
	}
	if !realtimeScopeDecidesNoData(plan(&contract.NoDataConfigV1{AggDimension: []string{"bk_target_cloud_id", "bk_target_ip"}}), biz("2")) {
		t.Fatal("no-data groups of a host are noted, which their leaving the business already covers")
	}
}

// What a round that cannot read the route keeps reading an item under is the filter the last publication froze it
// with - a new Leader's first round included, whose process has read nothing yet - and an item published with none
// is present with none.
func TestTheFilterKeptIsTheOneTheLastPublicationFroze(t *testing.T) {
	scoped := contract.RealtimeItemKey{StrategyID: 51, ItemID: 1, QueryMD5: "a"}
	unscoped := contract.RealtimeItemKey{StrategyID: 32, ItemID: 1, QueryMD5: "b"}
	scope := contract.NormalizeRealtimeScope([]map[string]string{{"bk_biz_id": "6"}})
	lastGood := &PublishedSnapshot{QueryGroups: []QueryGroup{
		{Plans: []FrozenPlan{{Plan: contract.EvaluationPlanV2{Realtime: &contract.RealtimeItemV2{Item: scoped, Scope: scope}}}}},
		{Plans: []FrozenPlan{{Plan: contract.EvaluationPlanV2{Realtime: &contract.RealtimeItemV2{Item: unscoped}}}, {Plan: contract.EvaluationPlanV2{}}}},
	}}
	got := publishedRealtimeScopes(lastGood)
	if len(got) != 2 || !reflect.DeepEqual(got[scoped], scope) {
		t.Fatalf("kept %+v, want 51 under its filter and 32 under none", got)
	}
	if none, present := got[unscoped]; !present || none != nil {
		t.Fatalf("an item published with no filter: %v present %v", none, present)
	}
	if publishedRealtimeScopes(nil) != nil {
		t.Fatal("no publication keeps a filter")
	}
}

// A name is read as the unified query reads it (SpaceFilter.DataList): as a data label first, then as a result table
// of its first two parts where it has both, every table that is not in the space skipped. An item reads under the
// space's filter only where every table its name reads in the unified query is in the space under one filter - its
// channel reads one of them and says not which. The shapes are the production ones: container tables named by a
// data label of one part and of two, a plugin table by one of two, all whole in the space with no filter, beside a
// table named as itself under a business filter.
func TestANameIsReadAsTheUnifiedQueryReadsItBeforeTheSpacesRoute(t *testing.T) {
	route := `{"2_bkmonitor_time_series_1500001.__default__":{"filters":[]},` +
		`"2_bkmonitor_time_series_1500002.__default__":{"filters":[]},` +
		`"script_probe_script.__default__":{"filters":[]},` +
		`"system.cpu_summary":{"filters":[{"bk_biz_id":"2"}]},` +
		`"2_custom.a":{"filters":[{"bk_biz_id":"2"}]},` +
		`"2_custom.b":{"filters":[{"bk_biz_id":"2"},{"bk_biz_id":"2"}]},` +
		`"2_custom.c":{"filters":[{"bk_biz_id":"3"}]},` +
		`"k8s_cluster.bcs_k8s_00001":{"filters":[]},` +
		`"x_db.x_measurement":{"filters":[{"bk_biz_id":"2"}]}}`
	business := contract.NormalizeRealtimeScope([]map[string]string{{"bk_biz_id": "2"}})
	labels := map[string]string{
		"k8s":                       `["2_bkmonitor_time_series_1500001.__default__"]`,
		"k8s_cluster.bcs_k8s_00000": `["2_bkmonitor_time_series_1500002.__default__"]`,
		"plugin.probe_script":       `["script_probe_script.__default__"]`,
		"custom_same":               `["2_custom.a","2_custom.b"]`,
		"custom_differ":             `["2_custom.a","2_custom.c"]`,
		"custom_outside":            `["2_custom.a","3_custom.x"]`,
		"custom_all_outside":        `["3_custom.x","3_custom.y"]`,
		"k8s_cluster.bcs_k8s_09999": `["2_custom.a"]`,
		"k8s_cluster.bcs_k8s_00001": `["2_bkmonitor_time_series_1500001.__default__"]`,
		"broken":                    `[`,
		"k8s_cluster.unread":        `["2_custom.a"]`,
	}
	// Whether the details hold the name, of two parts, as a result table: the one outside the space that a data label
	// of the space also names is; the data labels of two parts are not; "k8s_cluster.unread" was not read.
	tables := map[string]bool{"k8s_cluster.bcs_k8s_00000": false, "plugin.probe_script": false, "system.cpu_summary": true,
		"k8s_cluster.bcs_k8s_09999": true, "k8s_cluster.bcs_k8s_00001": true, "x_db.x_measurement": false, "2_custom.a": true}
	routes := RealtimeSpaceRoutes{TablesAsked: map[RealtimeTableKey]struct{}{}, Labels: map[RealtimeTableKey]string{},
		Tables: map[RealtimeTableKey]bool{}}
	for name, value := range labels {
		routes.Labels[RealtimeTableKey{Tenant: "system", Name: name}] = value
	}
	for name, isTable := range tables {
		routes.Tables[RealtimeTableKey{Tenant: "system", Name: name}] = isTable
	}
	for name, test := range map[string]struct {
		want       realtimeScopeRead
		unreadable bool
	}{
		// A data label of one part, of two parts that is no result table, and a plugin's: the space holds its table
		// whole, so the item reads unfiltered, as before the route was read.
		"k8s":                       {want: realtimeScopeRead{}},
		"k8s_cluster.bcs_k8s_00000": {want: realtimeScopeRead{}},
		"plugin.probe_script":       {want: realtimeScopeRead{}},
		// A result table named as itself, which no data label names: its own filter, as before.
		"system.cpu_summary": {want: realtimeScopeRead{scope: business}},
		// Three parts read as the first two, as TableID.Split does.
		"x_db.x_measurement.extra": {want: realtimeScopeRead{scope: business}},
		// A data label's tables in the space under one filter, written otherwise: that filter.
		"custom_same": {want: realtimeScopeRead{scope: business}},
		// A name that is a table of the space and a data label of another under the same filter: none.
		"k8s_cluster.bcs_k8s_00001": {want: realtimeScopeRead{}},
		"custom_differ": {want: realtimeScopeRead{reason: ReasonRealtimeSpaceTablesUndecided,
			detail: realtimeSpaceFiltersDiffer + " 2_custom.a 2_custom.c"}},
		"custom_outside": {want: realtimeScopeRead{reason: ReasonRealtimeSpaceTablesUndecided,
			detail: realtimeSpaceTableOutsideSpace + " 3_custom.x"}},
		// The name is a result table outside the space - which its channel reads first - and a data label of the
		// space's: polled, not read under the data label's filter.
		"k8s_cluster.bcs_k8s_09999": {want: realtimeScopeRead{reason: ReasonRealtimeSpaceTablesUndecided,
			detail: realtimeSpaceTableOutsideSpace + " k8s_cluster.bcs_k8s_09999"}},
		"custom_all_outside": {want: realtimeScopeRead{reason: ReasonRealtimeSpaceTableAbsent}},
		"unlabelled":         {want: realtimeScopeRead{reason: ReasonRealtimeSpaceTableAbsent}},
		"broken":             {unreadable: true},
		"k8s_cluster.unread": {unreadable: true},
	} {
		got := routes.realtimeScopeOf(route, RealtimeTableKey{Tenant: "system", Name: name})
		if test.unreadable {
			if !got.unreadable {
				t.Fatalf("%s: %+v, want a read that failed", name, got)
			}
			continue
		}
		if got.unreadable || got.reason != test.want.reason || !reflect.DeepEqual(got.scope, test.want.scope) ||
			(test.want.detail != "" && got.detail != test.want.detail) {
			t.Fatalf("%s: %+v, want %+v", name, got, test.want)
		}
	}
}

// The data labels' and the details' hashes are where the unified query reads them, beside the route under its prefix;
// a route's key that names no such place has neither.
func TestTheNamesAreReadBesideTheRouteUnderItsPrefix(t *testing.T) {
	keys, ok := RealtimeSpaceRouteKeysOf("bkmonitorv3:spaces:space_to_result_table")
	if !ok || keys.Space != "bkmonitorv3:spaces:space_to_result_table" || keys.DataLabel != "bkmonitorv3:spaces:data_label_to_result_table" ||
		keys.TableDetail != "bkmonitorv3:spaces:result_table_detail" {
		t.Fatalf("keys %+v, %v", keys, ok)
	}
	for _, key := range []string{"space_route_hash", "space_to_result_table", ":space_to_result_table", "bkmonitorv3:spaces:space_to_result_table:x"} {
		if keys, ok := RealtimeSpaceRouteKeysOf(key); ok || keys.DataLabel != "" || keys.TableDetail != "" {
			t.Fatalf("%s: %+v, want no place beside it", key, keys)
		}
	}
}
