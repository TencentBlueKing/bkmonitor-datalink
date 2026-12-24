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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	goRedis "github.com/go-redis/redis/v8"
	"github.com/jarcoal/httpmock"
	"github.com/stretchr/testify/require"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/influxdb"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/metadata"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/mock"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/query/structured"
	redisUtil "github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/redis"
)

func tableLabel(field, op string, values ...string) structured.ConditionField {
	return structured.ConditionField{DimensionName: field, Operator: op, Value: values}
}

// 选表之前就拒绝的表标签条件，各存储一致：非法正则（表上没有这个标签也要编译）、eq/ne/req/nreq 以外的算子、
// 空组（夹在多组里或单独的 [[]]）、没有值的条件。修复前，VM 上非法正则和多组夹空组只因写回 PromQL 时碰巧出错才是 400，
// contains 被改写成 eq 后返回 200、结果为空；ES、Doris 上一律 200，并选中多余的表或选不到表。
func rejectedTableConditions(field, value string) map[string]structured.AllConditions {
	return map[string]structured.AllConditions{
		"invalid regexp, label absent": {{tableLabel("region", structured.ConditionNotRegEqual, "[")}},
		"contains":                     {{tableLabel(field, structured.ConditionContains, value)}},
		"an empty group beside one":    {{tableLabel(field, structured.ConditionEqual, value)}, {}},
		"a single empty group":         {{}},
		"no values":                    {{tableLabel(field, structured.ConditionNotEqual)}},
	}
}

func TestQueryTsRejectsMalformedTableIDConditionsOnVM(t *testing.T) {
	setupTableConditionsVM(t)
	for name, conditions := range rejectedTableConditions(structured.ApmApplicationName, "shop") {
		t.Run(name, func(t *testing.T) {
			calls := httpmock.GetCallCountInfo()["POST "+mock.BkBaseUrl]
			_, err := queryTsWithPromEngine(tableConditionsContext(), tableConditionsQuery(conditions))
			require.Error(t, err)
			require.True(t, errors.Is(err, structured.ErrInvalidTableIDConditions), err.Error())
			require.Equal(t, http.StatusBadRequest, metadata.FailureStatus(err))
			require.Equal(t, calls, httpmock.GetCallCountInfo()["POST "+mock.BkBaseUrl], "nothing is sent to storage")
		})
	}
}

// `[]` 是唯一表示「不按标签过滤」的写法：两张表都选中。
func TestQueryTsTableIDConditionsWithoutAFilterSelectEveryTable(t *testing.T) {
	setupTableConditionsVM(t)
	ctx := tableConditionsContext()
	_, err := queryTsWithPromEngine(ctx, tableConditionsQuery(structured.AllConditions{}))
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"rt_shop", "rt_web"}, metadata.GetExpand(ctx).ResultTableList)
}

// 指定了 table_id 时表标签条件不参与选表，畸形的也只是被忽略：VM 上照常执行，只读指定的表。
func TestQueryTsIgnoresTableIDConditionsBesideATableID(t *testing.T) {
	setupTableConditionsVM(t)
	ctx := tableConditionsContext()
	query := tableConditionsQuery(structured.AllConditions{{tableLabel(structured.ApmApplicationName, structured.ConditionContains, "web")}, {}})
	query.QueryList[0].TableID = "table_conditions_shop.__default__"
	result, err := queryTsWithPromEngine(ctx, query)
	require.NoError(t, err)
	require.NotEmpty(t, result.(*PromData).Tables)
	require.Equal(t, []string{"rt_shop"}, metadata.GetExpand(ctx).ResultTableList)
}

// 命名输出（named_outputs/v1）在 VM 直查下按表标签选表并执行，语句里没有表标签条件。
func TestQueryTsNamedOutputsWithTableIDConditionsOnVM(t *testing.T) {
	setupTableConditionsVM(t)
	ctx := tableConditionsContext()
	query := tableConditionsQuery(applicationConditions("shop"))
	query.ResponseContract = structured.NamedOutputsV1
	query.LegacyOutputRef = "A"
	query.OutputList = []structured.QueryOutput{{ReferenceName: "A", Expression: "a"}}
	result, err := queryTsNamedOutputs(ctx, query)
	require.NoError(t, err)
	require.Len(t, result.Outputs, 1)
	require.NotEmpty(t, result.Outputs[0].Tables)
	require.Nil(t, result.Outputs[0].Status)
}

// is_regexp 的指标名不是合法正则时具名报 400，不能 panic。
func TestQueryTsRejectsAnInvalidFieldNameRegexp(t *testing.T) {
	setupTableConditionsVM(t)
	query := tableConditionsQuery(applicationConditions("shop"))
	query.QueryList[0].FieldName, query.QueryList[0].IsRegexp = "flow[", true
	var err error
	require.NotPanics(t, func() { _, err = queryTsWithPromEngine(tableConditionsContext(), query) })
	require.True(t, errors.Is(err, structured.ErrInvalidFieldNameRegexp), "%v", err)
	require.Contains(t, err.Error(), `"flow["`)
	require.Equal(t, http.StatusBadRequest, metadata.FailureStatus(err))
}

