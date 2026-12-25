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
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	ffclient "github.com/thomaspoignant/go-feature-flag"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/featureFlag"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/influxdb"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/metadata"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/redis"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/tsdb/bksql"
	ir "github.com/TencentBlueKing/bkmonitor-datalink/pkg/utils/router/influxdb"
)

func TestRollupRoutes(t *testing.T) {
	for _, tc := range []struct {
		name, dimension, filter, function, expected string
		mixed, counter, enabled                     bool
	}{
		{"disabled vm", "service", "app", "", "source.all", false, false, false},
		{"disabled doris", "service", "app", SumOT, "source.all", false, false, false},
		{"disabled counter", "service", "app", "increase", "source.all", false, true, false},
		{"direct", "service", "app", "", "summary.vm", false, false, true},
		{"excluded grouping", "host", "app", "", "source.all", false, false, true},
		{"excluded filter", "service", "host", "", "source.all", false, false, true},
		{"non additive", "service", "app", "increase", "source.all", false, false, true},
		{"counter", "service", "app", "increase", "summary.sql", false, true, true},
		{"counter sum", "service", "app", SumOT, "summary.vm", false, true, true},
		{"counter excluded", "host", "app", "increase", "source.all", false, true, true},
		{"counter partial", "service", "app", "increase", "source.all", true, true, true},
		{"doris", "service", "app", SumOT, "summary.sql", false, false, true},
		{"partial match", "service", "app", SumOT, "source.all", true, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, opt := setupDataLabelMetricRoutes(t)
			ctx = metadata.WithQueryFlags(ctx, metadata.QueryFlags{MetricRollupQuery: &tc.enabled})
			var savedFlags []byte
			require.NoError(t, featureFlag.WithClientLock(func() error {
				flags, err := ffclient.GetFlagsFromCache()
				if err != nil {
					return err
				}
				savedFlags, err = json.Marshal(flags)
				return err
			}))
			require.NoError(t, featureFlag.MockFeatureFlag(ctx, `{"must-vm-query":{"variations":{"Default":true},"defaultRule":{"variation":"Default"}}}`))
			t.Cleanup(func() {
				require.NoError(t, featureFlag.MockFeatureFlag(ctx, string(savedFlags)))
			})

			router, err := influxdb.GetSpaceTsDbRouter()
			require.NoError(t, err)
			source := &ir.ResultTableDetail{
				StorageId: 2, VmRt: "original", StorageType: metadata.VictoriaMetricsStorageType,
				Fields: []string{"requests", "other"}, MeasurementType: redis.BkSplitMeasurement,
			}
			rules := `{"options":{"metric_rollup_query":[
                {"target_table_id":"private.vm","metrics":["requests"]},
                {
                    "target_table_id":"summary.sql","metrics":["requests"],"exclude_dimensions":["host"],"window":"1m",
                    "rewrite":{
                        "metrics":{"requests":{"field":"metric_value","filters":{"metric_name":"total"},"aggregate_method":"sum"}},
                        "dimensions":{"mapping":{"service":"svc"},"dynamic":{"type":"variant","field":"attrs"}}
                    }
                },
                {"target_table_id":"summary.vm","metrics":["requests"],"exclude_dimensions":["host"]}
            ]}}`
			if tc.counter {
				rules = strings.Replace(rules, `"aggregate_method":"sum"`, `"aggregate_method":"sum","time_function":"increase"`, 1)
			}
			require.NoError(t, json.Unmarshal([]byte(rules), source))
			for id, rt := range map[string]*ir.ResultTableDetail{
				"source.all":  source,
				"private.vm":  {StorageId: 2, VmRt: "hidden", Fields: source.Fields},
				"summary.vm":  {StorageId: 3, VmRt: "reduced", Fields: source.Fields, MeasurementType: redis.BkSplitMeasurement},
				"summary.sql": {StorageId: 4, StorageType: metadata.BkSqlStorageType, Measurement: metadata.DorisStorageType, DB: "summary"},
			} {
				rt.TableId = id
				require.NoError(t, router.Add(ctx, ir.ResultTableDetailKey, id, rt))
			}
			require.NoError(t, router.Add(ctx, ir.SpaceToResultTableKey, opt.SpaceUid, &ir.Space{
				"source.all":  {TableId: "source.all", Filters: []map[string]string{{"tenant": "alpha"}}},
				"summary.vm":  {TableId: "summary.vm"},
				"summary.sql": {TableId: "summary.sql", Filters: []map[string]string{{"owner": "alpha"}}},
			}))
			item := &Query{ReferenceName: "a", TableID: "source.all", FieldName: "requests",
				AggregateMethodList: AggregateMethodList{{Method: SUM, Dimensions: Dimensions{tc.dimension}}},
				Conditions: Conditions{
					FieldList: []ConditionField{
						{DimensionName: tc.filter, Operator: ConditionEqual, Value: []string{"demo"}},
						{DimensionName: "app", Operator: ConditionEqual, Value: []string{"second"}},
					},
					ConditionList: []string{"or"},
				},
			}
			if tc.function != "" {
				item.TimeAggregation = TimeAggregation{Window: "1m", Function: tc.function}
			}
			request := QueryTs{SpaceUid: opt.SpaceUid, Start: "1710000000", End: "1710000600", Step: "60s", QueryList: []*Query{item}, MetricMerge: "a"}
			if tc.mixed {
				other := cloneQueryForPromExpr(item)
				other.ReferenceName = "b"
				other.FieldName = "other"
				request.QueryList = append(request.QueryList, other)
				request.MetricMerge = "a / b"
			}
			refs, err := request.ToQueryReference(ctx)
			require.NoError(t, err)
			require.Len(t, refs["a"][0].QueryList, 1)
			route := refs["a"][0].QueryList[0]
			require.Equal(t, tc.expected, route.TableID)
			require.Len(t, route.AllConditions, 2)
			for _, group := range route.AllConditions {
				values := map[string]string{}
				for _, c := range group {
					values[c.DimensionName] = c.Value[0]
				}
				require.Equal(t, "alpha", values["tenant"])
				if tc.expected == "summary.sql" {
					require.Equal(t, "total", values["metric_name"])
					require.Equal(t, "alpha", values["owner"])
				}
			}
			switch tc.expected {
			case "summary.vm":
				require.Equal(t, "reduced", route.VmRt)
				require.Contains(t, string(route.VmCondition), "reduced")
			case "summary.sql":
				t.Run("negative 1500ms shift", func(t *testing.T) {
					target := *item.rollup
					target.shift = -1500 * time.Millisecond
					plan, err := item.toQueryMetricPlan(ctx, opt.SpaceUid, rollupPlan{target: &target}, timeSeriesQuery)
					require.NoError(t, err)
					require.Len(t, plan.queries.QueryList, 1)
					require.Equal(t, 1500*time.Millisecond, plan.queries.QueryList[0].OffsetInfo.OffSet)
				})
				require.Equal(t, tc.function, item.TimeAggregation.Function)
				parsed, parseErr := NewQueryPromQLExpr(`sum by(service) (` + tc.function + `(bkmonitor:source:all:requests{app="demo"}[1m]))`).QueryTs()
				require.NoError(t, parseErr)
				parsed.SpaceUid, parsed.Start, parsed.End, parsed.Step = opt.SpaceUid, request.Start, request.End, request.Step
				promRefs, planErr := parsed.ToQueryReference(ctx)
				require.NoError(t, planErr)
				require.Equal(t, "summary.sql", promRefs[parsed.QueryList[0].ReferenceName][0].QueryList[0].TableID)
				require.Equal(t, "metric_value", route.Field)
				require.Equal(t, "svc", route.FieldAlias["service"])
				require.Equal(t, "attrs", route.RollupDimensions["app"].Field)
				sql, err := bksql.NewQueryFactory(ctx, route).WithRangeTime(time.Unix(1710000000, 0), time.Unix(1710000600, 0)).WithFieldsMap(metadata.FieldsMap{
					"svc": {FieldType: "STRING"}, "owner": {FieldType: "STRING"}, "metric_name": {FieldType: "STRING"}, "metric_value": {FieldType: "DOUBLE"}, "attrs": {FieldType: "VARIANT"},
				}).SQL()
				require.NoError(t, err)
				require.Contains(t, sql, "CAST(`attrs`['app'] AS STRING)")
				require.Contains(t, sql, "`svc` AS `service`")
				require.Contains(t, sql, "`metric_value`")
				require.Contains(t, sql, "SUM(`metric_value`)")
				require.False(t, metadata.GetQueryParams(ctx).IsDirectQuery())
				expr, err := request.ToPromExpr(ctx, &PromExprOption{IgnoreTimeAggregationEnable: true})
				require.NoError(t, err)
				require.Contains(t, expr.String(), "last_over_time")
				require.NotContains(t, expr.String(), "increase(")
			}
		})
	}
}

