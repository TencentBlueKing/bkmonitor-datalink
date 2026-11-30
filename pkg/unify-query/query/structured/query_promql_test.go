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
	"testing"
	"time"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/influxdb"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/log"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/metadata"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/mock"
)

func TestQueryPromQLValidateNamedOutputs(t *testing.T) {
	base := QueryPromQL{
		PromQL:           "vector(1) + vector(2)",
		ResponseContract: NamedOutputsV1,
		LegacyOutputRef:  "C",
		OutputList: []QueryOutput{
			{ReferenceName: "A", Expression: "vector(1)"},
			{ReferenceName: "B", Expression: "vector(2)"},
			{ReferenceName: "C", Expression: "vector(1)+vector(2)"},
		},
	}
	if err := base.ValidateNamedOutputs(4); err != nil {
		t.Fatal(err)
	}
	for _, mutate := range []func(*QueryPromQL){
		func(q *QueryPromQL) { q.ResponseContract = "" },
		func(q *QueryPromQL) { q.OutputList[1].ReferenceName = "A" },
		func(q *QueryPromQL) { q.OutputList[1].Expression = "bad[" },
		func(q *QueryPromQL) { q.OutputList[2].Expression = "vector(3)" },
		func(q *QueryPromQL) { q.OutputList = q.OutputList[:1] },
	} {
		q := base
		q.OutputList = append([]QueryOutput(nil), base.OutputList...)
		mutate(&q)
		if err := q.ValidateNamedOutputs(4); err == nil {
			t.Fatalf("expected validation error: %+v", q)
		}
	}
	legacy := QueryPromQL{PromQL: "vector(1)"}
	if err := legacy.ValidateNamedOutputs(4); err != nil {
		t.Fatal(err)
	}
	now := QueryPromQL{
		PromQL:           "vector(now())",
		ResponseContract: NamedOutputsV1,
		LegacyOutputRef:  "C",
		OutputList:       []QueryOutput{{ReferenceName: "C", Expression: "vector(now())"}},
	}
	if err := now.ValidateNamedOutputs(4); err != nil {
		t.Fatal(err)
	}
}

func TestQueryPromQLValidateNamedOutputsRejectsNowLiteralCollision(t *testing.T) {
	for _, expressions := range [][2]string{
		{"vector(now())", "vector(0)"},
		{"vector(0)", "vector(now())"},
		{"vector(now()) + vector(0)", "vector(0) + vector(0)"},
	} {
		query := QueryPromQL{
			PromQL:           expressions[0],
			ResponseContract: NamedOutputsV1,
			LegacyOutputRef:  "C",
			OutputList:       []QueryOutput{{ReferenceName: "C", Expression: expressions[1]}},
		}
		require.ErrorContains(t, query.ValidateNamedOutputs(4), "legacy output expression must be equivalent to promql")
	}
}

