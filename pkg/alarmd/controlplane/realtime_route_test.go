// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package controlplane_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/controlplane"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// realtimeStrategy is a strategy document with one REAL_TIME item over
// system.cpu's usage, updated at updatedAt; change edits its query config,
// item or algorithms as a cell needs.
type realtimeStrategy struct {
	id, item                         int64
	queryMD5                         string
	updatedAt                        int64
	conditions, dimensions           string
	interval                         int64
	functions, expression, algorithm string
	detectInterval                   string
	// tables is the query's table fields, result_table_id and data_label.
	tables string
}

func defaultRealtimeStrategy(id int64) realtimeStrategy {
	return realtimeStrategy{id: id, item: 1, queryMD5: fmt.Sprintf("query-%d", id), updatedAt: 1700000000,
		conditions: `[{"key":"ip","method":"eq","value":["127.0.0.1"]}]`, dimensions: `[]`, interval: 60, functions: `[]`,
		expression: "a", algorithm: `{"level":1,"type":"Threshold","config":[[{"method":"gte","threshold":1}]]}`,
		tables: `"result_table_id":"system.cpu"`}
}

func (s realtimeStrategy) source() controlplane.SourceStrategy {
	detect := ""
	if s.detectInterval != "" {
		detect = `"detect_interval":` + s.detectInterval + `,`
	}
	document := fmt.Sprintf(`{"id":%d,"bk_biz_id":2,"update_time":%d,"items":[{%s"id":%d,"query_md5":%q,"expression":%q,`+
		`"functions":[],"query_configs":[{"data_source_label":"bk_monitor","data_type_label":"time_series","metric_field":"usage",`+
		`"alias":"a","agg_method":"REAL_TIME","agg_interval":%d,"agg_dimension":%s,"agg_condition":%s,`+
		`%s,"functions":%s}],"algorithms":[%s]}],`+
		`"detects":[{"level":1,"trigger_config":{"count":1,"check_window":5},"recovery_config":{"check_window":3}}]}`,
		s.id, s.updatedAt, detect, s.item, s.queryMD5, s.expression, s.interval, s.dimensions, s.conditions, s.tables, s.functions, s.algorithm)
	return controlplane.SourceStrategy{SourceID: fmt.Sprint(s.id), Document: json.RawMessage(document),
		Identity: controlplane.SourceIdentity{TenantID: "tenant-a", BusinessID: "2", SpaceScope: "bkcc__2"}}
}

func (s realtimeStrategy) ref() controlplane.RealtimeItemRef {
	return controlplane.RealtimeItemRef{StrategyID: s.id, ItemID: s.item, QueryMD5: s.queryMD5}
}

// appliedChannel is system.cpu's channel record, its rules applying items.
func appliedChannel(items ...controlplane.RealtimeItemRef) map[controlplane.RealtimeChannelKey]controlplane.RealtimeChannel {
	key := controlplane.RealtimeChannelKey{Tenant: "tenant-a", ResultTable: "system.cpu"}
	return map[controlplane.RealtimeChannelKey]controlplane.RealtimeChannel{key: {Key: key, Topic: "inner_system_cpu",
		KafkaCluster: "kafka-inner", SchemaVersion: 1, SourceKind: contract.RealtimeSourcePluginFlat, Phase: "Ok",
		AppliedItems: items, AppliedAt: time.Unix(1700000100, 0).UTC()}}
}

func admitted() controlplane.RealtimeInputAdmission {
	return controlplane.RealtimeInputAdmission{Admitted: true, Known: true}
}

func buildRealtimeCatalog(t *testing.T, input controlplane.RealtimeInput, now time.Time, strategies ...realtimeStrategy) controlplane.Catalog {
	t.Helper()
	planner, err := controlplane.NewLegacyPrimaryQueryCompiler("uq-primary-v1", "Asia/Shanghai", testLegacyQueryRuntimeFacts())
	if err != nil {
		t.Fatal(err)
	}
	sources := make([]controlplane.SourceStrategy, 0, len(strategies))
	for _, strategy := range strategies {
		sources = append(sources, strategy.source())
	}
	catalog, err := controlplane.BuildCatalog(context.Background(), controlplane.BuildRequest{Strategies: sources, Planner: planner,
		Now: now, Realtime: input})
	if err != nil {
		t.Fatal(err)
	}
	return catalog
}

