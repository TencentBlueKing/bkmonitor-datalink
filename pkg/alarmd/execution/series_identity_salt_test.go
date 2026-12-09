// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package execution_test

import (
	"encoding/json"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// The salt label a salted table adds to every series (bk_salt, the query service's system label) is no dimension of a
// group whose dimensions are dynamic - a REAL_TIME item of no agg_dimension, whatever its contract excludes, and a
// PromQL query, which excludes nothing: a series answered with it is the series answered without it, and its record
// and events carry none of it. An item grouped by it by name keeps it: there it is a dimension the strategy chose.
func TestASaltedSeriesIsTheSeriesItWasBeforeItsTableWasSalted(t *testing.T) {
	host := json.RawMessage(`"192.0.2.1"`)
	for name, excluded := range map[string][]string{"a REAL_TIME item": {"__name__", "db"}, "a PromQL query": nil} {
		facts := execution.QueryPlanFacts{TenantID: "tenant", BusinessID: "2"}
		facts.Normalization.DatasetContract.IdentityFields = []string{}
		facts.Normalization.DatasetContract.DynamicDimensions = true
		facts.Normalization.DatasetContract.DynamicDimensionsExclude = excluded
		before, err := execution.DeriveSeriesIdentity(facts, map[string]json.RawMessage{"host": host})
		if err != nil {
			t.Fatal(err)
		}
		salted := map[string]json.RawMessage{"host": host, "bk_salt": json.RawMessage(`"3"`)}
		after, err := execution.DeriveSeriesIdentity(facts, salted)
		if err != nil || after.Encoding.Digest != before.Encoding.Digest || len(after.Fields) != 1 {
			t.Errorf("%s: salted identity %+v (%v), want the unsalted one, %+v", name, after, err, before)
		}
		if _, kept := salted["bk_salt"]; kept || len(salted) != 1 {
			t.Errorf("%s: salted dimensions %v, want host alone", name, salted)
		}
	}
	grouped := execution.QueryPlanFacts{TenantID: "tenant", BusinessID: "2"}
	grouped.Normalization.DatasetContract.IdentityFields = []string{"bk_salt", "host"}
	identity, err := execution.DeriveSeriesIdentity(grouped, map[string]json.RawMessage{"host": host, "bk_salt": json.RawMessage(`"3"`)})
	if err != nil || len(identity.Fields) != 2 || identity.Fields[0].Name != "bk_salt" || string(identity.Fields[0].Value) != `"3"` {
		t.Fatalf("an item grouped by bk_salt: identity %+v (%v), want bk_salt 3 and host", identity, err)
	}
}