func TestQueryPromQLExpr(t *testing.T) {
	log.InitTestLogger()

	testCases := map[string]struct {
		q string
		r string
	}{
		"q1": {
			q: `sum(floor(rate(custom:usage{}[1m]))) by (bk_biz_id)`,
			r: `sum by (bk_biz_id) (floor(rate(custom:usage[1m])))`,
		},
		"q2": {
			q: `sum(rate(usage{}[1m])) by (bk_biz_id)`,
			r: `sum by (bk_biz_id) (rate(bkmonitor:usage[1m]))`,
		},
		"q3": {
			q: `sum(floor(rate(usage{}[10s:20s]))) by (bk_biz_id)`,
			r: `sum by (bk_biz_id) (floor(rate(bkmonitor:usage[10s:20s])))`,
		},
		"q4": {
			q: `sum(floor(rate(usage{tag="value"}[10s:20s] @ end() ))) by (bk_biz_id)`,
			r: `sum by (bk_biz_id) (floor(rate(bkmonitor:usage{tag="value"}[10s:20s] @ end())))`,
		},
		"q5": {
			q: `sum(rate(usage{}[1m] @ end() )) by (bk_biz_id)`,
			r: `sum by (bk_biz_id) (rate(bkmonitor:usage[1m] @ end()))`,
		},
		"test @ modifier range-vector": {
			q: `sum(rate(metric_good_1{label="value"}[1m] @end()))`,
			r: `sum(rate(bkmonitor:metric_good_1{label="value"}[1m] @ end()))`,
		},
		"test @ modifier vector": {
			q: `topk(3, metric_good_1 @1609746000)`,
			r: `topk(3, bkmonitor:metric_good_1 @ 1609746000.000)`,
		},
		"test chinese and jisuan": {
			q: `topk(10, ((sum(bkmonitor:pushgateway_nba2_exporter:default_group:trade_proto_sold_total{world_name="Dev \u670d"}) by (proto_name) - sum(bkmonitor:pushgateway_nba2_exporter:default_group:trade_proto_sold_total{world_name="Dev \u670d"} offset 5m) by (proto_name)) / sum(bkmonitor:pushgateway_nba2_exporter:default_group:trade_proto_sold_role_num_5m{world_name="Dev \u670d"}) by (proto_name)))`,
			r: `topk(10, ((sum by (proto_name) (bkmonitor:pushgateway_nba2_exporter:default_group:trade_proto_sold_total{world_name="Dev 服"}) - sum by (proto_name) (bkmonitor:pushgateway_nba2_exporter:default_group:trade_proto_sold_total{world_name="Dev 服"} offset 5m)) / sum by (proto_name) (bkmonitor:pushgateway_nba2_exporter:default_group:trade_proto_sold_role_num_5m{world_name="Dev 服"})))`,
		},
		"test chinese": {
			q: `sum(count_over_time(bk_monitor:pushgateway_nba2_exporter:default_group:trade_proto_sold_total{world_name=~"Dev 服"}[1m]))`,
			r: `sum(count_over_time(bk_monitor:pushgateway_nba2_exporter:default_group:trade_proto_sold_total{world_name=~"Dev 服"}[1m]))`,
		},
		"test chinese with count sum": {
			q: `1 / count(metric_good_1{world_name="Dev 中文验证"} == 1) + sum(metric_bad_2222{a=~"你瞅啥??"})`,
			r: `1 / count(bkmonitor:metric_good_1{world_name="Dev 中文验证"} == 1) + sum(bkmonitor:metric_bad_2222{a=~"你瞅啥??"})`,
		},
		"group right and vector": {
			q: `(100 - (sum(rate(a[1m])) / on(ip) group_right() sum(rate(a[1m]))) * 100) OR on() vector(100)`,
			r: `(100 - (sum(rate(bkmonitor:a[1m])) / on (ip) group_right () sum(rate(bkmonitor:a[1m]))) * 100) or on () vector(100)`,
		},
		"on vector(0)": {
			q: `(100 - (sum(rate(a[1m]))/sum(rate(a[1m]))) * 100) OR on() vector(100)`,
			r: `(100 - (sum(rate(bkmonitor:a[1m])) / sum(rate(bkmonitor:a[1m]))) * 100) or on () vector(100)`,
		},
		"group": {
			q: `group(custom:datalabel:container_cpu_load_average_10s)`,
			r: `group(custom:datalabel:container_cpu_load_average_10s)`,
		},
		"std var": {
			q: `stdvar(datalabel:container_cpu_load_average_10s{tag="2"}) by (pod)`,
			r: `stdvar by (pod) (bkmonitor:datalabel:container_cpu_load_average_10s{tag="2"})`,
		},
		"std dev": {
			q: `stddev(container_cpu_load_average_10s{tag!="2"}) without (pod)`,
			r: `stddev without (pod) (bkmonitor:container_cpu_load_average_10s{tag!="2"})`,
		},
		"topk": {
			q: `topk(5, container_cpu_load_average_10s) by (tag)`,
			r: `topk by (tag) (5, bkmonitor:container_cpu_load_average_10s)`,
		},
		"count values": {
			q: `count_values("pod", container_cpu_load_average_10s) by (tag)`,
			r: `count_values by (tag) ("pod", bkmonitor:container_cpu_load_average_10s)`,
		},
		"avg without": {
			q: `avg(container_cpu_load_average_10s{container=~"alertmanager"}) without (condition)`,
			r: `avg without (condition) (bkmonitor:container_cpu_load_average_10s{container=~"alertmanager"})`,
		},
		"avg by and without": {
			q: `sum(avg without (pod) (container_cpu_load_average_10s{container=~"alertmanager"})) by (condition)`,
			r: `sum by (condition) (avg without (pod) (bkmonitor:container_cpu_load_average_10s{container=~"alertmanager"}))`,
		},
		"avg avg_over_time": {
			q: `avg by (tag1, tag2) (avg_over_time(bkmonitor:metric{tag!="abc"}[1m]))`,
			r: `avg by (tag1, tag2) (avg_over_time(bkmonitor:metric{tag!="abc"}[1m]))`,
		},
		"sum count_over_time": {
			q: `sum(count_over_time(bkmonitor:db:metric{tag!="abc"}[1m])) by (tag1, tag2)`,
			r: `sum by (tag1, tag2) (count_over_time(bkmonitor:db:metric{tag!="abc"}[1m]))`,
		},
		"many func": {
			q: `sum(label_join(round(quantile_over_time(0.9, container_cpu_load_average_10s[1m]), 100), "pod1", "pod2", "pod3")) by (pod1, pod2) + histogram_quantile(0.5, count(irate(container_cpu_load_average_10s[1m])) by (pod1, pod2))`,
			r: `sum by (pod1, pod2) (label_join(round(quantile_over_time(0.9, bkmonitor:container_cpu_load_average_10s[1m]), 100), "pod1", "pod2", "pod3")) + histogram_quantile(0.5, count by (pod1, pod2) (irate(bkmonitor:container_cpu_load_average_10s[1m])))`,
		},
		"avg rate": {
			q: `avg by (tag1, tag2) (avg_over_time(bkmonitor:metric{tag!="abc"}[15s:15s]))`,
			r: `avg by (tag1, tag2) (avg_over_time(bkmonitor:metric{tag!="abc"}[15s:15s]))`,
		},
		"sum with special": {
			q: `avg by (__ext__bk_46__container) (avg_over_time(bkmonitor:metric__bk_46__container{tag__bk_46__container!="abc__bk_46__container"}[15s:15s]))`,
			r: `avg by (__ext__bk_46__container) (avg_over_time(bkmonitor:metric__bk_46__container{tag__bk_46__container!="abc__bk_46__container"}[15s:15s]))`,
		},
	}

	for n, c := range testCases {
		t.Run(n, func(t *testing.T) {
			sp := NewQueryPromQLExpr(c.q)
			ts, err := sp.QueryTs()
			assert.Nil(t, err)
			if ts != nil {
				promExprOpt := &PromExprOption{}

				promExprOpt.ReferenceNameMetric = make(map[string]string, len(ts.QueryList))
				promExprOpt.ReferenceNameLabelMatcher = make(map[string][]*labels.Matcher, len(ts.QueryList))
				for _, q := range ts.QueryList {
					router, _ := q.ToRouter()
					promExprOpt.ReferenceNameMetric[q.ReferenceName] = router.RealMetricName()
					labelsMatcher, _, _ := q.Conditions.ToProm()
					promExprOpt.ReferenceNameLabelMatcher[q.ReferenceName] = labelsMatcher
				}

				result, err := ts.ToPromExpr(context.TODO(), promExprOpt)
				assert.Nil(t, err)
				assert.Equal(t, c.r, result.String())
			}
		})
	}
}