// 互转与执行用同一个校验：struct_to_promql 遇到畸形条件报 400，不再把 contains 写成等于。
func TestStructToPromQLRejectsMalformedTableIDConditions(t *testing.T) {
	setupTableConditionsVM(t)
	query := tableConditionsQuery(structured.AllConditions{{tableLabel(structured.ApmApplicationName, structured.ConditionContains, "shop")}})
	_, err := structToPromQL(tableConditionsContext(), query)
	require.Error(t, err)
	require.Contains(t, err.Error(), structured.ErrInvalidTableIDConditions.Error())
	require.Equal(t, http.StatusBadRequest, metadata.FailureStatus(err))
}

func esTableConditionsContext() context.Context {
	mock.Init()
	ctx := metadata.InitHashID(context.Background())
	influxdb.MockSpaceRouter(ctx)
	metadata.SetUser(ctx, &metadata.User{SpaceUID: influxdb.SpaceUid})
	return ctx
}

// ES 上同样在选表之前拒绝（mock 里 ES 表的 Labels 为 scene=k8s、stream=file，没有 region）；合法的多组 OR 照常选中。
func TestInfoParamsRejectMalformedTableIDConditionsOnES(t *testing.T) {
	ctx := esTableConditionsContext()
	for name, conditions := range rejectedTableConditions("scene", "k8s") {
		t.Run(name, func(t *testing.T) {
			_, err := infoParamsToQueryRef(ctx, &Params{DataSource: structured.BkLog, TableIDConditions: conditions})
			require.Error(t, err)
			require.True(t, errors.Is(err, structured.ErrInvalidTableIDConditions), err.Error())
			require.Equal(t, http.StatusBadRequest, metadata.FailureStatus(err))
		})
	}
	t.Run("or groups, none empty", func(t *testing.T) {
		queryRef, err := infoParamsToQueryRef(ctx, &Params{DataSource: structured.BkLog, TableIDConditions: structured.AllConditions{
			{tableLabel("scene", structured.ConditionEqual, "absent")},
			{tableLabel("scene", structured.ConditionEqual, "k8s"), tableLabel("stream", structured.ConditionRegEqual, "^fi")},
		}})
		require.NoError(t, err)
		// 只有这张表同时带 scene=k8s 和 stream=file；带 scene=k8s 而没有 stream 的 VM 表、scene=log 的表都不选。
		require.Equal(t, []string{influxdb.ResultTableEs}, queryRefResultTables(queryRef))
	})
}

// 滚动查询先建会话再选表：畸形条件要在碰 Redis 之前报错，会话不留任何 key。
func TestQueryRawWithScrollRejectsMalformedTableIDConditionsBeforeTheSession(t *testing.T) {
	ctx := esTableConditionsContext()
	miniRedis := miniredis.RunT(t)
	setupCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	require.NoError(t, redisUtil.SetInstance(setupCtx, "table-conditions-scroll", "table-conditions-scroll",
		&goRedis.UniversalOptions{Addrs: []string{miniRedis.Addr()}}))
	t.Cleanup(redisUtil.Close)

	query := &structured.QueryTs{
		QueryList: []*structured.Query{{
			DataSource: structured.BkLog, ReferenceName: "a",
			TableIDConditions: structured.AllConditions{{tableLabel("scene", structured.ConditionContains, "k8s")}},
		}},
		Start: "1700000000", End: "1700000060", Limit: 10,
	}
	body, err := json.Marshal(query)
	require.NoError(t, err)
	response := httptest.NewRecorder()
	ginContext, _ := gin.CreateTestContext(response)
	ginContext.Request = httptest.NewRequest(http.MethodPost, "/query/ts/raw_with_scroll/", bytes.NewReader(body)).WithContext(ctx)
	HandlerQueryRawWithScroll(ginContext)

	require.Equal(t, http.StatusBadRequest, response.Code, response.Body.String())
	require.Contains(t, response.Body.String(), structured.ErrInvalidTableIDConditions.Error())
	require.Contains(t, response.Body.String(), `\"contains\"`)
	require.Empty(t, miniRedis.Keys())
}

func queryRefResultTables(queryRef metadata.QueryReference) []string {
	tables := map[string]struct{}{}
	for _, metrics := range queryRef {
		for _, queryMetric := range metrics {
			for _, query := range queryMetric.QueryList {
				tables[query.TableID] = struct{}{}
			}
		}
	}
	result := make([]string, 0, len(tables))
	for table := range tables {
		result = append(result, table)
	}
	return result
}