// realtimeNotes are the REAL_TIME notes a Catalog's Plans carry, by reason.
func realtimeNotes(catalog controlplane.Catalog) map[string]int {
	notes := map[string]int{}
	for _, disposition := range catalog.Dispositions {
		for _, reason := range controlplane.RealtimePolledReasons() {
			if disposition.Reason == reason && disposition.Disposition == controlplane.DispositionConfigNoted && disposition.Scope == "PLAN" {
				notes[reason]++
			}
		}
	}
	return notes
}

var realtimeNow = time.Unix(1700000300, 0).UTC()

// A REAL_TIME item its table's channel has applied, under an admitted input,
// is read in process: its Query Group is the realtime provider's, over the
// table's topic as the record names it, and its Plan carries its key, its
// metric and its conditions. It carries no note.
func TestAnAppliedRealtimeItemIsReadInProcess(t *testing.T) {
	strategy := defaultRealtimeStrategy(1001)
	catalog := buildRealtimeCatalog(t, routed(controlplane.RealtimeInput{Admission: admitted(), Channels: appliedChannel(strategy.ref())}),
		realtimeNow, strategy)
	if len(catalog.QueryGroups) != 1 || len(catalog.QueryGroups[0].Plans) != 1 {
		t.Fatalf("query groups %d, dispositions %#v", len(catalog.QueryGroups), catalog.Dispositions)
	}
	group := catalog.QueryGroups[0]
	want := execution.RealtimeInputFacts{ResultTableID: "system.cpu", Cluster: "kafka-inner", Topic: "inner_system_cpu",
		SourceKind: contract.RealtimeSourcePluginFlat, PeriodSeconds: 60}
	if group.QueryPlan.Provider != execution.ProviderRealtime || group.QueryPlan.Realtime == nil || *group.QueryPlan.Realtime != want {
		t.Fatalf("group input %s %+v, want the realtime provider over %+v", group.QueryPlan.Provider, group.QueryPlan.Realtime, want)
	}
	part := group.Plans[0].Plan.Realtime
	if part == nil || part.Item != (contract.RealtimeItemKey{StrategyID: 1001, ItemID: 1, QueryMD5: "query-1001"}) || part.Metric != "usage" ||
		len(part.Conditions) != 1 || part.Conditions[0][0].Key != "ip" || part.Conditions[0][0].Method != contract.RealtimeConditionEq {
		t.Fatalf("realtime part %+v", part)
	}
	if queries := group.Plans[0].QueryPlans; len(queries) != 0 {
		t.Fatalf("the Plan carries query facts of its own %+v; its Query Group's are its only input", queries)
	}
	if notes := realtimeNotes(catalog); len(notes) != 0 {
		t.Fatalf("notes %v, want none", notes)
	}
}

