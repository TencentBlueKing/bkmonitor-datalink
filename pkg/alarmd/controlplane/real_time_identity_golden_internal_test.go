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
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// shapeIdentityGoldenShapes are one-item strategies of the shapes a change to how a REAL_TIME item is identified must
// leave where they are - a threshold with and without grouping, several metrics, PromQL, a REAL_TIME item grouped by
// its agg_dimension - and the REAL_TIME items of no agg_dimension and of the target identity alone (016 B11), the
// shapes it moves.
var shapeIdentityGoldenShapes = []struct {
	name, expression, queryConfigs string
}{
	{"threshold", "a", `{"data_source_label":"bk_monitor","data_type_label":"time_series","metric_field":"usage","alias":"a",` +
		`"agg_method":"SUM","agg_interval":60,"agg_dimension":["ip"],"agg_condition":[],"result_table_id":"system.cpu","functions":[]}`},
	{"threshold without grouping", "a", `{"data_source_label":"bk_monitor","data_type_label":"time_series","metric_field":"usage",` +
		`"alias":"a","agg_method":"SUM","agg_interval":60,"agg_dimension":[],"agg_condition":[],"result_table_id":"system.cpu",` +
		`"functions":[]}`},
	{"several metrics", "a + b", `{"data_source_label":"bk_monitor","data_type_label":"time_series","metric_field":"usage",` +
		`"alias":"a","agg_method":"SUM","agg_interval":60,"agg_dimension":["ip"],"agg_condition":[],"result_table_id":"system.cpu",` +
		`"functions":[]},{"data_source_label":"bk_monitor","data_type_label":"time_series","metric_field":"idle","alias":"b",` +
		`"agg_method":"AVG","agg_interval":60,"agg_dimension":["ip"],"agg_condition":[],"result_table_id":"system.cpu","functions":[]}`},
	{"PromQL", "a", `{"data_source_label":"prometheus","data_type_label":"time_series","promql":"avg_over_time(up[60s])",` +
		`"agg_interval":60,"alias":"a"}`},
	{"REAL_TIME grouped", "a", `{"data_source_label":"bk_monitor","data_type_label":"time_series","metric_field":"usage",` +
		`"alias":"a","agg_method":"REAL_TIME","agg_interval":60,"agg_dimension":["ip"],"agg_condition":[],` +
		`"result_table_id":"system.cpu","functions":[]}`},
	{"REAL_TIME", "a", `{"data_source_label":"bk_monitor","data_type_label":"time_series","metric_field":"usage","alias":"a",` +
		`"agg_method":"REAL_TIME","agg_interval":60,"agg_dimension":[],"agg_condition":[],"result_table_id":"system.cpu",` +
		`"functions":[]}`},
	{"REAL_TIME target identity", "a", `{"data_source_label":"bk_monitor","data_type_label":"time_series","metric_field":"usage",` +
		`"alias":"a","agg_method":"REAL_TIME","agg_interval":60,"agg_dimension":["model_inst_id","model_id"],"agg_condition":[],` +
		`"result_table_id":"system.cpu","functions":[]}`},
}

