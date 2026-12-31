// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package editclose

import (
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
)

// excludingPlan is the current Plans at revision 9 grouping by every dimension, leaving out the labels a REAL_TIME
// item's series identity does (the dataset contract's DynamicDimensionsExclude): their events state no grouping
// digest.
func excludingPlan() Plan {
	plan := current()
	plan.DimensionFields, plan.DynamicDimensions = nil, true
	plan.DynamicDimensionsExclude = []string{"__bk_db__", "__name__", "bk_cmdb_level", "bk_supplier_id", "db", "result_table_id"}
	plan.Facts = &contract.StrategyFactsV2{Schema: "v2", MetricDigest: "metric-b", ConditionMD5: "condition-b", ConditionBasis: "query",
		NoDataDimensionDigest: "no-data-b"}
	return plan
}

// An alert of Plans grouping by every dimension that carries a label those Plans now leave out was raised under
// another projection - another identity, which no event of the current Plans will reach again - and is decided
// dimensions_changed, at the current revision by its own note: no cap holds it back, the decision being certain. The label set the
// current Plans project, the labels alarmd adds itself, a fixed grouping, a no-data alert, and Plans that leave
// nothing out are kept as before.
func TestAnAlertCarryingALabelThePlansNowLeaveOutWasRaisedUnderAnotherProjection(t *testing.T) {
	facts := []byte(`{"schema":"v2","metric_digest":"metric-b","condition_md5":"condition-b","condition_basis":"query"}`)
	excluding := excludingPlan()
	nothingLeftOut := excludingPlan()
	nothingLeftOut.DynamicDimensionsExclude = nil
	fixed := current()
	fixed.Facts = &contract.StrategyFactsV2{Schema: "v2", MetricDigest: "metric-b", ConditionMD5: "condition-b", ConditionBasis: "query",
		DimensionDigest: "grouping-b", NoDataDimensionDigest: "no-data-b"}
	for name, test := range map[string]struct {
		plan       Plan
		alert      Alert
		want, note string
	}{
		"this revision, a label left out":       {excluding, withFacts(threshold(9, "warning", "__bk_db__", "bk_target_ip", "device_name"), facts), OutcomeDimensionsChanged, NoteExcludedLabel},
		"this revision, another left out":       {excluding, withFacts(threshold(9, "warning", "device_name", "result_table_id"), facts), OutcomeDimensionsChanged, NoteExcludedLabel},
		"this revision, no facts":               {excluding, threshold(9, "warning", "__bk_db__", "device_name"), OutcomeDimensionsChanged, NoteExcludedLabel},
		"this revision, today's projection":     {excluding, withFacts(threshold(9, "warning", "device_name", "hostname"), facts), OutcomeCurrentRevision, ""},
		"this revision, alarmd's own added":     {excluding, withFacts(threshold(9, "warning", "device_name", "bk_target_ip", "bk_target_cloud_id", "bk_host_id"), facts), OutcomeCurrentRevision, ""},
		"an older revision, a label left out":   {excluding, withFacts(threshold(8, "warning", "__bk_db__", "device_name"), facts), OutcomeDimensionsChanged, ""},
		"an older revision, today's projection": {excluding, withFacts(threshold(8, "warning", "device_name"), facts), OutcomeKept, ""},
		"a fixed grouping":                      {fixed, withFacts(threshold(9, "warning", "ip", "device", "__bk_db__"), facts), OutcomeCurrentRevision, ""},
		"a no-data alert":                       {excluding, withFacts(noData(9, "__bk_db__"), facts), OutcomeCurrentRevision, ""},
		"Plans that leave nothing out":          {nothingLeftOut, withFacts(threshold(9, "warning", "__bk_db__"), facts), OutcomeCurrentRevision, ""},
	} {
		t.Run(name, func(t *testing.T) {
			if got, note := Decide(test.plan, test.alert); got != test.want || note != test.note {
				t.Fatalf("Decide = %s, %q; want %s, %q", got, note, test.want, test.note)
			}
		})
	}
	// The labels left out are part of the Plans' key: a decision remembered under one list is not one under another.
	if excluding.Key() == nothingLeftOut.Key() {
		t.Fatal("the Plan key does not move with the labels left out")
	}
}

// A bucket of the current version under Plans that leave labels out is left to each alert's dimensions: its facts
// state no grouping, and only an alert's own labels say which projection it was raised under. A no-data bucket,
// and Plans that leave nothing out, are the current version's as before.
func TestABucketOfTheCurrentVersionUnderPlansThatLeaveLabelsOutIsJudgedAlertByAlert(t *testing.T) {
	excluding := excludingPlan()
	nothingLeftOut := excludingPlan()
	nothingLeftOut.DynamicDimensionsExclude = nil
	group := func(family string) Group {
		return Group{Revision: 9, Family: family, Facts: *excluding.Facts, Levels: []string{"warning"}, LevelsWhole: true}
	}
	for name, test := range map[string]struct {
		plan  Plan
		group Group
		want  string
	}{
		"a threshold bucket":           {excluding, group("metric_algorithm"), OutcomeGroupDimensionsUndecided},
		"a no-data bucket":             {excluding, group("no_data"), OutcomeCurrentRevision},
		"Plans that leave nothing out": {nothingLeftOut, group("metric_algorithm"), OutcomeCurrentRevision},
	} {
		if got, _ := DecideGroup(test.plan, test.group); got != test.want {
			t.Fatalf("%s: %s, want %s", name, got, test.want)
		}
	}
}
