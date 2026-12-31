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
	"context"
	"encoding/json"
	"maps"
	"slices"
	"time"

	"github.com/prometheus/common/model"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/featureFlag"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/metadata"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/query"
)

// Rules live on the source RT. Only the target's own space route supplies storage coordinates.
type rollupRule struct {
	Target          string   `json:"target_table_id"`
	Metrics         []string `json:"metrics"`
	Exclude         []string `json:"exclude_dimensions"`
	Window          string   `json:"window"`
	WindowAlignment string   `json:"window_alignment"`
	Delay           string   `json:"data_delay"`
	AvailableFrom   int64    `json:"available_from"`
	RetentionDays   int      `json:"retention_days"`
	Rewrite         struct {
		Metrics    map[string]rollupMetric `json:"metrics"`
		Dimensions struct {
			Mapping map[string]string        `json:"mapping"`
			Dynamic metadata.RollupDimension `json:"dynamic"`
		} `json:"dimensions"`
		Shift string `json:"time_shift"`
	} `json:"rewrite"`
}

const rollupIncrease = "increase"

type rollupMetric struct {
	TimeFunction string            `json:"time_function"`
	Field        string            `json:"field"`
	Filters      map[string]string `json:"filters"`
	Method       string            `json:"aggregate_method"`
}

type rollupTarget struct {
	dynamic    map[string]metadata.RollupDimension
	table      *query.TsDBV2
	conditions AllConditions
	doris      bool
	shift      time.Duration
}

type rollupPlan struct {
	selection  *tableSelection
	conditions AllConditions
	sources    TsDBs
	target     *rollupTarget
}

func (q *Query) resolveMetricTables(ctx context.Context, space string, conditions AllConditions, selection *tableSelection) (TsDBs, error) {
	return GetTsDBList(ctx, &TsDBOption{
		selection:         selection,
		SpaceUid:          space,
		TableID:           q.TableID,
		FieldName:         q.FieldName,
		IsRegexp:          q.IsRegexp,
		AllConditions:     conditions,
		IsSkipSpace:       metadata.GetUser(ctx).IsSkipSpace(),
		IsSkipK8s:         metadata.GetQueryParams(ctx).IsSkipK8s,
		IsSkipField:       q.FieldName == "" || q.DataSource == BkLog || q.DataSource == BkApm,
		TableIDConditions: q.TableIDConditions,
	})
}

// Resolve sources before buildStorageQuery records the request-wide VM execution mode.
// A partial match must leave every reference on its original route.
func (q *QueryTs) planRollups(ctx context.Context, mode queryMode, selections map[int]*tableSelection) ([]rollupPlan, error) {
	if mode != timeSeriesQuery || !metadata.GetQueryFlags(ctx).MetricRollupQuery {
		return nil, nil
	}
	if q.Reference || len(q.TsDBMap) > 0 || metadata.GetUser(ctx).IsSkipSpace() {
		return nil, nil
	}
	for _, item := range q.QueryList {
		if !item.rollupEligible() {
			return nil, nil
		}
	}
	plans := make([]rollupPlan, len(q.QueryList))
	for i, item := range q.QueryList {
		conditions, err := item.Conditions.AnalysisConditions()
		if err != nil {
			return nil, err
		}
		sources, err := item.resolveMetricTables(ctx, q.SpaceUid, conditions, selections[i])
		if err != nil {
			return nil, err
		}
		plans[i].sources = sources
		plans[i].conditions = conditions
		// 空切片代表已经查过但没有匹配项，nil 留给未执行选表的引用。
		if sources == nil {
			plans[i].sources = TsDBs{}
		}
		if len(sources) != 1 || sources[0].VmRt == "" || len(sources[0].MetricRollupQuery) == 0 {
			return plansWithoutTargets(plans), nil
		}
		if !featureFlag.GetMustVmQueryFeatureFlag(ctx, sources[0].TableID) {
			return plansWithoutTargets(plans), nil
		}
		target := item.selectRollup(ctx, q.SpaceUid, sources[0], conditions)
		if target == nil || i > 0 && target.doris != plans[0].target.doris {
			return plansWithoutTargets(plans), nil
		}
		plans[i].target = target
	}
	return plans, nil
}

func plansWithoutTargets(plans []rollupPlan) []rollupPlan {
	for i := range plans {
		plans[i].target = nil
	}
	return plans
}