func TestQueryPromQLExprMissingMetricDoesNotPanic(t *testing.T) {
	sp := NewQueryPromQLExpr(`sum(increase({namespace=~"Development",service_name=~".+"}[1m])) or vector(0)`)

	query, err := sp.QueryTs()

	assert.NotNil(t, query)
	assert.ErrorIs(t, err, ErrMetricMissing)
}

// TestPromQLWithBkQueryLabelSelector PromQL __bk_query_label_selector_* 解析与单组往返。
func TestPromQLWithBkQueryLabelSelector(t *testing.T) {
	log.InitTestLogger()

	promQL := `bklog:log_count{__bk_query_label_selector_scene="log",__bk_query_label_selector_cluster_id="1"}`
	sp := NewQueryPromQLExpr(promQL)
	ts, err := sp.QueryTs()
	require.NoError(t, err)
	require.NotNil(t, ts)
	require.NotEmpty(t, ts.QueryList)

	q := ts.QueryList[0]
	require.Len(t, q.TableIDConditions, 1)
	require.Len(t, q.TableIDConditions[0], 2)
	require.Equal(t, "scene", q.TableIDConditions[0][0].DimensionName)
	require.Equal(t, []string{"log"}, q.TableIDConditions[0][0].Value)
	require.Equal(t, "cluster_id", q.TableIDConditions[0][1].DimensionName)
	require.Equal(t, []string{"1"}, q.TableIDConditions[0][1].Value)

	// 往返转换：表标签条件写回 PromQL（执行路径不写，见 TestQueryTs_ToPromExpr_TableIDConditionsOnlyRoute）。
	promExprOpt := &PromExprOption{KeepTableIDConditions: true}
	promExprOpt.ReferenceNameMetric = make(map[string]string, len(ts.QueryList))
	promExprOpt.ReferenceNameLabelMatcher = make(map[string][]*labels.Matcher, len(ts.QueryList))
	for _, sub := range ts.QueryList {
		router, _ := sub.ToRouter()
		promExprOpt.ReferenceNameMetric[sub.ReferenceName] = router.RealMetricName()
		labelsMatcher, _, _ := sub.Conditions.ToProm()
		promExprOpt.ReferenceNameLabelMatcher[sub.ReferenceName] = labelsMatcher
	}
	result, err := ts.ToPromExpr(context.TODO(), promExprOpt)
	require.NoError(t, err)
	resultStr := result.String()
	require.Contains(t, resultStr, `__bk_query_label_selector_scene="log"`)
	require.Contains(t, resultStr, `__bk_query_label_selector_cluster_id="1"`)
}