func TestRollupWindow(t *testing.T) {
	start := time.Unix(1710000000, 0)
	params := &metadata.QueryParams{AlignStart: start, End: start.Add(time.Hour), Step: time.Minute}
	q := &Query{TimeAggregation: TimeAggregation{Function: SumOT, Window: "1m"}}
	var offsetRule rollupRule
	offsetRule.Rewrite.Shift = "-500us"
	_, valid := offsetRule.matchTime(q, params)
	require.False(t, valid)
	offsetRule.Rewrite.Shift = "-1ms"
	_, valid = offsetRule.matchTime(q, params)
	require.True(t, valid)

	rule := rollupRule{Window: "1m", AvailableFrom: start.Unix() + 60}
	_, ok := rule.matchTime(q, params)
	require.False(t, ok)
	rule.Rewrite.Shift = "-1m"
	shift, ok := rule.matchTime(q, params)
	require.True(t, ok)
	require.Equal(t, -time.Minute, shift)
	params.Step = 30 * time.Second
	_, ok = rule.matchTime(q, params)
	require.False(t, ok)
	params.Step = time.Minute
	params.End = params.End.Add(time.Second)
	_, ok = rule.matchTime(q, params)
	require.False(t, ok)
	rule.Delay = "5m"
	params.End = time.Now().Truncate(time.Minute)
	_, ok = rule.matchTime(q, params)
	require.False(t, ok)
}

