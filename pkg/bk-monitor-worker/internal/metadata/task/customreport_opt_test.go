// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package task

import (
	"context"
	"database/sql/driver"
	"errors"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	gomonkey "github.com/agiledragon/gomonkey/v2"
	"github.com/jinzhu/gorm"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/common"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/internal/metadata/apiservice"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/internal/metadata/models/customreport"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/internal/metadata/service"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/store/mysql"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/store/redis"
	ta "github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/task"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/worker"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/utils/logger"
)

func TestRefreshTimeSeriesMetric_PrefetchPruningAndRouting(t *testing.T) {
	groups := []customreport.TimeSeriesGroup{
		{
			CustomGroupBase:   customreport.CustomGroupBase{BkDataID: 101, TableID: "t.whitelist_skip", IsEnable: true},
			BkTenantId:        "system",
			TimeSeriesGroupID: 1,
		},
		{
			CustomGroupBase:   customreport.CustomGroupBase{BkDataID: 102, TableID: "t.bkdata_created", IsEnable: true},
			BkTenantId:        "system",
			TimeSeriesGroupID: 2,
		},
		{
			CustomGroupBase:   customreport.CustomGroupBase{BkDataID: 103, TableID: "t.bkdata_wl", IsEnable: true},
			BkTenantId:        "system",
			TimeSeriesGroupID: 3,
		},
		{
			CustomGroupBase:   customreport.CustomGroupBase{BkDataID: 104, TableID: "t.redis_normal", IsEnable: true},
			BkTenantId:        "system",
			TimeSeriesGroupID: 4,
		},
		{
			CustomGroupBase:   customreport.CustomGroupBase{BkDataID: 0, TableID: "t.zero_dataid", IsEnable: true},
			BkTenantId:        "system",
			TimeSeriesGroupID: 5,
		},
	}

	patches := gomonkey.NewPatches()
	defer patches.Reset()

	patches.ApplyFuncReturn(mysql.GetDBSession, &mysql.DBSession{DB: &gorm.DB{}})
	patches.ApplyFuncReturn(loadEnabledTimeSeriesGroups, groups, nil)
	patches.ApplyFuncReturn(preFetchAccessVMRecords, map[tenantTableKey]string{
		{tenantID: "system", tableID: "t.whitelist_skip"}: "vm.skip",
		{tenantID: "system", tableID: "t.bkdata_created"}: "vm.created",
		{tenantID: "system", tableID: "t.bkdata_wl"}:      "vm.wl",
		{tenantID: "system", tableID: "t.redis_normal"}:   "vm.redis",
		{tenantID: "system", tableID: "t.zero_dataid"}:    "vm.zero",
	})
	patches.ApplyFunc(preFetchDataSourceCreatedFrom, func(_ context.Context, _ *gorm.DB, tenantDataIDs map[string][]uint) map[tenantDataIDKey]string {
		assert.ElementsMatch(t, []uint{101, 102, 103, 104}, tenantDataIDs["system"])
		return map[tenantDataIDKey]string{
			{tenantID: "system", dataID: 102}: common.DataIdFromBkData,
			{tenantID: "system", dataID: 103}: common.DataIdFromBkGse,
			{tenantID: "system", dataID: 104}: common.DataIdFromBkGse,
		}
	})
	patches.ApplyFunc(preFetchTimeSeriesRefreshOptions, func(_ context.Context, _ *gorm.DB, _ map[string][]string) map[tenantTableKey]service.TimeSeriesMetricRefreshOptions {
		return map[tenantTableKey]service.TimeSeriesMetricRefreshOptions{
			{tenantID: "system", tableID: "t.whitelist_skip"}: {HasAutoDiscovery: true, IsAutoDiscovery: false, HasFieldWhitelist: true},
			{tenantID: "system", tableID: "t.bkdata_created"}: {HasAutoDiscovery: true, IsAutoDiscovery: true, HasFieldWhitelist: true},
			{tenantID: "system", tableID: "t.bkdata_wl"}:      {HasAutoDiscovery: true, IsAutoDiscovery: true, HasFieldWhitelist: true},
			{tenantID: "system", tableID: "t.redis_normal"}:   {HasAutoDiscovery: true, IsAutoDiscovery: true, HasFieldWhitelist: true, FieldWhitelist: []string{"m1"}},
			{tenantID: "system", tableID: "t.zero_dataid"}:    {HasAutoDiscovery: true, IsAutoDiscovery: true, HasFieldWhitelist: true},
		}
	})

	patches.ApplyFuncReturn(redis.GetStorageRedisInstance, &redis.Instance{})
	patches.ApplyMethod(reflect.TypeOf(&redis.Instance{}), "Get", func(_ *redis.Instance, _ string) ([]byte, error) {
		return []byte(`["t.bkdata_wl"]`), nil
	})

	type callRecord struct {
		vmRt            string
		queryFromBkdata bool
		whitelist       []string
	}
	var mu sync.Mutex
	calls := make(map[string]callRecord)
	patches.ApplyMethod(reflect.TypeOf(&service.TimeSeriesGroupSvc{}), "UpdateTimeSeriesMetricsWithContext",
		func(s *service.TimeSeriesGroupSvc, _ context.Context, vmRt string, queryFromBkdata bool, opts *service.TimeSeriesMetricRefreshOptions) (bool, error) {
			mu.Lock()
			var wl []string
			if opts != nil {
				wl = opts.FieldWhitelist
			}
			calls[s.TableID] = callRecord{vmRt: vmRt, queryFromBkdata: queryFromBkdata, whitelist: wl}
			mu.Unlock()
			if s.TableID == "t.bkdata_wl" {
				return false, apiservice.ErrNoMetricData
			}
			if s.TableID == "t.redis_normal" {
				return false, context.DeadlineExceeded
			}
			return s.TableID == "t.bkdata_created", nil
		},
	)

	mockMetricRouteQueue(t, patches)
	var pushedTables []string
	patches.ApplyMethod(reflect.TypeOf(&service.SpacePusher{}), "PushTableIdDetail",
		func(_ *service.SpacePusher, bkTenantId string, tableIdList []string, isPublish bool) error {
			assert.Equal(t, "system", bkTenantId)
			assert.True(t, isPublish)
			pushedTables = append(pushedTables, tableIdList...)
			return nil
		},
	)

	var summaryErrors int64 = -1
	patches.ApplyFunc(logger.Infof, func(format string, args ...any) {
		if strings.HasPrefix(format, "RefreshTimeSeriesMetric finished successfully") {
			summaryErrors = args[3].(int64)
		}
	})
	err := RefreshTimeSeriesMetric(context.Background(), &ta.Task{})
	require.NoError(t, err)
	require.EqualValues(t, 1, summaryErrors)

	// 非自动发现表被前置剪枝，不会进入 UpdateTimeSeriesMetricsWithContext
	assert.NotContains(t, calls, "t.whitelist_skip")
	assert.Equal(t, callRecord{vmRt: "vm.created", queryFromBkdata: true}, calls["t.bkdata_created"])
	assert.Equal(t, callRecord{vmRt: "vm.wl", queryFromBkdata: true}, calls["t.bkdata_wl"])
	assert.Equal(t, callRecord{vmRt: "vm.redis", queryFromBkdata: false, whitelist: []string{"m1"}}, calls["t.redis_normal"])
	assert.Equal(t, callRecord{vmRt: "vm.zero", queryFromBkdata: true}, calls["t.zero_dataid"])
	assert.Equal(t, []string{"t.bkdata_created"}, pushedTables)
}