// A REAL_TIME item that is not read in process is polled as it was before
// the realtime path, and its Plan says why, one reason each: the first that
// holds of no channel record, a condition method or value the path cannot
// judge, a shape, period or algorithm it does not read, an input not
// admitted, rules that refused the item, and rules that have not applied it
// yet, pending and then missing.
func TestARealtimeItemNotReadInProcessIsPolledWithWhy(t *testing.T) {
	applied := func(strategy realtimeStrategy) map[controlplane.RealtimeChannelKey]controlplane.RealtimeChannel {
		return appliedChannel(strategy.ref())
	}
	for _, cell := range []struct {
		reason string
		change func(*realtimeStrategy)
		input  func(realtimeStrategy) controlplane.RealtimeInput
		now    time.Time
	}{
		{controlplane.ReasonRealtimeChannelAbsent, nil,
			func(realtimeStrategy) controlplane.RealtimeInput {
				return routed(controlplane.RealtimeInput{Admission: admitted()})
			}, realtimeNow},
		{controlplane.ReasonRealtimeConditionUnsupported, func(s *realtimeStrategy) {
			s.conditions = `[{"key":"ip","method":"req","value":["127.*"]}]`
		}, nil, realtimeNow},
		{controlplane.ReasonRealtimeConditionInvalid, func(s *realtimeStrategy) {
			s.conditions = `[{"key":"module","method":"reg","value":["db-("]}]`
		}, nil, realtimeNow},
		{controlplane.ReasonRealtimeShapeUnsupported, func(s *realtimeStrategy) { s.dimensions = `["ip"]` }, nil, realtimeNow},
		{controlplane.ReasonRealtimeIntervalUnsupported, func(s *realtimeStrategy) { s.interval = 120 }, nil, realtimeNow},
		// A detection step under the period, run as written, moves the
		// evaluation off the minute the period is cut on.
		{controlplane.ReasonRealtimeIntervalUnsupported, func(s *realtimeStrategy) { s.detectInterval = "30" }, nil, realtimeNow},
		{controlplane.ReasonRealtimeAlgorithmUnsupported, func(s *realtimeStrategy) {
			s.algorithm = `{"level":1,"type":"SimpleRingRatio","config":{"floor":50,"ceil":null}}`
		}, nil, realtimeNow},
		{controlplane.ReasonRealtimeInputHeld, nil, func(s realtimeStrategy) controlplane.RealtimeInput {
			return routed(controlplane.RealtimeInput{Admission: controlplane.RealtimeInputAdmission{Known: true, Unaware: []string{"worker-2"}},
				Channels: applied(s)})
		}, realtimeNow},
		{controlplane.ReasonRealtimeRuleRefused, nil, func(s realtimeStrategy) controlplane.RealtimeInput {
			channels := appliedChannel()
			for key, channel := range channels {
				channel.RefusedItems = []controlplane.RealtimeRefusedItem{{RealtimeItemRef: s.ref(), Reason: "metrics_over_limit"}}
				channels[key] = channel
			}
			return routed(controlplane.RealtimeInput{Admission: admitted(), Channels: channels})
		}, realtimeNow},
		{controlplane.ReasonRealtimeChannelPending, nil, func(realtimeStrategy) controlplane.RealtimeInput {
			return routed(controlplane.RealtimeInput{Admission: admitted(), Channels: appliedChannel()})
		}, time.Unix(1700000000, 0).Add(controlplane.RealtimeChannelMissingAfter - time.Second).UTC()},
		{controlplane.ReasonRealtimeChannelMissing, nil, func(realtimeStrategy) controlplane.RealtimeInput {
			return routed(controlplane.RealtimeInput{Admission: admitted(), Channels: appliedChannel()})
		}, time.Unix(1700000000, 0).Add(controlplane.RealtimeChannelMissingAfter).UTC()},
	} {
		t.Run(cell.reason, func(t *testing.T) {
			strategy := defaultRealtimeStrategy(1001)
			if cell.change != nil {
				cell.change(&strategy)
			}
			input := routed(controlplane.RealtimeInput{Admission: admitted(), Channels: applied(strategy)})
			if cell.input != nil {
				input = cell.input(strategy)
			}
			catalog := buildRealtimeCatalog(t, input, cell.now, strategy)
			if len(catalog.QueryGroups) != 1 || len(catalog.QueryGroups[0].Plans) != 1 {
				t.Fatalf("not polled: groups %d, dispositions %#v", len(catalog.QueryGroups), catalog.Dispositions)
			}
			group := catalog.QueryGroups[0]
			if group.QueryPlan.Provider == execution.ProviderRealtime || group.QueryPlan.Realtime != nil || group.Plans[0].Plan.Realtime != nil {
				t.Fatalf("read in process, want polled: %s %+v", group.QueryPlan.Provider, group.QueryPlan.Realtime)
			}
			if notes := realtimeNotes(catalog); len(notes) != 1 || notes[cell.reason] != 1 {
				t.Fatalf("notes %v, want one %s", notes, cell.reason)
			}
			// What catalog_noted_objects publishes: this reason one, every
			// other reason present at zero; and nothing withheld, the item runs.
			composition := controlplane.ComposeCatalog(catalog)
			for _, reason := range controlplane.RealtimePolledReasons() {
				want := 0
				if reason == cell.reason {
					want = 1
				}
				if count, published := composition.Noted[reason]; !published || count != want {
					t.Fatalf("noted %s: %d (published %v), want %d", reason, count, published, want)
				}
			}
			for key, count := range composition.Withheld {
				if count != 0 {
					t.Fatalf("withheld %+v = %d, want nothing: the item is polled", key, count)
				}
			}
			if cell.reason == controlplane.ReasonRealtimeInputHeld {
				for _, disposition := range catalog.Dispositions {
					if disposition.Reason == cell.reason && disposition.Detail != "workers not declaring the realtime input: worker-2" {
						t.Fatalf("held note's detail %q, want the worker not declaring", disposition.Detail)
					}
				}
			}
		})
	}
}

