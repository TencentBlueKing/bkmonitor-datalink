// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package http

import (
	"context"
	"encoding/json"
	"slices"
	"testing"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
	ffclient "github.com/thomaspoignant/go-feature-flag"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/featureFlag"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/influxdb"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/memcache"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/metadata"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/mock"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/query/promql"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/query/structured"
	ir "github.com/TencentBlueKing/bkmonitor-datalink/pkg/utils/router/influxdb"
)

const (
	tableConditionsSpace = "bkcc__table_conditions"
	// 与按 table_id 查询时下发给 VM 的语句相同：表标签条件只决定读哪张表，不出现在语句里。
	tableConditionsVMKey = "query_range:1700000000170000006060count_over_time(a[5m])"
	tableConditionsVMRaw = `{"result":true,"code":"00","data":{"vm_query_cluster":{"storage_cluster_list":["storage-a"]},"list":[{"status":"success","isPartial":false,"data":{"resultType":"matrix","result":[{"metric":{"service":"api"},"values":[[1700000000,"7"],[1700000060,"8"]]}]}}]}}`
)

// 同一空间两张 VM 表，指标相同，只靠结果表 Labels 里的应用名区分（metadata 按 MetricDataSource.app_name 写入）。
func setupTableConditionsVM(t *testing.T) {
	t.Helper()
	mock.Init()
	promql.MockEngine()
	ctx := metadata.InitHashID(context.Background())
	// Some settings tests reset Viper, removing package init defaults.
	for key, value := range map[string]any{
		memcache.RistrettoNumCountersPath: 1e7, memcache.RistrettoMaxCostPath: 1 << 30,
		memcache.RistrettoBufferItemsPath: 64, memcache.RistrettoExpiredTimePath: 60,
		memcache.RistrettoExpiredTimeFluxValuePath: 20,
	} {
		old := viper.Get(key)
		viper.Set(key, value)
		t.Cleanup(func() { viper.Set(key, old) })
	}
	influxdb.MockSpaceRouter(ctx)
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
		mock.Vm.Clear()
		require.NoError(t, featureFlag.MockFeatureFlag(context.Background(), string(savedFlags)))
	})

	router, err := influxdb.GetSpaceTsDbRouter()
	require.NoError(t, err)
	space := ir.Space{}
	for _, table := range []struct{ id, vmRT, application string }{
		{"table_conditions_shop.__default__", "rt_shop", "shop"},
		{"table_conditions_web.__default__", "rt_web", "web"},
	} {
		require.NoError(t, router.Add(ctx, ir.ResultTableDetailKey, table.id, &ir.ResultTableDetail{
			StorageId: 2, StorageName: "storage-a", TableId: table.id, VmRt: table.vmRT,
			StorageType: metadata.VictoriaMetricsStorageType, Fields: []string{"flow"},
			MeasurementType: "bk_split_measurement", DataLabel: "APM",
			Labels: map[string]string{structured.ApmApplicationName: table.application},
		}))
		space[table.id] = &ir.SpaceResultTable{TableId: table.id}
	}
	require.NoError(t, router.Add(ctx, ir.SpaceToResultTableKey, tableConditionsSpace, &space))
	mock.Vm.Set(map[string]any{tableConditionsVMKey: tableConditionsVMRaw})
}

func tableConditionsContext() context.Context {
	ctx := metadata.InitHashID(context.Background())
	metadata.SetUser(ctx, &metadata.User{Key: "username:test", SpaceUID: tableConditionsSpace})
	return ctx
}

func applicationConditions(applications ...string) structured.AllConditions {
	conditions := structured.AllConditions{}
	for _, application := range applications {
		conditions = append(conditions, []structured.ConditionField{
			{DimensionName: structured.ApmApplicationName, Value: []string{application}, Operator: structured.ConditionEqual},
		})
	}
	return conditions
}

func tableConditionsQuery(conditions structured.AllConditions) *structured.QueryTs {
	return &structured.QueryTs{
		SpaceUid: tableConditionsSpace, Start: "1700000000", End: "1700000060", Step: "60s", NotTimeAlign: true, MetricMerge: "a",
		QueryList: []*structured.Query{{
			FieldName: "flow", ReferenceName: "a", TableIDConditions: conditions,
			TimeAggregation: structured.TimeAggregation{Function: "count_over_time", Window: "5m"},
		}},
	}
}

