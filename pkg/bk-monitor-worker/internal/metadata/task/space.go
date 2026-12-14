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
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/jinzhu/gorm"
	ants "github.com/panjf2000/ants/v2"

	cfg "github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/config"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/internal/metadata/models"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/internal/metadata/models/recordrule"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/internal/metadata/models/resulttable"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/internal/metadata/models/space"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/internal/metadata/service"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/store/mysql"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/store/redis"
	t "github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/task"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/utils/slicex"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/utils/logger"
)

const (
	// recordRuleV4DeletedRetentionDays 保留已删除 V4 预计算表的路由窗口，避免删除后一段时间内历史查询提前 404。
	recordRuleV4DeletedRetentionDays = 180
	// maxSpaceRouteCASRetries 空间路由写入遇到并发 CAS 冲突时的最大重建重试次数。
	maxSpaceRouteCASRetries = 3
)

var ErrSpaceNotFound = errors.New("space not found")

// RefreshSpaceRoute rebuilds one complete space route using the same prefetch order as the periodic task.
func RefreshSpaceRoute(tenantID, spaceType, spaceID string) error {
	db := mysql.GetDBSession().DB.Where("bk_tenant_id = ?", tenantID)
	var sp space.Space
	if err := db.Where("space_type_id = ? AND space_id = ?", spaceType, spaceID).First(&sp).Error; err != nil {
		if gorm.IsRecordNotFoundError(err) {
			return ErrSpaceNotFound
		}
		return err
	}
	redisClient := redis.GetStorageRedisInstance()
	redisField := service.SpaceToResultTableRedisKey(tenantID, spaceType, spaceID)
	key := service.SpaceRouteKeyWithTenant(tenantID, spaceType, spaceID)

	for attempt := 1; attempt <= maxSpaceRouteCASRetries; attempt++ {
		// 摘要必须在所有依赖查库（含 preFetchSpaceTableIds）之前获取，确保能捕获整个组装窗口内的并发写入。
		digests, err := redisClient.HGetSHA1Hex(cfg.SpaceToResultTableKey, redisField)
		if err != nil {
			return err
		}
		values, err := preFetchSpaceTableIds(db, []space.Space{sp}, &sp)
		if err != nil {
			return err
		}
		err = service.NewSpacePusher().PushSpaceTableIdsWithDigest(tenantID, spaceType, spaceID, values[key], digests[redisField])
		if !errors.Is(err, redis.ErrHashFieldVersionConflict) {
			return err
		}
		logger.Warnf(
			"RefreshSpaceRoute: space_to_result_table CAS conflict, retry [%d/%d], space [%s__%s], tenant [%s]",
			attempt, maxSpaceRouteCASRetries, spaceType, spaceID, tenantID,
		)
	}
	return redis.ErrHashFieldVersionConflict
}

// preFetchSpaceTableIds 提前获取部分空间路由信息，减少后续的查询次数
// 1. 预计算表路由 2. VM 短链路表路由 3. APM 全局表路由 4. 配置了 query_router_config 的结果表路由
func preFetchSpaceTableIds(db *gorm.DB, spaceList []space.Space, target *space.Space) (service.SpaceTableIdValuesBySpace, error) {
	logger.Info("start pre fetch space table ids task")

	pusher := service.NewSpacePusher()
	prefetchedValuesBySpace := make(service.SpaceTableIdValuesBySpace)

	recordDB, shortLinkDB := db, db
	if target != nil {
		recordDB = db.Where("space_type = ? AND space_id = ?", target.SpaceTypeId, target.SpaceId)
		shortLinkDB = db.Where("is_global = ? OR (space_type = ? AND space_id = ?)", true, target.SpaceTypeId, target.SpaceId)
	}
	recordRuleValuesBySpace, err := preFetchRecordRuleTableIdValues(recordDB, pusher)
	if err != nil {
		return nil, err
	}
	mergeSpaceTableIdValuesBySpace(prefetchedValuesBySpace, recordRuleValuesBySpace)

	recordRuleV4ValuesBySpace, err := preFetchRecordRuleV4TableIdValues(recordDB, pusher)
	if err != nil {
		return nil, err
	}
	mergeSpaceTableIdValuesBySpace(prefetchedValuesBySpace, recordRuleV4ValuesBySpace)

	shortLinkValuesBySpace, err := preFetchVMShortLinkTableIdValues(shortLinkDB, pusher, spaceList)
	if err != nil {
		return nil, err
	}
	mergeSpaceTableIdValuesBySpace(prefetchedValuesBySpace, shortLinkValuesBySpace)

	if target == nil || target.SpaceTypeId == models.SpaceTypeBKCI || target.SpaceTypeId == models.SpaceTypeBKSAAS {
		apmValuesBySpace, err := preFetchApmAllTypeTableIdValues(db, pusher, spaceList)
		if err != nil {
			return nil, err
		}
		mergeSpaceTableIdValuesBySpace(prefetchedValuesBySpace, apmValuesBySpace)
	}

	globalValuesBySpace, err := preFetchGlobalTableIdValues(db, pusher, spaceList)
	if err != nil {
		return nil, err
	}
	// 与 Python metadata 的路由合并顺序一致。
	mergeSpaceTableIdValuesBySpace(prefetchedValuesBySpace, globalValuesBySpace)

	logger.Infof("pre fetch space table ids success, space_count [%d]", len(prefetchedValuesBySpace))
	return prefetchedValuesBySpace, nil
}