// Every REAL_TIME item of one table read in process is one Query Group, and
// one item turning to the realtime path or back changes nothing of the
// others': their Plans keep their revisions and the group its input.
func TestATablesRealtimeItemsAreOneGroupAndOneItemsSwitchLeavesTheOthers(t *testing.T) {
	first, second := defaultRealtimeStrategy(1001), defaultRealtimeStrategy(1002)
	both := buildRealtimeCatalog(t, routed(controlplane.RealtimeInput{Admission: admitted(), Channels: appliedChannel(first.ref(), second.ref())}),
		realtimeNow, first, second)
	if len(both.QueryGroups) != 1 || len(both.QueryGroups[0].Plans) != 2 {
		t.Fatalf("groups %d, want one of two Plans: %#v", len(both.QueryGroups), both.Dispositions)
	}
	one := buildRealtimeCatalog(t, routed(controlplane.RealtimeInput{Admission: admitted(), Channels: appliedChannel(first.ref())}),
		realtimeNow, first, second)
	var realtimeGroup *controlplane.QueryGroup
	for index := range one.QueryGroups {
		if one.QueryGroups[index].QueryPlan.Provider == execution.ProviderRealtime {
			realtimeGroup = &one.QueryGroups[index]
		}
	}
	if len(one.QueryGroups) != 2 || realtimeGroup == nil || len(realtimeGroup.Plans) != 1 {
		t.Fatalf("one item turned back to polling: groups %d, want a realtime group of one Plan beside a polled one", len(one.QueryGroups))
	}
	if realtimeGroup.Identity != both.QueryGroups[0].Identity || realtimeGroup.QueryPlan.QueryRevision != both.QueryGroups[0].QueryPlan.QueryRevision {
		t.Fatal("the realtime group's identity or input moved with another item's switch")
	}
	for _, plan := range both.QueryGroups[0].Plans {
		if plan.Identity.StrategyID == "1001" && plan.PlanRevision != realtimeGroup.Plans[0].PlanRevision {
			t.Fatal("the item that stayed changed its Plan revision with the other's switch")
		}
	}
}

// An item that is not a REAL_TIME one carries no realtime note: the path is
// not one it is ever read on.
func TestAnItemThatIsNotRealtimeCarriesNoRealtimeNote(t *testing.T) {
	catalog := buildIntervalCatalog(t, []string{`{"agg_interval":60}`})
	if notes := realtimeNotes(catalog); len(notes) != 0 {
		t.Fatalf("notes %v on a queried item", notes)
	}
}

// A realtime Plan's levels that judge each point against thresholds prove a
// point abnormal from the points that arrived: they are registered
// PROVABLE_ABNORMAL_ONLY with the realtime proof, the kind of evidence the
// period source attaches to a PARTIAL period. The same item polled, and any
// level of a Plan that is not realtime, concludes nothing from a partial
// period (REQUIRES_FULL, no proof).
func TestARealtimePlansThresholdLevelsProveAbnormalFromAPartialPeriod(t *testing.T) {
	strategy := defaultRealtimeStrategy(1001)
	realtime := buildRealtimeCatalog(t, routed(controlplane.RealtimeInput{Admission: admitted(), Channels: appliedChannel(strategy.ref())}),
		realtimeNow, strategy)
	group := realtime.QueryGroups[0]
	capabilities := controlplane.LevelPartialCapabilitiesForTest(group.Plans[0], compileEveryLevel(t, group))
	proof := execution.RealtimePointThresholdProof()
	if len(capabilities) == 0 || proof.EvidenceKind != execution.PartialEvidenceOmissionStable || proof.ProofDigest == "" {
		t.Fatalf("capabilities %+v, proof %+v", capabilities, proof)
	}
	for _, capability := range capabilities {
		if capability.Policy != execution.PartialProvableAbnormalOnly || capability.Proof == nil || *capability.Proof != proof {
			t.Fatalf("level %d: %+v, want PROVABLE_ABNORMAL_ONLY with the realtime proof", capability.LevelID, capability)
		}
	}
	polled := buildRealtimeCatalog(t, routed(controlplane.RealtimeInput{Admission: admitted()}), realtimeNow, strategy)
	group = polled.QueryGroups[0]
	for _, capability := range controlplane.LevelPartialCapabilitiesForTest(group.Plans[0], compileEveryLevel(t, group)) {
		if capability.Policy != execution.PartialRequiresFull || capability.Proof != nil {
			t.Fatalf("a polled Plan's level %d: %+v, want REQUIRES_FULL", capability.LevelID, capability)
		}
	}
}