// Run the queued handler with its own context, as a separate worker would.
func mockMetricRouteQueue(t *testing.T, patches *gomonkey.Patches) {
	patches.ApplyFuncReturn(worker.GetClient, &worker.Client{}, nil)
	patches.ApplyMethodFunc(&worker.Client{}, "EnqueueWithContext", func(ctx context.Context, task *ta.Task, _ ...ta.Option) (*ta.TaskInfo, error) {
		require.NoError(t, ctx.Err())
		_, bounded := ctx.Deadline()
		require.True(t, bounded)
		require.Equal(t, PushUpdatedMetricRoutesTask, task.Kind)
		return nil, PushUpdatedMetricRoutes(context.Background(), task)
	})
}

func TestRefreshTimeSeriesMetric_StopsPromptlyOnContextCancel(t *testing.T) {
	groups := make([]customreport.TimeSeriesGroup, 0, 50)
	for i := 1; i <= 50; i++ {
		groups = append(groups, customreport.TimeSeriesGroup{
			CustomGroupBase:   customreport.CustomGroupBase{BkDataID: 0, TableID: "t.item", IsEnable: true},
			BkTenantId:        "system",
			TimeSeriesGroupID: uint(i),
		})
	}

	patches := gomonkey.NewPatches()
	defer patches.Reset()

	patches.ApplyFuncReturn(mysql.GetDBSession, &mysql.DBSession{DB: &gorm.DB{}})
	patches.ApplyFuncReturn(loadEnabledTimeSeriesGroups, groups, nil)
	patches.ApplyFuncReturn(preFetchAccessVMRecords, map[tenantTableKey]string{})
	patches.ApplyFuncReturn(preFetchDataSourceCreatedFrom, map[tenantDataIDKey]string{})
	patches.ApplyFuncReturn(preFetchTimeSeriesRefreshOptions, map[tenantTableKey]service.TimeSeriesMetricRefreshOptions{})
	groups[0].TableID = "t.updated"
	patches.ApplyFuncReturn(GetGoroutineLimit, 1)

	patches.ApplyFuncReturn(redis.GetStorageRedisInstance, &redis.Instance{})
	patches.ApplyMethod(reflect.TypeOf(&redis.Instance{}), "Get", func(_ *redis.Instance, _ string) ([]byte, error) {
		return nil, nil
	})

	mockMetricRouteQueue(t, patches)
	var pushed []string
	patches.ApplyMethodFunc(&service.SpacePusher{}, "PushTableIdDetail", func(tenant string, ids []string, publish bool) error {
		require.Equal(t, "system", tenant)
		require.True(t, publish)
		pushed = append(pushed, ids...)
		return nil
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var started int64
	patches.ApplyMethod(reflect.TypeOf(&service.TimeSeriesGroupSvc{}), "UpdateTimeSeriesMetricsWithContext",
		func(_ *service.TimeSeriesGroupSvc, callCtx context.Context, _ string, _ bool, _ *service.TimeSeriesMetricRefreshOptions) (bool, error) {
			if atomic.AddInt64(&started, 1) == 1 {
				return true, nil
			}
			cancel()
			select {
			case <-callCtx.Done():
				return false, callCtx.Err()
			case <-time.After(2 * time.Second):
				return false, nil
			}
		},
	)

	start := time.Now()
	err := RefreshTimeSeriesMetric(ctx, &ta.Task{})
	elapsed := time.Since(start)

	assert.ErrorIs(t, err, context.Canceled)
	assert.Less(t, elapsed, time.Second)
	assert.EqualValues(t, 2, started)
	assert.Equal(t, []string{"t.updated"}, pushed)
}

func TestPreFetchDataSourceCreatedFromFailedBatch(t *testing.T) {
	sqlDB, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer sqlDB.Close()
	db, err := gorm.Open("mysql", sqlDB)
	require.NoError(t, err)
	ids := make([]uint, 501)
	args := []driver.Value{"tenant"}
	for i := range ids {
		ids[i] = uint(i + 1)
		if i < 500 {
			args = append(args, int64(i+1))
		}
	}
	columns := []string{"bk_tenant_id", "bk_data_id", "created_from"}
	mock.ExpectQuery("bk_data_id IN").WithArgs(args...).WillReturnRows(sqlmock.NewRows(columns).AddRow("tenant", 1, common.DataIdFromBkGse))
	mock.ExpectQuery("bk_data_id IN").WithArgs("tenant", 501).WillReturnError(errors.New("batch failed"))
	mock.ExpectQuery("bk_data_id =").WithArgs("tenant", 501).WillReturnRows(sqlmock.NewRows(columns).AddRow("tenant", 501, common.DataIdFromBkData))
	sources := preFetchDataSourceCreatedFrom(context.Background(), db, map[string][]uint{"tenant": ids})
	require.NoError(t, mock.ExpectationsWereMet())
	require.Len(t, sources, 501)
	assert.Equal(t, common.DataIdFromBkGse, sources[tenantDataIDKey{"tenant", 1}])
	assert.Equal(t, common.DataIdFromBkData, sources[tenantDataIDKey{"tenant", 501}])
}