// shapeIdentityGolden is each shape's Query Group identity and state generation, pinned. A change that moves one says so
// in its review, with the reason; every other stays as it is.
var shapeIdentityGolden = map[string][2]string{
	"threshold": {"1a9acbca21b16b1489a0f1118f5b465247f6b0cb36c431a0c9717a903b87694f",
		"b9a835b50138210d91a997a53566c89ecc0d672196d02c7722b4c80ca4810916"},
	"threshold without grouping": {"1b100db375a0d2bba194b099a151dbe4733e7e12edc898bbd52a37690f4975e8",
		"4cc7d1af08006be747ce84541190844f1c5a32304ebc5629fc28274b45464d7b"},
	"several metrics": {"3f6654e8ee6c8bf110c00d9127f3022b0b4aafc72be20c80668791bcc74f7aec",
		"b9a835b50138210d91a997a53566c89ecc0d672196d02c7722b4c80ca4810916"},
	"PromQL": {"68e905d4a9eed96e34673e6752621429fea9d573fa80d64a9ff229be13748703",
		"fb028f359cf2c7bcdfdefbe0bce26d2345b216651f08b0731eb760bb37c124f4"},
	"REAL_TIME grouped": {"37cb5efadab73dc5f4b565459eaa7b7cc40e421145231f67a9b432686aefed13",
		"b9a835b50138210d91a997a53566c89ecc0d672196d02c7722b4c80ca4810916"},
	// Moved once, by identifying the item by all its labels but those it leaves out: its dimensions dynamic and the
	// labels it excludes in its dataset contract, so its Query Group and its generation are new and no State of the
	// series it collapsed into one is read again.
	// Moved again by leaving __bk_db__ out with the labels VictoriaMetrics' storage adds: the queried and the in-process
	// read of one series are one identity, and the item warms up once under its new group and generation.
	"REAL_TIME": {"c148988d7c3063a9ebce7ec7da7ff5f27e0c533055614a198c0d6a31627fc336",
		"8e71fc2c928ecf0752ad5fb1b844f1300531a5f6f24bf44ad0b23876b9c7bf7e"},
	// Moved once, as the REAL_TIME item of no agg_dimension was: grouped by the target identity alone, a host model's
	// plugin item is identified by all its labels too, and no State of the series it collapsed into one - its target's
	// disks - is read again (016 B11).
	// Moved again with it, by the same list.
	"REAL_TIME target identity": {"236263ce4609ac09e8c600e33066eb0ccebacb120ea670b4243248a31b33b598",
		"8e71fc2c928ecf0752ad5fb1b844f1300531a5f6f24bf44ad0b23876b9c7bf7e"},
}

// Each shape's Query Group and state generation are where they were pinned: a change to how one shape is identified
// moves that shape's and leaves every other's, so no other Plan's State, gaps or no-data memory is read under a key it
// was not written under.
func TestEachShapeKeepsItsQueryGroupAndStateGeneration(t *testing.T) {
	planner, err := NewLegacyPrimaryQueryCompiler("uq-primary-v1", "Asia/Shanghai", LegacyQueryRuntimeFacts{})
	if err != nil {
		t.Fatal(err)
	}
	compiler, semantics := runtimeClosureCompiler(t)
	got := map[string][2]string{}
	for index, shape := range shapeIdentityGoldenShapes {
		id := 101 + index
		document := fmt.Sprintf(`{"id":%d,"bk_biz_id":2,"update_time":1700000000,"items":[{"id":1,"query_md5":"query-%d",`+
			`"expression":%q,"functions":[],"query_configs":[%s],"algorithms":[{"level":1,"type":"Threshold",`+
			`"config":[[{"method":"gte","threshold":1}]]}]}],"detects":[{"level":1,"trigger_config":{"count":1,"check_window":5},`+
			`"recovery_config":{"check_window":3}}]}`, id, id, shape.expression, shape.queryConfigs)
		source := SourceStrategy{SourceID: fmt.Sprint(id), Document: json.RawMessage(document),
			Identity: SourceIdentity{TenantID: "tenant-a", BusinessID: "2", SpaceScope: "bkcc__2"}}
		catalog, err := BuildCatalog(context.Background(), BuildRequest{Strategies: []SourceStrategy{source}, Planner: planner,
			Now: time.Unix(1700000000, 0).UTC()})
		if err != nil {
			t.Fatalf("%s: %v", shape.name, err)
		}
		executable, err := retainRuntimeExecutableCatalog(context.Background(), catalog, nil, compiler, semantics)
		if err != nil {
			t.Fatalf("%s: %v", shape.name, err)
		}
		if len(executable.QueryGroups) != 1 || len(executable.QueryGroups[0].Plans) != 1 {
			t.Fatalf("%s compiled to %d Query Groups, want one of one Plan: %+v", shape.name, len(executable.QueryGroups),
				executable.Dispositions)
		}
		group := executable.QueryGroups[0]
		got[shape.name] = [2]string{string(group.Identity), string(group.Plans[0].StateGeneration)}
	}
	for _, shape := range shapeIdentityGoldenShapes {
		want, pinned := shapeIdentityGolden[shape.name]
		if !pinned {
			t.Errorf("%s not pinned: group %s generation %s", shape.name, got[shape.name][0], got[shape.name][1])
			continue
		}
		if got[shape.name] != want {
			t.Errorf("%s: group %s generation %s, pinned %s / %s", shape.name, got[shape.name][0], got[shape.name][1],
				want[0], want[1])
		}
	}
}