// A realtime Plan is frozen with the item it judges, and the same item
// polled with none: what the realtime Plan's physical query is its own by.
func TestARealtimePlanIsFrozenWithTheItemItJudges(t *testing.T) {
	strategy := defaultRealtimeStrategy(1001)
	realtime := buildRealtimeCatalog(t, routed(controlplane.RealtimeInput{Admission: admitted(), Channels: appliedChannel(strategy.ref())}),
		realtimeNow, strategy)
	plan := realtime.QueryGroups[0].Plans[0]
	if plan.Plan.Realtime == nil {
		t.Fatal("fixture: the item was not read in process")
	}
	if item := controlplane.RealtimeItemOfForTest(plan); item == nil || *item != plan.Plan.Realtime.Item {
		t.Fatalf("the realtime Plan is frozen with item %+v, want %+v", item, plan.Plan.Realtime.Item)
	}
	polled := buildRealtimeCatalog(t, routed(controlplane.RealtimeInput{Admission: admitted()}), realtimeNow, strategy)
	if item := controlplane.RealtimeItemOfForTest(polled.QueryGroups[0].Plans[0]); item != nil {
		t.Fatalf("the polled Plan is frozen with item %+v, want none", item)
	}
}

// A realtime Plan is due two of its periods after its evaluation time, its
// schedule revision and its Query Group's the ones that schedule derives;
// the same item polled is due as a polled Plan is, one period after.
func TestARealtimePlanIsDueTwoOfItsPeriodsAfterItsEvaluationTime(t *testing.T) {
	strategy := defaultRealtimeStrategy(1001)
	realtime := buildRealtimeCatalog(t, routed(controlplane.RealtimeInput{Admission: admitted(), Channels: appliedChannel(strategy.ref())}),
		realtimeNow, strategy)
	group := realtime.QueryGroups[0]
	plan := group.Plans[0]
	if plan.Plan.Realtime == nil {
		t.Fatal("fixture: the item was not read in process")
	}
	if plan.ScheduleSpec.CompletionOffsetSeconds() != execution.RealtimeCompletionDeadlineOffsetSeconds ||
		plan.ScheduleSpec.EvaluationIntervalSeconds != execution.RealtimePeriodSeconds {
		t.Fatalf("the realtime Plan's schedule %+v, want due %d s after a %d s period", plan.ScheduleSpec,
			execution.RealtimeCompletionDeadlineOffsetSeconds, execution.RealtimePeriodSeconds)
	}
	revision, err := execution.DerivePlanScheduleRevision(plan.ScheduleSpec)
	if err != nil || plan.ScheduleRevision != revision {
		t.Fatalf("the realtime Plan's schedule revision %s, its schedule's %s (%v)", plan.ScheduleRevision, revision, err)
	}
	groupRevision, err := execution.DeriveQueryGroupScheduleRevision([]execution.FrozenPlanSchedule{{Identity: plan.Identity,
		ScheduleRevision: revision, Spec: plan.ScheduleSpec}})
	if err != nil || group.ScheduleRevision != groupRevision {
		t.Fatalf("the realtime Query Group's schedule revision %s, its Plan's schedule's %s (%v)", group.ScheduleRevision, groupRevision, err)
	}
	polled := buildRealtimeCatalog(t, routed(controlplane.RealtimeInput{Admission: admitted()}), realtimeNow, strategy).QueryGroups[0].Plans[0]
	if polled.ScheduleSpec.CompletionOffsetSeconds() != execution.RealtimePeriodSeconds {
		t.Fatalf("the polled Plan's schedule %+v, want due one period after", polled.ScheduleSpec)
	}
}

