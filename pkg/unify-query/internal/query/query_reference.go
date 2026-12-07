// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package query

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/promql/parser"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/internal/set"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/metadata"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/query/systemlabel"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/trace"
)

// ToVmExpandForExpression limits routing and coverage to the selectors actually
// executed. A named output must not inherit another output's physical tables.
// The expression must be rendered with reference names, as in QueryTs direct queries.
// With no routed selector the query stays empty. A reference without a storage
// binding reads no data, as in an expression with no binding at all: it gets a
// condition on a bound table that matches no series, so `a or b` with a unbound
// returns b and the selector keeps its type inside functions. Leaving it unbound is
// unsafe, since the gateway can expand an unbound alias into a wide match. The
// unbound names are recorded on the current span for troubleshooting.
func ToVmExpandForExpression(ctx context.Context, qr metadata.QueryReference, expr parser.Expr) (*metadata.VmExpand, error) {
	used := make(metadata.QueryReference)
	parser.Inspect(expr, func(node parser.Node, _ []parser.Node) error {
		if selector, ok := node.(*parser.VectorSelector); ok {
			name := selector.Name
			if name == "" {
				// Query.IsRegexp renders its reference as {__name__=~"a"}.
				// Resolve the literal reference identity, not a regex over references.
				for _, matcher := range selector.LabelMatchers {
					if matcher.Name == labels.MetricName && (matcher.Type == labels.MatchEqual || matcher.Type == labels.MatchRegexp) {
						name = matcher.Value
						break
					}
				}
			}
			if name == "" {
				used[name] = nil
			} else {
				used[name] = qr[name]
			}
		}
		return nil
	})
	if len(used) == 0 {
		// Keep the existing VM execution envelope for constants such as vector(1),
		// which still require a table to dispatch through the gateway. They read no
		// physical metric, so those dispatch tables are not coverage requirements.
		expand := ToVmExpand(ctx, qr)
		if expand != nil {
			expand.RtDetailList = nil
			// Nothing is read from these tables, so none of them can bring the system label in.
			expand.SaltSwitchovers = nil
		}
		decideSystemLabel(ctx, expr, expand)
		return expand, nil
	}
	expand := ToVmExpand(ctx, used)
	if expand == nil {
		return nil, nil
	}
	decideSystemLabel(ctx, expr, expand)
	var unbound []string
	for ref := range used {
		if expand.MetricFilterCondition[ref] != "" {
			continue
		}
		if ref == "" {
			// A selector without a reference name cannot be scoped to any table.
			return nil, fmt.Errorf("VM direct query has a selector without a reference name")
		}
		expand.MetricFilterCondition[ref] = unboundReferenceCondition(expand.ResultTableList[0])
		unbound = append(unbound, ref)
	}
	if len(unbound) > 0 {
		sort.Strings(unbound)
		trace.SpanFromContext(ctx).Set("vm-unbound-references", strings.Join(unbound, ","))
	}
	return expand, nil
}

// decideSystemLabel makes the request's one decision on the system label: the switch is on and a table the expression
// reads may hold it within the expression's read window (query/systemlabel ReadWindow, MaySalt). It records the tables
// that may on the expand and the decision on the query params, which every later step of the request reads instead of
// the switch. A request reading no VM table never gets here and keeps the decision unset.
func decideSystemLabel(ctx context.Context, expr parser.Expr, expand *metadata.VmExpand) {
	params := metadata.GetQueryParams(ctx)
	if expand == nil {
		params.SetSystemLabelActive(false)
		return
	}
	window := systemlabel.ReadWindow(expr, params.Start, params.End, params.Step, params.LookBackDelta)
	// A request without its time range set reads anything.
	window.Unbounded = window.Unbounded || params.Start.IsZero() || params.End.IsZero()
	expand.SaltTables = nil
	for table, switchovers := range expand.SaltSwitchovers {
		if systemlabel.MaySalt(switchovers, window) {
			expand.SaltTables = append(expand.SaltTables, table)
		}
	}
	sort.Strings(expand.SaltTables)
	active := systemlabel.Enabled() && len(expand.SaltTables) > 0
	params.SetSystemLabelActive(active)
	if len(expand.SaltTables) > 0 {
		span := trace.SpanFromContext(ctx)
		span.Set("system-label-tables", strings.Join(expand.SaltTables, ","))
		span.Set("system-label-active", active)
	}
}

// unboundReferenceName 以 "__" 开头，属于 Prometheus 保留的指标名，不会有真实序列。
const unboundReferenceName = "__unify_query_unbound_reference__"

// unboundReferenceCondition 把没有存储绑定的引用限定在已绑定的表上，且匹配不到任何序列。
func unboundReferenceCondition(resultTable string) string {
	return "result_table_id=" + strconv.Quote(resultTable) + ", " + labels.MetricName + "=" + strconv.Quote(unboundReferenceName)
}

func ToVmExpand(ctx context.Context, qr metadata.QueryReference) *metadata.VmExpand {
	vmClusterNames := set.New[string]()
	vmResultTable := set.New[string]()
	metricFilterCondition := make(map[string]string)
	rtDetailList := make(map[string]metadata.RtDetail)
	saltSwitchovers := make(map[string][]metadata.SaltSwitchover)

	for referenceName, references := range qr {
		if len(references) == 0 {
			continue
		}

		// 因为是直查，reference 还需要承担聚合语法生成，所以 vm 不支持同指标的拼接，所以这里只取第一个 reference
		reference := references[0]
		if 0 < len(reference.QueryList) {
			vmConditions := set.New[string]()
			for _, query := range reference.QueryList {
				if query.VmRt == "" {
					continue
				}

				vmResultTable.Add(query.VmRt)
				vmConditions.Add(string(query.VmCondition))
				vmClusterNames.Add(query.StorageName)
				rtDetailList[query.VmRt] = metadata.RtDetail{
					TableID:     query.TableID,
					StorageName: query.StorageName,
				}
				if len(query.SaltSwitchovers) > 0 {
					// By vm_rt, where the ingestion writes Salt, as a union of what each query brings. metadata
					// publishes the same switchovers to every table_id sharing a vm_rt (alias tables); the union only
					// backs that up within one request. A metric's separate table (structured
					// SpaceFilter.GetMetricSepRT) keeps its main table's TableID with its own vm_rt and switchovers,
					// and stays apart. Since a table may hold Salt from its earliest switchover on, deciding on the
					// union is deciding on each query and taking the or.
					saltSwitchovers[query.VmRt] = append(saltSwitchovers[query.VmRt], query.SaltSwitchovers...)
				}
			}

			filterCondition := ""
			if vmConditions.Size() > 0 {
				conditions := vmConditions.ToArray()
				sort.Strings(conditions)
				filterCondition = strings.Join(conditions, ` or `)
			}

			metricFilterCondition[referenceName] = filterCondition
		}
	}

	if vmResultTable.Size() == 0 {
		return nil
	}

	vmExpand := &metadata.VmExpand{
		MetricFilterCondition: metricFilterCondition,
		ResultTableList:       vmResultTable.ToArray(),
		RtDetailList:          rtDetailList,
	}
	if len(saltSwitchovers) > 0 {
		vmExpand.SaltSwitchovers = saltSwitchovers
	}
	sort.Strings(vmExpand.ResultTableList)

	// 当所有的 vm 集群都一样的时候，才进行传递
	if vmClusterNames.Size() == 1 {
		vmExpand.ClusterName = vmClusterNames.First()
	}

	return vmExpand
}