func (q *Query) rollupEligible() bool {
	if q.DataSource != "" && q.DataSource != BkMonitor {
		return false
	}
	if q.FieldName == "" || q.IsRegexp || q.NotPromFunc ||
		q.SQL != "" || q.QueryString != "" || q.Offset != "" || q.Timestamp != nil || q.StartOrEnd != 0 ||
		q.TimeAggregation.IsSubQuery || q.TimeAggregation.NodeIndex > 2 || len(q.AggregateMethodList) != 1 {
		return false
	}
	method := q.AggregateMethodList[0]
	if method.Without || method.Window != "" || method.Field != "" && method.Field != q.FieldName {
		return false
	}
	switch method.Method {
	case SUM:
		return q.TimeAggregation.Function == "" || q.TimeAggregation.Function == SumOT || q.TimeAggregation.Function == rollupIncrease
	case MAX:
		return q.TimeAggregation.Function == MaxOT
	case MIN:
		return q.TimeAggregation.Function == MinOT
	}
	return false
}

func (q *Query) selectRollup(ctx context.Context, space string, source *query.TsDBV2, conditions AllConditions) *rollupTarget {
	var rules []rollupRule
	if json.Unmarshal(source.MetricRollupQuery, &rules) != nil {
		return nil
	}
	sf, err := NewSpaceFilter(ctx, &TsDBOption{SpaceUid: space})
	if err != nil {
		return nil
	}
	dims := slices.Clone([]string(q.AggregateMethodList[0].Dimensions))
	for _, c := range q.Conditions.FieldList {
		dims = append(dims, c.DimensionName)
	}
	var filters AllConditions
	for _, filter := range source.Filters {
		var group []ConditionField
		for _, k := range slices.Sorted(maps.Keys(filter)) {
			dims = append(dims, k)
			group = append(group, ConditionField{DimensionName: k, Operator: ConditionEqual, Value: []string{filter[k]}})
		}
		if len(group) > 0 {
			filters = append(filters, group)
		}
	}
	for _, rule := range rules {
		if !slices.Contains(rule.Metrics, q.FieldName) || rule.Target == source.TableID || sf.GetSpaceRtInfo(rule.Target) == nil {
			continue
		}
		target := rule.match(ctx, q, sf, dims, conditions, filters)
		if target != nil {
			return target
		}
	}
	return nil
}

func (r rollupRule) match(ctx context.Context, q *Query, sf *SpaceFilter, dims []string, conditions, filters AllConditions) *rollupTarget {
	metric := r.Rewrite.Metrics[q.FieldName]
	method := q.AggregateMethodList[0].Method
	if metric.Method == "" {
		metric.Method = SUM
	}
	if metric.Method != method {
		return nil
	}
	field := metric.Field
	if field == "" {
		field = q.FieldName
	}
	detail := sf.router.GetResultTableIfPresent(ctx, r.Target)
	if detail == nil {
		return nil
	}
	doris := detail.Measurement == metadata.DorisStorageType && (detail.StorageType == metadata.BkSqlStorageType || detail.StorageType == metadata.DorisStorageType)
	// A minute delta is only interchangeable with increase on the same window.
	// In particular, legacy rules must not match a counter query (or vice versa).
	if metric.TimeFunction != "" || q.TimeAggregation.Function == rollupIncrease {
		if !doris || method != SUM || metric.TimeFunction != rollupIncrease || q.TimeAggregation.Function != rollupIncrease {
			return nil
		}
	}
	if doris {
		// Doris 必须能复用 Aggregates 的时间下推，避免把累计计数器当成分钟增量。
		if metric.Field == "" || r.Window == "" || q.TimeAggregation.Function == "" || StepParse(q.Step) < q.windowDuration(q.TimeAggregation.Window) {
			return nil
		}
		physical := detail.PhysicalTables["main"]
		if _, err := metadata.SelectDorisQueryBackend(metadata.GetQueryFlags(ctx), physical.Database != "" && physical.Table != "", detail.DB != ""); err != nil {
			return nil
		}
	} else if detail.VmRt == "" || r.Rewrite.Shift != "" || !featureFlag.GetMustVmQueryFeatureFlag(ctx, r.Target) {
		return nil
	}
	shift, ok := r.matchTime(q, metadata.GetQueryParams(ctx))
	if !ok {
		return nil
	}
	tables, err := sf.NewTsDBs(sf.GetSpaceRtInfo(r.Target), nil, conditions, field, r.Target, false, false, doris, false, nil)
	if err != nil || len(tables) != 1 {
		return nil
	}
	table := tables[0]
	if !doris && table.VmRt == "" {
		return nil
	}
	// Older generations may have a different label set or prefix.
	if records := table.StorageClusterRecords; len(records) > 0 {
		latest := records[0].EnableTime
		for _, record := range records[1:] {
			latest = max(latest, record.EnableTime)
		}
		if metadata.GetQueryParams(ctx).AlignStart.Add(-shift).Unix() < latest {
			return nil
		}
	}
	target := &rollupTarget{table: table, doris: doris, shift: shift}
	if !r.mapDimensions(target, dims) {
		return nil
	}
	// A source label alias must never redirect a target space constraint or metric selector.
	for _, filter := range table.Filters {
		for key := range filter {
			if _, ok := target.dynamic[key]; ok || table.FieldAlias[key] != detail.FieldAlias[key] {
				return nil
			}
		}
	}
	var fixed []ConditionField
	for _, name := range slices.Sorted(maps.Keys(metric.Filters)) {
		if _, ok := target.dynamic[name]; ok || table.FieldAlias[name] != detail.FieldAlias[name] {
			return nil
		}
		fixed = append(fixed, ConditionField{DimensionName: name, Operator: ConditionEqual, Value: []string{metric.Filters[name]}})
	}
	if len(fixed) > 0 {
		filters = MergeConditionField(filters, AllConditions{fixed})
	}
	target.conditions = filters
	return target
}

