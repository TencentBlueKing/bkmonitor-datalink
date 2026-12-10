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
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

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
	patches.ApplyFunc(preFetchDataSourceCreatedFrom, func(_ *gorm.DB, tenantDataIDs map[string][]uint) map[tenantDataIDKey]string {
		assert.ElementsMatch(t, []uint{101, 102, 103, 104}, tenantDataIDs["system"])
		return map[tenantDataIDKey]string{
			{tenantID: "system", dataID: 102}: common.DataIdFromBkData,
			{tenantID: "system", dataID: 103}: common.DataIdFromBkGse,
			{tenantID: "system", dataID: 104}: common.DataIdFromBkGse,
		}
	})
	patches.ApplyFunc(preFetchTimeSeriesRefreshOptions, func(_ *gorm.DB, _ map[string][]string) map[tenantTableKey]service.TimeSeriesMetricRefreshOptions {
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
			return s.TableID == "t.bkdata_created", nil
		},
	)

	var pushedTables []string
	patches.ApplyMethod(reflect.TypeOf(&service.SpacePusher{}), "PushTableIdDetail",
		func(_ *service.SpacePusher, bkTenantId string, tableIdList []string, isPublish bool) error {
			assert.Equal(t, "system", bkTenantId)
			assert.True(t, isPublish)
			pushedTables = append(pushedTables, tableIdList...)
			return nil
		},
	)

	err := RefreshTimeSeriesMetric(context.Background(), &ta.Task{})
	require.NoError(t, err)

	// 非自动发现表被前置剪枝，不会进入 UpdateTimeSeriesMetricsWithContext
	assert.NotContains(t, calls, "t.whitelist_skip")
	assert.Equal(t, callRecord{vmRt: "vm.created", queryFromBkdata: true}, calls["t.bkdata_created"])
	assert.Equal(t, callRecord{vmRt: "vm.wl", queryFromBkdata: true}, calls["t.bkdata_wl"])
	assert.Equal(t, callRecord{vmRt: "vm.redis", queryFromBkdata: false, whitelist: []string{"m1"}}, calls["t.redis_normal"])
	assert.Equal(t, callRecord{vmRt: "vm.zero", queryFromBkdata: true}, calls["t.zero_dataid"])
	assert.Equal(t, []string{"t.bkdata_created"}, pushedTables)
}

func TestRefreshTimeSeriesMetric_StopsPromptlyOnContextCancel(t *testing.T) {
	groups := make([]customreport.TimeSeriesGroup, 0, 50)
	for i := 1; i <= 50; i++ {
		groups = append(groups, customreport.TimeSeriesGroup{
			CustomGroupBase:   customreport.CustomGroupBase{BkDataID: uint(i), TableID: "t.item", IsEnable: true},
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
	patches.ApplyFuncReturn(GetGoroutineLimit, 2)

	patches.ApplyFuncReturn(redis.GetStorageRedisInstance, &redis.Instance{})
	patches.ApplyMethod(reflect.TypeOf(&redis.Instance{}), "Get", func(_ *redis.Instance, _ string) ([]byte, error) {
		return nil, nil
	})

	ctx, cancel := context.WithCancel(context.Background())
	var started int64
	patches.ApplyMethod(reflect.TypeOf(&service.TimeSeriesGroupSvc{}), "UpdateTimeSeriesMetricsWithContext",
		func(_ *service.TimeSeriesGroupSvc, callCtx context.Context, _ string, _ bool, _ *service.TimeSeriesMetricRefreshOptions) (bool, error) {
			if atomic.AddInt64(&started, 1) == 1 {
				cancel()
			}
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
	assert.Less(t, atomic.LoadInt64(&started), int64(10))
}