func TestRollupRetention(t *testing.T) {
	var rule rollupRule
	require.NoError(t, json.Unmarshal([]byte(`{"window":"1m","retention_days":7}`), &rule))
	loc := time.FixedZone("UTC+8", 8*3600)
	now := time.Now().In(loc)
	first := time.Date(now.Year(), now.Month(), now.Day()-7, 0, 0, 0, 0, loc)
	q := &Query{TimeAggregation: TimeAggregation{Function: SumOT, Window: "1m"}}
	params := &metadata.QueryParams{AlignStart: first, End: now.Truncate(time.Minute), Step: time.Minute}
	_, ok := rule.matchTime(q, params)
	require.True(t, ok)
	params.AlignStart = first.Add(-time.Minute)
	_, ok = rule.matchTime(q, params)
	require.False(t, ok)
	rule.RetentionDays = 0
	_, ok = rule.matchTime(q, params)
	require.True(t, ok)
}

func TestRollupStartWindow(t *testing.T) {
	start := time.Unix(600, 0)
	params := &metadata.QueryParams{AlignStart: start, End: start.Add(10 * time.Minute), Step: time.Minute}
	q := &Query{TimeAggregation: TimeAggregation{Function: SumOT, Window: "1m"}}
	rule := rollupRule{Window: "1m", WindowAlignment: "start"}
	_, ok := rule.matchTime(q, params)
	require.False(t, ok)
	q.AlignInfluxdbResult = true
	_, ok = rule.matchTime(q, params)
	require.True(t, ok)
	params.Step = 2 * time.Minute
	_, ok = rule.matchTime(q, params)
	require.False(t, ok)
	rule.WindowAlignment = ""
	_, ok = rule.matchTime(q, params)
	require.True(t, ok)
}
