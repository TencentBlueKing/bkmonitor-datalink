// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package execution

import (
	"slices"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
)

// A query reads its source's raw series under an identity of its own only as one clause of a metric source, no
// function and no time aggregation, its dataset not a series per label set and its identity named: what a REAL_TIME
// item grouped by agg_dimension compiles to (016 B12 section 8). Its identity comes back sorted. An aggregated query,
// a series per label set (no agg_dimension, or the target identity alone, 016 B11), a log or event source, two
// clauses, or no identity are not such a query.
func TestAQueryReadingRawSeriesUnderItsOwnIdentityIsNamedByIt(t *testing.T) {
	raw := func(source string, identity ...string) QueryPlanFacts {
		query := QueryPlanFacts{QueryList: []QueryClause{{Functions: []QueryFunction{}, Dimensions: identity}}}
		if source != "" {
			query.SourceSemantics = []string{source}
		}
		query.Normalization.DatasetContract = contract.DatasetContractV2{IdentityFields: identity}
		return query
	}
	aggregated := raw("", "pod")
	aggregated.QueryList[0].TimeAggregation = QueryFunction{Method: "avg_over_time"}
	withFunction := raw("", "pod")
	withFunction.QueryList[0].Functions = []QueryFunction{{Method: "sum", Dimensions: []string{"pod"}}}
	perLabelSet := raw("")
	perLabelSet.Normalization.DatasetContract.DynamicDimensions = true
	twoClauses := raw("", "pod")
	twoClauses.QueryList = append(twoClauses.QueryList, twoClauses.QueryList[0])
	for name, test := range map[string]struct {
		query QueryPlanFacts
		want  []string
	}{
		"REAL_TIME grouped by pod, bk_monitor unnamed": {raw("", "pod"), []string{"pod"}},
		"REAL_TIME grouped by two, named, unsorted":    {raw("bk_monitor/time_series", "pod", "namespace"), []string{"namespace", "pod"}},
		"a custom time series":                         {raw("custom/time_series", "pod"), []string{"pod"}},
		"aggregated":                                   {aggregated, nil},
		"a function over it":                           {withFunction, nil},
		"a series per label set":                       {perLabelSet, nil},
		"no identity":                                  {raw(""), nil},
		"two clauses":                                  {twoClauses, nil},
		"a log time series":                            {raw("bk_log_search/time_series", "path"), nil},
		"an event":                                     {raw("custom/event", "target"), nil},
		"two sources, one of them a metric": {func() QueryPlanFacts {
			q := raw("", "pod")
			q.SourceSemantics = []string{"bk_monitor/time_series", "custom/time_series"}
			return q
		}(), nil},
	} {
		if got := UnaggregatedIdentity(test.query); !slices.Equal(got, test.want) {
			t.Errorf("%s: unaggregated identity %v, want %v", name, got, test.want)
		}
	}
	// The identity handed back is the function's own: sorting it does not reorder the query's facts.
	query := raw("", "pod", "namespace")
	_ = UnaggregatedIdentity(query)
	if !slices.Equal(query.Normalization.DatasetContract.IdentityFields, []string{"pod", "namespace"}) {
		t.Fatalf("the query's identity fields were reordered: %v", query.Normalization.DatasetContract.IdentityFields)
	}
}