func preFetchRecordRuleTableIdValues(db *gorm.DB, pusher *service.SpacePusher) (service.SpaceTableIdValuesBySpace, error) {
	var recordRuleList []recordrule.RecordRule
	if err := recordrule.NewRecordRuleQuerySet(db).
		Select(
			recordrule.RecordRuleDBSchema.BkTenantId,
			recordrule.RecordRuleDBSchema.SpaceType,
			recordrule.RecordRuleDBSchema.SpaceId,
			recordrule.RecordRuleDBSchema.TableId,
		).
		All(&recordRuleList); err != nil {
		logger.Errorf("pre fetch record rule table ids failed, err: %s", err)
		return nil, err
	}

	valuesBySpace := pusher.ComposeRecordRuleTableIdValuesBySpace(recordRuleList)
	logger.Infof("pre fetch record rule table ids success, record_rule_count [%d], space_count [%d]", len(recordRuleList), len(valuesBySpace))
	return valuesBySpace, nil
}

func preFetchRecordRuleV4TableIdValues(db *gorm.DB, pusher *service.SpacePusher) (service.SpaceTableIdValuesBySpace, error) {
	tableName := recordrule.RecordRuleV4{}.TableName()
	if !db.HasTable(tableName) {
		logger.Warnf("pre fetch record rule v4 table ids skipped, table [%s] not exists", tableName)
		return make(service.SpaceTableIdValuesBySpace), nil
	}

	var recordRuleList []recordrule.RecordRuleV4
	queryableDeletedAt := time.Now().AddDate(0, 0, -recordRuleV4DeletedRetentionDays)
	if err := db.Unscoped().Table(tableName).
		Select("bk_tenant_id, space_type, space_id, table_id").
		Where("deleted_at IS NULL OR deleted_at > ?", queryableDeletedAt).
		Find(&recordRuleList).Error; err != nil {
		logger.Errorf("pre fetch record rule v4 table ids failed, err: %s", err)
		return nil, err
	}

	valuesBySpace := pusher.ComposeRecordRuleV4TableIdValuesBySpace(recordRuleList)
	logger.Infof("pre fetch record rule v4 table ids success, record_rule_count [%d], space_count [%d]", len(recordRuleList), len(valuesBySpace))
	return valuesBySpace, nil
}

func preFetchVMShortLinkTableIdValues(db *gorm.DB, pusher *service.SpacePusher, spaceList []space.Space) (service.SpaceTableIdValuesBySpace, error) {
	var shortLinkRecords []space.VMShortLinkRecord
	if !db.HasTable(&space.VMShortLinkRecord{}) {
		logger.Warnf("pre fetch vm short link table ids skipped, table [%s] not exists", space.VMShortLinkRecord{}.TableName())
		return make(service.SpaceTableIdValuesBySpace), nil
	}
	// 短链路路由在预取阶段一次性查出，并提前拼成 space_to_result_table 的 Redis value。
	// 下游只按 space key 合并，避免每个空间重复查询短链路记录。
	if err := db.Model(&space.VMShortLinkRecord{}).
		Select("bk_tenant_id, space_type, space_id, table_id, is_global, query_router_config").
		Where("is_enabled = ? AND is_deleted = ?", true, false).
		Find(&shortLinkRecords).Error; err != nil {
		logger.Errorf("pre fetch vm short link table ids failed, err: %s", err)
		return nil, err
	}

	valuesBySpace := pusher.ComposeVMShortLinkTableIdValuesBySpace(shortLinkRecords, spaceList)
	logger.Infof("pre fetch vm short link table ids success, record_count [%d], space_count [%d]", len(shortLinkRecords), len(valuesBySpace))
	return valuesBySpace, nil
}