// A REAL_TIME item of no agg_dimension, or of the target identity alone (016 B11), is identified by all its labels but
// those it leaves out, its dimensions dynamic; a REAL_TIME item grouped by another agg_dimension, and every other shape,
// is identified as it was.
func TestARealTimeItemOfNoGroupingIsIdentifiedByAllItsLabels(t *testing.T) {
	compiler, err := NewLegacyPrimaryQueryCompiler("uq-primary-v1", "Asia/Shanghai", LegacyQueryRuntimeFacts{})
	if err != nil {
		t.Fatal(err)
	}
	for index, shape := range shapeIdentityGoldenShapes {
		var configs []json.RawMessage
		if err := json.Unmarshal([]byte("["+shape.queryConfigs+"]"), &configs); err != nil {
			t.Fatal(err)
		}
		id := fmt.Sprint(101 + index)
		facts, err := compiler.CompilePrimaryQuery(context.Background(), PrimaryQuerySource{
			Identity: SourceIdentity{TenantID: "tenant-a", BusinessID: "2", SpaceScope: "bkcc__2"}, StrategyID: id, ItemID: "1",
			QueryMD5: "query-" + id, Expression: shape.expression, QueryConfigs: configs})
		if err != nil {
			t.Fatalf("%s: %v", shape.name, err)
		}
		dataset := facts.Normalization.DatasetContract
		perLabelSet := shape.name == "REAL_TIME" || shape.name == "REAL_TIME target identity"
		wantDynamic, wantExcluded := perLabelSet || shape.name == "PromQL", []string(nil)
		if perLabelSet {
			wantExcluded = []string{"__bk_db__", "__name__", "bk_cmdb_level", "bk_supplier_id", "db", "result_table_id"}
		}
		if dataset.DynamicDimensions != wantDynamic || !slices.Equal(dataset.DynamicDimensionsExclude, wantExcluded) {
			t.Errorf("%s: dynamic %t excluding %v, want %t excluding %v", shape.name, dataset.DynamicDimensions,
				dataset.DynamicDimensionsExclude, wantDynamic, wantExcluded)
		}
	}
}

// A REAL_TIME item identified by all its labels is one series whichever way its data is read: queried, the
// computing platform's VictoriaMetrics answers each series with the labels its storage adds - __name__,
// result_table_id, and its database as __bk_db__, beside result_table_id - and read in process, a row is projected to
// its cleaned labels, which have none of them. Each such label left out, the
// two derive one identity: an alert does not reopen under another as the item moves between its reads.
func TestARealTimeItemsSeriesIsOneIdentityQueriedOrReadInProcess(t *testing.T) {
	compiler, err := NewLegacyPrimaryQueryCompiler("uq-primary-v1", "Asia/Shanghai", LegacyQueryRuntimeFacts{})
	if err != nil {
		t.Fatal(err)
	}
	for index, shape := range shapeIdentityGoldenShapes {
		if shape.name != "REAL_TIME" && shape.name != "REAL_TIME target identity" {
			continue
		}
		var configs []json.RawMessage
		if err := json.Unmarshal([]byte("["+shape.queryConfigs+"]"), &configs); err != nil {
			t.Fatal(err)
		}
		id := fmt.Sprint(101 + index)
		facts, err := compiler.CompilePrimaryQuery(context.Background(), PrimaryQuerySource{
			Identity: SourceIdentity{TenantID: "tenant-a", BusinessID: "2", SpaceScope: "bkcc__2"}, StrategyID: id, ItemID: "1",
			QueryMD5: "query-" + id, Expression: shape.expression, QueryConfigs: configs})
		if err != nil {
			t.Fatalf("%s: %v", shape.name, err)
		}
		cleaned := map[string]json.RawMessage{"ip": json.RawMessage(`"192.0.2.1"`), "disk_name": json.RawMessage(`"/data"`)}
		queried := map[string]json.RawMessage{"ip": json.RawMessage(`"192.0.2.1"`), "disk_name": json.RawMessage(`"/data"`),
			"__name__": json.RawMessage(`"usage_value"`), "result_table_id": json.RawMessage(`"system.cpu"`),
			"__bk_db__": json.RawMessage(`"default"`), "bk_supplier_id": json.RawMessage(`"0"`)}
		inProcess, err := execution.DeriveSeriesIdentity(facts, cleaned)
		if err != nil {
			t.Fatal(err)
		}
		polled, err := execution.DeriveSeriesIdentity(facts, queried)
		if err != nil {
			t.Fatal(err)
		}
		if polled.Encoding.Digest != inProcess.Encoding.Digest {
			t.Errorf("%s: queried, its series is %v; read in process, %v - two identities of one series", shape.name,
				polled.Fields, inProcess.Fields)
		}
	}
}

