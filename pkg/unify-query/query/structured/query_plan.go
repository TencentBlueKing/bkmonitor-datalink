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
	"cmp"
	"context"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/internal/function"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/metadata"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/metric"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/trace"
)

// QueryPlan 分别保存执行查询与完整历史路由，路由数量不决定执行次数。
type QueryPlan struct {
	Queries metadata.QueryReference
	Routes  metadata.QueryReference
	Stats   QueryPlanStats
}

// QueryPlanStats 记录规划过程中实际发生的目标复用和数据库合并次数。
type QueryPlanStats struct {
	ReusedTargets int // 因重复历史目标而复用的查询项数。
	MergedQueries int // 启用 IsMergeDB 后合并的查询项数。
}

type queryMode uint8

const (
	timeSeriesQuery queryMode = iota
	rawQuery
	eventAggregateQuery
)

func canMergeEventAggregate(aggs metadata.Aggregates, queries []*metadata.Query) bool {
	// 一个值聚合，可带分组、内置窗口或外层 date_histogram。
	if len(aggs) != 1 && !(len(aggs) == 2 && aggs[1].Name == "date_histogram") {
		return false
	}
	switch aggs[0].Name {
	case function.Count, function.Sum, function.Min, function.Max, function.Avg:
	case "cardinality":
		// 同一张物理表反复登记时，由后端在完整区间内去重一次。
		// 不同目标交回分段路径，只有一个生效分段时才能返回原生去重值。
		if len(aggs) != 1 || len(queries) == 0 || aggs[0].HasTimeBucket(queries[0].StorageType) {
			return false
		}
		first := queries[0]
		target := rawTarget(first)
		for _, q := range queries[1:] {
			if q.TableID != first.TableID || rawTarget(q) != target {
				return false
			}
		}
	default:
		return false
	}
	for _, q := range queries {
		switch q.StorageType {
		case metadata.ElasticsearchStorageType, metadata.BkSqlStorageType, metadata.DorisStorageType:
		default:
			return false
		}
	}
	return true
}

type queryMetricPlan struct {
	queries *metadata.QueryMetric
	routes  *metadata.QueryMetric
	stats   QueryPlanStats
}

// ToRawQueryPlan 按完整查询时间生成执行目标，保留每个目标对应的历史分段。
// 完整规划成功后统一发布目标复用与 DB 合并指标。
func (q *QueryTs) ToRawQueryPlan(ctx context.Context) (plan QueryPlan, err error) {
	ctx, span := trace.NewSpan(ctx, "query-raw-plan")
	defer span.End(&err)

	plan, err = q.toQueryPlan(ctx, rawQuery)
	span.Set("raw.plan.route_count", plan.Routes.Count())
	span.Set("raw.plan.query_count", plan.Queries.Count())
	span.Set("raw.plan.reused_target_count", plan.Stats.ReusedTargets)
	span.Set("raw.plan.merge_db_count", plan.Stats.MergedQueries)
	if err != nil {
		return plan, err
	}
	metric.RawQueryDecisionAdd(ctx, metric.RawQueryDecisionHistoryDuplicate, plan.Stats.ReusedTargets)
	metric.RawQueryDecisionAdd(ctx, metric.RawQueryDecisionMergeDB, plan.Stats.MergedQueries)
	return plan, nil
}

// rawStorageTarget 只在同一个逻辑查询和同一个结果表的历史展开中使用。
// 查询条件、投影和分页属于该逻辑查询；历史记录只改变这里的存储定位信息。
type rawStorageTarget struct {
	backend     string
	physical    string
	storageType string
	storageID   string
	storageName string
	clusterName string
	db          string
	measurement string
	sourceType  string
}

// rawTarget 提取已完成默认值补齐和历史覆盖的存储定位字段。
func rawTarget(query *metadata.Query) rawStorageTarget {
	physical := ""
	if query.QueryBackend == metadata.DorisStorageType {
		physical = metadata.PhysicalTableSQL(query.PhysicalTables["main"])
	}
	return rawStorageTarget{
		backend: query.QueryBackend, physical: physical,
		storageType: query.StorageType,
		storageID:   query.StorageID,
		storageName: query.StorageName,
		clusterName: query.ClusterName,
		db:          query.DB,
		measurement: query.Measurement,
		sourceType:  query.SourceType,
	}
}

type queryMergeTarget struct {
	backend     string
	storageUUID string
	clusterName string
	measurement string
	sourceType  string
}

// 按存储目标查询时，只有集群、Measurement 和 SourceType 相同的 DB 才能合并。
func mergeTarget(query *metadata.Query, mode queryMode) queryMergeTarget {
	target := queryMergeTarget{storageUUID: query.StorageUUID(), backend: query.QueryBackend}
	// 未显式选后端时执行器使用 StorageType，续页的显式标记不应拆分同一组查询。
	if target.backend == "" {
		target.backend = query.StorageType
	}
	if mode != timeSeriesQuery {
		target.clusterName = query.ClusterName
		target.measurement = query.Measurement
		target.sourceType = query.SourceType
	}
	return target
}

func compareMergeTargets(left, right queryMergeTarget) int {
	return cmp.Or(
		cmp.Compare(left.backend, right.backend),
		cmp.Compare(left.storageUUID, right.storageUUID),
		cmp.Compare(left.clusterName, right.clusterName),
		cmp.Compare(left.measurement, right.measurement),
		cmp.Compare(left.sourceType, right.sourceType),
	)
}

// restoreMergedDorisPagination 在按后端分组合并前，将主表游标应用到同组成员。
// 只从当前授权路由构造查询目标，游标中的物理表列表仅用于匹配成员。
func restoreMergedDorisPagination(queries []*metadata.Query) {
	groups := make(map[queryMergeTarget][]*metadata.Query)
	for _, query := range queries {
		if query.Measurement != metadata.DorisStorageType || !query.GetMergeDBStatus() {
			continue
		}
		target := mergeTarget(query, rawQuery)
		target.backend = ""
		groups[target] = append(groups[target], query)
	}
	for _, group := range groups {
		// Doris 游标明确列出物理成员，先恢复其归属，避免被 BKBase 游标提前接管。
		for _, backend := range []string{metadata.DorisStorageType, metadata.BkSqlStorageType} {
			for _, primary := range group {
				option := primary.ResultTableOption
				if option == nil || primary.QueryBackend != backend {
					continue
				}
				for _, member := range group {
					if member.ResultTableOption != nil {
						continue
					}
					switch primary.QueryBackend {
					case metadata.BkSqlStorageType:
						if member.DB == "" {
							continue
						}
						member.QueryBackend = metadata.BkSqlStorageType
						member.DirectTables = nil
					case metadata.DorisStorageType:
						target := member.PhysicalTables["main"]
						matched := false
						for _, saved := range option.DirectTables {
							if target.Database != "" && target.Table != "" && target.Database == saved.Database && target.Table == saved.Table {
								matched = true
								break
							}
						}
						if !matched {
							continue
						}
						member.QueryBackend = metadata.DorisStorageType
						member.DirectTables = []metadata.PhysicalTable{target}
					default:
						continue
					}
					member.ResultTableOption = option
				}
			}
		}
	}
}