// TestE2E_PromQL_BkQueryLabelSelector_ToQueryMetric_GetTsDBList 端到端：PromQL 带 __bk_query_label_selector_* → ToQueryMetric(GetTsDBList)
func TestE2E_PromQL_BkQueryLabelSelector_ToQueryMetric_GetTsDBList(t *testing.T) {
	log.InitTestLogger()
	mock.Init()
	ctx := metadata.InitHashID(context.Background())
	influxdb.MockSpaceRouter(ctx)

	promQL := `bklog:log_count{__bk_query_label_selector_scene="log"}`
	sp := NewQueryPromQLExpr(promQL)
	ts, err := sp.QueryTs()
	require.NoError(t, err)
	require.NotNil(t, ts)
	require.NotEmpty(t, ts.QueryList)

	q := ts.QueryList[0]
	require.NotEmpty(t, q.TableIDConditions)

	metric, err := q.ToQueryMetric(ctx, influxdb.SpaceUid, nil)
	require.NoError(t, err)
	require.NotNil(t, metric)
	assert.NotEmpty(t, metric.QueryList, "表标签条件 scene=log 应匹配到带 Labels 的 RT")
}

// TestE2E_PromQL_TableIDConditions_RoundTrip_After_GetTsDBList 端到端：PromQL → QueryTs → ToQueryMetric 选表后，
// 再按互转选项（KeepTableIDConditions）转回 PromQL，表标签条件写回为 __bk_query_label_selector_*；执行路径不写回。
func TestE2E_PromQL_TableIDConditions_RoundTrip_After_GetTsDBList(t *testing.T) {
	log.InitTestLogger()
	mock.Init()
	ctx := metadata.InitHashID(context.Background())
	influxdb.MockSpaceRouter(ctx)

	promQL := `metric_name{__bk_query_label_selector_scene="k8s"}`
	sp := NewQueryPromQLExpr(promQL)
	ts, err := sp.QueryTs()
	require.NoError(t, err)
	require.NotNil(t, ts)
	require.NotEmpty(t, ts.QueryList)

	_, err = ts.QueryList[0].ToQueryMetric(ctx, influxdb.SpaceUid, nil)
	require.NoError(t, err)

	// 往返转换：表标签条件写回 PromQL（执行路径不写，见 TestQueryTs_ToPromExpr_TableIDConditionsOnlyRoute）。
	promExprOpt := &PromExprOption{KeepTableIDConditions: true}
	promExprOpt.ReferenceNameMetric = make(map[string]string, len(ts.QueryList))
	promExprOpt.ReferenceNameLabelMatcher = make(map[string][]*labels.Matcher, len(ts.QueryList))
	for _, sub := range ts.QueryList {
		router, _ := sub.ToRouter()
		promExprOpt.ReferenceNameMetric[sub.ReferenceName] = router.RealMetricName()
		labelsMatcher, _, _ := sub.Conditions.ToProm()
		promExprOpt.ReferenceNameLabelMatcher[sub.ReferenceName] = labelsMatcher
	}
	result, err := ts.ToPromExpr(ctx, promExprOpt)
	require.NoError(t, err)
	require.NotNil(t, result)
	resultStr := result.String()
	require.Contains(t, resultStr, `__bk_query_label_selector_scene="k8s"`)
}

func TestQueryPromQLRecordsSelectorBranchCount(t *testing.T) {
	queryTs, err := NewQueryPromQLExpr(`left_metric + right_metric`).QueryTs()
	require.NoError(t, err)
	require.Len(t, queryTs.QueryList, 2)
	for _, query := range queryTs.QueryList {
		require.Equal(t, 2, query.ASTBranchCount)
	}
}

func TestQueryPromQLRecordsSubqueryEvaluationDensity(t *testing.T) {
	for name, testCase := range map[string]struct {
		expression string
		window     time.Duration
		step       time.Duration
	}{
		"direct subquery": {
			expression: `count_over_time(metric[1d:1m])`,
			window:     24 * time.Hour,
			step:       time.Minute,
		},
		"range function inside subquery": {
			expression: `max_over_time(rate(metric[1d])[5m:1m])`,
			window:     24 * time.Hour,
			step:       time.Minute,
		},
	} {
		t.Run(name, func(t *testing.T) {
			queryTs, err := NewQueryPromQLExpr(testCase.expression).QueryTs()
			require.NoError(t, err)
			require.Len(t, queryTs.QueryList, 1)

			query := queryTs.QueryList[0]
			query.Step = "1d"
			hasRangeFunction, window, step := query.queryCostRangeProfile()
			require.True(t, hasRangeFunction)
			require.Equal(t, testCase.window, window)
			require.Equal(t, testCase.step, step)
		})
	}
}