func preFetchApmAllTypeTableIdValues(db *gorm.DB, pusher *service.SpacePusher, spaceList []space.Space) (service.SpaceTableIdValuesBySpace, error) {
	var rtList []resulttable.ResultTable
	if err := resulttable.NewResultTableQuerySet(db).
		Select(
			resulttable.ResultTableDBSchema.TableId,
			resulttable.ResultTableDBSchema.BkBizIdAlias,
			resulttable.ResultTableDBSchema.BkTenantId,
		).
		IsDeletedEq(false).
		IsEnableEq(true).
		TableIdLike("apm_global.%").
		All(&rtList); err != nil {
		logger.Errorf("pre fetch apm all type table ids failed, err: %s", err)
		return nil, err
	}
	logger.Infof(
		"pre fetch apm all type table ids queried, query_condition [is_deleted=false, is_enable=true, table_id like apm_global.%%], result_table_count [%d], table_ids [%v], log_limit [%d]",
		len(rtList),
		limitedApmAllTypeTableIds(rtList, 20),
		20,
	)

	valuesBySpace := pusher.ComposeApmAllTypeTableIdValuesBySpace(rtList, spaceList)
	logger.Infof("pre fetch apm all type table ids success, result_table_count [%d], space_count [%d]", len(rtList), len(valuesBySpace))
	return valuesBySpace, nil
}

func preFetchGlobalTableIdValues(db *gorm.DB, pusher *service.SpacePusher, spaceList []space.Space) (service.SpaceTableIdValuesBySpace, error) {
	var options []resulttable.ResultTableOption
	query := db.Model(&resulttable.ResultTableOption{}).
		Select("bk_tenant_id, table_id, value, value_type").
		Where("name = ?", models.OptionQueryRouterConfig)
	if db.HasTable(&space.VMShortLinkRecord{}) {
		// 即使短链路没有共享给这次刷新的空间，也不能从同表 option 重新获得授权。
		query = query.Where(`NOT EXISTS (SELECT 1 FROM metadata_vmshortlinkrecord AS link
            WHERE link.bk_tenant_id = metadata_resulttableoption.bk_tenant_id
            AND link.table_id = metadata_resulttableoption.table_id AND link.is_deleted = ?)`, false)
	}
	if err := query.Find(&options).Error; err != nil {
		logger.Errorf("pre fetch global table ids failed, err: %s", err)
		return nil, err
	}
	if len(options) == 0 {
		return make(service.SpaceTableIdValuesBySpace), nil
	}

	tableIDSet := make(map[string]struct{}, len(options))
	for _, option := range options {
		tableIDSet[option.TableID] = struct{}{}
	}
	tableIDs := make([]string, 0, len(tableIDSet))
	for tableID := range tableIDSet {
		tableIDs = append(tableIDs, tableID)
	}

	var resultTables []resulttable.ResultTable
	for _, chunkTableIDs := range slicex.ChunkSlice(tableIDs, 0) {
		var chunkResultTables []resulttable.ResultTable
		if err := resulttable.NewResultTableQuerySet(db).
			Select(
				resulttable.ResultTableDBSchema.BkTenantId,
				resulttable.ResultTableDBSchema.TableId,
				resulttable.ResultTableDBSchema.BkBizId,
				resulttable.ResultTableDBSchema.DefaultStorage,
				resulttable.ResultTableDBSchema.IsDeleted,
				resulttable.ResultTableDBSchema.IsEnable,
			).
			TableIdIn(chunkTableIDs...).
			IsDeletedEq(false).
			IsEnableEq(true).
			All(&chunkResultTables); err != nil {
			logger.Errorf("pre fetch global result tables failed, err: %s", err)
			return nil, err
		}
		resultTables = append(resultTables, chunkResultTables...)
	}

	valuesBySpace := pusher.ComposeGlobalTableIdValuesBySpace(options, resultTables, spaceList)
	logger.Infof(
		"pre fetch global table ids success, option_count [%d], result_table_count [%d], space_count [%d]",
		len(options), len(resultTables), len(valuesBySpace),
	)
	return valuesBySpace, nil
}

