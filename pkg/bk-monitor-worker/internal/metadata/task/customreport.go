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
	"encoding/json"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jinzhu/gorm"
	"github.com/pkg/errors"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/common"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/config"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/internal/metadata/apiservice"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/internal/metadata/models"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/internal/metadata/models/customreport"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/internal/metadata/models/resulttable"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/internal/metadata/models/storage"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/internal/metadata/service"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/store/mysql"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/store/redis"
	t "github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/task"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/utils/jsonx"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/utils/slicex"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/worker"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/utils/logger"
)

type tenantDataIDKey struct {
	tenantID string
	dataID   uint
}

type tenantTableKey struct {
	tenantID string
	tableID  string
}

func loadEnabledTimeSeriesGroups(db *gorm.DB) ([]customreport.TimeSeriesGroup, error) {
	var tsGroupList []customreport.TimeSeriesGroup
	if err := customreport.NewTimeSeriesGroupQuerySet(db).IsEnableEq(true).IsDeleteEq(false).All(&tsGroupList); err != nil {
		return nil, err
	}
	return tsGroupList, nil
}

func preFetchAccessVMRecords(ctx context.Context, db *gorm.DB, tenantTableIDs map[string][]string) map[tenantTableKey]string {
	rtMapVmRt := make(map[tenantTableKey]string)
	for tenantID, tableIDList := range tenantTableIDs {
		for _, chunkTableIDs := range slicex.ChunkSlice(tableIDList, 0) {
			if ctx.Err() != nil {
				return rtMapVmRt
			}
			var tempList []storage.AccessVMRecord
			if err := storage.NewAccessVMRecordQuerySet(db).
				Select(storage.AccessVMRecordDBSchema.BkTenantId, storage.AccessVMRecordDBSchema.ResultTableId, storage.AccessVMRecordDBSchema.VmResultTableId).
				BkTenantIdEq(tenantID).
				ResultTableIdIn(chunkTableIDs...).
				All(&tempList); err != nil {
				logger.Errorf("RefreshTimeSeriesMetric get vm table id by monitor table id error, %s", err)
				continue
			}
			for _, rtInfo := range tempList {
				rtMapVmRt[tenantTableKey{tenantID: rtInfo.BkTenantId, tableID: rtInfo.ResultTableId}] = rtInfo.VmResultTableId
			}
		}
	}
	return rtMapVmRt
}

func preFetchDataSourceCreatedFrom(ctx context.Context, db *gorm.DB, tenantDataIDs map[string][]uint) map[tenantDataIDKey]string {
	createdFromMap := make(map[tenantDataIDKey]string)
	for tenantID, dataIDList := range tenantDataIDs {
		for _, chunkDataIDs := range slicex.ChunkSlice(dataIDList, 0) {
			if ctx.Err() != nil {
				return createdFromMap
			}
			var dsList []resulttable.DataSource
			query := resulttable.NewDataSourceQuerySet(db).
				Select(resulttable.DataSourceDBSchema.BkTenantId, resulttable.DataSourceDBSchema.BkDataId, resulttable.DataSourceDBSchema.CreatedFrom).
				BkTenantIdEq(tenantID)
			if err := query.BkDataIdIn(chunkDataIDs...).All(&dsList); err != nil {
				logger.Errorf("RefreshTimeSeriesMetric batch get datasource created_from error, tenant [%s], err: %v", tenantID, err)
				for _, id := range chunkDataIDs {
					if ctx.Err() != nil {
						return createdFromMap
					}
					var ds resulttable.DataSource
					if err := query.BkDataIdEq(id).One(&ds); err != nil && !gorm.IsRecordNotFoundError(err) {
						logger.Errorf("RefreshTimeSeriesMetric datasource lookup failed, tenant [%s], data_id [%d]: %v", tenantID, id, err)
						continue
					}
					createdFromMap[tenantDataIDKey{tenantID, id}] = ds.CreatedFrom
				}
				continue
			}
			// A successful query may legitimately find no DataSource for an ID.
			for _, id := range chunkDataIDs {
				createdFromMap[tenantDataIDKey{tenantID, id}] = ""
			}
			for _, ds := range dsList {
				createdFromMap[tenantDataIDKey{tenantID: ds.BkTenantId, dataID: ds.BkDataId}] = ds.CreatedFrom
			}
		}
	}
	return createdFromMap
}

