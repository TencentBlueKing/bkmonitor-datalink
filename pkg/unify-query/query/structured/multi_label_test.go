// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package structured

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	ir "github.com/TencentBlueKing/bkmonitor-datalink/pkg/utils/router/influxdb"
)

func TestMultiValueTableLabels(t *testing.T) {
	labels := map[string]ir.LabelValue{"cluster_id": {Values: []string{"A", "B"}}, "scene": {Scalar: "k8s"}}
	for _, tc := range []struct {
		op     string
		filter []string
		want   bool
	}{
		{ConditionEqual, []string{"C", "B"}, true},
		{ConditionEqual, []string{"C"}, false},
		{ConditionNotEqual, []string{"A"}, true},
		{ConditionNotEqual, []string{"A", "B"}, false},
		{ConditionRegEqual, []string{"^B$"}, true},
		{ConditionRegEqual, []string{"^C$"}, false},
		{ConditionNotRegEqual, []string{"^A$"}, true},
		{ConditionNotRegEqual, []string{"A", "^A$"}, true},
		{ConditionNotRegEqual, []string{"^A$", "^B$"}, false},
	} {
		c := AllConditions{{
			{DimensionName: "scene", Operator: ConditionEqual, Value: []string{"k8s"}},
			{DimensionName: "cluster_id", Operator: tc.op, Value: tc.filter},
		}}
		got, err := c.matchTableLabels(labels)
		require.NoError(t, err)
		require.Equal(t, tc.want, got, "%s %v", tc.op, tc.filter)
	}
}

func TestEmptyAndSingleTableLabels(t *testing.T) {
	for _, tc := range []struct {
		values []string
		op     string
		want   bool
	}{
		{[]string{}, ConditionEqual, false},
		{[]string{}, ConditionRegEqual, false},
		{[]string{}, ConditionNotEqual, true},
		{[]string{}, ConditionNotRegEqual, true},
		{[]string{"A"}, ConditionEqual, true},
		{[]string{"A"}, ConditionRegEqual, true},
		{[]string{"A"}, ConditionNotEqual, false},
		{[]string{"A"}, ConditionNotRegEqual, false},
	} {
		labels := map[string]ir.LabelValue{"tag": {Values: tc.values}}
		c := AllConditions{{{DimensionName: "tag", Operator: tc.op, Value: []string{"A"}}}}
		got, err := c.matchTableLabels(labels)
		require.NoError(t, err)
		require.Equal(t, tc.want, got, "%v %s", tc.values, tc.op)
	}
}

func TestMultiValueTableLabelsSameCandidate(t *testing.T) {
	labels := map[string]ir.LabelValue{"cluster_id": {Values: []string{"A", "B"}}, "zone": {Values: []string{"east", "west"}}}
	field := func(op, value string) ConditionField {
		return ConditionField{DimensionName: "cluster_id", Operator: op, Value: []string{value}}
	}
	a, b := field(ConditionEqual, "A"), field(ConditionEqual, "B")
	noA, noB := field(ConditionNotEqual, "A"), field(ConditionNotEqual, "B")
	east := ConditionField{DimensionName: "zone", Operator: ConditionEqual, Value: []string{"east"}}
	for _, tc := range []struct {
		c    AllConditions
		want bool
	}{
		{AllConditions{{noA, noB}}, false},
		{AllConditions{{a, noA}}, false},
		{AllConditions{{a, b}}, false},
		{AllConditions{{field(ConditionNotRegEqual, "^A$"), field(ConditionNotRegEqual, "^B$")}}, false},
		{AllConditions{{field(ConditionRegEqual, "^A$"), east, noA}}, false},
		{AllConditions{{noA, east, b}}, true},
		{AllConditions{{noA, noB}, {a, noB}}, true},
	} {
		got, err := tc.c.matchTableLabels(labels)
		require.NoError(t, err)
		require.Equal(t, tc.want, got, "%v", tc.c)
	}
	require.Equal(t, []string{"A", "B"}, labels["cluster_id"].Values)
	labels["cluster_id"] = ir.LabelValue{Values: []string{"A"}}
	got, err := (AllConditions{{a, noA}}).matchTableLabels(labels)
	require.NoError(t, err)
	require.False(t, got)
}

func BenchmarkScalarTableLabelFirstPattern(b *testing.B) {
	patterns := []string{"^A$"}
	for i := 1; i < 20; i++ {
		patterns = append(patterns, fmt.Sprintf("^B%d$", i))
	}
	conditions := AllConditions{{{DimensionName: "cluster_id", Operator: ConditionRegEqual, Value: patterns}}}
	labels := map[string]ir.LabelValue{"cluster_id": {Scalar: "A"}}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if ok, err := conditions.matchTableLabels(labels); err != nil || !ok {
			b.Fatal(ok, err)
		}
	}
}