func limitedApmAllTypeTableIds(rtList []resulttable.ResultTable, limit int) []string {
	if limit <= 0 {
		return []string{}
	}
	tableIds := make([]string, 0, limit)
	for _, rt := range rtList {
		if len(tableIds) >= limit {
			break
		}
		tableIds = append(tableIds, rt.TableId)
	}
	return tableIds
}

func mergeSpaceTableIdValuesBySpace(dst, src service.SpaceTableIdValuesBySpace) {
	for spaceKey, values := range src {
		if _, ok := dst[spaceKey]; !ok {
			dst[spaceKey] = make(service.SpaceTableIdValues)
		}
		mergeSpaceTableIdValues(dst[spaceKey], values)
	}
}

func mergeSpaceTableIdValues(dst, src service.SpaceTableIdValues) {
	for tableId, value := range src {
		dst[tableId] = value
	}
}

// PushAndPublishSpaceRouterInfo 推送并发布空间路由信息
func PushAndPublishSpaceRouterInfo(ctx context.Context, t *t.Task) error {
	defer func() {
		if err := recover(); err != nil {
			logger.Errorf("PushAndPublishSpaceRouterInfo Runtime panic caught: %v", err)
		}
	}()

	var wg sync.WaitGroup

	logger.Info("start push and publish space router task")
	db := mysql.GetDBSession().DB
	// 获取到所有的空间信息
	var spaceList []space.Space
	if err := space.NewSpaceQuerySet(db).All(&spaceList); err != nil {
		logger.Errorf("PushAndPublishSpaceRouterInfo get all space error, %s", err)
		return err
	}

	// 沿用原调度语义：直接从已加载的空间列表去重租户，避免为枚举租户额外扫描大表。
	bkTenantIdSet := make(map[string]struct{})
	for _, sp := range spaceList {
		if sp.BkTenantId != "" {
			bkTenantIdSet[sp.BkTenantId] = struct{}{}
		}
	}

	// 在任何路由预取之前批量快照 Redis 中各空间当前内容摘要，用于提交阶段原子 CAS 校验，防止旧快照覆盖新路由。
	redisFields := make([]string, 0, len(spaceList))
	for _, sp := range spaceList {
		redisFields = append(redisFields, service.SpaceToResultTableRedisKey(sp.BkTenantId, sp.SpaceTypeId, sp.SpaceId))
	}
	expectedDigests, err := redis.GetStorageRedisInstance().HGetSHA1Hex(cfg.SpaceToResultTableKey, redisFields...)
	if err != nil {
		logger.Errorf("PushAndPublishSpaceRouterInfo snapshot space route digests failed, err: %s", err)
		return err
	}

	// 预获取空间路由信息
	prefetchedValuesBySpace, preFetchErr := preFetchSpaceTableIds(db, spaceList, nil)
	if preFetchErr != nil {
		logger.Errorf("PushAndPublishSpaceRouterInfo pre fetch space table ids failed, err: %s", preFetchErr)
		return preFetchErr
	}

	goroutineCount := GetGoroutineLimit("push_and_publish_space_router_info")
	pusher := service.NewSpacePusher()
	if err := pusher.PreloadSpaceSharedDependencies(spaceList); err != nil {
		return err
	}
	// 存放结果表数据

	t0 := time.Now()
	p, _ := ants.NewPool(goroutineCount)
	defer p.Release()

	// 处理 bk_app_to_space 关联路由
	wg.Add(1)
	_ = p.Submit(func() {
		defer wg.Done()
		t1 := time.Now()
		name := "[task] PushAndPublishSpaceRouterInfo bk_app_to_space"
		if pushErr := pusher.PushBkAppToSpace(); pushErr != nil {
			logger.Errorf("%s error %s", name, pushErr)
			return
		}
		logger.Infof("%s success, cost: %s", name, time.Since(t1))
	})

	// 按批预取 ES/Doris 表并推送 space_to_result_table，缩短预取到写回的窗口；
	// 写回阶段若命中 CAS 冲突，丢弃旧快照并以单空间刷新从数据库重建。
	batchSize := cfg.DefaultDBFilterSize
	if batchSize <= 0 {
		batchSize = len(spaceList)
	}
	for start := 0; start < len(spaceList); start += batchSize {
		end := start + batchSize
		if end > len(spaceList) {
			end = len(spaceList)
		}
		batch := spaceList[start:end]
		pusher.PreloadSpaceLogTables(batch)

		var batchWg sync.WaitGroup
		for _, sp := range batch {
			batchWg.Add(1)
			sp := sp
			_ = p.Submit(func() {
				defer batchWg.Done()
				t1 := time.Now()
				name := fmt.Sprintf("[task] PushAndPublishSpaceRouterInfo space_to_result_table space[%s] ", sp.SpaceUid())
				// 所有预取路由（预计算、短链路、APM、全局结果表）统一按 (tenant, spaceType, spaceId) 入桶，
				// 此处直接按当前空间的租户键一次取出即可，不再做 plain key 兼容合并。
				prefetchedValues := prefetchedValuesBySpace[service.SpaceRouteKeyWithTenant(sp.BkTenantId, sp.SpaceTypeId, sp.SpaceId)]
				redisField := service.SpaceToResultTableRedisKey(sp.BkTenantId, sp.SpaceTypeId, sp.SpaceId)
				pushErr := pusher.PushSpaceTableIdsWithDigest(sp.BkTenantId, sp.SpaceTypeId, sp.SpaceId, prefetchedValues, expectedDigests[redisField])
				if errors.Is(pushErr, redis.ErrHashFieldVersionConflict) {
					logger.Warnf("%s CAS conflict detected, discard stale snapshot and rebuild space from DB", name)
					pushErr = RefreshSpaceRoute(sp.BkTenantId, sp.SpaceTypeId, sp.SpaceId)
				}
				if pushErr != nil {
					logger.Errorf("%s error %s", name, pushErr)
					return
				}
				logger.Infof("%s success, cost: %s", name, time.Since(t1))
			})
		}
		batchWg.Wait()
	}

	// 处理 data_label_to_result_table 关联路由
	for bkTenantId := range bkTenantIdSet {
		wg.Add(1)
		bkTenantId := bkTenantId
		_ = p.Submit(func() {
			defer wg.Done()
			t1 := time.Now()
			name := fmt.Sprintf("[task] PushAndPublishSpaceRouterInfo data_label_to_result_table tenant[%s]", bkTenantId)
			if pushErr := pusher.PushDataLabelTableIds(bkTenantId, nil, true); pushErr != nil {
				logger.Errorf("%s error %s", name, pushErr)
				return
			}
			logger.Infof("%s success, cost: %s", name, time.Since(t1))
		})
	}

	// 每个租户只调用一次统一入口；nil 表示由 service 层全量枚举并组装
	// ES、Doris、AccessVMRecord 和 RecordRule 路由。
	for bkTenantId := range bkTenantIdSet {
		wg.Add(1)
		bkTenantId := bkTenantId
		_ = p.Submit(func() {
			defer wg.Done()
			t1 := time.Now()

			name := fmt.Sprintf("[task] PushAndPublishSpaceRouterInfo result_table_detail tenant[%s]", bkTenantId)
			if pushErr := pusher.PushTableIdDetail(bkTenantId, nil, true); pushErr != nil {
				logger.Errorf("%s error %s", name, pushErr)
				return
			}
			logger.Infof("%s success, cost: %s", name, time.Since(t1))
		})
	}
	wg.Wait()
	logger.Infof("push and publish space router successfully, cost: %s", time.Since(t0))
	return nil
}

// ClearDeprecatedRedisKey 清理过期的 redis key field
// redis key:
// - bkmonitorv3:spaces:space_to_result_table
// - bkmonitorv3:spaces:data_label_to_result_table
// - bkmonitorv3:spaces:result_table_detail
func ClearDeprecatedRedisKey(ctx context.Context, t *t.Task) error {
	logger.Info("start clear deprecated redis key field task")
	// 清理对应的key
	clearer := service.NewSpaceRedisClearer()
	clearer.ClearSpaceToRt()
	clearer.ClearDataLabelToRt()
	clearer.ClearRtDetail()

	return nil
}