func preFetchTimeSeriesRefreshOptions(ctx context.Context, db *gorm.DB, tenantTableIDs map[string][]string) map[tenantTableKey]service.TimeSeriesMetricRefreshOptions {
	optionsMap := make(map[tenantTableKey]service.TimeSeriesMetricRefreshOptions)
	for tenantID, tableIDList := range tenantTableIDs {
		for _, chunkTableIDs := range slicex.ChunkSlice(tableIDList, 0) {
			if ctx.Err() != nil {
				return optionsMap
			}
			var optList []resulttable.ResultTableOption
			if err := resulttable.NewResultTableOptionQuerySet(db).
				Select(
					resulttable.ResultTableOptionDBSchema.TableID,
					resulttable.ResultTableOptionDBSchema.Name,
					resulttable.ResultTableOptionDBSchema.Value,
				).
				BkTenantIdEq(tenantID).
				TableIDIn(chunkTableIDs...).
				NameIn(models.OptionEnableFieldBlackList, models.OptionFieldWhitelist).
				All(&optList); err != nil {
				logger.Errorf("RefreshTimeSeriesMetric batch get result_table_option error, tenant [%s], err: %v", tenantID, err)
				continue
			}
			// 批次查询成功后，该批次内表默认开启自动发现且无字段白名单；若查询失败则不写入 map，交由单表兜底查询。
			for _, tableID := range chunkTableIDs {
				optionsMap[tenantTableKey{tenantID: tenantID, tableID: tableID}] = service.TimeSeriesMetricRefreshOptions{
					HasAutoDiscovery:  true,
					IsAutoDiscovery:   true,
					HasFieldWhitelist: true,
				}
			}
			for _, opt := range optList {
				key := tenantTableKey{tenantID: tenantID, tableID: opt.TableID}
				entry := optionsMap[key]
				switch opt.Name {
				case models.OptionEnableFieldBlackList:
					if opt.Value == "false" {
						entry.IsAutoDiscovery = false
					}
				case models.OptionFieldWhitelist:
					var fields []string
					if err := json.Unmarshal([]byte(opt.Value), &fields); err != nil {
						logger.Errorf("RefreshTimeSeriesMetric parse whitelist fields for table_id [%s] failed: %v", opt.TableID, err)
					} else {
						entry.FieldWhitelist = fields
					}
				}
				optionsMap[key] = entry
			}
		}
	}
	return optionsMap
}

func buildStringSet(items []string) map[string]struct{} {
	set := make(map[string]struct{}, len(items))
	for _, item := range items {
		set[item] = struct{}{}
	}
	return set
}

const PushUpdatedMetricRoutesTask = "async:metadata:push_updated_metric_routes"

func PushUpdatedMetricRoutes(ctx context.Context, task *t.Task) error {
	var tables map[string][]string
	if err := json.Unmarshal(task.Payload, &tables); err != nil {
		return err
	}
	pusher := service.NewSpacePusher()
	for tenant, ids := range tables {
		if err := ctx.Err(); err != nil {
			return err
		}
		if len(ids) == 0 {
			continue
		}
		if err := pusher.PushTableIdDetail(tenant, ids, true); err != nil {
			return errors.Wrapf(err, "push updated metric routes for tenant %s", tenant)
		}
	}
	return nil
}