// A Catalog with a pending REAL_TIME item says when the first such item
// turns missing, so a round reusing it builds again then; one with none
// pending says nothing.
func TestACatalogSaysWhenItsFirstPendingRealtimeItemTurnsMissing(t *testing.T) {
	strategy := defaultRealtimeStrategy(1001)
	pending := buildRealtimeCatalog(t, routed(controlplane.RealtimeInput{Admission: admitted(), Channels: appliedChannel()}), realtimeNow, strategy)
	if want := time.Unix(1700000000, 0).Add(controlplane.RealtimeChannelMissingAfter).UTC(); !pending.RealtimeMissingAtForTest().Equal(want) {
		t.Fatalf("missing at %s, want %s", pending.RealtimeMissingAtForTest(), want)
	}
	applied := buildRealtimeCatalog(t, routed(controlplane.RealtimeInput{Admission: admitted(), Channels: appliedChannel(strategy.ref())}),
		realtimeNow, strategy)
	if !applied.RealtimeMissingAtForTest().IsZero() {
		t.Fatalf("missing at %s with nothing pending", applied.RealtimeMissingAtForTest())
	}
}

// A round's realtime input joins its round key: the same input keys the
// same, whatever order its records and its unaware workers are held in, and
// a record that applies another item, or an admission that opens - the
// realtime input's or the host basic source's - or names other workers keys
// another round, so the Catalog is built again, not reused.
func TestARoundsRealtimeInputKeyMovesWithTheRecordsAndTheAdmission(t *testing.T) {
	first, second := defaultRealtimeStrategy(1001), defaultRealtimeStrategy(1002)
	held := controlplane.RealtimeInputAdmission{Known: true, Unaware: []string{"worker-2", "worker-1"},
		BasereportUnaware: []string{"worker-4", "worker-3"}}
	base := routed(controlplane.RealtimeInput{Admission: held, Channels: appliedChannel(first.ref())})
	same := routed(controlplane.RealtimeInput{Admission: controlplane.RealtimeInputAdmission{Known: true, Unaware: []string{"worker-1", "worker-2"},
		BasereportUnaware: []string{"worker-3", "worker-4"}}, Channels: appliedChannel(first.ref())})
	hostBasicAdmitted, hostBasicOther := held, held
	hostBasicAdmitted.BasereportAdmitted, hostBasicAdmitted.BasereportUnaware = true, nil
	hostBasicOther.BasereportUnaware = []string{"worker-3"}
	if base.KeyForTest() != same.KeyForTest() {
		t.Fatal("the same input keys two rounds")
	}
	for name, other := range map[string]controlplane.RealtimeInput{
		"another item applied":                      {Admission: held, Channels: appliedChannel(first.ref(), second.ref())},
		"the input admitted":                        {Admission: admitted(), Channels: appliedChannel(first.ref())},
		"no records":                                {Admission: held},
		"the host basic source admitted":            {Admission: hostBasicAdmitted, Channels: appliedChannel(first.ref())},
		"another worker not reading the host basic": {Admission: hostBasicOther, Channels: appliedChannel(first.ref())},
	} {
		if routed(other).KeyForTest() == base.KeyForTest() {
			t.Errorf("%s: keyed the same round", name)
		}
	}
}