// 结构化查询和 PromQL 写法都按表标签选表：VM 收到的语句与按 table_id 查询时相同，过滤条件里只有命中的表。
func TestQueryTsTableIDConditionsOnVM(t *testing.T) {
	setupTableConditionsVM(t)
	shopFilter := `result_table_id="rt_shop", __name__="flow_value"`
	webFilter := `result_table_id="rt_web", __name__="flow_value"`

	for name, c := range map[string]struct {
		query   func(ctx context.Context) *structured.QueryTs
		rts     []string
		filters []string
	}{
		"structured, one application": {
			query: func(context.Context) *structured.QueryTs { return tableConditionsQuery(applicationConditions("shop")) },
			rts:   []string{"rt_shop"}, filters: []string{shopFilter},
		},
		"structured, either application": {
			query: func(context.Context) *structured.QueryTs {
				return tableConditionsQuery(applicationConditions("shop", "web"))
			},
			rts: []string{"rt_shop", "rt_web"}, filters: []string{shopFilter, webFilter},
		},
		"promql label selector": {
			query: func(ctx context.Context) *structured.QueryTs {
				qts, err := promQLToStruct(ctx, &structured.QueryPromQL{
					PromQL: `count_over_time(flow{__bk_query_label_selector_apm_application_name="shop"}[5m])`,
					Start:  "1700000000", End: "1700000060", Step: "60s", NotTimeAlign: true,
				})
				require.NoError(t, err)
				qts.SpaceUid = tableConditionsSpace
				return qts
			},
			rts: []string{"rt_shop"}, filters: []string{shopFilter},
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := tableConditionsContext()
			result, err := queryTsWithPromEngine(ctx, c.query(ctx))
			require.NoError(t, err)
			response := result.(*PromData)
			require.NotEmpty(t, response.Tables)
			require.Nil(t, response.Status)

			vmExpand := metadata.GetExpand(ctx)
			require.NotNil(t, vmExpand)
			require.ElementsMatch(t, c.rts, vmExpand.ResultTableList)
			filter := vmExpand.MetricFilterCondition["a"]
			for _, want := range c.filters {
				require.Contains(t, filter, want)
			}
			for _, other := range []string{shopFilter, webFilter} {
				if !slices.Contains(c.filters, other) {
					require.NotContains(t, filter, other)
				}
			}
		})
	}
}

// 条件匹配不到任何表：不发 VM 请求，返回没有路由的状态，不是没有数据。
func TestQueryTsTableIDConditionsWithoutMatchingTable(t *testing.T) {
	setupTableConditionsVM(t)
	ctx := tableConditionsContext()
	result, err := queryTsWithPromEngine(ctx, tableConditionsQuery(applicationConditions("absent")))
	require.NoError(t, err)
	response := result.(*PromData)
	require.Empty(t, response.Tables)
	require.NotNil(t, response.Status)
	require.Equal(t, metadata.SpaceTableIDFieldIsNotExists, response.Status.Code)
}

// check 预览与执行一致：MetricQL 里只有命中表的过滤条件，没有表标签条件。
func TestCheckQueryTsTableIDConditionsPreview(t *testing.T) {
	setupTableConditionsVM(t)
	ctx := tableConditionsContext()
	qts := tableConditionsQuery(applicationConditions("shop"))
	qr, err := checkQueryTsToReference(ctx, qts)
	require.NoError(t, err)
	metricql, err := vmCheckMetricql(ctx, qts, qr)
	require.NoError(t, err)
	require.Equal(t, `count_over_time({result_table_id="rt_shop", __name__="flow_value"}[5m])`, metricql)
}

// 结构体与 PromQL 互转仍写回表标签条件（不带表的指标按数据源前缀命名），转回来条件不变。
func TestStructToPromQLKeepsTableIDConditions(t *testing.T) {
	setupTableConditionsVM(t)
	ctx := tableConditionsContext()
	converted, err := structToPromQL(ctx, tableConditionsQuery(applicationConditions("shop")))
	require.NoError(t, err)
	require.Equal(t, `count_over_time(bkmonitor:flow{__bk_query_label_selector_apm_application_name="shop"}[5m])`, converted.PromQL)

	back, err := promQLToStruct(ctx, converted)
	require.NoError(t, err)
	require.Len(t, back.QueryList, 1)
	require.Equal(t, applicationConditions("shop"), back.QueryList[0].TableIDConditions)
}