// RefreshTimeSeriesMetric : update ts metrics from redis or bkdata
func RefreshTimeSeriesMetric(ctx context.Context, _ *t.Task) (taskErr error) {
	defer func() {
		if err := recover(); err != nil {
			taskErr = errors.Errorf("RefreshTimeSeriesMetric panic: %v", err)
			logger.Error(taskErr)
		}
	}()
	if ctx == nil {
		ctx = context.Background()
	}
	startTime := time.Now() // 记录开始时间
	logger.Info("RefreshTimeSeriesMetric started!")
	if err := ctx.Err(); err != nil {
		return err
	}
	db := mysql.GetDBSession().DB
	tsGroupList, err := loadEnabledTimeSeriesGroups(db)
	if err != nil {
		return errors.Wrap(err, "find ts group record error")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(tsGroupList) == 0 {
		logger.Infof("RefreshTimeSeriesMetric finished with no enabled ts groups, took %s", time.Since(startTime))
		return nil
	}

	// 按租户分组收集 table_id 与 bk_data_id（去重）
	tenantTableIDs := make(map[string][]string)
	seenTenantTable := make(map[tenantTableKey]struct{}, len(tsGroupList))
	tenantDataIDs := make(map[string][]uint)
	seenTenantDataID := make(map[tenantDataIDKey]struct{}, len(tsGroupList))
	for _, tg := range tsGroupList {
		tKey := tenantTableKey{tenantID: tg.BkTenantId, tableID: tg.TableID}
		if _, ok := seenTenantTable[tKey]; !ok {
			seenTenantTable[tKey] = struct{}{}
			tenantTableIDs[tg.BkTenantId] = append(tenantTableIDs[tg.BkTenantId], tg.TableID)
		}
		if tg.BkDataID != 0 {
			dKey := tenantDataIDKey{tenantID: tg.BkTenantId, dataID: tg.BkDataID}
			if _, ok := seenTenantDataID[dKey]; !ok {
				seenTenantDataID[dKey] = struct{}{}
				tenantDataIDs[tg.BkTenantId] = append(tenantDataIDs[tg.BkTenantId], tg.BkDataID)
			}
		}
	}

	// 批量预取 AccessVMRecord、DataSource.CreatedFrom 和 ResultTableOption，消除主循环内 N+1 查询
	rtMapVmRt := preFetchAccessVMRecords(ctx, db, tenantTableIDs)
	dsCreatedFromMap := preFetchDataSourceCreatedFrom(ctx, db, tenantDataIDs)
	rtOptionsMap := preFetchTimeSeriesRefreshOptions(ctx, db, tenantTableIDs)

	if err := ctx.Err(); err != nil {
		return err
	}
	// 获取redis中白名单数据并构建 O(1) 集合
	client := redis.GetStorageRedisInstance().WithContext(ctx)
	wlTableIdList := make([]string, 0)
	if wlTableIdByte, err := client.Get(config.BkDataTableIdListRedisPath); err == nil && wlTableIdByte != nil {
		if err := jsonx.Unmarshal(wlTableIdByte, &wlTableIdList); err != nil {
			logger.Errorf("RefreshTimeSeriesMetric get white list table id from redis failed, %v", err)
		}
	}
	wlTableIDSet := buildStringSet(wlTableIdList)

	// 收集需要更新推送redis的table_id
	goroutineLimit := GetGoroutineLimit("refresh_time_series_metric")
	if goroutineLimit <= 0 {
		goroutineLimit = 10
	}
	tableIdChan := make(chan [2]string, goroutineLimit)
	updatedTableIds := make(map[string][]string)
	wgReceive := sync.WaitGroup{}
	wgReceive.Add(1)
	go func(wg *sync.WaitGroup) {
		defer wg.Done()
		for tableId := range tableIdChan {
			bkTenantId := tableId[0]
			updatedTableIds[bkTenantId] = append(updatedTableIds[bkTenantId], tableId[1])
		}
	}(&wgReceive)

	ch := make(chan struct{}, goroutineLimit)
	wg := sync.WaitGroup{}
	var skippedWhitelistCount int64
	var noDataCount int64
	var errCount int64
	var canceled bool

	for _, eg := range tsGroupList {
		if ctx.Err() != nil {
			canceled = true
			break
		}

		tKey := tenantTableKey{tenantID: eg.BkTenantId, tableID: eg.TableID}
		var refreshOpts *service.TimeSeriesMetricRefreshOptions
		if opts, ok := rtOptionsMap[tKey]; ok {
			// 非自动发现（白名单模式）直接前置剪枝，避免无效 BKData/Redis 请求
			if opts.HasAutoDiscovery && !opts.IsAutoDiscovery {
				skippedWhitelistCount++
				continue
			}
			optsCopy := opts
			refreshOpts = &optsCopy
		}

		// 默认不在白名单中
		queryFromBkdata := false
		// 如果不存在 vm rt, 则不会通过bkbase查询
		vmRt, ok := rtMapVmRt[tKey]

		createdFrom := ""
		if eg.BkDataID == 0 {
			// bk_data_id 为 0 表示没有 monitor 侧 DataSource，指标发现直接按 BKBase RT 处理。
			createdFrom = common.DataIdFromBkData
		} else {
			var found bool
			createdFrom, found = dsCreatedFromMap[tenantDataIDKey{tenantID: eg.BkTenantId, dataID: eg.BkDataID}]
			if !found {
				atomic.AddInt64(&errCount, 1)
				continue
			}
		}

		if !ok {
			logger.Errorf("RefreshTimeSeriesMetric:can not find vm result table id by monitor table id: %s", eg.TableID)
			queryFromBkdata = false
		} else if _, inWhitelist := wlTableIDSet[eg.TableID]; inWhitelist {
			// 判断是否在白名单中
			logger.Debugf("RefreshTimeSeriesMetric:table_id %s ,data_id %v in white list, will query metrics from bkdata", eg.TableID, eg.BkDataID)
			queryFromBkdata = true
		} else if createdFrom == common.DataIdFromBkData {
			logger.Debugf("RefreshTimeSeriesMetric:table_id %s ,data_id %v created from bkbase, will query metrics from bkdata", eg.TableID, eg.BkDataID)
			// 如果TSGroup的创建来源是计算平台，则需从计算平台获取相应的指标
			queryFromBkdata = true
		}

		select {
		case <-ctx.Done():
			canceled = true
		case ch <- struct{}{}:
		}
		if canceled {
			break
		}

		wg.Add(1)
		go func(ts customreport.TimeSeriesGroup, vmRt string, queryFromBkdata bool, opts *service.TimeSeriesMetricRefreshOptions) {
			defer func() {
				<-ch
				wg.Done()
			}()
			if ctx.Err() != nil {
				return
			}

			svc := service.NewTimeSeriesGroupSvc(&ts)
			updated, err := svc.UpdateTimeSeriesMetricsWithContext(ctx, vmRt, queryFromBkdata, opts)
			if updated {
				tableIdChan <- [2]string{ts.BkTenantId, svc.TableID}
			}
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				if errors.Is(err, apiservice.ErrNoMetricData) {
					atomic.AddInt64(&noDataCount, 1)
					logger.Debugf("RefreshTimeSeriesMetric: time_series_group: [%s] query metrics returned no data", ts.TableID)
					return
				}
				atomic.AddInt64(&errCount, 1)
				logger.Errorf("RefreshTimeSeriesMetric: time_series_group: [%s] try to update metrics from bkdata or redis failed, %v", ts.TableID, err)
				return
			}
		}(eg, vmRt, queryFromBkdata, refreshOpts)
	}

	wg.Wait()
	close(tableIdChan)
	// 防止数据没有读完
	wgReceive.Wait()

	if len(updatedTableIds) > 0 {
		// Route publication must survive cancellation of the discovery task.
		enqueueCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		payload, err := json.Marshal(updatedTableIds)
		if err != nil {
			return err
		}
		client, err := worker.GetClient()
		if err != nil {
			return err
		}
		if _, err = client.EnqueueWithContext(enqueueCtx, t.NewTask(PushUpdatedMetricRoutesTask, payload)); err != nil {
			return errors.Wrapf(err, "enqueue route push for updated tables %v", updatedTableIds)
		}
	}
	if err := ctx.Err(); err != nil {
		logger.Warnf(
			"RefreshTimeSeriesMetric stopped early due to context error: %v, total_groups: %d, skipped_whitelist: %d, no_data: %d, errors: %d, took: %s",
			err, len(tsGroupList), skippedWhitelistCount, atomic.LoadInt64(&noDataCount), atomic.LoadInt64(&errCount), time.Since(startTime),
		)
		return err
	}

	elapsedTime := time.Since(startTime) // 计算耗时
	logger.Infof(
		"RefreshTimeSeriesMetric finished successfully, total_groups: %d, skipped_whitelist: %d, no_data: %d, errors: %d, took %s",
		len(tsGroupList), skippedWhitelistCount, atomic.LoadInt64(&noDataCount), atomic.LoadInt64(&errCount), elapsedTime,
	)
	return nil
}