// An item's conditions are grouped as the polled query groups them: a
// condition with no value dropped with its connector, a group opened on "or"
// and only on it - "and" and any other word join.
func TestARealtimeItemsConditionsAreGroupedAsThePolledQueryGroupsThem(t *testing.T) {
	strategy := defaultRealtimeStrategy(1001)
	strategy.conditions = `[{"key":"host","method":"eq","value":[]},{"condition":"and","key":"ip","method":"eq","value":["127.0.0.1"]},` +
		`{"condition":"or","key":"module","method":"reg","value":["db-.*"]},{"condition":"and","key":"env","method":"neq","value":["test"]},` +
		`{"condition":"AND","key":"zone","method":"eq","value":["a"]}]`
	catalog := buildRealtimeCatalog(t, routed(controlplane.RealtimeInput{Admission: admitted(), Channels: appliedChannel(strategy.ref())}),
		realtimeNow, strategy)
	if len(catalog.QueryGroups) != 1 || catalog.QueryGroups[0].Plans[0].Plan.Realtime == nil {
		t.Fatalf("not read in process: %#v", catalog.Dispositions)
	}
	var got [][]string
	for _, group := range catalog.QueryGroups[0].Plans[0].Plan.Realtime.Conditions {
		keys := []string{}
		for _, condition := range group {
			keys = append(keys, condition.Key)
		}
		got = append(got, keys)
	}
	if fmt.Sprint(got) != "[[ip] [module env zone]]" {
		t.Fatalf("groups %v, want [[ip] [module env zone]]", got)
	}
}

// A strategy that carries strategy_revision may name its update_time as any
// JSON number or not at all (decodeLegacyStrategy); it is read as the
// Catalog reads it, and a strategy without one, or with zero, has its
// REAL_TIME item pending from the round this process first compiled its
// document, and missing ten minutes after it. A zero round clock is the wall
// clock.
func TestARealtimeItemIsPendingFromItsStrategysUpdateAsTheCatalogReadsIt(t *testing.T) {
	strategy := defaultRealtimeStrategy(1001)
	edited := func(from, to string) controlplane.SourceStrategy {
		source := strategy.source()
		changed := bytes.Replace(source.Document, []byte(from), []byte(`"strategy_revision":7,`+to), 1)
		if bytes.Equal(changed, source.Document) {
			t.Fatalf("the edit %q -> %q changed nothing", from, to)
		}
		source.Document = changed
		return source
	}
	planner, err := controlplane.NewLegacyPrimaryQueryCompiler("uq-primary-v1", "Asia/Shanghai", testLegacyQueryRuntimeFacts())
	if err != nil {
		t.Fatal(err)
	}
	build := func(cache *controlplane.CandidateCache, now time.Time, source controlplane.SourceStrategy) controlplane.Catalog {
		t.Helper()
		catalog, err := controlplane.BuildCatalog(context.Background(), controlplane.BuildRequest{Strategies: []controlplane.SourceStrategy{source},
			Planner: planner, Now: now, Cache: cache, Realtime: routed(controlplane.RealtimeInput{Admission: admitted(), Channels: appliedChannel()})})
		if err != nil {
			t.Fatal(err)
		}
		return catalog
	}
	want := func(catalog controlplane.Catalog, reason string, missingAt time.Time) {
		t.Helper()
		if notes := realtimeNotes(catalog); len(notes) != 1 || notes[reason] != 1 {
			t.Fatalf("notes %v, want one %s", notes, reason)
		}
		if got := catalog.RealtimeMissingAtForTest(); !got.Equal(missingAt) {
			t.Fatalf("missing at %s, want %s", got, missingAt)
		}
	}

	fractional := edited(`"update_time":1700000000,`, `"update_time":1700000000.5,`)
	want(build(nil, realtimeNow, fractional), controlplane.ReasonRealtimeChannelPending,
		time.Unix(1700000000, 500_000_000).Add(controlplane.RealtimeChannelMissingAfter))

	unstamped := edited(`"update_time":1700000000,`, ``)
	cache := controlplane.NewCandidateCache()
	firstCompiled := realtimeNow
	missingAt := firstCompiled.Add(controlplane.RealtimeChannelMissingAfter)
	want(build(cache, firstCompiled, unstamped), controlplane.ReasonRealtimeChannelPending, missingAt)
	want(build(cache, missingAt.Add(-time.Second), unstamped), controlplane.ReasonRealtimeChannelPending, missingAt)
	want(build(cache, missingAt, unstamped), controlplane.ReasonRealtimeChannelMissing, time.Time{})
	zero := edited(`"update_time":1700000000,`, `"update_time":0,`)
	want(build(nil, realtimeNow, zero), controlplane.ReasonRealtimeChannelPending, missingAt)

	want(build(nil, time.Time{}, strategy.source()), controlplane.ReasonRealtimeChannelMissing, time.Time{})
}