func (r rollupRule) matchTime(q *Query, qp *metadata.QueryParams) (time.Duration, bool) {
	var delay, shift time.Duration
	var err error
	if r.Delay != "" {
		delay, err = time.ParseDuration(r.Delay)
		if err != nil || delay < 0 {
			return 0, false
		}
	}
	if r.Rewrite.Shift != "" {
		shift, err = time.ParseDuration(r.Rewrite.Shift)
		if err != nil || shift%time.Millisecond != 0 {
			return 0, false
		}
	}
	start, end := qp.AlignStart.Add(-shift), qp.End.Add(-shift)
	now := time.Now()
	if r.RetentionDays > 0 {
		// Doris 的日分区按 UTC+8 划分，首个保留分区的零点也可命中。
		const offset = 8 * time.Hour
		midnight := now.UTC().Add(offset).Truncate(24 * time.Hour).Add(-offset)
		if start.Before(midnight.AddDate(0, 0, -r.RetentionDays)) {
			return 0, false
		}
	}
	if end.After(now.Add(-delay)) {
		return 0, false
	}
	// 起点汇总对应原查询的 -step+1ms 偏移，仅在步长等于窗口时等价。
	if r.WindowAlignment == "start" && (!q.AlignInfluxdbResult || shift != 0 || qp.Step != q.windowDuration(q.TimeAggregation.Window)) {
		return 0, false
	}
	if r.Window != "" {
		w, err := Window(r.Window).Duration()
		if err != nil || w <= 0 || w != q.windowDuration(q.TimeAggregation.Window) || qp.Step < w || qp.Step%w != 0 ||
			start.UnixNano()%int64(w) != 0 || end.UnixNano()%int64(w) != 0 {
			return 0, false
		}
	}
	return shift, r.AvailableFrom == 0 || start.Unix() >= r.AvailableFrom
}

func (r rollupRule) mapDimensions(target *rollupTarget, dims []string) bool {
	table := target.table
	config := r.Rewrite.Dimensions
	table.FieldAlias = maps.Clone(table.FieldAlias)
	for _, dim := range dims {
		if slices.Contains(r.Exclude, dim) || dim == "__name__" || dim == "bk_inst_id" || dim == "bk_obj_id" {
			return false
		}
		column, ok := config.Mapping[dim]
		if !ok {
			switch config.Dynamic.Type {
			case "":
				if config.Mapping != nil {
					return false
				}
				continue
			case "direct", "column", "label":
				continue
			case "variant", "json":
				if !target.doris || config.Dynamic.Field == "" || !model.LabelName(dim).IsValid() {
					return false
				}
				if target.dynamic == nil {
					target.dynamic = make(map[string]metadata.RollupDimension)
				}
				target.dynamic[dim] = config.Dynamic
				continue
			default:
				return false
			}
		}
		if column == dim {
			continue
		}
		if !target.doris || column == "" {
			return false
		}
		if table.FieldAlias == nil {
			table.FieldAlias = metadata.FieldAlias{}
		}
		table.FieldAlias[dim] = column
	}
	return true
}
