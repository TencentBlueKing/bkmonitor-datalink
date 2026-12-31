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
	"strings"
)

// UnaggregatedIdentity is the identity, sorted, of a query that reads its source's raw series while it names its
// series by fields of its own; nil for every other query. Such a query is one clause of a metric source with no
// function and no time aggregation - what a REAL_TIME item, and one of no agg_method, compile to - whose dataset is not
// a series per label set and whose identity is the item's agg_dimension. Its rows are the source's raw series, which
// are finer than the identity wherever two of them carry one identity's values (016 B12 section 8). The controlplane
// binds it to the primary requirement (DataRequirement.UnaggregatedIdentity) and the worker reads it there; one
// function, so the compiler's shape and the worker's refusal cannot disagree.
func UnaggregatedIdentity(query QueryPlanFacts) []string {
	if len(query.QueryList) != 1 || !readsOneMetricSource(query) {
		return nil
	}
	clause := query.QueryList[0]
	if len(clause.Functions) != 0 || clause.TimeAggregation.Method != "" {
		return nil
	}
	dataset := query.Normalization.DatasetContract
	if dataset.DynamicDimensions || len(dataset.IdentityFields) == 0 {
		return nil
	}
	identity := slices.Clone(dataset.IdentityFields)
	slices.Sort(identity)
	return slices.Compact(identity)
}

// readsOneMetricSource is whether a query reads one metric source: a time series not of the log platform's, or the
// bk_monitor/time_series a query's facts leave unnamed (the controlplane's omittedSourceSemantics).
func readsOneMetricSource(query QueryPlanFacts) bool {
	switch len(query.SourceSemantics) {
	case 0:
		return true
	case 1:
		source, kind, _ := strings.Cut(query.SourceSemantics[0], "/")
		return source != "bk_log_search" && kind == "time_series"
	default:
		return false
	}
}