// Each shape's grouping digest - the dimension_digest its events carry and
// an alert opened under it keeps - is the key set's as the platform digests
// it (contract.GroupingDigest; the vectors there are python3's MD5s), and a
// REAL_TIME item of no agg_dimension, grouped by every dimension, states
// none: editclose closes an alert raised under a digest the Plans no longer
// have (NoteGroupingDrift), so a build that moved any other shape's digest
// would close that shape's open alerts. Only the REAL_TIME item's moved,
// from the empty key set's to none.
func TestEachShapeKeepsTheGroupingDigestItsAlertsCarry(t *testing.T) {
	planner, err := NewLegacyPrimaryQueryCompiler("uq-primary-v1", "Asia/Shanghai", LegacyQueryRuntimeFacts{})
	if err != nil {
		t.Fatal(err)
	}
	const byIP, byNothing = "1f99f60df760995e0e77a1169a328a0d", "d751713988987e9331980363e24189ce"
	want := map[string]string{"threshold": byIP, "threshold without grouping": byNothing, "several metrics": byIP,
		"REAL_TIME grouped": byIP, "REAL_TIME": "", "REAL_TIME target identity": ""}
	for index, shape := range shapeIdentityGoldenShapes {
		if shape.name == "PromQL" {
			// A PromQL query names no metric_id: its Plans freeze no facts.
			continue
		}
		var configs []map[string]json.RawMessage
		if err := json.Unmarshal([]byte("["+shape.queryConfigs+"]"), &configs); err != nil {
			t.Fatal(err)
		}
		for _, config := range configs {
			config["metric_id"] = json.RawMessage(`"bk_monitor.system.cpu.` + string(config["metric_field"][1:len(config["metric_field"])-1]) + `"`)
		}
		queryConfigs, _ := json.Marshal(configs)
		id := 201 + index
		document := fmt.Sprintf(`{"id":%d,"bk_biz_id":2,"update_time":1700000000,"strategy_revision":7,"items":[{"id":1,`+
			`"query_md5":"query-%d","expression":%q,"functions":[],"query_configs":%s,"algorithms":[{"level":1,`+
			`"type":"Threshold","config":[[{"method":"gte","threshold":1}]]}]}],"detects":[{"level":1,`+
			`"trigger_config":{"count":1,"check_window":5},"recovery_config":{"check_window":3}}]}`, id, id, shape.expression, queryConfigs)
		catalog, err := BuildCatalog(context.Background(), BuildRequest{Strategies: []SourceStrategy{{SourceID: fmt.Sprint(id),
			Document: json.RawMessage(document), Identity: SourceIdentity{TenantID: "tenant-a", BusinessID: "2", SpaceScope: "bkcc__2"}}},
			Planner: planner, Now: time.Unix(1700000000, 0).UTC()})
		if err != nil {
			t.Fatalf("%s: %v", shape.name, err)
		}
		if len(catalog.QueryGroups) != 1 || len(catalog.QueryGroups[0].Plans) != 1 {
			t.Fatalf("%s compiled to %d Query Groups: %+v", shape.name, len(catalog.QueryGroups), catalog.Dispositions)
		}
		plan := catalog.QueryGroups[0].Plans[0].Plan
		facts := plan.StrategyFacts
		if facts == nil {
			t.Fatalf("%s froze no strategy facts", shape.name)
		}
		if facts.DimensionDigest != want[shape.name] {
			t.Errorf("%s: dimension_digest %q, want %q", shape.name, facts.DimensionDigest, want[shape.name])
		}
		// editclose reads a Plan as grouping by every dimension from its output identity, and an event's grouping from
		// these facts: the two must say the same, or every alert of the current version reads as drifted.
		if plan.OutputIdentity == nil || plan.OutputIdentity.DynamicDimensions != (facts.DimensionDigest == "") {
			t.Errorf("%s: output identity %+v beside dimension_digest %q", shape.name, plan.OutputIdentity, facts.DimensionDigest)
		}
	}
}
