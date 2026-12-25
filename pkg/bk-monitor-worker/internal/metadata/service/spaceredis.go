// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package service

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	mapset "github.com/deckarep/golang-set"
	"github.com/jinzhu/gorm"
	"github.com/pkg/errors"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/common"
	cfg "github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/config"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/internal/metadata/models"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/internal/metadata/models/bcs"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/internal/metadata/models/customreport"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/internal/metadata/models/recordrule"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/internal/metadata/models/resulttable"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/internal/metadata/models/space"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/internal/metadata/models/storage"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/internal/tenant"
	metadataMetrics "github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/metrics"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/store/memcache"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/store/mysql"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/store/redis"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/utils/jsonx"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/utils/mapx"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/utils/optionx"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/utils/slicex"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/utils/stringx"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/utils/logger"
)

type FilterUsage int

const (
	// UsageComposeData BKCC适用,组装业务关联数据路由
	UsageComposeData FilterUsage = iota

	// UsageComposeRecordRuleTableIds BKCC & BKCI & BKSAAS 适用,组装预计算数据
	UsageComposeRecordRuleTableIds
	// UsageComposeEsTableIds BKCC & BKCI & BKSAAS 适用,组装ES链路数据
	UsageComposeEsTableIds
	// UsageComposeEsBkciTableIds BKCI类型适用,组装BKCI关联的ES链路数据
	UsageComposeEsBkciTableIds
	// UsageComposeBcsSpaceBizTableIds BKCI类型适用,组装BKCI关联的业务数据
	UsageComposeBcsSpaceBizTableIds
	// UsageComposeBksaasSpaceClusterTableIds BKSAAS类型适用,组装BKSAAS关联的集群数据
	UsageComposeBksaasSpaceClusterTableIds
	// UsageComposeBcsSpaceClusterTableIds BKCI类型适用,组装BKCI关联的集群数据
	UsageComposeBcsSpaceClusterTableIds
	// UsageComposeBkciLevelTableIds BKCI类型适用,组装BKCI关联的全局数据
	UsageComposeBkciLevelTableIds
	// UsageComposeBkciOtherTableIds BKCI类型适用,组装BKCI关联的其他非集群数据
	UsageComposeBkciOtherTableIds
	// UsageComposeBkciCrossTableIds BKCI类型适用,组装BKCI关联的跨空间数据
	UsageComposeBkciCrossTableIds
	// UsageComposeBksaasOtherTableIds BKSAAS类型适用,组装BKSAAS关联的其他非集群数据
	UsageComposeBksaasOtherTableIds
	// UsageComposeAllTypeTableIds BKCI&BKSAAS类型 组装指定全空间的可以访问的结果表数据
	UsageComposeAllTypeTableIds
	UsageComposeDorisTableIds
	// UsageComposeVMShortLinkTableIds BKCC & BKCI & BKSAAS 适用,组装VM短链路数据
	UsageComposeVMShortLinkTableIds
)

type FilterBuildContext struct {
	SpaceType      string
	SpaceId        string
	TableId        string
	ClusterId      string
	NamespaceList  []string
	BkBizId        string // 真实的业务ID,如BKCI容器项目归属的业务ID
	IsShared       bool   // 用于判断共享集群
	ExtraStringVal string // 用于如 spaceObj.Id 这种转字符串场景
	FilterAlias    string // 过滤条件key的别名
}

// 基础数据表名
var BaseReportTableNames = []string{
	"cpu_summary",
	"cpu_detail",
	"disk",
	"env",
	"inode",
	"io",
	"load",
	"mem",
	"net",
	"netstat",
	"swap",
}

// 基础采集数据链路来源 -- 主机系统、DBM、DEVX、Perforce
const (
	BaseReportSourceSystem   = "sys"
	BaseReportSourceDBM      = "dbm"
	BaseReportSourceDevx     = "devx"
	BaseReportSourcePerforce = "perforce"
)

var BaseReportSources = []string{
	BaseReportSourceSystem,
	BaseReportSourceDBM,
	BaseReportSourceDevx,
	BaseReportSourcePerforce,
}

const (
	CachedSpaceBizIdKey = "bmw_cached_space_biz_id"
)

// RTFBatchQueryConfig ResultTableField 分批查询配置
type RTFBatchQueryConfig struct {
	BatchSize  int           // 每批查询的记录数量
	BatchDelay time.Duration // 批次间隔时间
}

// GetDefaultRTFBatchConfig 获取默认配置
func GetDefaultRTFBatchConfig() *RTFBatchQueryConfig {
	return &RTFBatchQueryConfig{
		BatchSize:  cfg.QueryDbBatchSize,  // 默认每批1000条记录
		BatchDelay: cfg.QueryDbBatchDelay, // 默认延迟20毫秒
	}
}

// SpaceRedisSvc 空间Redis service
type SpaceRedisSvc struct {
	goroutineLimit int
}

func (s *SpacePusher) buildFiltersByUsage(filterBuilderOptions FilterBuildContext, usage FilterUsage) []map[string]any {
	logger.Debugf("buildFiltersByUsage: try to build space router filters for spaceType->[%s],spaceId->[%s],tableId->[%s],Usage->[%d]",
		filterBuilderOptions.SpaceType, filterBuilderOptions.SpaceId, filterBuilderOptions.TableId, usage)

	switch usage {

	case UsageComposeData: // BKCC类型,业务关联数据路由
		key := filterBuilderOptions.FilterAlias
		return []map[string]any{{key: filterBuilderOptions.SpaceId}}

	case UsageComposeBcsSpaceBizTableIds: // 适用于BKCI类型, BKCI空间关联的归属业务数据,如主机数据、插件数据等
		key := filterBuilderOptions.FilterAlias
		return []map[string]any{{key: filterBuilderOptions.BkBizId}} // 	这里拼接的过滤条件,是BKCI项目归属的业务ID

	case UsageComposeBkciLevelTableIds, UsageComposeBkciCrossTableIds: // BKCI类型,自身数据,关联跨空间数据
		key := filterBuilderOptions.FilterAlias
		return []map[string]any{{key: filterBuilderOptions.SpaceId}}

	case UsageComposeBkciOtherTableIds, UsageComposeBksaasOtherTableIds, UsageComposeRecordRuleTableIds, UsageComposeEsTableIds, UsageComposeEsBkciTableIds, UsageComposeDorisTableIds, UsageComposeVMShortLinkTableIds:
		return []map[string]any{}

	case UsageComposeAllTypeTableIds: // BKCI&BKSAAS类型，组装指定全空间的可以访问的结果表数据
		key := filterBuilderOptions.FilterAlias
		return []map[string]any{{key: filterBuilderOptions.ExtraStringVal}} // e.g. "-1001"

	case UsageComposeBksaasSpaceClusterTableIds, UsageComposeBcsSpaceClusterTableIds: // 适用于BKCI、BKSAAS类型,推送关联的集群数据,包括共享集群
		if filterBuilderOptions.IsShared && len(filterBuilderOptions.NamespaceList) > 0 {
			filters := make([]map[string]any, 0, len(filterBuilderOptions.NamespaceList))
			for _, ns := range filterBuilderOptions.NamespaceList {
				filters = append(filters, map[string]any{
					"bcs_cluster_id": filterBuilderOptions.ClusterId,
					"namespace":      ns,
				})
			}
			return filters
		}
		// 单集群
		return []map[string]any{{
			"bcs_cluster_id": filterBuilderOptions.ClusterId,
			"namespace":      nil,
		}}

	default:
		return []map[string]any{}
	}
}

func NewSpaceRedisSvc(goroutineLimit int) SpaceRedisSvc {
	if goroutineLimit <= 0 {
		goroutineLimit = 10
	}
	return SpaceRedisSvc{goroutineLimit: goroutineLimit}
}

type SpacePusher struct {
	mut  sync.Mutex
	once sync.Once
	// Populated before a periodic task shares this pusher across spaces. Read-only during refresh.
	clusterDataIDs    map[uint]struct{}
	bkciBizTableIDs   []string
	spacesByUID       map[string]*space.Space
	logTables         map[int]map[string][]string
	bkciLevelTables   map[string][]string
	bkciAliases       map[string]map[string]string
	bkciCrossTables   map[string]map[string][]string
	bkciProjectTables map[string][]string // 无业务、集群关联的项目，按租户和空间存放普通表 ID
}

// SpaceTableIdValues stores redis values keyed by result table ID.
type SpaceTableIdValues = map[string]map[string]any

// SpaceTableIdValuesBySpace stores redis values grouped by space route key.
type SpaceTableIdValuesBySpace map[string]SpaceTableIdValues

// SpaceToResultTableRedisKey 返回 space_to_result_table Hash 中空间对应的 field 名称。
func SpaceToResultTableRedisKey(bkTenantId, spaceType, spaceId string) string {
	if cfg.EnableMultiTenantMode {
		return fmt.Sprintf("%s__%s|%s", spaceType, spaceId, bkTenantId)
	}
	return fmt.Sprintf("%s__%s", spaceType, spaceId)
}

// SpaceRouteKey returns the grouping key used by space route prefetch.
func SpaceRouteKey(spaceType, spaceId string) string {
	return fmt.Sprintf("%s__%s", spaceType, spaceId)
}

// SpaceRouteKeyWithTenant returns the tenant-scoped grouping key used by space route prefetch.
// 不变式：调用方必须传非空 bkTenantId（所有空间/路由记录在 DB 层均要求带租户 ID）。
// 一旦传入空值，说明上游数据被破坏，这里仍然拼出形如 "bkcc__1001|" 的孤儿 key，
// 配合 error 日志做 fail-loud；该 key 不会被任何消费者命中，避免静默退化为跨租户合桶。
func SpaceRouteKeyWithTenant(bkTenantId, spaceType, spaceId string) string {
	if bkTenantId == "" {
		logger.Errorf("SpaceRouteKeyWithTenant got empty tenant, space_type [%s] space_id [%s]", spaceType, spaceId)
	}
	return fmt.Sprintf("%s|%s", SpaceRouteKey(spaceType, spaceId), bkTenantId)
}

func NewSpacePusher() *SpacePusher {
	return &SpacePusher{}
}

// GetSpaceTableIdDataId 获取空间下的结果表和数据源信息
func (s *SpacePusher) GetSpaceTableIdDataId(bkTenantId string, spaceType, spaceId string, tableIdList []string, excludeDataIdList []uint, options *optionx.Options) (map[string]uint, error) {
	logger.Infof("GetSpaceTableIdDataId:space_type: %s, space_id: %s, table_id_list: %v, exclude_data_id_list: %v", spaceType, spaceId, tableIdList, excludeDataIdList)
	if options == nil {
		options = optionx.NewOptions(nil)
	}
	options.SetDefault("includePlatformDataId", true)
	db := mysql.GetDBSession().DB
	if len(tableIdList) != 0 {
		var dsrtList []resulttable.DataSourceResultTable
		for _, chunkTableIdList := range slicex.ChunkSlice(tableIdList, 0) {
			var tempList []resulttable.DataSourceResultTable
			qs := resulttable.NewDataSourceResultTableQuerySet(db).BkTenantIdEq(bkTenantId).TableIdIn(chunkTableIdList...)
			if len(excludeDataIdList) != 0 {
				qs = qs.BkDataIdNotIn(excludeDataIdList...)
			}
			if err := qs.All(&tempList); err != nil {
				logger.Errorf("GetSpaceTableIdDataId:query space [%s__%s] table [%v] data_id error, %v", spaceType, spaceId, tableIdList, err)
				return nil, err
			}
			dsrtList = append(dsrtList, tempList...)
		}
		dataMap := make(map[string]uint)
		for _, dsrt := range dsrtList {
			dataMap[dsrt.TableId] = dsrt.BkDataId
		}
		return dataMap, nil
	}
	// 否则，查询空间下的所有数据源，再过滤对应的结果表
	var spdsList []space.SpaceDataSource
	qs := space.NewSpaceDataSourceQuerySet(db).SpaceTypeIdEq(spaceType).SpaceIdEq(spaceId)

	// 获取是否授权数据
	if fromAuthorization, ok := options.GetBool("fromAuthorization"); ok {
		logger.Infof("GetSpaceTableIdDataId:fromAuthorization: %v,space_type: %s, space_id: %s, table_id_list: %v, exclude_data_id_list: %v", fromAuthorization, spaceType, spaceId, tableIdList, excludeDataIdList)
		qs = qs.FromAuthorizationEq(fromAuthorization)
	}
	if err := qs.All(&spdsList); err != nil {
		logger.Errorf("GetSpaceTableIdDataId:query space [%s__%s] data_id error, %v", spaceType, spaceId, err)
		return nil, err
	}
	dataIdSet := mapset.NewSet()
	for _, spds := range spdsList {
		dataIdSet.Add(spds.BkDataId)
	}
	// 过滤包含全局空间级的数据源
	if includePlatformDataId, _ := options.GetBool("includePlatformDataId"); includePlatformDataId {
		dataIds, err := s.getPlatformDataIds(bkTenantId, spaceType)
		if err != nil {
			return nil, err
		}
		dataIdSet = dataIdSet.Union(slicex.UintList2Set(dataIds))
	}

	// Apply cluster exclusions before collapsing DataSourceResultTable rows into a map.
	// One RT can have multiple DataIDs during migration, so a non-cluster relation must survive.
	if excludeClusters, _ := options.GetBool("excludeClusterDataIDs"); excludeClusters {
		clusterDataIDs, err := s.findClusterDataIDs(slicex.UintSet2List(dataIdSet))
		if err != nil {
			return nil, err
		}
		excludeDataIdList = append(excludeDataIdList, clusterDataIDs...)
	}

	// 排除元素
	if len(excludeDataIdList) != 0 {
		dataIdSet = dataIdSet.Difference(slicex.UintList2Set(excludeDataIdList))
	}
	dataIdList := slicex.UintSet2List(dataIdSet)
	if len(dataIdList) == 0 {
		logger.Errorf("GetSpaceTableIdDataId:space [%s__%s] data_id [%v] is empty", spaceType, spaceId, dataIdList)
		return map[string]uint{}, nil
	}
	dataMap := make(map[string]uint)
	var dsrtList []resulttable.DataSourceResultTable
	if err := resulttable.NewDataSourceResultTableQuerySet(db).BkTenantIdEq(bkTenantId).BkDataIdIn(dataIdList...).All(&dsrtList); err != nil {
		logger.Errorf("GetSpaceTableIdDataId:query space [%s__%s] data_id error, %v", spaceType, spaceId, err)
		return nil, err
	}
	for _, dsrt := range dsrtList {
		dataMap[dsrt.TableId] = dsrt.BkDataId
	}
	logger.Debugf("GetSpaceTableIdDataId:space [%s__%s] data_id [%v] data_map [%v]", spaceType, spaceId, dataIdList, dataMap)
	return dataMap, nil
}

// PushDataLabelTableIds 推送 data_label 及对应的结果表。
// isPublish 为兼容既有调用保留；沿用 BMW 根据映射变化决定是否发布的行为，此参数不控制发布。
func (s *SpacePusher) PushDataLabelTableIds(bkTenantId string, tableIdList []string, isPublish bool) error {
	logger.Infof("PushDataLabelTableIds:start to push data_label table_id data")

	// 如果标签存在，则按照标签进行过滤
	dlRtsMap := make(map[string][]string)
	var err error
	// 1. 如果标签存在，则按照标签更新路由
	// 2. 如果结果表存在，则按照结果表更新路由
	// 3. 如果都不存在，则更新所有标签路由
	if len(tableIdList) != 0 {
		// 这里需要注意，因为是指定标签下所有更新，所以通过结果表查询到标签，再通过标签查询其下的所有结果表
		dataLabels, err := s.getDataLabelByTableId(bkTenantId, tableIdList)
		if err != nil {
			logger.Errorf("PushDataLabelTableIds end, get data label by table id error->[%s]", err)
			return err
		}
		if len(dataLabels) == 0 {
			return nil
		}
		dlRtsMap, err = s.getDataLabelTableIdMap(bkTenantId, dataLabels)
		if err != nil {
			logger.Errorf("PushDataLabelTableIds error->[%s]", err)
			return err
		}
	} else {
		dlRtsMap, err = s.getAllDataLabelTableId(bkTenantId)
		if err != nil {
			logger.Errorf("PushDataLabelTableIds: get all data label and table id map error->[%s]", err)
			return err
		}

		// 多租户模式下添加内置数据源
		if cfg.EnableMultiTenantMode {
		}

	}

	return s.pushDataLabelMappings(dlRtsMap, len(tableIdList) == 0)
}

// PushNamedDataLabels rebuilds the complete RT mapping for each requested label.
func (s *SpacePusher) PushNamedDataLabels(tenantID string, labels []string) error {
	mappings, err := s.getDataLabelTableIdMap(tenantID, labels)
	if err != nil {
		return err
	}
	return s.pushDataLabelMappings(mappings, false)
}

func (s *SpacePusher) pushDataLabelMappings(dlRtsMap map[string][]string, fullRefresh bool) error {
	// 如果数据标签和结果表的映射关系为空，则直接返回
	if len(dlRtsMap) == 0 {
		logger.Infof("pushDataLabelMappings: data label and table id map is empty, skip push redis data_label_to_result_table,")
		return nil
	}

	client := redis.GetStorageRedisInstance()
	// TODO: 待旁路没有问题，可以移除的逻辑
	key := cfg.DataLabelToResultTableKey
	const labelBatchSize = 500
	for _, labels := range slicex.ChunkSlice(mapx.GetMapKeys(dlRtsMap), labelBatchSize) {
		var cached []any
		if fullRefresh {
			var err error
			cached, err = client.HMGet(key, labels...)
			if err != nil {
				return errors.Wrap(err, "read cached data label mappings")
			}
		}
		for i, label := range labels {
			rts := dlRtsMap[label]
			for idx, value := range rts {
				rts[idx] = reformatTableId(value)
			}
			payload, err := jsonx.MarshalString(rts)
			if err != nil {
				return errors.Wrapf(err, "marshal data label %q", label)
			}
			if fullRefresh && cached[i] == payload {
				continue
			}
			// 变化候选沿用单字段的最新值比较、JSON 等价判断和发布语义。
			if _, err := client.HSetWithCompareAndPublish(key, label, payload, cfg.DataLabelToResultTableChannel, label); err != nil {
				return errors.Wrapf(err, "push data label %q", label)
			}
		}
	}

	logger.Infof("pushDataLabelMappings: push data_label table_id data successfully")
	return nil
}

// getDataLabelTableIdMap 获取数据标签和结果表的映射关系。
func (s *SpacePusher) getDataLabelTableIdMap(bkTenantId string, dataLabelList []string) (map[string][]string, error) {
	if len(dataLabelList) == 0 {
		return nil, errors.New("data label is null")
	}
	return getDataLabelTableIds(mysql.GetDBSession().DB, &bkTenantId, dataLabelList, nil)
}

// getDataLabelByTableId 获取结果表对应的旧标签和 Option 别名。
func (s *SpacePusher) getDataLabelByTableId(bkTenantId string, tableIdList []string) ([]string, error) {
	if len(tableIdList) == 0 {
		return nil, errors.New("table id is null")
	}
	labelTableIds, err := getDataLabelTableIds(mysql.GetDBSession().DB, &bkTenantId, nil, tableIdList)
	if err != nil {
		return nil, err
	}
	var dataLabels []string
	for label := range labelTableIds {
		if cfg.EnableMultiTenantMode {
			label = strings.TrimSuffix(label, "|"+bkTenantId)
		}
		dataLabels = append(dataLabels, label)
	}
	slices.Sort(dataLabels)
	return dataLabels, nil
}

// 获取所有标签和结果表的映射关系
func (s *SpacePusher) getAllDataLabelTableId(bkTenantId string) (map[string][]string, error) {
	db := mysql.GetDBSession().DB
	dataLabelTableIdMap, err := getDataLabelTableIds(db, &bkTenantId, nil, nil)
	if err != nil {
		return nil, err
	}

	// 多租户模式特殊处理 -- 内置系统数据路由
	if cfg.EnableMultiTenantMode {
		var builtInRts []resulttable.ResultTable

		// 表名格式为{bk_tenant_id}_{bk_biz_id}_{source}.{table}，先进行粗略匹配
		tablePattern := fmt.Sprintf("%s_%%_%%.%%", bkTenantId)
		if err := resulttable.NewResultTableQuerySet(db).Select(resulttable.ResultTableDBSchema.TableId).TableIdLike(tablePattern).BkTenantIdEq(bkTenantId).IsEnableEq(true).IsDeletedEq(false).All(&builtInRts); err != nil {
			logger.Errorf("get built in data label and table id map error, %s", err)
			return nil, err
		}

		tableRegex := fmt.Sprintf("^%s_\\d+_(%s)\\.(%s)$", bkTenantId, strings.Join(BaseReportSources, "|"), strings.Join(BaseReportTableNames, "|"))
		re := regexp.MustCompile(tableRegex)
		for _, rt := range builtInRts {
			// 严格匹配正则表达式
			if !re.MatchString(rt.TableId) {
				continue
			}

			// 提取source和table
			matches := re.FindStringSubmatch(rt.TableId)
			if len(matches) != 3 {
				continue
			}
			source := matches[1]
			tableName := matches[2]

			// 根据source和table生成数据标签
			var dataLabel string
			if source == BaseReportSourceSystem {
				// 系统数据标签
				dataLabel = fmt.Sprintf("system.%s", tableName)
			} else {
				// 其他数据标签
				dataLabel = fmt.Sprintf("%s_system.%s", source, tableName)
			}

			// 多租户模式下，data_label需要加上租户ID后缀
			key := fmt.Sprintf("%s|%s", dataLabel, bkTenantId)

			// 添加到数据标签和结果表的映射关系中
			if rts, ok := dataLabelTableIdMap[key]; ok {
				dataLabelTableIdMap[key] = append(rts, rt.TableId)
			} else {
				dataLabelTableIdMap[key] = []string{rt.TableId}
			}
		}
	}

	return dataLabelTableIdMap, nil
}

// getDataLabelTableIds 批量读取旧标签和列表 Option，发布和清理使用相同的标签来源。
// bkTenantId 为 nil 时仅供清理任务读取所有租户；发布时始终传入当前租户。
func getDataLabelTableIds(db *gorm.DB, bkTenantId *string, dataLabelList, tableIdList []string) (map[string][]string, error) {
	requestedLabels := make(map[string]bool)
	var labels []string
	for _, value := range dataLabelList {
		for _, label := range strings.Split(value, ",") {
			if label != "" && !requestedLabels[label] {
				requestedLabels[label] = true
				labels = append(labels, label)
			}
		}
	}
	labelTableIds := make(map[string][]string)
	for _, label := range labels {
		// 标签已移除时也发布空列表，清掉查询端的旧映射。
		labelTableIds[composeTenantRedisKey(label, *bkTenantId)] = []string{}
	}
	if len(dataLabelList) != 0 && len(labels) == 0 {
		return labelTableIds, nil
	}

	chunks := slicex.ChunkSlice(labels, 0)
	if len(tableIdList) != 0 {
		chunks = slicex.ChunkSlice(tableIdList, 0)
	}
	if len(chunks) == 0 {
		chunks = [][]string{nil}
	}
	for _, chunk := range chunks {
		fullRefresh := len(tableIdList) == 0 && len(chunk) == 0
		optionQuery := db.Model(&resulttable.ResultTableOption{}).
			Select("table_id, bk_tenant_id, value").
			Where("name = ? AND value_type = ?", resulttable.OptionDataLabelAliases, "list")
		rtQuery := db.Model(&resulttable.ResultTable{}).
			Select("table_id, bk_tenant_id, data_label")
		if bkTenantId != nil {
			optionQuery = optionQuery.Where("bk_tenant_id = ?", *bkTenantId)
			rtQuery = rtQuery.Where("bk_tenant_id = ?", *bkTenantId)
		}
		var labelConditions []string
		var labelArgs []interface{}
		if len(tableIdList) != 0 {
			// 保留停用、删除 RT 的标签，以便定向刷新时清理它们的旧映射。
			optionQuery = optionQuery.Where("table_id IN (?)", chunk)
			rtQuery = rtQuery.Where("table_id IN (?)", chunk)
		} else {
			rtQuery = rtQuery.Where("is_enable = ? AND is_deleted = ?", true, false)
			if len(chunk) != 0 {
				var aliasConditions []string
				var aliasArgs []interface{}
				for _, label := range chunk {
					jsonLabel, err := jsonx.MarshalString(label)
					if err != nil {
						return nil, err
					}
					// 非法 JSON 按空列表处理，避免单条异常 Option 导致整批查询失败。
					aliasConditions = append(aliasConditions, "JSON_CONTAINS(IF(JSON_VALID(value), value, '[]'), ?)")
					aliasArgs = append(aliasArgs, jsonLabel)
					labelConditions = append(labelConditions, "FIND_IN_SET(?, data_label) > 0")
					labelArgs = append(labelArgs, label)
				}
				optionQuery = optionQuery.Where("("+strings.Join(aliasConditions, " OR ")+")", aliasArgs...)
			}
		}

		// 全量时只按 Option 名称、类型和租户查询，不拼接 RT 或标签过滤条件。
		var options []resulttable.ResultTableOption
		if err := optionQuery.Find(&options).Error; err != nil {
			return nil, err
		}
		// 清理任务会跨租户读取，关联键同时包含租户和 table_id。
		aliases := make(map[[2]string]string, len(options))
		var aliasTableIds []string
		aliasTableIdsByTenant := make(map[string][]string)
		for _, option := range options {
			aliases[[2]string{option.BkTenantId, option.TableID}] = option.Value
			if fullRefresh {
				aliasTableIdsByTenant[option.BkTenantId] = append(aliasTableIdsByTenant[option.BkTenantId], option.TableID)
			} else if len(labelConditions) != 0 {
				aliasTableIds = append(aliasTableIds, option.TableID)
			}
		}
		if len(labelConditions) != 0 {
			if len(aliasTableIds) != 0 {
				labelConditions = append(labelConditions, "table_id IN (?)")
				labelArgs = append(labelArgs, aliasTableIds)
			}
			rtQuery = rtQuery.Where("("+strings.Join(labelConditions, " OR ")+")", labelArgs...)
		}

		var rows []resulttable.ResultTable
		query := rtQuery
		if fullRefresh {
			query = query.Where("data_label IS NOT NULL AND data_label <> ''")
		}
		if err := query.Find(&rows).Error; err != nil {
			return nil, err
		}
		if fullRefresh {
			// 只补查 Option 关联的无旧标签 RT，不加载整个无标签目录。
			// 旧标签 RT 已在前一条查询中读取，避免同一张表被重复组装。
			for tenantId, tableIds := range aliasTableIdsByTenant {
				for _, chunkTableIds := range slicex.ChunkSlice(tableIds, 0) {
					var aliasOnlyRows []resulttable.ResultTable
					if err := rtQuery.Where("bk_tenant_id = ? AND (data_label IS NULL OR data_label = '') AND table_id IN (?)", tenantId, chunkTableIds).Find(&aliasOnlyRows).Error; err != nil {
						return nil, err
					}
					rows = append(rows, aliasOnlyRows...)
				}
			}
		}
		chunkLabels := make(map[string]bool, len(chunk))
		for _, label := range chunk {
			chunkLabels[label] = true
		}
		for _, row := range rows {
			var rowLabels []string
			if value, ok := aliases[[2]string{row.BkTenantId, row.TableId}]; ok {
				if err := jsonx.UnmarshalString(value, &rowLabels); err != nil {
					logger.Warnf("skip invalid data label aliases, tenant [%s], table_id [%s], error: %s", row.BkTenantId, row.TableId, err)
					rowLabels = nil
				}
			}
			if row.DataLabel != nil {
				rowLabels = append(strings.Split(*row.DataLabel, ","), rowLabels...)
			}
			for _, label := range slicex.RemoveDuplicate(&rowLabels) {
				if label == "" || (len(labels) != 0 && !requestedLabels[label]) {
					continue
				}
				// 同一 RT 可能命中多批标签，每批只组装当前批次的映射。
				if len(tableIdList) == 0 && len(chunk) != 0 && !chunkLabels[label] {
					continue
				}
				key := composeTenantRedisKey(label, row.BkTenantId)
				labelTableIds[key] = append(labelTableIds[key], row.TableId)
			}
		}
	}
	return labelTableIds, nil
}

// refineTableIds 只保留当前租户具备 AccessVMRecord 或 ESStorage 链路的结果表。
// AccessVMRecord 需要兼容 default_storage 为 influxdb 的指标表。
func (s *SpacePusher) refineTableIds(bkTenantId string, tableIdList []string) ([]string, error) {
	db := mysql.GetDBSession().DB

	// 过滤具备指标查询链路的结果表。
	var vmRecordList []storage.AccessVMRecord
	qs2 := storage.NewAccessVMRecordQuerySet(db).
		Select(storage.AccessVMRecordDBSchema.ResultTableId).
		BkTenantIdEq(bkTenantId)
	if len(tableIdList) != 0 {
		for _, chunkTableIdList := range slicex.ChunkSlice(tableIdList, 0) {
			var tempList []storage.AccessVMRecord
			qsTemp := qs2.ResultTableIdIn(chunkTableIdList...)
			if err := qsTemp.All(&tempList); err != nil {
				return nil, err
			}
			vmRecordList = append(vmRecordList, tempList...)
		}
	} else {
		if err := qs2.All(&vmRecordList); err != nil {
			return nil, err
		}
	}

	// 过滤写入 ES 的结果表
	var esStorageList []storage.ESStorage
	qs3 := storage.NewESStorageQuerySet(db).
		Select(storage.ESStorageDBSchema.TableID).
		BkTenantIDEq(bkTenantId)
	if len(tableIdList) != 0 {
		for _, chunkTableIdList := range slicex.ChunkSlice(tableIdList, 0) {
			var tempList []storage.ESStorage
			qsTemp := qs3.TableIDIn(chunkTableIdList...)
			if err := qsTemp.All(&tempList); err != nil {
				return nil, err
			}
			esStorageList = append(esStorageList, tempList...)
		}
	} else {
		if err := qs3.All(&esStorageList); err != nil {
			return nil, err
		}
	}

	// 合并所有表 ID
	var tableIds []string
	for _, i := range vmRecordList {
		tableIds = append(tableIds, i.ResultTableId)
	}
	for _, i := range esStorageList {
		tableIds = append(tableIds, i.TableID)
	}

	// 去重
	tableIds = slicex.RemoveDuplicate(&tableIds)
	return tableIds, nil
}

// composeMetricTableIdDetail 只组装 AccessVMRecord 指标 payload；不合并 RecordRule，
// 也不直接写 Redis，这两步统一由 PushTableIdDetail 编排。
func (s *SpacePusher) composeMetricTableIdDetail(
	bkTenantId string,
	tableIdList []string,
	clusters *routeDetailClusters,
) (map[string]map[string]any, error) {
	logger.Infof("PushTableIdDetail: start to push table_id detail data")

	tableIdDetail, err := s.getTableInfoForAccessVMRecord(bkTenantId, tableIdList, clusters)
	logger.Infof("PushTableIdDetail: got table info from access vm records, tenant [%s], count [%d]", bkTenantId, len(tableIdDetail))
	if err != nil {
		return nil, err
	}
	if len(tableIdDetail) == 0 {
		logger.Infof("PushTableIdDetail: not found table from access vm records")
		return map[string]map[string]any{}, nil
	}
	var tableIds []string
	for tableId := range tableIdDetail {
		tableIds = append(tableIds, tableId)
	}
	db := mysql.GetDBSession().DB
	// 获取结果表类型
	var rtList []resulttable.ResultTable
	if err := resulttable.NewResultTableQuerySet(db).Select(
		resulttable.ResultTableDBSchema.TableId,
		resulttable.ResultTableDBSchema.SchemaType,
		resulttable.ResultTableDBSchema.DataLabel,
		resulttable.ResultTableDBSchema.Labels,
	).BkTenantIdEq(bkTenantId).TableIdIn(tableIds...).All(&rtList); err != nil {
		return nil, err
	}
	tableIdRtMap := make(map[string]resulttable.ResultTable)
	for _, rt := range rtList {
		tableIdRtMap[rt.TableId] = rt
	}

	var dsrtList []resulttable.DataSourceResultTable
	if err := resulttable.NewDataSourceResultTableQuerySet(db).Select(resulttable.DataSourceResultTableDBSchema.TableId, resulttable.DataSourceResultTableDBSchema.BkDataId).BkTenantIdEq(bkTenantId).TableIdIn(tableIds...).All(&dsrtList); err != nil {
		return nil, err
	}
	tableIdDataIdMap := make(map[string]uint)
	for _, dsrt := range dsrtList {
		tableIdDataIdMap[dsrt.TableId] = dsrt.BkDataId
	}
	applicationNames, err := loadAPMApplicationNames(db, bkTenantId, tableIdRtMap, dsrtList)
	if err != nil {
		// Ownership is optional: an unavailable APM schema must not block ordinary
		// metric routes. Rebuild labels without ownership so stale values are cleared.
		logger.Warnf("PushTableIdDetail: load APM application ownership failed, tenant [%s], continuing without ownership labels: %s", bkTenantId, err)
		applicationNames = nil
	}

	// 获取结果表对应的类型
	measurementTypeMap, err := s.getMeasurementTypeByTableId(bkTenantId, tableIds, rtList, tableIdDataIdMap)
	if err != nil {
		logger.Errorf("PushTableIdDetail: get measurement type by table id failed, err: %s", err.Error())
		return nil, err
	}
	// 再追加上结果表的指标数据、集群 ID、类型
	tableIdClusterIdMap, err := s.getTableIdClusterId(bkTenantId, tableIds, tableIdDataIdMap)
	if err != nil {
		logger.Errorf("PushTableIdDetail: get table id cluster id failed, err: %s", err.Error())
		return nil, err
	}
	tableIdFields, err := s.composeTableIdFields(bkTenantId, tableIds)
	if err != nil {
		logger.Errorf("PushTableIdDetail: compose table id fields failed, err: %s", err.Error())
		return nil, err
	}

	const rollupOption = "metric_rollup_query"
	for _, ids := range chunkResultTableIDs(tableIds) {
		var rules []resulttable.ResultTableOption
		if err := resulttable.NewResultTableOptionQuerySet(db).BkTenantIdEq(bkTenantId).
			TableIDIn(ids...).NameEq(rollupOption).ValueTypeEq("list").All(&rules); err != nil {
			return nil, err
		}
		for _, option := range rules {
			var values []json.RawMessage
			if json.Unmarshal([]byte(option.Value), &values) == nil && len(values) > 0 {
				detail := tableIdDetail[option.TableID]
				options, _ := detail["options"].(map[string]any)
				if options == nil {
					options = make(map[string]any)
					detail["options"] = options
				}
				options[rollupOption] = values
			}
		}
	}

	for tableId, detail := range tableIdDetail {
		var ok bool
		// fields
		detail["fields"], ok = tableIdFields[tableId]
		if !ok {
			detail["fields"] = []string{}
		}

		// data_label
		rt, ok := tableIdRtMap[tableId]
		if !ok {
			detail["data_label"] = ""
		} else {
			detail["data_label"] = rt.DataLabel
		}
		detail["labels"] = metricRouteLabels(tableId, rt, applicationNames[tableId])
		detail["measurement_type"] = measurementTypeMap[tableId]
		detail["bcs_cluster_id"] = tableIdClusterIdMap[tableId]
		detail["bk_data_id"] = tableIdDataIdMap[tableId]

		// 添加结果表的指标数量
		metadataMetrics.RtMetricNum(tableId, float64(getTableDetailMetricNum(detail["fields"])))

	}

	return tableIdDetail, nil
}

// getFieldAliasMap 构建字段别名映射map
func (s *SpacePusher) getFieldAliasMap(bkTenantId string, tableIDList []string) (map[string]map[string]string, error) {
	logger.Infof("getFieldAliasMap: try to get field alias map, bk_tenant_id->[%s], table_count->[%d]", bkTenantId, len(tableIDList))

	db := mysql.GetDBSession().DB

	if len(tableIDList) == 0 {
		return make(map[string]map[string]string), nil
	}

	// 获取指定table_id列表的未删除别名记录, 按租户过滤避免跨租户 table_id 重复
	var aliasRecords []resulttable.ESFieldQueryAliasOption

	fieldAliasQuerySet := resulttable.NewESFieldQueryAliasOptionQuerySet(db).Select(
		resulttable.ESFieldQueryAliasOptionDBSchema.TableID,
		resulttable.ESFieldQueryAliasOptionDBSchema.FieldPath,
		resulttable.ESFieldQueryAliasOptionDBSchema.QueryAlias,
		resulttable.ESFieldQueryAliasOptionDBSchema.IsDeleted,
	).BkTenantIDEq(bkTenantId)

	for _, chunkTableIDList := range slicex.ChunkSlice(tableIDList, 0) {
		var tempRecords []resulttable.ESFieldQueryAliasOption
		err := fieldAliasQuerySet.TableIDIn(chunkTableIDList...).IsDeletedEq(false).All(&tempRecords)
		if err != nil {
			logger.Errorf("getFieldAliasMap: Error getting field alias map for table_ids: %v, error: %v", chunkTableIDList, err)
			return nil, err
		}
		aliasRecords = append(aliasRecords, tempRecords...)
	}

	// 按table_id分组构建别名映射
	fieldAliasMap := make(map[string]map[string]string)
	for _, record := range aliasRecords {
		tableID := record.TableID
		queryAlias := record.QueryAlias
		fieldPath := record.FieldPath

		// 验证数据完整性
		if tableID == "" || queryAlias == "" || fieldPath == "" {
			logger.Warnf("getFieldAliasMap: invalid alias record, skipping - table_id: %s, query_alias: %s, field_path: %s",
				tableID, queryAlias, fieldPath)
			continue
		}

		if fieldAliasMap[tableID] == nil {
			fieldAliasMap[tableID] = make(map[string]string)
		}

		fieldAliasMap[tableID][queryAlias] = fieldPath
	}

	logger.Infof("getFieldAliasMap: field alias map generated, bk_tenant_id->[%s], table_count->[%d], alias_record_count->[%d]", bkTenantId, len(fieldAliasMap), len(aliasRecords))
	return fieldAliasMap, nil
}

func resultTableDataLabel(dataLabel *string) string {
	if dataLabel == nil {
		return ""
	}
	return *dataLabel
}

// composeTenantRedisKey 在多租户模式下为 redis key 补充租户ID后缀
func composeTenantRedisKey(redisKey, bkTenantId string) string {
	if cfg.EnableMultiTenantMode {
		return fmt.Sprintf("%s|%s", redisKey, bkTenantId)
	}
	return redisKey
}

func normalizeResultTableLabels(tableId string, labels json.RawMessage) map[string]any {
	if len(labels) == 0 {
		return map[string]any{}
	}

	labelsStr := strings.TrimSpace(string(labels))
	if labelsStr == "" || labelsStr == "null" {
		return map[string]any{}
	}

	var parsed any
	if err := json.Unmarshal([]byte(labelsStr), &parsed); err != nil {
		logger.Errorf("normalizeResultTableLabels: unmarshal labels failed, table_id [%s], labels [%s], err [%s]", tableId, labelsStr, err)
		return map[string]any{}
	}

	labelsMap, ok := parsed.(map[string]any)
	if !ok {
		logger.Errorf("normalizeResultTableLabels: labels is not object, table_id [%s], labels [%s]", tableId, labelsStr)
		return map[string]any{}
	}
	return labelsMap
}

type recordRuleTableIdDetailRow struct {
	TableId      string `gorm:"column:table_id"`
	VmClusterId  int    `gorm:"column:vm_cluster_id"`
	DstVmTableId string `gorm:"column:dst_vm_table_id"`
	RuleMetrics  string `gorm:"column:rule_metrics"`
}

func getTableDetailMetricNum(fields any) int {
	switch typed := fields.(type) {
	case []string:
		return len(typed)
	case []any:
		return len(typed)
	default:
		return 0
	}
}

func parseRecordRuleMetricValues(ruleMetrics string) ([]string, error) {
	ruleMetrics = strings.TrimSpace(ruleMetrics)
	if ruleMetrics == "" || ruleMetrics == "null" {
		return []string{}, nil
	}

	decoder := json.NewDecoder(strings.NewReader(ruleMetrics))
	token, err := decoder.Token()
	if err != nil {
		return nil, err
	}

	delim, ok := token.(json.Delim)
	if !ok || delim != '{' {
		return nil, errors.Errorf("rule_metrics must be a json object")
	}

	metrics := make([]string, 0)
	for decoder.More() {
		if _, err := decoder.Token(); err != nil {
			return nil, err
		}

		var metricName string
		if err := decoder.Decode(&metricName); err != nil {
			return nil, err
		}
		metrics = append(metrics, metricName)
	}

	if _, err := decoder.Token(); err != nil {
		return nil, err
	}
	return metrics, nil
}

// composeRecordRuleTableIdDetail 使用租户刷新入口预加载的 ClusterInfo 组装 RecordRule。
// 引用的集群缺失或不是 VM 时仍保留规则路由，只让兼容字段 storage_name 为空。
func (s *SpacePusher) composeRecordRuleTableIdDetail(
	bkTenantId string, clusters *routeDetailClusters, tableIDs []string,
) (map[string]map[string]any, error) {
	logger.Infof("composeRecordRuleTableIdDetail:start to compose record rule table detail, bk_tenant_id [%s]", bkTenantId)

	db := mysql.GetDBSession().DB
	var recordRuleList []recordRuleTableIdDetailRow
	batches := chunkResultTableIDs(tableIDs)
	if len(tableIDs) == 0 {
		batches = [][]string{nil}
	}
	for _, batch := range batches {
		query := db.Table(recordrule.RecordRule{}.TableName()).Select("table_id, vm_cluster_id, dst_vm_table_id, rule_metrics").Where("bk_tenant_id = ?", bkTenantId)
		if len(batch) > 0 {
			query = query.Where("table_id IN (?)", batch)
		}
		var rows []recordRuleTableIdDetailRow
		if err := query.Scan(&rows).Error; err != nil {
			return nil, err
		}
		recordRuleList = append(recordRuleList, rows...)
	}
	clusterIDs := make([]uint, 0, len(recordRuleList))
	for _, rule := range recordRuleList {
		clusterIDs = append(clusterIDs, uint(rule.VmClusterId))
	}
	if err := clusters.load(clusterIDs); err != nil {
		return nil, err
	}

	tableIdDetail := make(map[string]map[string]any, len(recordRuleList))
	for _, recordRule := range recordRuleList {
		fields, err := parseRecordRuleMetricValues(recordRule.RuleMetrics)
		if err != nil {
			return nil, err
		}
		storageName := ""
		if recordRule.VmClusterId > 0 {
			if cluster, exists := clusters.values[uint(recordRule.VmClusterId)]; exists && cluster.ClusterType == models.StorageTypeVM {
				storageName = cluster.ClusterName
			}
		}

		tableIdDetail[recordRule.TableId] = map[string]any{
			"vm_rt":            recordRule.DstVmTableId,
			"storage_id":       recordRule.VmClusterId,
			"cluster_name":     "",
			"storage_name":     storageName,
			"db":               "",
			"measurement":      "",
			"tags_key":         []string{},
			"fields":           fields,
			"measurement_type": models.MeasurementTypeBkSplit,
			"bcs_cluster_id":   "",
			"data_label":       "",
			"labels":           map[string]any{},
			"storage_type":     models.StorageTypeVM,
			"bk_data_id":       nil,
		}
	}

	return tableIdDetail, nil
}

// getTableInfoForAccessVMRecord 仅从 AccessVMRecord 组装指标查询路由。
// 同时兼容 default_storage 为 influxdb 的结果表；ClusterInfo 由租户刷新入口预加载。
func (s *SpacePusher) getTableInfoForAccessVMRecord(
	bkTenantId string,
	tableIdList []string,
	clusters *routeDetailClusters,
) (map[string]map[string]any, error) {
	logger.Debugf("get table info from access vm records, table_id_list->[%v]", tableIdList)
	if len(tableIdList) == 0 {
		return map[string]map[string]any{}, nil
	}

	db := mysql.GetDBSession().DB
	var vmRecordList []storage.AccessVMRecord
	if err := storage.NewAccessVMRecordQuerySet(db).
		Select(
			storage.AccessVMRecordDBSchema.ResultTableId,
			storage.AccessVMRecordDBSchema.VmClusterId,
			storage.AccessVMRecordDBSchema.VmResultTableId,
		).
		BkTenantIdEq(bkTenantId).
		ResultTableIdIn(tableIdList...).
		All(&vmRecordList); err != nil {
		return nil, err
	}

	clusterIDs := make([]uint, 0, len(vmRecordList))
	for _, record := range vmRecordList {
		clusterIDs = append(clusterIDs, record.VmClusterId)
	}
	if err := clusters.load(clusterIDs); err != nil {
		return nil, err
	}

	vmTableIDSet := make(map[string]struct{})
	for _, record := range vmRecordList {
		if record.ResultTableId != "" {
			vmTableIDSet[record.ResultTableId] = struct{}{}
		}
	}
	var rtCmdbLevelOptionList []resulttable.ResultTableOption
	vmTableIDs := sortedTableIDSet(vmTableIDSet)
	if len(vmTableIDs) > 0 {
		if err := resulttable.NewResultTableOptionQuerySet(db).
			Select(resulttable.ResultTableOptionDBSchema.TableID, resulttable.ResultTableOptionDBSchema.Value).
			BkTenantIdEq(bkTenantId).
			NameEq(models.CmdbLevelVmrt).
			TableIDIn(vmTableIDs...).
			All(&rtCmdbLevelOptionList); err != nil {
			logger.Errorf("getTableInfoForAccessVMRecord: get cmdb level vm rt option error:%s", err.Error())
		}
	}

	cmdbLevelVmrtMap := make(map[string]string)
	for _, option := range rtCmdbLevelOptionList {
		cmdbLevelVmrtMap[option.TableID] = option.Value
	}

	tableIdInfo := make(map[string]map[string]any, len(vmRecordList))
	for _, record := range vmRecordList {
		storageName := ""
		if cluster, exists := clusters.values[record.VmClusterId]; exists && cluster.ClusterType == models.StorageTypeVM {
			storageName = cluster.ClusterName
		}
		cmdbLevelVmrt := cmdbLevelVmrtMap[record.ResultTableId]
		if cmdbLevelVmrt != "" {
			logger.Infof("getTableInfoForAccessVMRecord: found cmdb_level_vm_rt for table_id %s, value: %s", record.ResultTableId, cmdbLevelVmrt)
		}
		tableIdInfo[record.ResultTableId] = map[string]any{
			"vm_rt":            record.VmResultTableId,
			"storage_name":     storageName,
			"storage_id":       record.VmClusterId,
			"cmdb_level_vm_rt": cmdbLevelVmrt,
			"cluster_name":     "",
			"db":               "",
			"measurement":      "",
			"tags_key":         []string{},
			"storage_type":     models.StorageTypeVM,
		}
	}
	return tableIdInfo, nil
}

// 通过结果表Id, 获取对应的 option 配置, 通过 option 转到到 measurement 类型
func (s *SpacePusher) getMeasurementTypeByTableId(bkTenantId string, tableIdList []string, tableList []resulttable.ResultTable, tableDataIdMap map[string]uint) (map[string]string, error) {
	if len(tableIdList) == 0 {
		return make(map[string]string), nil
	}
	db := mysql.GetDBSession().DB
	// 过滤对应关系，用以进行判断单指标单表、多指标单表
	var rtoList []resulttable.ResultTableOption
	for _, chunkTableIdList := range slicex.ChunkSlice(tableIdList, 0) {
		var tempList []resulttable.ResultTableOption
		if err := resulttable.NewResultTableOptionQuerySet(db).Select(resulttable.ResultTableOptionDBSchema.TableID, resulttable.ResultTableOptionDBSchema.Value).BkTenantIdEq(bkTenantId).TableIDIn(chunkTableIdList...).NameEq(models.OptionIsSplitMeasurement).All(&tempList); err != nil {
			return nil, err
		}
		rtoList = append(rtoList, tempList...)
	}

	rtoMap := make(map[string]bool)
	for _, rto := range rtoList {
		var value bool
		if err := jsonx.UnmarshalString(rto.Value, &value); err != nil {
			return nil, err
		}
		rtoMap[rto.TableID] = value
	}

	var bkDataIdList []uint
	for _, bkDataId := range tableDataIdMap {
		bkDataIdList = append(bkDataIdList, bkDataId)
	}
	bkDataIdList = slicex.RemoveDuplicate(&bkDataIdList)
	// 过滤数据源对应的 etl_config
	dataIdEtlMap := make(map[uint]string)
	var dsList []resulttable.DataSource
	if len(bkDataIdList) != 0 {
		if err := resulttable.NewDataSourceQuerySet(db).Select(resulttable.DataSourceDBSchema.BkDataId, resulttable.DataSourceDBSchema.EtlConfig).BkTenantIdEq(bkTenantId).BkDataIdIn(bkDataIdList...).All(&dsList); err != nil {
			return nil, err
		}
	}
	for _, ds := range dsList {
		dataIdEtlMap[ds.BkDataId] = ds.EtlConfig
	}

	// 获取到对应的类型
	measurementTypeMap := make(map[string]string)
	tableIdCutterMap, err := NewResultTableSvc(nil).GetTableIdCutter(
		bkTenantId, tableIdList, tableDataIdMap,
	)
	if err != nil {
		return nil, err
	}
	for _, table := range tableList {
		bkDataId := tableDataIdMap[table.TableId]
		etlConfig := dataIdEtlMap[bkDataId]
		// 获取是否禁用指标切分模式
		isDisableMetricCutter := tableIdCutterMap[table.TableId]
		measurementTypeMap[table.TableId] = s.getMeasurementType(table.SchemaType, rtoMap[table.TableId], isDisableMetricCutter, etlConfig)
	}
	return measurementTypeMap, nil
}

// 获取表类型
func (s *SpacePusher) getMeasurementType(schemaType string, isSplitMeasurement, isDisableMetricCutter bool, etlConfig string) string {
	// - 当 schema_type 为 fixed 时，为多指标单表
	if schemaType == models.ResultTableSchemaTypeFixed {
		return models.MeasurementTypeBkTraditional
	}
	// - 当 schema_type 为 free 时，
	if schemaType == models.ResultTableSchemaTypeFree {
		// - 如果 is_split_measurement 为 True, 则为单指标单表
		if isSplitMeasurement {
			return models.MeasurementTypeBkSplit
		}
		// - is_split_measurement 为 False
		// - 如果etl_config 不为`bk_standard_v2_time_series`
		if etlConfig != models.ETLConfigTypeBkStandardV2TimeSeries {
			return models.MeasurementTypeBkExporter
		}
		// - etl_config 为`bk_standard_v2_time_series`，
		// - 如果 is_disable_metric_cutter 为 False，则为固定 metric_name，metric_value
		if !isDisableMetricCutter {
			return models.MeasurementTypeBkExporter
		}
		// - 否则为自定义多指标单表
		return models.MeasurementTypeBkStandardV2TimeSeries

	}
	return models.MeasurementTypeBkTraditional
}

// 组装结果表对应的指标数据
func (s *SpacePusher) composeTableIdFields(bkTenantId string, tableIds []string) (map[string][]string, error) {
	if len(tableIds) == 0 {
		return make(map[string][]string), nil
	}

	db := mysql.GetDBSession().DB

	// 分批配置
	queryConfig := GetDefaultRTFBatchConfig()

	// 分批查询 ResultTableField,降低DB压力
	var rtfList []resulttable.ResultTableField

	logger.Infof("composeTableIdFields: Starting batch query for ResultTableField records, target tables: %d, batch size: %d records per batch",
		len(tableIds), queryConfig.BatchSize)

	// 记录查询开始时间
	startTime := time.Now()
	var lastID uint
	batchNum := 1
	totalRecords := 0

	for {
		logger.Infof("composeTableIdFields: Querying ResultTableField batch %d, after id: %d, limit: %d", batchNum, lastID, queryConfig.BatchSize)

		// 执行当前批次的查询，按主键继续读取下一批
		var batchRtfList []resulttable.ResultTableField
		query := resulttable.NewResultTableFieldQuerySet(db).
			Select(resulttable.ResultTableFieldDBSchema.Id, resulttable.ResultTableFieldDBSchema.TableID, resulttable.ResultTableFieldDBSchema.FieldName).
			TagEq(models.ResultTableFieldTagMetric).
			TableIDIn(tableIds...).
			BkTenantIdEq(bkTenantId).
			IdGt(lastID).
			OrderAscById().
			Limit(queryConfig.BatchSize)

		if err := query.All(&batchRtfList); err != nil {
			logger.Errorf("composeTableIdFields: Failed to query ResultTableField batch %d (after id: %d): %v", batchNum, lastID, err)
			return nil, err
		}

		// 如果当前批次没有数据，说明已经查询完毕
		if len(batchRtfList) == 0 {
			logger.Infof("composeTableIdFields: No more ResultTableField records found, batch query completed")
			break
		}

		// 合并当前批次的结果
		rtfList = append(rtfList, batchRtfList...)
		totalRecords += len(batchRtfList)

		logger.Infof("composeTableIdFields: Completed ResultTableField batch %d, retrieved %d records, total so far: %d",
			batchNum, len(batchRtfList), totalRecords)

		// 如果当前批次的记录数少于批次大小，说明这是最后一批
		if len(batchRtfList) < queryConfig.BatchSize {
			logger.Infof("composeTableIdFields: Last batch detected (records: %d < batch_size: %d), query completed", len(batchRtfList), queryConfig.BatchSize)
			break
		}

		// 准备下一批次
		lastID = batchRtfList[len(batchRtfList)-1].Id
		batchNum++

		// 批次间延迟
		time.Sleep(queryConfig.BatchDelay)
	}

	queryDuration := time.Since(startTime)
	logger.Infof("composeTableIdFields:: ResultTableField batch query completed, total records: %d, batches: %d, duration: %v", totalRecords, batchNum, queryDuration)

	// ========== 构建 tableIdFieldMap（保持原逻辑&数据结构不变）==========
	tableIdFieldMap := make(map[string][]string)
	for _, field := range rtfList {
		if fieldList, ok := tableIdFieldMap[field.TableID]; ok {
			tableIdFieldMap[field.TableID] = append(fieldList, field.FieldName)
		} else {
			tableIdFieldMap[field.TableID] = []string{field.FieldName}
		}
	}

	// 根据 option 过滤是否有开启黑名单，如果开启黑名单，则指标会有过期时间
	var rtoList []resulttable.ResultTableOption
	if err := resulttable.NewResultTableOptionQuerySet(db).
		Select(resulttable.ResultTableOptionDBSchema.TableID).
		BkTenantIdEq(bkTenantId).
		TableIDIn(tableIds...).
		NameEq(models.OptionEnableFieldBlackList).
		ValueEq("false").
		All(&rtoList); err != nil {
		return nil, err
	}

	var whiteTableIdList []string
	for _, o := range rtoList {
		whiteTableIdList = append(whiteTableIdList, o.TableID)
	}
	whiteTableIdList = slicex.RemoveDuplicate(&whiteTableIdList)
	// 剩余的结果表，需要判断是否时序的，然后根据过期时间过滤数据

	logger.Infof("white table_id list: %v", whiteTableIdList)

	tableIdList := slicex.StringSet2List(slicex.StringList2Set(tableIds).Difference(slicex.StringList2Set(whiteTableIdList)))
	if len(tableIdList) == 0 {
		return make(map[string][]string), nil
	}

	tsInfo, err := s.filterTsInfo(bkTenantId, tableIdList)
	if err != nil {
		return nil, err
	}
	// 组装结果表对应的指标数据
	tableIdMetrics := make(map[string][]string)
	existTableIdList := make(map[string]bool)

	// 如果是自定义指标，优先使用自定义指标的字段信息
	if tsInfo != nil {
		for tableId, groupId := range tsInfo.TableIdTsGroupIdMap {
			if metrics, ok := tsInfo.GroupIdFieldsMap[groupId]; ok {
				tableIdMetrics[tableId] = metrics
			} else {
				tableIdMetrics[tableId] = []string{}
			}
			existTableIdList[tableId] = true
		}
	}

	// 处理非自定义指标
	for tableId, fieldList := range tableIdFieldMap {
		if !existTableIdList[tableId] {
			tableIdMetrics[tableId] = fieldList
		}
	}

	return tableIdMetrics, nil
}

type TsInfo struct {
	TableIdTsGroupIdMap map[string]uint
	GroupIdFieldsMap    map[uint][]string
}

// 根据结果表获取对应的时序数据
// V3 链路（created_from=bkgse）: 严格根据 last_modify_time 过滤
// V4 链路（created_from=bkdata）: 根据 last_modify_time 或 is_active 过滤
func (s *SpacePusher) filterTsInfo(bkTenantId string, tableIds []string) (*TsInfo, error) {
	if len(tableIds) == 0 {
		return nil, nil
	}
	db := mysql.GetDBSession().DB
	var tsGroupList []customreport.TimeSeriesGroup
	if err := customreport.NewTimeSeriesGroupQuerySet(db).BkTenantIdEq(bkTenantId).TableIDIn(tableIds...).All(&tsGroupList); err != nil {
		return nil, err
	}
	if len(tsGroupList) == 0 {
		return nil, nil
	}

	var tsGroupIdList []uint
	TableIdTsGroupIdMap := make(map[string]uint)
	groupIdDataIdMap := make(map[uint]uint)
	for _, group := range tsGroupList {
		tsGroupIdList = append(tsGroupIdList, group.TimeSeriesGroupID)
		TableIdTsGroupIdMap[group.TableID] = group.TimeSeriesGroupID
		groupIdDataIdMap[group.TimeSeriesGroupID] = group.BkDataID
	}

	// 查询 DataSource 获取 created_from，用于区分 V3/V4 链路
	var dataIdList []uint
	for _, dataId := range groupIdDataIdMap {
		dataIdList = append(dataIdList, dataId)
	}
	dataIdList = slicex.RemoveDuplicate(&dataIdList)

	dataIdCreatedFromMap := make(map[uint]string)
	if len(dataIdList) > 0 {
		var dsList []resulttable.DataSource
		if err := resulttable.NewDataSourceQuerySet(db).
			Select(resulttable.DataSourceDBSchema.BkDataId, resulttable.DataSourceDBSchema.CreatedFrom).
			BkDataIdIn(dataIdList...).
			All(&dsList); err != nil {
			return nil, err
		}
		for _, ds := range dsList {
			dataIdCreatedFromMap[ds.BkDataId] = ds.CreatedFrom
		}
	}

	// 按 V3/V4 链路分组 tsGroupId
	var v3GroupIdList, v4GroupIdList []uint
	for _, groupId := range tsGroupIdList {
		dataId := groupIdDataIdMap[groupId]
		createdFrom := dataIdCreatedFromMap[dataId]
		if createdFrom == common.DataIdFromBkData {
			v4GroupIdList = append(v4GroupIdList, groupId)
		} else {
			v3GroupIdList = append(v3GroupIdList, groupId)
		}
	}

	logger.Infof("filterTsInfo: group classification, v3(bkgse) groups: %d, v4(bkdata) groups: %d",
		len(v3GroupIdList), len(v4GroupIdList))

	beginTime := time.Now().UTC().Add(-time.Duration(cfg.GlobalTimeSeriesMetricExpiredSeconds) * time.Second)

	var tsmList []customreport.TimeSeriesMetric

	// V3 链路: 严格根据 last_modify_time 过滤
	if len(v3GroupIdList) > 0 {
		v3Metrics, err := s.batchQueryTsMetrics(db, v3GroupIdList, "last_modify_time", beginTime)
		if err != nil {
			return nil, err
		}
		tsmList = append(tsmList, v3Metrics...)
	}

	// V4 链路: 根据 last_modify_time 或 is_active 过滤
	if len(v4GroupIdList) > 0 {
		v4Metrics, err := s.batchQueryTsMetrics(db, v4GroupIdList, "last_modify_time_or_is_active", beginTime)
		if err != nil {
			return nil, err
		}
		tsmList = append(tsmList, v4Metrics...)
	}

	groupIdFieldsMap := make(map[uint][]string)
	for _, metric := range tsmList {
		if fieldList, ok := groupIdFieldsMap[metric.GroupID]; ok {
			groupIdFieldsMap[metric.GroupID] = append(fieldList, metric.FieldName)
		} else {
			groupIdFieldsMap[metric.GroupID] = []string{metric.FieldName}
		}
	}

	return &TsInfo{
		TableIdTsGroupIdMap: TableIdTsGroupIdMap,
		GroupIdFieldsMap:    groupIdFieldsMap,
	}, nil
}

// batchQueryTsMetrics 分批查询 TimeSeriesMetric
// filterMode: "last_modify_time" 仅按时间过滤, "last_modify_time_or_is_active" 按时间或活跃状态过滤
func (s *SpacePusher) batchQueryTsMetrics(db *gorm.DB, groupIdList []uint, filterMode string, beginTime time.Time) ([]customreport.TimeSeriesMetric, error) {
	if len(groupIdList) == 0 {
		return nil, nil
	}

	queryConfig := GetDefaultRTFBatchConfig()

	logger.Infof("batchQueryTsMetrics: Starting batch query, target groups: %d, batch size: %d, filter_mode: %s",
		len(groupIdList), queryConfig.BatchSize, filterMode)

	var tsmList []customreport.TimeSeriesMetric
	startTime := time.Now()
	offset := 0
	batchNum := 1
	totalRecords := 0

	for {
		logger.Infof("batchQueryTsMetrics: Querying batch %d, offset: %d, limit: %d, filter_mode: %s",
			batchNum, offset, queryConfig.BatchSize, filterMode)

		var batchTsmList []customreport.TimeSeriesMetric

		switch filterMode {
		case "last_modify_time_or_is_active":
			// V4 链路: last_modify_time >= beginTime OR is_active = true
			if err := db.Table("metadata_timeseriesmetric").
				Select("field_name, group_id").
				Where("group_id IN (?)", groupIdList).
				Where("(last_modify_time >= ? OR is_active = ?)", beginTime, true).
				Limit(queryConfig.BatchSize).
				Offset(offset).
				Find(&batchTsmList).Error; err != nil {
				logger.Errorf("batchQueryTsMetrics: Failed to query batch %d (offset: %d, mode: %s): %v", batchNum, offset, filterMode, err)
				return nil, err
			}
		default:
			// V3 链路: 严格根据 last_modify_time 过滤
			query := customreport.NewTimeSeriesMetricQuerySet(db).
				Select(customreport.TimeSeriesMetricDBSchema.FieldName, customreport.TimeSeriesMetricDBSchema.GroupID).
				GroupIDIn(groupIdList...).
				LastModifyTimeGte(beginTime).
				Limit(queryConfig.BatchSize).
				Offset(offset)
			if err := query.All(&batchTsmList); err != nil {
				logger.Errorf("batchQueryTsMetrics: Failed to query batch %d (offset: %d, mode: %s): %v", batchNum, offset, filterMode, err)
				return nil, err
			}
		}

		if len(batchTsmList) == 0 {
			logger.Infof("batchQueryTsMetrics: No more records found, batch query completed (mode: %s)", filterMode)
			break
		}

		tsmList = append(tsmList, batchTsmList...)
		totalRecords += len(batchTsmList)

		logger.Infof("batchQueryTsMetrics: Completed batch %d, retrieved %d records, total so far: %d (mode: %s)",
			batchNum, len(batchTsmList), totalRecords, filterMode)

		if len(batchTsmList) < queryConfig.BatchSize {
			logger.Infof("batchQueryTsMetrics: Last batch detected (records: %d < batch_size: %d), query completed (mode: %s)",
				len(batchTsmList), queryConfig.BatchSize, filterMode)
			break
		}

		offset += queryConfig.BatchSize
		batchNum++

		time.Sleep(queryConfig.BatchDelay)
	}

	queryDuration := time.Since(startTime)
	logger.Infof("batchQueryTsMetrics: Batch query completed, total records: %d, batches: %d, duration: %v, filter_mode: %s",
		totalRecords, batchNum, queryDuration, filterMode)

	return tsmList, nil
}

// getTableIdClusterId 根据已加载的 table_id -> data_id 映射获取结果表对应的集群 ID。
// BCS 集群和 binding_bcs_cluster_id 仍在当前批次查询，只复用 DataSourceResultTable 结果。
func (s *SpacePusher) getTableIdClusterId(
	bkTenantId string,
	tableIds []string,
	tableIdDataIdMap map[string]uint,
) (map[string]string, error) {
	if len(tableIds) == 0 {
		return make(map[string]string), nil
	}
	db := mysql.GetDBSession().DB

	// 根据 BCS 集群使用的数据源 ID，获取结果表与集群的映射关系。
	var dataIds []uint
	for _, tableId := range tableIds {
		if dataId, ok := tableIdDataIdMap[tableId]; ok {
			dataIds = append(dataIds, dataId)
		}
	}
	dataIds = slicex.RemoveDuplicate(&dataIds)
	var clusterListA []bcs.BCSClusterInfo
	var clusterListB []bcs.BCSClusterInfo
	if len(dataIds) > 0 {
		// 过滤到集群的数据源，仅包含两类，集群内置和集群自定义，已删除状态但是允许访问历史数据的集群依然进行推送
		qs := bcs.NewBCSClusterInfoQuerySet(db)
		if err := qs.Select(bcs.BCSClusterInfoDBSchema.K8sMetricDataID, bcs.BCSClusterInfoDBSchema.ClusterID).BkTenantIdEq(bkTenantId).K8sMetricDataIDIn(dataIds...).All(&clusterListA); err != nil {
			return nil, err
		}
		if err := qs.Select(bcs.BCSClusterInfoDBSchema.CustomMetricDataID, bcs.BCSClusterInfoDBSchema.ClusterID).BkTenantIdEq(bkTenantId).CustomMetricDataIDIn(dataIds...).All(&clusterListB); err != nil {
			return nil, err
		}
	}

	// 组装数据源 ID 到集群 ID 的映射
	dataIdClusterIdMap := make(map[uint]string)
	for _, c := range clusterListA {
		dataIdClusterIdMap[c.K8sMetricDataID] = c.ClusterID
	}
	for _, c := range clusterListB {
		dataIdClusterIdMap[c.CustomMetricDataID] = c.ClusterID
	}
	// 组装结果表到集群的信息
	tableIdClusterIdMap := make(map[string]string)
	for _, tableId := range tableIds {
		if dataId, ok := tableIdDataIdMap[tableId]; ok {
			tableIdClusterIdMap[tableId] = dataIdClusterIdMap[dataId]
		}
	}

	// 补充特殊配置，ResultTableOption中的binding_bcs_cluster_id
	var rtoList []resulttable.ResultTableOption
	if err := resulttable.NewResultTableOptionQuerySet(db).Select(resulttable.ResultTableOptionDBSchema.TableID, resulttable.ResultTableOptionDBSchema.Value).BkTenantIdEq(bkTenantId).TableIDIn(tableIds...).NameEq(models.BindingBcsClusterId).All(&rtoList); err != nil {
		return nil, err
	}
	for _, rto := range rtoList {
		if rto.Value == "" {
			continue
		}
		tableIdClusterIdMap[rto.TableID] = rto.Value
	}

	return tableIdClusterIdMap, nil
}

// PushBkAppToSpace  推送 bk_app_code 对应的 space 关联
func (s *SpacePusher) PushBkAppToSpace() (err error) {
	var appSpaces space.BkAppSpaces

	defer func() {
		if err != nil {
			logger.Errorf("PushBkAppToSpace error: %s", err.Error())
			return
		}

		logger.Infof("PushBkAppToSpace success")
	}()

	db := mysql.GetDBSession().DB
	if db == nil {
		return err
	}

	res := db.Find(&appSpaces)
	if res.Error != nil {
		err = res.Error
		return err
	}

	client := redis.GetStorageRedisInstance()
	key := cfg.BkAppToSpaceKey
	for field, value := range appSpaces.HashData() {
		// 多租户模式下，需要加上租户ID后缀
		if cfg.EnableMultiTenantMode {
			newValue := make([]string, 0)
			for _, spaceUID := range value {

				// 如果 spaceUID 为 *，则表示所有空间
				if spaceUID == "*" {
					newValue = append(newValue, spaceUID)
					continue
				}

				bkTenantId, err := tenant.GetTenantIdBySpaceUID(spaceUID)
				if err != nil {
					logger.Errorf("PushBkAppToSpace:get tenant id by space uid failed, space_uid [%s], err: %s", spaceUID, err)
					return err
				}
				newValue = append(newValue, fmt.Sprintf("%s|%s", spaceUID, bkTenantId))
			}
			value = newValue
		}

		valueStr, jsonErr := jsonx.MarshalString(value)
		if err != nil {
			logger.Errorf("%+v jsonMarshalString error %s", value, jsonErr)
			continue
		}
		_, err = client.HSetWithCompareAndPublish(key, field, valueStr, cfg.BkAppToSpaceChannelKey, field)
		if err != nil {
			return err
		}
	}

	return err
}

const maxSpaceRouteCASRetries = 3

func (s *SpacePusher) hasPreloadedDependencies() bool {
	return s.clusterDataIDs != nil ||
		s.bkciBizTableIDs != nil ||
		s.spacesByUID != nil ||
		s.logTables != nil ||
		s.bkciLevelTables != nil ||
		s.bkciAliases != nil ||
		s.bkciCrossTables != nil ||
		s.bkciProjectTables != nil
}

// PushSpaceTableIds 推送空间及对应的结果表和过滤条件。
// 若调用方已提前查库预取 prefetchedSpaceTableIdValues 或预加载了 SpacePusher 依赖，
// 应在查库前先快照摘要并调用 PushSpaceTableIdsWithDigest；此处仅在无外部预取/预加载数据时
// 才在 CAS 冲突后自动重试，避免用旧快照重取最新摘要并覆盖并发写入。
func (s *SpacePusher) PushSpaceTableIds(bkTenantId, spaceType, spaceId string, prefetchedSpaceTableIdValues SpaceTableIdValues) error {
	redisField := SpaceToResultTableRedisKey(bkTenantId, spaceType, spaceId)
	client := redis.GetStorageRedisInstance()
	maxAttempts := maxSpaceRouteCASRetries
	if len(prefetchedSpaceTableIdValues) > 0 || s.hasPreloadedDependencies() {
		maxAttempts = 1
	}
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		digests, err := client.HGetSHA1Hex(cfg.SpaceToResultTableKey, redisField)
		if err != nil {
			return errors.Wrapf(err, "PushSpaceTableIds: snapshot digest failed, space_type [%s], space_id [%s]", spaceType, spaceId)
		}
		err = s.PushSpaceTableIdsWithDigest(bkTenantId, spaceType, spaceId, prefetchedSpaceTableIdValues, digests[redisField])
		if !errors.Is(err, redis.ErrHashFieldVersionConflict) {
			return err
		}
		if attempt < maxAttempts {
			logger.Warnf(
				"PushSpaceTableIds: space_to_result_table CAS conflict, retry [%d/%d], space_type [%s], space_id [%s]",
				attempt, maxAttempts, spaceType, spaceId,
			)
		}
	}
	return redis.ErrHashFieldVersionConflict
}

// PushSpaceTableIdsWithDigest 使用调用方在查库前捕获的摘要快照执行空间路由 CAS 写入。
// 当发生并发冲突时返回 redis.ErrHashFieldVersionConflict，由调用方丢弃旧快照并重新查库组装。
func (s *SpacePusher) PushSpaceTableIdsWithDigest(
	bkTenantId, spaceType, spaceId string,
	prefetchedSpaceTableIdValues SpaceTableIdValues,
	expectedDigest string,
) error {
	isSuccess := false
	var err error
	logger.Infof("PushSpaceTableIds:start to push space table_id data, space_type [%s], space_id [%s]", spaceType, spaceId)
	switch spaceType {
	case models.SpaceTypeBKCC:
		isSuccess, err = s.pushBkccSpaceTableIdsWithDigest(bkTenantId, spaceType, spaceId, prefetchedSpaceTableIdValues, &expectedDigest)
		if err != nil {
			logger.Errorf("PushSpaceTableIds:push bkcc space table_id data failed, space_type [%s], space_id [%s], err: %v", spaceType, spaceId, err)
			return err
		}
		logger.Infof("PushSpaceTableIds:push bkcc space table_id data success, space_type [%s], space_id [%s]", spaceType, spaceId)
	case models.SpaceTypeBKCI:
		// 开启容器服务，则需要处理集群+业务+构建机+其它(在当前空间下创建的插件、自定义上报等)
		isSuccess, err = s.pushBkciSpaceTableIdsWithDigest(bkTenantId, spaceType, spaceId, prefetchedSpaceTableIdValues, &expectedDigest)
		if err != nil {
			logger.Errorf("PushSpaceTableIds:push bkci space table_id data failed, space_type [%s], space_id [%s], err: %v", spaceType, spaceId, err)
			return err
		}
		logger.Infof("PushSpaceTableIds:push bkci space table_id data success, space_type [%s], space_id [%s]", spaceType, spaceId)
	case models.SpaceTypeBKSAAS:
		isSuccess, err = s.pushBksaasSpaceTableIdsWithDigest(bkTenantId, spaceType, spaceId, prefetchedSpaceTableIdValues, &expectedDigest)
		if err != nil {
			logger.Errorf("PushSpaceTableIds:push bksaas space table_id data failed, space_type [%s], space_id [%s], err: %v", spaceType, spaceId, err)
			return err
		}
		logger.Infof("PushSpaceTableIds:push bksaas space table_id data success, space_type [%s], space_id [%s]", spaceType, spaceId)
	default:
		logger.Errorf("PushSpaceTableIds:push space table_id data failed, space_type [%s], space_id [%s], err: %v", spaceType, spaceId, err)
		return nil
	}
	logger.Infof("PushSpaceTableIds:push space table_id data successfully, space_type [%s], space_id [%s],is_success [%v]", spaceType, spaceId, isSuccess)

	return nil
}

func (s *SpacePusher) writeSpaceTableIds(
	bkTenantId, spaceType, spaceId string,
	values SpaceTableIdValues,
	expectedDigest *string,
) (bool, error) {
	if len(values) == 0 {
		return false, nil
	}
	redisKey := SpaceToResultTableRedisKey(bkTenantId, spaceType, spaceId)
	client := redis.GetStorageRedisInstance()
	valuesStr, err := jsonx.MarshalString(values)
	if err != nil {
		return false, errors.Wrapf(err, "writeSpaceTableIds: marshal space [%s] values failed", redisKey)
	}
	key := cfg.SpaceToResultTableKey
	logger.Debugf(
		"writeSpaceTableIds: start to push_and_publish_space_router_info, key [%s], redisKey [%s], values [%v], channelName [%s], channelKey [%s]",
		key, redisKey, valuesStr, cfg.SpaceToResultTableChannel, redisKey,
	)
	var isSuccess bool
	if expectedDigest != nil {
		isSuccess, err = client.HSetWithCASAndPublish(key, redisKey, *expectedDigest, valuesStr, cfg.SpaceToResultTableChannel, redisKey)
	} else {
		isSuccess, err = client.HSetWithCompareAndPublish(key, redisKey, valuesStr, cfg.SpaceToResultTableChannel, redisKey)
	}
	if err != nil {
		if errors.Is(err, redis.ErrHashFieldVersionConflict) {
			return false, err
		}
		return false, errors.Wrapf(err, "writeSpaceTableIds: push space [%s] value [%v] failed", redisKey, valuesStr)
	}
	logger.Infof(
		"writeSpaceTableIds: push_and_publish_space_router_info, key [%s], redisKey [%s], isSuccess [%t]",
		key, redisKey, isSuccess,
	)
	return isSuccess, nil
}

// composeValue 组装数据
func (s *SpacePusher) composeValue(values *map[string]map[string]any, composedData *map[string]map[string]any) {
	if composedData != nil && len(*composedData) != 0 {
		for tid, val := range *composedData {
			(*values)[tid] = val
		}
	}
}

// 推送 bkcc 类型空间数据
func (s *SpacePusher) pushBkccSpaceTableIds(bkTenantId, spaceType, spaceId string, prefetchedSpaceTableIdValues SpaceTableIdValues) (bool, error) {
	return s.pushBkccSpaceTableIdsWithDigest(bkTenantId, spaceType, spaceId, prefetchedSpaceTableIdValues, nil)
}

func (s *SpacePusher) pushBkccSpaceTableIdsWithDigest(bkTenantId, spaceType, spaceId string, prefetchedSpaceTableIdValues SpaceTableIdValues, expectedDigest *string) (bool, error) {
	logger.Infof("pushBkccSpaceTableIds:start to push bkcc space table_id, space_type [%s], space_id [%s]", spaceType, spaceId)
	// 组装基础数据,需要filters
	values, errMetric := s.composeData(bkTenantId, spaceType, spaceId, nil, nil, nil)
	if errMetric != nil {
		return false, errors.Wrapf(errMetric, "pushBkccSpaceTableIds:compose space table_id data failed, space_type [%s], space_id [%s]", spaceType, spaceId)
	}
	// 如果为空，则初始化一次
	if values == nil {
		values = make(map[string]map[string]any)
	}

	// 追加es空间路由表,不需要filters
	esValues, errEs := s.ComposeEsTableIds(spaceType, spaceId)
	if errEs != nil {
		return false, errors.Wrapf(errEs, "pushBkccSpaceTableIds:compose es space table_id data failed, space_type [%s], space_id [%s]", spaceType, spaceId)
	}
	s.composeValue(&values, &esValues)

	// 追加Doris空间路由表,不需要filters
	dorisValues, errDoris := s.ComposeDorisTableIds(spaceType, spaceId)
	if errDoris != nil {
		return false, errors.Wrapf(errDoris, "pushBkccSpaceTableIds:compose doris space table_id data failed, space_type [%s], space_id [%s]", spaceType, spaceId)
	}
	s.composeValue(&values, &dorisValues)

	// 追加关联的BKCI相关的ES结果表,不需要filters
	esBkciValues, errEsBkci := s.ComposeRelatedBkciTableIds(spaceType, spaceId)
	if errEsBkci != nil {
		return false, errors.Wrapf(errEsBkci, "pushBkccSpaceTableIds:compose es bkci space table_id data failed, space_type [%s], space_id [%s]", spaceType, spaceId)
	}
	logger.Infof("pushBkccSpaceTableIds:compose es bkci space table_id data successfully, space_type [%s], space_id [%s],data->[%v]", spaceType, spaceId, esBkciValues)
	s.composeValue(&values, &esBkciValues)

	// 合并当前空间预取的路由数据，优先级高于普通结果表路由。
	s.composeValue(&values, &prefetchedSpaceTableIdValues)

	isSuccess, err := s.writeSpaceTableIds(bkTenantId, spaceType, spaceId, values, expectedDigest)
	if err != nil {
		return false, err
	}
	logger.Infof("pushBkccSpaceTableIds:push redis space_to_result_table, space_type [%s], space_id [%s] success", spaceType, spaceId)
	return isSuccess, nil
}

// 推送 bcs 类型空间下的关联业务的数据
func (s *SpacePusher) pushBkciSpaceTableIds(bkTenantId, spaceType, spaceId string, prefetchedSpaceTableIdValues SpaceTableIdValues) (bool, error) {
	return s.pushBkciSpaceTableIdsWithDigest(bkTenantId, spaceType, spaceId, prefetchedSpaceTableIdValues, nil)
}

func (s *SpacePusher) pushBkciSpaceTableIdsWithDigest(bkTenantId, spaceType, spaceId string, prefetchedSpaceTableIdValues SpaceTableIdValues, expectedDigest *string) (bool, error) {
	logger.Infof("pushBkciSpaceTableIds: start to push biz of bcs space table_id, space_type [%s], space_id [%s]", spaceType, spaceId)
	values := make(SpaceTableIdValues)
	otherTables, preloaded := s.bkciProjectTables[SpaceRouteKeyWithTenant(bkTenantId, spaceType, spaceId)]
	if !preloaded {
		bizValues, err := s.composeBcsSpaceBizTableIds(spaceType, spaceId)
		if err != nil {
			return false, errors.Wrapf(err, "pushBkciSpaceTableIds: compose bcs space biz table_id data failed, space_type [%s], space_id [%s]", spaceType, spaceId)
		}
		s.composeValue(&values, &bizValues)
		bcsValues, err := s.composeBcsSpaceClusterTableIds(spaceType, spaceId)
		if err != nil {
			return false, errors.Wrapf(err, "pushBkciSpaceTableIds: compose bcs space cluster table_id data failed, space_type [%s], space_id [%s]", spaceType, spaceId)
		}
		s.composeValue(&values, &bcsValues)
	}

	// 追加 bkci 空间级别的结果表
	bkciLevelValues, err := s.composeBkciLevelTableIds(bkTenantId, spaceType, spaceId)
	if err != nil {
		return false, errors.Wrapf(err, "pushBkciSpaceTableIds: compose bcs space bkci level table_id data failed, space_type [%s], space_id [%s]", spaceType, spaceId)
	}
	s.composeValue(&values, &bkciLevelValues)
	// 追加剩余的结果表
	var bkciOtherValues SpaceTableIdValues
	if preloaded {
		bkciOtherValues = s.bkciOtherTableValues(spaceType, spaceId, otherTables)
	} else {
		bkciOtherValues, err = s.composeBkciOtherTableIds(bkTenantId, spaceType, spaceId)
		if err != nil {
			return false, errors.Wrapf(err, "pushBkciSpaceTableIds: compose bcs space bkci other table_id data failed, space_type [%s], space_id [%s]", spaceType, spaceId)
		}
	}
	s.composeValue(&values, &bkciOtherValues)

	// 追加跨空间的结果表
	bkciCrossValues, err := s.composeBkciCrossTableIds(bkTenantId, spaceType, spaceId)
	if err != nil {
		return false, errors.Wrapf(err, "pushBkciSpaceTableIds: compose bcs space bkci cross table_id data failed, space_type [%s], space_id [%s]", spaceType, spaceId)
	}
	s.composeValue(&values, &bkciCrossValues)
	// 追加全空间空间的结果表
	allTypeTableIdValues, err := s.composeAllTypeTableIds(spaceType, spaceId)
	if err != nil {
		return false, errors.Wrapf(err, "pushBkciSpaceTableIds: compose all type table_id data failed, space_type [%s], space_id [%s]", spaceType, spaceId)
	}
	s.composeValue(&values, &allTypeTableIdValues)

	// 追加es空间结果表
	esValues, err := s.ComposeEsTableIds(spaceType, spaceId)
	if err != nil {
		return false, errors.Wrapf(err, "pushBkciSpaceTableIds: compose es space table_id data failed, space_type [%s], space_id [%s]", spaceType, spaceId)
	}
	s.composeValue(&values, &esValues)

	// 追加Doris空间结果表
	dorisValues, err := s.ComposeDorisTableIds(spaceType, spaceId)
	if err != nil {
		return false, errors.Wrapf(err, "pushBkciSpaceTableIds: compose doris space table_id data failed, space_type [%s], space_id [%s]", spaceType, spaceId)
	}
	s.composeValue(&values, &dorisValues)

	// 合并当前空间预取的路由数据，优先级高于普通结果表路由。
	s.composeValue(&values, &prefetchedSpaceTableIdValues)

	// 推送数据
	isSuccess, err := s.writeSpaceTableIds(bkTenantId, spaceType, spaceId, values, expectedDigest)
	if err != nil {
		return false, err
	}
	logger.Infof("push redis space_to_result_table, space_type [%s], space_id [%s] success, isSuccess [%v]", spaceType, spaceId, isSuccess)
	return isSuccess, nil
}

// 推送 bksaas 类型空间下的数据
func (s *SpacePusher) pushBksaasSpaceTableIds(bkTenantId, spaceType, spaceId string, prefetchedSpaceTableIdValues SpaceTableIdValues) (bool, error) {
	return s.pushBksaasSpaceTableIdsWithDigest(bkTenantId, spaceType, spaceId, prefetchedSpaceTableIdValues, nil)
}

func (s *SpacePusher) pushBksaasSpaceTableIdsWithDigest(bkTenantId, spaceType, spaceId string, prefetchedSpaceTableIdValues SpaceTableIdValues, expectedDigest *string) (bool, error) {
	logger.Infof("pushBksaasSpaceTableIds: start to push bksaas space table_id, space_type [%s], space_id [%s]", spaceType, spaceId)
	values, err := s.composeBksaasSpaceClusterTableIds(spaceType, spaceId)
	if err != nil {
		return false, errors.Wrapf(err, "pushBksaasSpaceTableIds: compose bksaas space table_id data failed, space_type [%s], space_id [%s]", spaceType, spaceId)
	}
	logger.Infof("pushBksaasSpaceTableIds: pushBksaasSpaceTableIds values: %v", values)
	if values == nil {
		values = make(map[string]map[string]any)
	}
	bksaasOtherValues, errOther := s.composeBksaasOtherTableIds(bkTenantId, spaceType, spaceId)
	if errOther != nil {
		return false, errors.Wrapf(errOther, "pushBksaasSpaceTableIds: compose bksaas space other table_id data failed, space_type [%s], space_id [%s]", spaceType, spaceId)
	}
	s.composeValue(&values, &bksaasOtherValues)

	// 追加es空间路由表
	esValues, esErr := s.ComposeEsTableIds(spaceType, spaceId)
	if esErr != nil {
		return false, errors.Wrapf(esErr, "pushBksaasSpaceTableIds: compose es space table_id data failed, space_type [%s], space_id [%s]", spaceType, spaceId)
	}
	s.composeValue(&values, &esValues)

	// 追加Doris空间路由表
	dorisValues, errDoris := s.ComposeDorisTableIds(spaceType, spaceId)
	if errDoris != nil {
		return false, errors.Wrapf(errDoris, "pushBksaasSpaceTableIds: compose doris space table_id data failed, space_type [%s], space_id [%s]", spaceType, spaceId)
	}
	s.composeValue(&values, &dorisValues)

	allTypeTableIdValues, allTypeErr := s.composeAllTypeTableIds(spaceType, spaceId)
	if allTypeErr != nil {
		return false, errors.Wrapf(allTypeErr, "pushBksaasSpaceTableIds: compose all type table_id data failed, space_type [%s], space_id [%s]", spaceType, spaceId)
	}
	s.composeValue(&values, &allTypeTableIdValues)

	// 合并当前空间预取的路由数据，优先级高于普通结果表路由。
	s.composeValue(&values, &prefetchedSpaceTableIdValues)

	// 推送数据
	isSuccess, err := s.writeSpaceTableIds(bkTenantId, spaceType, spaceId, values, expectedDigest)
	if err != nil {
		return false, err
	}
	logger.Infof("pushBksaasSpaceTableIds: push redis space_to_result_table, space_type [%s], space_id [%s], isSuccess [%v]", spaceType, spaceId, isSuccess)
	return isSuccess, nil
}

// ComposeRecordRuleTableIdValuesBySpace compose record rule redis values grouped by space.
func (s *SpacePusher) ComposeRecordRuleTableIdValuesBySpace(recordRuleList []recordrule.RecordRule) SpaceTableIdValuesBySpace {
	valuesBySpace := make(SpaceTableIdValuesBySpace)
	for _, recordRuleObj := range recordRuleList {
		key := SpaceRouteKeyWithTenant(recordRuleObj.BkTenantId, recordRuleObj.SpaceType, recordRuleObj.SpaceId)
		if _, ok := valuesBySpace[key]; !ok {
			valuesBySpace[key] = make(SpaceTableIdValues)
		}

		reformattedTableId := reformatTableId(recordRuleObj.TableId)
		valuesBySpace[key][reformattedTableId] = s.composeRecordRuleTableIdValue(recordRuleObj.SpaceType, recordRuleObj.SpaceId, recordRuleObj.TableId)
	}
	return valuesBySpace
}

// ComposeRecordRuleV4TableIdValuesBySpace compose record rule v4 redis values grouped by space.
func (s *SpacePusher) ComposeRecordRuleV4TableIdValuesBySpace(recordRuleList []recordrule.RecordRuleV4) SpaceTableIdValuesBySpace {
	valuesBySpace := make(SpaceTableIdValuesBySpace)
	for _, recordRuleObj := range recordRuleList {
		key := SpaceRouteKeyWithTenant(recordRuleObj.BkTenantId, recordRuleObj.SpaceType, recordRuleObj.SpaceId)
		if _, ok := valuesBySpace[key]; !ok {
			valuesBySpace[key] = make(SpaceTableIdValues)
		}

		reformattedTableId := reformatTableId(recordRuleObj.TableId)
		valuesBySpace[key][reformattedTableId] = s.composeRecordRuleTableIdValue(recordRuleObj.SpaceType, recordRuleObj.SpaceId, recordRuleObj.TableId)
	}
	return valuesBySpace
}

func (s *SpacePusher) composeRecordRuleTableIdValue(spaceType, spaceId, tableId string) map[string]any {
	options := FilterBuildContext{
		SpaceType: spaceType,
		SpaceId:   spaceId,
		TableId:   tableId,
	}
	filters := s.buildFiltersByUsage(options, UsageComposeRecordRuleTableIds)
	return map[string]any{"filters": filters}
}

// ComposeVMShortLinkTableIdValuesBySpace compose vm short link redis values grouped by space.
// 不变式：shortLinkRecords 中所有 record.BkTenantId、spaceList 中所有 sp.BkTenantId 均非空。
func (s *SpacePusher) ComposeVMShortLinkTableIdValuesBySpace(shortLinkRecords []space.VMShortLinkRecord, spaceList []space.Space) SpaceTableIdValuesBySpace {
	valuesBySpace := make(SpaceTableIdValuesBySpace)
	spacesByTypeAndTenant := make(map[string][]space.Space)
	spaceIndex := make(map[string]int, len(spaceList))
	spacesByTenant := make(map[string][]space.Space)
	// 提前构建不同维度的空间索引，后续根据 query_router_config 快速确定全局短链路覆盖范围。
	for i, sp := range spaceList {
		spaceIndex[SpaceRouteKeyWithTenant(sp.BkTenantId, sp.SpaceTypeId, sp.SpaceId)] = i
		key := vmShortLinkGlobalSpaceKey(sp.SpaceTypeId, sp.BkTenantId)
		spacesByTypeAndTenant[key] = append(spacesByTypeAndTenant[key], sp)
		spacesByTenant[sp.BkTenantId] = append(spacesByTenant[sp.BkTenantId], sp)
	}

	for _, record := range shortLinkRecords {
		if record.IsGlobal {
			rules, err := parseVMShortLinkRules(record.QueryRouterConfig, record.SpaceType)
			if err != nil {
				logger.Warnf("skip invalid short link query_router_config, tenant [%s], table [%s]: %v", record.BkTenantId, record.TableId, err)
				continue
			}
			// 归属空间未匹配任何规则时，沿用首条规则的豁免设置。
			first := rules[0]
			if first.SpaceType != models.SpaceTypeAll && first.SpaceType != record.SpaceType {
				if i, ok := spaceIndex[SpaceRouteKeyWithTenant(record.BkTenantId, record.SpaceType, record.SpaceId)]; ok {
					filters := first.filters(spaceList[i], true, true)
					s.addTableRoute(valuesBySpace, record.BkTenantId, record.SpaceType, record.SpaceId, record.TableId, filters)
				}
			}
			// 同一空间的同一表后写覆盖前写，逆序生成使第一条匹配规则优先。
			for i := len(rules) - 1; i >= 0; i-- {
				rule := rules[i]
				for _, sp := range s.getVMShortLinkTargetSpaces(rule, record.BkTenantId, spacesByTypeAndTenant, spacesByTenant) {
					isOwner := sp.SpaceTypeId == record.SpaceType && sp.SpaceId == record.SpaceId
					s.addTableRoute(valuesBySpace, sp.BkTenantId, sp.SpaceTypeId, sp.SpaceId, record.TableId, rule.filters(sp, isOwner, true))
				}
			}
			continue
		}
		s.addTableRoute(valuesBySpace, record.BkTenantId, record.SpaceType, record.SpaceId, record.TableId, nil)
	}
	return valuesBySpace
}

const (
	vmShortLinkFilterKeyBkBizID   = "bk_biz_id"
	vmShortLinkFilterValueSpaceID = "space_id"
	vmShortLinkFilterValueBkBizID = "bk_biz_id"
	queryRouterFilterValueNone    = "none"
)

type queryRouterConfig struct {
	SpaceType   string `json:"space_type"`
	FilterKey   string `json:"filter_key"`
	FilterValue string `json:"filter_value"`
	ExemptOwner *bool  `json:"exempt_owner,omitempty"`
}

func (s *SpacePusher) getVMShortLinkTargetSpaces(
	config queryRouterConfig,
	bkTenantId string,
	spacesByTypeAndTenant map[string][]space.Space,
	spacesByTenant map[string][]space.Space,
) []space.Space {
	// space_type=all 表示覆盖租户内所有空间类型；否则只覆盖该租户下配置指定的空间类型。
	if config.SpaceType == models.SpaceTypeAll {
		return spacesByTenant[bkTenantId]
	}
	return spacesByTypeAndTenant[vmShortLinkGlobalSpaceKey(config.SpaceType, bkTenantId)]
}

func vmShortLinkGlobalSpaceKey(spaceType, bkTenantId string) string {
	return fmt.Sprintf("%s|%s", spaceType, bkTenantId)
}

// filters 返回 nil 时保留已有归属路由；空切片表示显式豁免。
func (config queryRouterConfig) filters(sp space.Space, isOwner, shortLink bool) []map[string]any {
	if config.FilterValue == queryRouterFilterValueNone {
		return []map[string]any{}
	}
	if isOwner {
		if config.ExemptOwner == nil && !shortLink {
			return nil
		}
		if config.ExemptOwner == nil || *config.ExemptOwner {
			return []map[string]any{}
		}
	}
	value := sp.SpaceId
	if config.FilterValue == vmShortLinkFilterValueBkBizID && sp.SpaceTypeId != models.SpaceTypeBKCC {
		value = strconv.Itoa(-sp.Id)
	}
	return []map[string]any{{config.FilterKey: value}}
}

func (s *SpacePusher) addTableRoute(valuesBySpace SpaceTableIdValuesBySpace, bkTenantId, spaceType, spaceId, tableId string, filters []map[string]any) {
	key := SpaceRouteKeyWithTenant(bkTenantId, spaceType, spaceId)
	if _, ok := valuesBySpace[key]; !ok {
		valuesBySpace[key] = make(SpaceTableIdValues)
	}
	if filters == nil {
		filters = []map[string]any{}
	}
	reformattedTableId := reformatTableId(tableId)
	valuesBySpace[key][reformattedTableId] = map[string]any{"filters": filters}
}

// ComposeGlobalTableIdValuesBySpace 按结果表的 query_router_config 组装全局路由。
func (s *SpacePusher) ComposeGlobalTableIdValuesBySpace(
	options []resulttable.ResultTableOption,
	resultTables []resulttable.ResultTable,
	spaceList []space.Space,
) SpaceTableIdValuesBySpace {
	valuesBySpace := make(SpaceTableIdValuesBySpace)
	resultTablesByTenant := make(map[string]map[string]resulttable.ResultTable)
	for _, rt := range resultTables {
		if !rt.IsEnable || rt.IsDeleted {
			continue
		}
		if _, ok := resultTablesByTenant[rt.BkTenantId]; !ok {
			resultTablesByTenant[rt.BkTenantId] = make(map[string]resulttable.ResultTable)
		}
		resultTablesByTenant[rt.BkTenantId][rt.TableId] = rt
	}

	spacesByTypeAndTenant := make(map[string][]space.Space)
	spacesByTenant := make(map[string][]space.Space)
	for _, sp := range spaceList {
		if !isSupportedGlobalSpaceType(sp.SpaceTypeId) {
			continue
		}
		key := vmShortLinkGlobalSpaceKey(sp.SpaceTypeId, sp.BkTenantId)
		spacesByTypeAndTenant[key] = append(spacesByTypeAndTenant[key], sp)
		spacesByTenant[sp.BkTenantId] = append(spacesByTenant[sp.BkTenantId], sp)
	}

	for _, option := range options {
		rt, ok := resultTablesByTenant[option.BkTenantId][option.TableID]
		if !ok {
			continue
		}

		allowNoFilter := rt.BkBizId == 0 && rt.DefaultStorage == models.StorageTypeES
		config, err := parseGlobalQueryRouterConfig(option, allowNoFilter)
		if err != nil {
			logger.Warnf(
				"compose global table ids: invalid query_router_config skipped, tenant [%s], table_id [%s], error [%s]",
				option.BkTenantId, option.TableID, err,
			)
			continue
		}

		targetSpaces := spacesByTypeAndTenant[vmShortLinkGlobalSpaceKey(config.SpaceType, option.BkTenantId)]
		if config.SpaceType == models.SpaceTypeAll {
			targetSpaces = spacesByTenant[option.BkTenantId]
		}
		for _, sp := range targetSpaces {
			bkBizID, err := getSpaceRouteBizID(sp)
			if err != nil {
				logger.Warnf(
					"compose global table ids: get space bk_biz_id failed, tenant [%s], space_type [%s], space_id [%s], error [%s]",
					sp.BkTenantId, sp.SpaceTypeId, sp.SpaceId, err,
				)
				continue
			}
			filters := config.filters(sp, rt.BkBizId == bkBizID, false)
			if filters != nil {
				s.addTableRoute(valuesBySpace, sp.BkTenantId, sp.SpaceTypeId, sp.SpaceId, option.TableID, filters)
			}
		}
	}
	return valuesBySpace
}

func isSupportedGlobalSpaceType(spaceType string) bool {
	return spaceType == models.SpaceTypeBKCC || spaceType == models.SpaceTypeBKCI || spaceType == models.SpaceTypeBKSAAS
}

func defaultQueryRouterConfig(defaultSpaceType string) queryRouterConfig {
	return queryRouterConfig{
		SpaceType:   defaultSpaceType,
		FilterKey:   vmShortLinkFilterKeyBkBizID,
		FilterValue: vmShortLinkFilterValueBkBizID,
	}
}

// parseVMShortLinkRules 兼容单对象和有序规则数组，完整解析后再生成路由。
func parseVMShortLinkRules(raw, defaultSpaceType string) ([]queryRouterConfig, error) {
	items := []json.RawMessage{json.RawMessage(raw)}
	if strings.HasPrefix(strings.TrimSpace(raw), "[") {
		if err := jsonx.UnmarshalString(raw, &items); err != nil {
			return nil, err
		}
		if len(items) == 0 {
			return nil, errors.New("empty query_router_config list")
		}
	}
	rules := make([]queryRouterConfig, 0, len(items))
	for _, item := range items {
		rule, err := parseQueryRouterConfig(string(item), defaultSpaceType, false)
		if err != nil {
			return nil, err
		}
		rules = append(rules, rule)
	}
	return rules, nil
}

// parseQueryRouterConfig 与 metadata 的通用 query_router_config 解析保持一致：
// 缺失或空值使用调用方默认值，space_type/filter_value 仅接受当前协议支持的取值。
func parseQueryRouterConfig(rawConfigJSON, defaultSpaceType string, allowNoFilter bool) (queryRouterConfig, error) {
	config := defaultQueryRouterConfig(defaultSpaceType)
	if rawConfigJSON == "" {
		if !isValidQueryRouterSpaceType(config.SpaceType) {
			return config, errors.Errorf("space_type [%s] is invalid", config.SpaceType)
		}
		return config, nil
	}

	var rawConfig map[string]any
	if err := jsonx.UnmarshalString(rawConfigJSON, &rawConfig); err != nil {
		return config, errors.Wrap(err, "unmarshal query_router_config")
	}
	if rawConfig == nil {
		return config, errors.New("query_router_config is not a dict")
	}

	if value, ok := rawConfig["space_type"]; ok && value != nil {
		spaceType, ok := value.(string)
		if !ok {
			return config, errors.Errorf("space_type [%v] is not string", value)
		}
		if spaceType != "" {
			config.SpaceType = spaceType
		}
	}
	if !isValidQueryRouterSpaceType(config.SpaceType) {
		return config, errors.Errorf("space_type [%s] is invalid", config.SpaceType)
	}

	if value, ok := rawConfig["filter_key"]; ok && value != nil {
		filterKey, ok := value.(string)
		if !ok {
			return config, errors.Errorf("filter_key [%v] is not string", value)
		}
		if filterKey != "" {
			config.FilterKey = filterKey
		}
	}

	if value, ok := rawConfig["filter_value"]; ok && value != nil {
		filterValue, ok := value.(string)
		if !ok {
			return config, errors.Errorf("filter_value [%v] is not string", value)
		}
		if filterValue != "" {
			config.FilterValue = filterValue
		}
	}
	switch config.FilterValue {
	case vmShortLinkFilterValueSpaceID, vmShortLinkFilterValueBkBizID:
	case queryRouterFilterValueNone:
		if !allowNoFilter || rawConfig["space_type"] != models.SpaceTypeBKCC {
			return config, errors.Errorf("filter_value [%s] requires a global ES table and explicit bkcc scope", config.FilterValue)
		}
	default:
		return config, errors.Errorf("filter_value [%s] is invalid", config.FilterValue)
	}
	if raw, exists := rawConfig["exempt_owner"]; exists {
		exempt, ok := raw.(bool)
		if !ok {
			return config, errors.New("exempt_owner must be a boolean")
		}
		config.ExemptOwner = &exempt
	}
	return config, nil
}

func isValidQueryRouterSpaceType(spaceType string) bool {
	return spaceType == models.SpaceTypeBKCC || spaceType == models.SpaceTypeBCS ||
		spaceType == models.SpaceTypeBKCI || spaceType == models.SpaceTypeBKSAAS ||
		spaceType == models.SpaceTypeDefault || spaceType == models.SpaceTypeAll
}

func parseGlobalQueryRouterConfig(option resulttable.ResultTableOption, allowNoFilter bool) (queryRouterConfig, error) {
	config := defaultQueryRouterConfig(models.SpaceTypeAll)
	if option.Value == "" {
		return config, errors.New("query_router_config is empty")
	}
	if option.ValueType != "dict" {
		return config, errors.Errorf("value_type [%s] is not dict", option.ValueType)
	}

	config, err := parseQueryRouterConfig(option.Value, models.SpaceTypeAll, allowNoFilter)
	if err != nil {
		return config, err
	}
	if !isSupportedGlobalSpaceType(config.SpaceType) && config.SpaceType != models.SpaceTypeAll {
		return config, errors.Errorf("space_type [%s] is not supported", config.SpaceType)
	}
	return config, nil
}

func getSpaceRouteBizID(sp space.Space) (int, error) {
	if sp.SpaceTypeId == models.SpaceTypeBKCC {
		bkBizID, err := strconv.Atoi(sp.SpaceId)
		if err != nil {
			return 0, errors.Wrapf(err, "invalid bkcc space_id [%s]", sp.SpaceId)
		}
		return bkBizID, nil
	}
	return -sp.Id, nil
}

// ComposeEsTableIds 组装关联的 ES 结果表。保留方法调用，供错误路径测试替换。
//
//go:noinline
func (s *SpacePusher) ComposeEsTableIds(spaceType, spaceId string) (map[string]map[string]any, error) {
	return s.composeLogTableIDs(spaceType, spaceId, models.StorageTypeES, UsageComposeEsTableIds)
}

// ComposeDorisTableIds 组装关联的 Doris 结果表。保留方法调用，供错误路径测试替换。
//
//go:noinline
func (s *SpacePusher) ComposeDorisTableIds(spaceType, spaceId string) (map[string]map[string]any, error) {
	return s.composeLogTableIDs(spaceType, spaceId, models.StorageTypeDoris, UsageComposeDorisTableIds)
}

func (s *SpacePusher) composeLogTableIDs(spaceType, spaceID, storageType string, usage FilterUsage) (SpaceTableIdValues, error) {
	bizID, err := s.getBizIdBySpace(spaceType, spaceID)
	if err != nil {
		return nil, err
	}
	if tables, ok := s.logTables[bizID]; ok {
		return s.logTableValues(spaceType, spaceID, tables[storageType], usage), nil
	}
	var ids []string
	err = mysql.GetDBSession().DB.Model(&resulttable.ResultTable{}).
		Where("bk_biz_id = ? AND default_storage = ? AND is_deleted = ? AND is_enable = ?", bizID, storageType, false, true).
		Pluck("table_id", &ids).Error
	if err != nil {
		return nil, err
	}
	return s.logTableValues(spaceType, spaceID, ids, usage), nil
}

func (s *SpacePusher) logTableValues(spaceType, spaceID string, ids []string, usage FilterUsage) SpaceTableIdValues {
	values := make(SpaceTableIdValues, len(ids))
	for _, id := range ids {
		values[reformatTableId(id)] = map[string]any{"filters": s.buildFiltersByUsage(FilterBuildContext{SpaceType: spaceType, SpaceId: spaceID, TableId: id}, usage)}
	}
	return values
}

// ComposeRelatedBkciTableIds 组装关联的BKCI类型的es/doris结果表
func (s *SpacePusher) ComposeRelatedBkciTableIds(spaceType, spaceId string) (map[string]map[string]any, error) {
	logger.Infof("start to push es table_id, space_type [%s], space_id [%s]", spaceType, spaceId)
	var bizIdsList []int
	// 获取关联的BKCI类型的空间ID列表
	relatedSpaces, err := s.GetRelatedSpaces(spaceType, spaceId, models.SpaceTypeBKCI)
	if err != nil {
		return nil, errors.Wrapf(err, "ComposeRelatedBkciTableIds, get related bkci spaces failed,space_type->[%s],space_id->[%s]", spaceType, spaceId)
	}

	logger.Infof("ComposeRelatedBkciTableIds,space_type->[%s],space_id->[%s],has related bkci spaces->[%v]", spaceType, spaceId, relatedSpaces)
	for _, bkciSpaceId := range relatedSpaces {
		// 获取该BKCI空间对应的业务ID（负数）
		bizId, err := s.getBizIdBySpace(models.SpaceTypeBKCI, bkciSpaceId)
		if err != nil {
			return nil, errors.Wrapf(err, "ComposeRelatedBkciTableIds, get biz_id by space [%s] failed", bkciSpaceId)
		}
		bizIdsList = append(bizIdsList, bizId)
	}

	// 如果关联的BKCI空间没有业务ID，则不进行处理
	if len(bizIdsList) == 0 {
		logger.Infof("ComposeRelatedBkciTableIds, no related bkci spaces, space_type->[%s],space_id->[%s]", spaceType, spaceId)
		return nil, nil
	}

	// 旧业务 ID 可能来自进程缓存；预取未覆盖时沿用关联业务的原查询。
	if s.logTables != nil {
		var ids []string
		covered := true
		for _, bizID := range bizIdsList {
			tables, ok := s.logTables[bizID]
			if !ok {
				covered = false
				break
			}
			ids = append(ids, tables[models.StorageTypeES]...)
			ids = append(ids, tables[models.StorageTypeDoris]...)
		}
		if covered {
			return s.logTableValues(spaceType, spaceId, ids, UsageComposeEsBkciTableIds), nil
		}
	}
	var ids []string
	err = mysql.GetDBSession().DB.Model(&resulttable.ResultTable{}).
		Where("bk_biz_id IN (?) AND default_storage IN (?) AND is_deleted = ? AND is_enable = ?", bizIdsList, []string{models.StorageTypeES, models.StorageTypeDoris}, false, true).
		Pluck("table_id", &ids).Error
	if err != nil {
		return nil, err
	}
	return s.logTableValues(spaceType, spaceId, ids, UsageComposeEsBkciTableIds), nil
}

// GetRelatedSpaces 获取获取{SpaceTypeID}__{spaceID} 关联的{targetSpaceTypeId}类型的空间ID
func (s *SpacePusher) GetRelatedSpaces(spaceTypeID, spaceID, targetSpaceTypeID string) ([]string, error) {
	var filteredResources []space.SpaceResource
	db := mysql.GetDBSession().DB
	if err := space.NewSpaceResourceQuerySet(db).ResourceTypeEq(spaceTypeID).ResourceIdEq(spaceID).SpaceTypeIdEq(targetSpaceTypeID).All(&filteredResources); err != nil {
		logger.Errorf("GetRelatedSpaces, get related spaces for failed, space_type->[%s],space_id ->[%s],err: %s", spaceTypeID, spaceID, err)
		return nil, err
	}

	// 返回space_id列表
	var spaceIDs []string
	for _, resource := range filteredResources {
		spaceIDs = append(spaceIDs, resource.SpaceId)
	}
	return spaceIDs, nil
}

// GetBizIdBySpace 获取空间对应的业务ID列表
func (s *SpacePusher) getBizIdsBySpace(spaceType string, spaceIds []string) ([]int, error) {
	logger.Infof("getBizIdsBySpace: start to get biz_id list by space, space_type [%s], space_ids [%s]", spaceType, spaceIds)
	var bizIds []int
	for _, spaceId := range spaceIds {
		bizId, err := s.GetBizIdBySpace(models.SpaceTypeBKCI, spaceId)
		if err != nil {
			return nil, err
		}
		bizIds = append(bizIds, bizId)
	}
	logger.Infof("getBizIdsBySpace: get biz_id list by space success, space_type [%s], space_ids [%s], biz_ids %v", spaceType, spaceIds, bizIds)
	return bizIds, nil
}

// GetBizIdBySpace 获取空间对应的业务，因为创建后一般不会变动，增加缓存，减少对 db 的影响
func (s *SpacePusher) getBizIdBySpace(spaceType, spaceId string) (int, error) {
	bizId, err := s.GetBizIdBySpace(spaceType, spaceId)
	if err != nil {
		return 0, err
	}

	cache, err := memcache.GetMemCache()
	if err != nil {
		return 0, err
	}

	s.mut.Lock()
	defer s.mut.Unlock()

	ok := false
	var data any
	dataMap := make(map[string]int)
	data, ok = cache.Get(CachedSpaceBizIdKey)
	if ok {
		dataMap, ok = data.(map[string]int)
		if ok {
			bizId, ok := dataMap[fmt.Sprintf("%s__%s", spaceType, spaceId)]
			if ok {
				return bizId, nil
			}
		}
	}

	// 赋值
	dataMap[fmt.Sprintf("%s__%s", spaceType, spaceId)] = bizId
	cache.PutWithTTL(CachedSpaceBizIdKey, dataMap, 0, 24*time.Hour)
	return bizId, err
}

// GetBizIdBySpace getBizIdBySpace get biz id by space
func (s *SpacePusher) GetBizIdBySpace(spaceType, spaceId string) (int, error) {
	sp, err := s.lookupSpace(spaceType, spaceId)
	if err != nil {
		return 0, err
	}
	return spaceBizID(spaceType, sp.SpaceId, sp.Id), nil
}

func spaceBizID(spaceType, spaceID string, id int) int {
	if spaceType == models.SpaceTypeBKCC {
		bizID, _ := strconv.ParseInt(spaceID, 10, 64)
		return int(bizID)
	}
	return -id
}

func (s *SpacePusher) lookupSpace(spaceType, spaceID string) (*space.Space, error) {
	if s.spacesByUID != nil {
		if sp := s.spacesByUID[SpaceRouteKey(spaceType, spaceID)]; sp != nil {
			return sp, nil
		}
	}
	var sp space.Space
	err := space.NewSpaceQuerySet(mysql.GetDBSession().DB).SpaceTypeIdEq(spaceType).SpaceIdEq(spaceID).One(&sp)
	return &sp, err
}

// 获取平台级 data id
func (s *SpacePusher) getPlatformDataIds(bkTenantId, spaceType string) ([]uint, error) {
	// 获取平台级的数据源
	// 仅针对当前空间类型，比如 bkcc，特殊的是 all 类型
	db := mysql.GetDBSession().DB
	var bkDataIdList []uint
	var dsList []resulttable.DataSource
	qs := resulttable.NewDataSourceQuerySet(db).Select(resulttable.DataSourceDBSchema.BkDataId, resulttable.DataSourceDBSchema.SpaceTypeId).BkTenantIdEq(bkTenantId).IsPlatformDataIdEq(true)

	// 多住模式下去除单租户使用的全局数据源
	if cfg.EnableMultiTenantMode {
		qs = qs.BkDataIdNotIn(1001, 1002, 1003, 1004, 1005, 1006, 1007, 1013, 1008, 1009, 1010, 1011, 1100003, 1100005, 1100000)
	}

	// 针对 bkcc 类型，这要是插件，不属于某个业务空间，也没有传递空间类型，因此，需要包含 all 类型
	if spaceType != "" && spaceType != models.SpaceTypeBKCC {
		qs = qs.SpaceTypeIdEq(spaceType)
	}
	if err := qs.All(&dsList); err != nil {
		return nil, err
	}
	for _, ds := range dsList {
		bkDataIdList = append(bkDataIdList, ds.BkDataId)
	}
	return bkDataIdList, nil
}

type DataIdDetail struct {
	EtlConfig        string `json:"etl_config"`
	SpaceUid         string `json:"space_uid"`
	IsPlatformDataId bool   `json:"is_platform_data_id"`
}

// reformat_table_id 用于校验并补充二段式的逻辑
func reformatTableId(tid string) string {
	parts := strings.Split(tid, ".")
	if len(parts) == 1 {
		// 如果长度为 1，补充 `.__default__`
		logger.Infof("reformatTableId: table_id [%s] is missing '.', adding '.__default__'", tid)
		return fmt.Sprintf("%s.__default__", tid)
	} else if len(parts) != 2 {
		// 如果长度不是 2，记录错误日志并返回原始值
		logger.Errorf("reformatTableId: table_id [%s] is invalid, contains too many dots", tid)
		return tid // 保持原样
	}
	// 如果已经是二段式，直接返回
	return tid
}

// UsageComposeData 组装业务关联数据路由
func (s *SpacePusher) composeData(bkTenantId string, spaceType, spaceId string, tableIdList []string, defaultFilters []map[string]any, options *optionx.Options) (map[string]map[string]any, error) {
	logger.Infof("composeData space_type [%s], space_id [%s], table_id_list [%s]", spaceType, spaceId, tableIdList)
	if options == nil {
		options = optionx.NewOptions(nil)
	}
	options.SetDefault("includePlatformDataId", true)

	includePlatformDataId, _ := options.GetBool("includePlatformDataId")
	// 过滤到对应的结果表
	ops := optionx.NewOptions(map[string]any{"includePlatformDataId": includePlatformDataId})
	if need, ok := options.GetBool("fromAuthorization"); ok {
		ops.Set("fromAuthorization", need)
	}
	tableIdDataId, err := s.GetSpaceTableIdDataId(bkTenantId, spaceType, spaceId, tableIdList, nil, ops)
	if err != nil {
		logger.Errorf("composeData: GetSpaceTableIdDataId failed,space_type [%s], space_id [%s],err[%v]", spaceType, spaceId, err)
		return nil, err
	}
	valueData := make(map[string]map[string]any)
	// 如果为空，返回默认值
	if len(tableIdDataId) == 0 {
		logger.Errorf("space_type [%s], space_id [%s] not found table_id and data_id", spaceType, spaceId)
		return valueData, nil
	}
	var tableIds []string
	for tableId := range tableIdDataId {
		tableIds = append(tableIds, tableId)
	}
	// 只保留当前租户具备 AccessVMRecord 或 ESStorage 查询链路的结果表。
	tableIds, err = s.refineTableIds(bkTenantId, tableIds)
	if err != nil {
		return nil, err
	}
	tableIdDataIdMap := make(map[string]uint)
	var dataIdList []uint
	for _, tableId := range tableIds {
		dataId := tableIdDataId[tableId]
		tableIdDataIdMap[tableId] = dataId
		dataIdList = append(dataIdList, dataId)
	}
	if len(dataIdList) == 0 {
		return valueData, nil
	}
	db := mysql.GetDBSession().DB
	var dsList []resulttable.DataSource
	if err := resulttable.NewDataSourceQuerySet(db).Select(resulttable.DataSourceDBSchema.BkDataId, resulttable.DataSourceDBSchema.EtlConfig, resulttable.DataSourceDBSchema.SpaceUid, resulttable.DataSourceDBSchema.IsPlatformDataId).BkTenantIdEq(bkTenantId).BkDataIdIn(dataIdList...).All(&dsList); err != nil {
		return nil, err
	}
	// 获取datasource的信息，避免后续每次都去查询db
	dataIdDetail := make(map[uint]*DataIdDetail)
	for _, ds := range dsList {
		dataIdDetail[ds.BkDataId] = &DataIdDetail{
			EtlConfig:        ds.EtlConfig,
			SpaceUid:         ds.SpaceUid,
			IsPlatformDataId: ds.IsPlatformDataId,
		}
	}
	// 查询结果表，同时获取 bk_biz_id_alias 字段
	var rtList []resulttable.ResultTable
	if err := resulttable.NewResultTableQuerySet(db).
		Select(
			resulttable.ResultTableDBSchema.TableId,
			resulttable.ResultTableDBSchema.SchemaType,
			resulttable.ResultTableDBSchema.DataLabel,
			resulttable.ResultTableDBSchema.BkBizIdAlias, // 查询 bk_biz_id_alias
		).
		BkTenantIdEq(bkTenantId).
		TableIdIn(tableIds...).
		IsEnableEq(true).
		IsDeletedEq(false).
		All(&rtList); err != nil {
		return nil, err
	}
	// 构建 table_id -> bk_biz_id_alias 的映射
	bkBizIdAliasMap := make(map[string]string)
	for _, rt := range rtList {
		bkBizIdAliasMap[rt.TableId] = rt.BkBizIdAlias
	}
	// 获取结果表对应的类型
	measurementTypeMap, err := s.getMeasurementTypeByTableId(bkTenantId, tableIds, rtList, tableIdDataIdMap)
	if err != nil {
		return nil, err
	}
	// 获取空间所属的数据源 ID
	var spdsList []space.SpaceDataSource
	if err := space.NewSpaceDataSourceQuerySet(db).Select(space.SpaceDataSourceDBSchema.BkDataId).SpaceTypeIdEq(spaceType).SpaceIdEq(spaceId).FromAuthorizationEq(false).All(&spdsList); err != nil {
		return nil, err
	}
	for _, tid := range tableIds {
		// NOTE: 特殊逻辑，忽略跨空间类型的 bkci 的结果表
		if strings.HasPrefix(tid, models.Bkci1001TableIdPrefix) {
			continue
		}
		// NOTE: 特殊逻辑，针对 `dbm_system` 开头的结果表，授权给DBM业务访问全部数据,之所以没走常规授权,是因为这部分数据的DataId都是1001
		spaceUid := fmt.Sprintf("%s__%s", spaceType, spaceId)
		if strings.HasPrefix(tid, models.Dbm1001TableIdPrefix) && stringx.StringInSlice(spaceUid, cfg.GlobalAccessDbmRtSpaceUid) {
			valueData[tid] = map[string]any{"filters": []any{}}
			continue
		}
		// 如果查询不到类型，则忽略
		measurementType, ok := measurementTypeMap[tid]
		if !ok {
			logger.Errorf("table_id [%s] not find measurement type", tid)
			continue
		}
		// 如果没有对应的结果表，则忽略
		dataId, ok := tableIdDataIdMap[tid]
		if !ok {
			logger.Errorf("table_id [%s] not found data_id", tid)
			continue
		}
		detail := dataIdDetail[dataId]
		var isExistSpace bool
		for _, spds := range spdsList {
			if spds.BkDataId == dataId {
				isExistSpace = true
				break
			}
		}
		// 拼装过滤条件, 如果有指定，则按照指定数据设置过滤条件
		if len(defaultFilters) != 0 { // 当存在指定过滤条件时,则使用指定过滤条件
			valueData[tid] = map[string]any{"filters": defaultFilters}
		} else {
			filters := make([]map[string]any, 0)
			if s.isNeedFilterForBkcc(measurementType, spaceType, spaceId, detail, isExistSpace) {
				// 若需要拼接过滤条件,那么调用通用filters生成方法,生成filters
				builderContext := FilterBuildContext{
					SpaceType: spaceType,
					SpaceId:   spaceId,
					TableId:   tid,
					FilterAlias: func() string {
						if alias, ok := bkBizIdAliasMap[tid]; ok && alias != "" {
							return alias
						}
						return "bk_biz_id"
					}(),
				}

				newFilters := s.buildFiltersByUsage(builderContext, UsageComposeData)
				filters = append(filters, newFilters...)
			}
			valueData[tid] = map[string]any{"filters": filters}
		}
	}

	// 二段式补充&校验
	valueDataToRedis := make(map[string]map[string]any)
	for tid, value := range valueData {
		// 处理key
		reformattedTid := reformatTableId(tid)
		valueDataToRedis[reformattedTid] = value
	}

	logger.Infof("space_type [%s], space_id [%s], table_id_list [%s], value_data [%+v]", spaceType, spaceId, tableIdList, valueDataToRedis)
	return valueDataToRedis, nil
}

// 针对业务类型空间判断是否需要添加过滤条件
func (s *SpacePusher) isNeedFilterForBkcc(measurementType, spaceType, spaceId string, dataIdDetail *DataIdDetail, isExistSpace bool) bool {
	if dataIdDetail == nil {
		return true
	}

	// 为防止查询范围放大，先功能开关控制，针对归属到具体空间的数据源，不需要添加过滤条件
	if !cfg.GlobalIsRestrictDsBelongSpace && (dataIdDetail.SpaceUid == fmt.Sprintf("%s__%s", spaceType, spaceId)) {
		return false
	}

	// 如果不是自定义时序或exporter，则不需要关注类似的情况，必须增加过滤条件
	tsMeasurementTypes := []string{models.MeasurementTypeBkSplit, models.MeasurementTypeBkStandardV2TimeSeries, models.MeasurementTypeBkExporter}
	if dataIdDetail.EtlConfig != models.ETLConfigTypeBkStandardV2TimeSeries {
		var exist bool
		for _, tp := range tsMeasurementTypes {
			if tp == measurementType {
				exist = true
				break
			}
		}
		if !exist {
			return true
		}
	}
	// 对自定义插件的处理，兼容黑白名单对类型的更改
	// 黑名单时，会更改为单指标单表
	if (dataIdDetail.IsPlatformDataId && measurementType == models.MeasurementTypeBkExporter) || (dataIdDetail.EtlConfig == models.ETLConfigTypeBkExporter && measurementType == models.MeasurementTypeBkSplit) {
		// 如果space_id与data_id所属空间UID相同，则不需要过滤
		if dataIdDetail.SpaceUid == fmt.Sprintf("%s__%s", spaceType, spaceId) {
			return false
		}
		return true
	}
	// 可以执行到以下代码，必然是自定义时序的数据源
	// 1. 非公共的(全空间或指定空间类型)自定义时序，查询时，不需要任何查询条件
	if !dataIdDetail.IsPlatformDataId {
		return false
	}

	// 2. 公共自定义时序，如果属于当前space，不需要添加过滤条件
	if isExistSpace {
		return false
	}
	// 3. 此时，必然是自定义时序，且是公共的平台数据源，同时非该当前空间下，需要添加过滤条件
	return true
}

// composeBcsSpaceBizTableIds 推送 bcs 类型空间下的集群数据
func (s *SpacePusher) composeBcsSpaceBizTableIds(spaceType, spaceId string) (map[string]map[string]any, error) {
	logger.Infof("start to push cluster of bcs space table_id, space_type [%s], space_id [%s]", spaceType, spaceId)
	// 首先获取关联业务的数据
	resourceType := models.SpaceTypeBKCC
	db := mysql.GetDBSession().DB
	var sr space.SpaceResource
	// 设置默认值，如果有异常，则返回默认值
	dataValues := make(map[string]map[string]any)
	if err := space.NewSpaceResourceQuerySet(db).SpaceTypeIdEq(spaceType).SpaceIdEq(spaceId).ResourceTypeEq(resourceType).One(&sr); err != nil {
		if gorm.IsRecordNotFoundError(err) {
			logger.Errorf("space: [%s__%s], resource_type [%s] not found", spaceType, spaceId, resourceType)
			return dataValues, nil
		}
		return dataValues, err
	}
	// 获取空间关联的业务，注意这里业务 ID 为字符串类型
	var bizIdStr string
	if sr.ResourceId != nil {
		bizIdStr = *sr.ResourceId
	}
	tableIDs := s.bkciBizTableIDs
	if tableIDs == nil {
		var err error
		tableIDs, err = loadBkciBizTableIDs()
		if err != nil {
			return nil, err
		}
	}

	for _, tableID := range tableIDs {
		// dataValues[tableID] = map[string]interface{}{"filters": []map[string]interface{}{{"bk_biz_id": bizIdStr}}}
		options := FilterBuildContext{
			SpaceType:   spaceType,
			SpaceId:     spaceId,
			TableId:     tableID,
			BkBizId:     bizIdStr,    // 归属的业务ID
			FilterAlias: "bk_biz_id", // 过滤条件的别名
		}
		filters := s.buildFiltersByUsage(options, UsageComposeBcsSpaceBizTableIds)
		dataValues[tableID] = map[string]any{"filters": filters}
	}

	// 二段式校验&补充
	dataValuesToRedis := make(map[string]map[string]any)
	for tid, values := range dataValues {
		reformattedTid := reformatTableId(tid)
		dataValuesToRedis[reformattedTid] = values
	}
	return dataValuesToRedis, nil
}

// composeBksaasSpaceClusterTableIds 推送 bksaas空间关联的集群数据
func (s *SpacePusher) composeBksaasSpaceClusterTableIds(spaceType, spaceId string) (map[string]map[string]any, error) {
	logger.Infof("start to push cluster of bksaas space table_id, space_type [%s], space_id [%s]", spaceType, spaceId)
	// 获取空间的集群数据
	resourceType := models.SpaceTypeBKSAAS
	// 优先进行判断项目相关联的容器资源，减少等待
	db := mysql.GetDBSession().DB
	var sr space.SpaceResource
	dataValues := make(map[string]map[string]any)
	if err := space.NewSpaceResourceQuerySet(db).SpaceTypeIdEq(spaceType).SpaceIdEq(spaceId).ResourceTypeEq(resourceType).ResourceIdEq(spaceId).One(&sr); err != nil {
		if gorm.IsRecordNotFoundError(err) {
			logger.Errorf("space: [%s__%s], resource_type [%s] not found", spaceType, spaceId, resourceType)
			return dataValues, nil
		}
		return dataValues, err
	}
	var resList []map[string]any
	if err := jsonx.UnmarshalString(sr.DimensionValues, &resList); err != nil {
		return nil, errors.Wrap(err, "unmarshal space resource dimension failed")
	}
	// 如果关键维度数据为空，同样返回默认
	if len(resList) == 0 {
		return dataValues, nil
	}
	// 获取集群的数据, 格式: {cluster_id: {"bcs_cluster_id": xxx, "namespace": xxx}}
	clusterInfoMap := make(map[string]any)
	var clusterIdList []string
	for _, res := range resList {
		resOptions := optionx.NewOptions(res)
		clusterId, ok := resOptions.GetString("cluster_id")
		if !ok {
			logger.Errorf("parse space resource cluster values failed, %v", res)
			continue
		}
		clusterType, ok := resOptions.GetString("cluster_type")
		if !ok {
			clusterType = models.BcsClusterTypeSingle
		}
		namespaceList, ok := resOptions.GetInterfaceSliceWithString("namespace")
		if !ok {
			logger.Errorf("parse space resource dimension values failed, %v", res)
			continue
		}

		//if clusterType == models.BcsClusterTypeShared && len(namespaceList) != 0 {
		//	var nsDataList []map[string]interface{}
		//	for _, ns := range namespaceList {
		//		nsDataList = append(nsDataList, map[string]interface{}{"bcs_cluster_id": clusterId, "namespace": ns})
		//	}
		//	clusterInfoMap[clusterId] = nsDataList
		//} else if clusterType == models.BcsClusterTypeSingle {
		//	clusterInfoMap[clusterId] = []map[string]interface{}{{"bcs_cluster_id": clusterId, "namespace": nil}}
		//}

		// 当集群类型为共享集群,且允许访问的namespace列表为空时,跳过
		if clusterType == models.BcsClusterTypeShared && len(namespaceList) == 0 {
			continue
		}

		options := FilterBuildContext{
			SpaceType:     spaceType,
			SpaceId:       spaceId,
			ClusterId:     clusterId,
			NamespaceList: namespaceList,
			IsShared:      clusterType == models.BcsClusterTypeShared,
		}
		// 使用统一抽象方法生成filters
		filters := s.buildFiltersByUsage(options, UsageComposeBksaasSpaceClusterTableIds)
		clusterInfoMap[clusterId] = filters

		clusterIdList = append(clusterIdList, clusterId)
	}
	dataIdClusterIdMap, err := s.getClusterDataIds(clusterIdList)
	if err != nil {
		return nil, err
	}
	if len(dataIdClusterIdMap) == 0 {
		logger.Errorf("space [%s__%s] not found cluster", spaceType, spaceId)
		return dataValues, nil
	}
	var dataIdList []uint
	for dataId := range dataIdClusterIdMap {
		dataIdList = append(dataIdList, dataId)
	}
	// 获取结果表及数据源
	tableIdDataIdMap, err := s.getResultTablesByDataIds(dataIdList)
	if err != nil {
		return nil, err
	}
	for tid, dataId := range tableIdDataIdMap {
		clusterId, ok := dataIdClusterIdMap[dataId]
		if !ok {
			continue
		}
		// 获取对应的集群及命名空间信息
		filters := clusterInfoMap[clusterId]
		if filters == nil {
			filters = make([]any, 0)
		}
		dataValues[tid] = map[string]any{"filters": filters}
	}
	// 二段式校验&补充
	dataValuesToRedis := make(map[string]map[string]any)
	for tid, values := range dataValues {
		reformattedTid := reformatTableId(tid)
		dataValuesToRedis[reformattedTid] = values
	}
	return dataValuesToRedis, nil
}

// composeBcsSpaceClusterTableIds 推送BKCI空间关联的集群信息,包括共享集群等
func (s *SpacePusher) composeBcsSpaceClusterTableIds(spaceType, spaceId string) (map[string]map[string]any, error) {
	logger.Infof("start to push cluster of bcs space table_id, space_type [%s], space_id [%s]", spaceType, spaceId)
	// 获取空间的集群数据
	resourceType := models.SpaceTypeBCS
	// 优先进行判断项目相关联的容器资源，减少等待
	db := mysql.GetDBSession().DB
	dataValues := make(map[string]map[string]any)
	var sr space.SpaceResource
	if err := space.NewSpaceResourceQuerySet(db).SpaceTypeIdEq(spaceType).SpaceIdEq(spaceId).ResourceTypeEq(resourceType).ResourceIdEq(spaceId).One(&sr); err != nil {
		if gorm.IsRecordNotFoundError(err) {
			logger.Errorf("space: [%s__%s], resource_type [%s] not found", spaceType, spaceId, resourceType)
			return dataValues, nil
		}
		return nil, err
	}
	var resList []map[string]any
	if err := jsonx.UnmarshalString(sr.DimensionValues, &resList); err != nil {
		return nil, errors.Wrap(err, "unmarshal space resource dimension failed")
	}
	// 如果关键维度数据为空，同样返回默认
	if len(resList) == 0 {
		return dataValues, nil
	}
	// 获取集群的数据, 格式: {cluster_id: {"bcs_cluster_id": xxx, "namespace": xxx}}
	clusterInfoMap := make(map[string]any)
	var clusterIdList []string
	for _, res := range resList {
		resOptions := optionx.NewOptions(res)
		clusterId, ok := resOptions.GetString("cluster_id")
		if !ok {
			return nil, errors.Errorf("parse space resource dimension values failed, %v", res)
		}
		clusterType, ok := resOptions.GetString("cluster_type")
		if !ok {
			clusterType = models.BcsClusterTypeSingle
		}
		namespaceList, nsOk := resOptions.GetStringSlice("namespace")
		if !nsOk {
			namespaceList = []string{}
		}

		//if clusterType == models.BcsClusterTypeShared && len(namespaceList) != 0 {
		//	var nsDataList []map[string]interface{}
		//	for _, ns := range namespaceList {
		//		nsDataList = append(nsDataList, map[string]interface{}{"bcs_cluster_id": clusterId, "namespace": ns})
		//	}
		//	clusterInfoMap[clusterId] = nsDataList
		//	clusterIdList = append(clusterIdList, clusterId)
		//} else if clusterType == models.BcsClusterTypeSingle {
		//	clusterInfoMap[clusterId] = []map[string]interface{}{{"bcs_cluster_id": clusterId, "namespace": nil}}
		//	clusterIdList = append(clusterIdList, clusterId)
		//}

		// 若是共享集群,但是namespaces列表为空,跳过
		if clusterType == models.BcsClusterTypeShared && len(namespaceList) == 0 {
			continue
		}

		options := FilterBuildContext{
			SpaceType:     spaceType,
			SpaceId:       spaceId,
			ClusterId:     clusterId,
			NamespaceList: namespaceList,
			IsShared:      clusterType == models.BcsClusterTypeShared,
		}
		// 使用统一抽象方法生成filters
		filters := s.buildFiltersByUsage(options, UsageComposeBcsSpaceClusterTableIds)
		clusterInfoMap[clusterId] = filters
		clusterIdList = append(clusterIdList, clusterId)

	}
	dataIdClusterIdMap, err := s.getClusterDataIds(clusterIdList)
	if err != nil {
		return nil, err
	}

	if len(dataIdClusterIdMap) == 0 {
		logger.Errorf("space [%s__%s] not found cluster", spaceType, spaceId)
		return dataValues, nil
	}
	var dataIdList []uint
	for dataId := range dataIdClusterIdMap {
		dataIdList = append(dataIdList, dataId)
	}
	// 获取结果表及数据源
	tableIdDataIdMap, err := s.getResultTablesByDataIds(dataIdList)
	if err != nil {
		return nil, err
	}
	for tid, dataId := range tableIdDataIdMap {
		clusterId, ok := dataIdClusterIdMap[dataId]
		if !ok {
			continue
		}
		// 获取对应的集群及命名空间信息
		filters, ok := clusterInfoMap[clusterId]
		if !ok {
			filters = make([]any, 0)
		}
		dataValues[tid] = map[string]any{"filters": filters}
	}
	// 二段式校验&补充
	dataValuesToRedis := make(map[string]map[string]any)
	for tid, values := range dataValues {
		reformattedTid := reformatTableId(tid)
		dataValuesToRedis[reformattedTid] = values
	}
	return dataValuesToRedis, nil
}

// 获取集群及数据源
func (s *SpacePusher) getClusterDataIds(clusterIdList []string) (map[uint]string, error) {
	db := mysql.GetDBSession().DB
	var dataIdList []uint
	if len(clusterIdList) != 0 {
		// 如果集群存在，则获取集群下的内置和自定义数据源
		var clusterList []bcs.BCSClusterInfo
		if err := bcs.NewBCSClusterInfoQuerySet(db).Select(bcs.BCSClusterInfoDBSchema.K8sMetricDataID, bcs.BCSClusterInfoDBSchema.CustomMetricDataID).StatusNotIn(models.BcsClusterStatusDeleted, models.BcsRawClusterStatusDeleted).ClusterIDIn(clusterIdList...).All(&clusterList); err != nil {
			return nil, err
		}
		for _, cluster := range clusterList {
			dataIdList = append(dataIdList, cluster.K8sMetricDataID)
			dataIdList = append(dataIdList, cluster.CustomMetricDataID)
		}
	}
	if len(dataIdList) == 0 {
		return make(map[uint]string), nil
	}
	// 过滤到集群的数据源，仅包含两类，集群内置和集群自定义
	dataIdClusterIdMap := make(map[uint]string)

	var clusterListA []bcs.BCSClusterInfo
	// 已经限制了data id, 也就是状态已经确认，不需要在根据状态进行过滤
	if err := bcs.NewBCSClusterInfoQuerySet(db).Select(bcs.BCSClusterInfoDBSchema.K8sMetricDataID, bcs.BCSClusterInfoDBSchema.ClusterID).K8sMetricDataIDIn(dataIdList...).All(&clusterListA); err != nil {
		return nil, err
	}
	for _, cluster := range clusterListA {
		dataIdClusterIdMap[cluster.K8sMetricDataID] = cluster.ClusterID
	}

	var clusterListB []bcs.BCSClusterInfo
	if err := bcs.NewBCSClusterInfoQuerySet(db).Select(bcs.BCSClusterInfoDBSchema.CustomMetricDataID, bcs.BCSClusterInfoDBSchema.ClusterID).CustomMetricDataIDIn(dataIdList...).All(&clusterListB); err != nil {
		return nil, err
	}
	for _, cluster := range clusterListB {
		dataIdClusterIdMap[cluster.CustomMetricDataID] = cluster.ClusterID
	}

	return dataIdClusterIdMap, nil
}

// 通过数据源 ID 获取结果表数据
func (s *SpacePusher) getResultTablesByDataIds(dataIdList []uint) (map[string]uint, error) {
	db := mysql.GetDBSession().DB
	var dsrtList []resulttable.DataSourceResultTable
	qs := resulttable.NewDataSourceResultTableQuerySet(db).Select(resulttable.DataSourceResultTableDBSchema.BkDataId, resulttable.DataSourceResultTableDBSchema.TableId)
	if len(dataIdList) != 0 {
		qs = qs.BkDataIdIn(dataIdList...)
	}
	if err := qs.All(&dsrtList); err != nil {
		return nil, err
	}
	dataMap := make(map[string]uint)
	for _, dsrt := range dsrtList {
		dataMap[dsrt.TableId] = dsrt.BkDataId
	}
	return dataMap, nil
}

// composeBkciLevelTableIds 组装 bkci 全局下的结果表
func (s *SpacePusher) composeBkciLevelTableIds(bkTenantId, spaceType, spaceId string) (map[string]map[string]any, error) {
	logger.Infof("start to push bkci level table_id, space_type [%s], space_id [%s]", spaceType, spaceId)
	tableIds, loaded := s.bkciLevelTables[bkTenantId]
	if !loaded {
		var err error
		tableIds, err = s.loadBkciLevelTables(bkTenantId, spaceType)
		if err != nil {
			return nil, err
		}
	}
	dataValues := make(SpaceTableIdValues)
	for _, tid := range tableIds {
		// dataValues[tid] = map[string]interface{}{"filters": []map[string]interface{}{{"projectId": spaceId}}}
		filterAlias := "projectId"
		if slices.Contains(cfg.SpecialRtRouterAliasResultTableList, tid) {
			logger.Infof("composeBkciLevelTableIds: table_id->[%s] in special rt router alias list, use rt bk_biz_id_alias as filter alias", tid)
			alias, ok := s.bkciAliases[bkTenantId][tid]
			if !ok {
				var rt resulttable.ResultTable
				if err := resulttable.NewResultTableQuerySet(mysql.GetDBSession().DB).Select(resulttable.ResultTableDBSchema.BkBizIdAlias).BkTenantIdEq(bkTenantId).TableIdEq(tid).One(&rt); err != nil {
					logger.Errorf("composeBkciLevelTableIds get bk_biz_id_alias for table_id [%s] error, %s", tid, err)
					continue
				}
				alias = rt.BkBizIdAlias
			}
			filterAlias = alias
		}
		options := FilterBuildContext{
			SpaceType:   spaceType,
			SpaceId:     spaceId,
			TableId:     tid,
			FilterAlias: filterAlias,
		}
		// 使用统一抽象方法生成filters
		filters := s.buildFiltersByUsage(options, UsageComposeBkciLevelTableIds)
		dataValues[tid] = map[string]any{"filters": filters}
	}

	// 二段式校验&补充
	dataValuesToRedis := make(map[string]map[string]any)
	for tid, values := range dataValues {
		reformattedTid := reformatTableId(tid)
		dataValuesToRedis[reformattedTid] = values
	}
	return dataValuesToRedis, nil
}

func (s *SpacePusher) loadBkciLevelTables(bkTenantId, spaceType string) ([]string, error) {
	// 过滤空间级的数据源
	dataIds, err := s.getPlatformDataIds(bkTenantId, spaceType)
	if err != nil {
		return nil, err
	}
	if len(dataIds) == 0 {
		return nil, nil
	}
	return s.loadBkciSourceTables(bkTenantId, dataIds)
}

// loadBkciSourceTables 只保留当前租户已关联 VM 或 ES 的结果表。
func (s *SpacePusher) loadBkciSourceTables(bkTenantId string, dataIds []uint) ([]string, error) {
	db := mysql.GetDBSession().DB
	var dsrtList []resulttable.DataSourceResultTable
	if err := resulttable.NewDataSourceResultTableQuerySet(db).Select(resulttable.DataSourceResultTableDBSchema.TableId).BkTenantIdEq(bkTenantId).BkDataIdIn(dataIds...).All(&dsrtList); err != nil {
		return nil, err
	}
	if len(dsrtList) == 0 {
		return nil, nil
	}
	var tableIds []string
	for _, dsrt := range dsrtList {
		tableIds = append(tableIds, dsrt.TableId)
	}
	return s.refineTableIds(bkTenantId, tableIds)
}

// composeBkciOtherTableIds 组装BKCI级别结果表
func (s *SpacePusher) composeBkciOtherTableIds(bkTenantId, spaceType, spaceId string) (map[string]map[string]any, error) {
	logger.Infof("start to push bkci other table_id, space_type [%s], space_id [%s]", spaceType, spaceId)
	// 普通数据源的自有和授权关系均生成路由，容器数据源仍由集群分支处理。
	options := optionx.NewOptions(map[string]any{"includePlatformDataId": false, "excludeClusterDataIDs": true})
	tableIdDataIdMap, err := s.GetSpaceTableIdDataId(bkTenantId, spaceType, spaceId, nil, nil, options)
	if err != nil {
		return nil, err
	}

	if len(tableIdDataIdMap) == 0 {
		return SpaceTableIdValues{}, nil
	}
	tableIDs, err := s.refineTableIds(bkTenantId, mapx.GetMapKeys(tableIdDataIdMap))
	if err != nil {
		return nil, err
	}
	return s.bkciOtherTableValues(spaceType, spaceId, tableIDs), nil
}

func (s *SpacePusher) bkciOtherTableValues(spaceType, spaceID string, tableIDs []string) SpaceTableIdValues {
	values := make(SpaceTableIdValues)
	for _, tid := range tableIDs {
		// 1001 下的主机表和 DBM 表不能覆盖业务路由。
		if strings.HasPrefix(tid, models.SystemTableIdPrefix) || strings.HasPrefix(tid, models.Dbm1001TableIdPrefix) {
			continue
		}
		options := FilterBuildContext{SpaceType: spaceType, SpaceId: spaceID, TableId: tid}
		values[reformatTableId(tid)] = map[string]any{"filters": s.buildFiltersByUsage(options, UsageComposeBkciOtherTableIds)}
	}
	return values
}

func (s *SpacePusher) composeBkciCrossTableIds(bkTenantId, spaceType, spaceId string) (map[string]map[string]any, error) {
	logger.Infof("start to push bkci cross table_id, space_type [%s], space_id [%s]", spaceType, spaceId)
	rtList, err := s.bkciPrefixTables(bkTenantId, models.Bkci1001TableIdPrefix)
	if err != nil {
		return nil, err
	}
	dataValues := make(map[string]map[string]any)
	for _, id := range rtList {
		// dataValues[id] = map[string]interface{}{"filters": []map[string]interface{}{{"projectId": spaceId}}}
		options := FilterBuildContext{
			SpaceType:   spaceType,
			SpaceId:     spaceId,
			TableId:     id,
			FilterAlias: "projectId",
		}
		// 使用统一抽象方法生成filters
		filters := s.buildFiltersByUsage(options, UsageComposeBkciCrossTableIds)
		dataValues[id] = map[string]any{"filters": filters}
	}

	// 添加P4主机数据相关
	rtP4List, err := s.bkciPrefixTables(bkTenantId, models.P4SystemTableIdPrefixToBkCi)
	if err != nil {
		// 当有异常时，返回已有的数据
		return dataValues, err
	}
	for _, id := range rtP4List {
		// dataValues[id] = map[string]interface{}{"filters": []map[string]interface{}{{"devops_id": spaceId}}}
		options := FilterBuildContext{
			SpaceType:   spaceType,
			SpaceId:     spaceId,
			TableId:     id,
			FilterAlias: "devops_id",
		}
		// 使用统一抽象方法生成filters
		filters := s.buildFiltersByUsage(options, UsageComposeBkciCrossTableIds)
		dataValues[id] = map[string]any{"filters": filters}
	}

	// 二段式校验&补充
	dataValuesToRedis := make(map[string]map[string]any)
	for tid, values := range dataValues {
		reformattedTid := reformatTableId(tid)
		dataValuesToRedis[reformattedTid] = values
	}

	return dataValuesToRedis, nil
}

func (s *SpacePusher) bkciPrefixTables(tenant, prefix string) ([]string, error) {
	if rows, ok := s.bkciCrossTables[tenant][prefix]; ok {
		return rows, nil
	}
	var ids []string
	err := mysql.GetDBSession().DB.Model(&resulttable.ResultTable{}).
		Where("bk_tenant_id = ? AND table_id LIKE ?", tenant, prefix+"%").Pluck("table_id", &ids).Error
	return ids, err
}

// PreloadSpaceDependencies loads shared candidates once before the full-refresh workers start.
func (s *SpacePusher) PreloadSpaceDependencies(spaces []space.Space) error {
	needClusters := false
	var bkciIDs []int
	tenants := make(map[string]struct{})
	for _, sp := range spaces {
		needClusters = needClusters || sp.SpaceTypeId == models.SpaceTypeBKCI || sp.SpaceTypeId == models.SpaceTypeBKSAAS
		if sp.SpaceTypeId == models.SpaceTypeBKCI {
			tenants[sp.BkTenantId] = struct{}{}
			bkciIDs = append(bkciIDs, sp.Id)
		}
	}
	if needClusters {
		var rows []bcs.BCSClusterInfo
		if err := bcs.NewBCSClusterInfoQuerySet(mysql.GetDBSession().DB).
			Select(bcs.BCSClusterInfoDBSchema.K8sMetricDataID, bcs.BCSClusterInfoDBSchema.CustomMetricDataID).All(&rows); err != nil {
			return err
		}
		s.clusterDataIDs = make(map[uint]struct{}, len(rows)*2)
		for _, row := range rows {
			s.clusterDataIDs[row.K8sMetricDataID] = struct{}{}
			s.clusterDataIDs[row.CustomMetricDataID] = struct{}{}
		}
	}
	if len(tenants) > 0 {
		var err error
		s.bkciBizTableIDs, err = loadBkciBizTableIDs()
		if err != nil {
			return err
		}
	}
	s.preloadSpaceLogTables(spaces)
	s.bkciLevelTables = make(map[string][]string)
	s.bkciAliases = make(map[string]map[string]string)
	s.bkciCrossTables = make(map[string]map[string][]string)
	for tenant := range tenants {
		s.preloadBkciTables(tenant)
	}
	s.preloadBkciProjectTables(bkciIDs)
	return nil
}

// 只预取无业务、集群关联且最多一个数据源的项目。按空间主键分批，
// 关联条件由 MySQL 匹配，沿用单空间查询的大小写规则和自有、授权范围。
func (s *SpacePusher) preloadBkciProjectTables(ids []int) {
	start := time.Now()
	type source struct {
		tenant string
		id     uint
	}
	projects := make(map[source][]string)
	s.bkciProjectTables = make(map[string][]string, len(ids))
	db := mysql.GetDBSession().DB
	for _, batch := range slicex.ChunkSlice(ids, cfg.DefaultDBFilterSize) {
		var rows []struct {
			BkTenantId string
			SpaceId    string
			DataId     *uint
		}
		err := db.Table("metadata_space AS sp").
			Select("sp.bk_tenant_id, sp.space_id, MIN(ds.bk_data_id) AS data_id").
			Joins(`LEFT JOIN metadata_spaceresource AS r
				ON r.space_type_id = sp.space_type_id AND r.space_id = sp.space_id
				AND r.resource_type IN (?)`, []string{models.SpaceTypeBKCC, models.SpaceTypeBCS}).
			Joins(`LEFT JOIN metadata_spacedatasource AS ds
				ON ds.space_type_id = sp.space_type_id AND ds.space_id = sp.space_id`).
			Where("sp.id IN (?) AND sp.space_type_id = ? AND r.space_id IS NULL", batch, models.SpaceTypeBKCI).
			Group("sp.id, sp.bk_tenant_id, sp.space_id").
			Having("COUNT(DISTINCT ds.bk_data_id) <= 1").Scan(&rows).Error
		if err != nil {
			logger.Warnf("preload BKCI project relations failed: %v", err)
			continue
		}
		for _, row := range rows {
			key := SpaceRouteKeyWithTenant(row.BkTenantId, models.SpaceTypeBKCI, row.SpaceId)
			if row.DataId == nil {
				s.bkciProjectTables[key] = nil
				continue
			}
			if _, cluster := s.clusterDataIDs[*row.DataId]; cluster {
				s.bkciProjectTables[key] = nil
				continue
			}
			src := source{tenant: row.BkTenantId, id: *row.DataId}
			projects[src] = append(projects[src], key)
		}
	}
	// 只合并共享数据源。未命中或读取失败时由原有逐空间逻辑处理。
	for src, keys := range projects {
		if len(keys) < 2 {
			continue
		}
		tables, err := s.loadBkciSourceTables(src.tenant, []uint{src.id})
		if err != nil {
			logger.Warnf("preload BKCI tables for tenant [%s] data_id [%d] failed: %v", src.tenant, src.id, err)
			continue
		}
		for _, key := range keys {
			s.bkciProjectTables[key] = tables
		}
	}
	logger.Infof("preload BKCI project routes: %d/%d projects, cost: %s", len(s.bkciProjectTables), len(ids), time.Since(start))
}

// Only successful batches are installed. An uncovered business or tenant uses the targeted query.
func (s *SpacePusher) preloadSpaceLogTables(spaces []space.Space) {
	// Match SpaceQuerySet.One (First) using the database collation. Two tenants may
	// have space IDs that differ only in case. Other spellings use the targeted lookup.
	var firstIDs []int
	err := mysql.GetDBSession().DB.Model(&space.Space{}).Group("space_type_id, space_id").Pluck("MIN(id)", &firstIDs).Error
	if err != nil {
		logger.Warnf("preload space IDs failed: %v", err)
	}
	byID := make(map[int]*space.Space, len(spaces))
	var bizIDs []int
	for i := range spaces {
		sp := &spaces[i]
		switch sp.SpaceTypeId {
		case models.SpaceTypeBKCC, models.SpaceTypeBKCI, models.SpaceTypeBKSAAS:
		default:
			continue
		}
		byID[sp.Id] = sp
		bizIDs = append(bizIDs, spaceBizID(sp.SpaceTypeId, sp.SpaceId, sp.Id))
	}
	s.spacesByUID = make(map[string]*space.Space, len(byID))
	if err == nil {
		for _, id := range firstIDs {
			if sp := byID[id]; sp != nil {
				s.spacesByUID[sp.SpaceUid()] = sp
			}
		}
	}
	s.logTables = make(map[int]map[string][]string)
	for _, batch := range slicex.ChunkSlice(slicex.RemoveDuplicate(&bizIDs), 0) {
		var rows []struct {
			BkBizId int
			TableId string
			IsES    bool `gorm:"column:is_es"`
		}
		err := mysql.GetDBSession().DB.Table(resulttable.ResultTable{}.TableName()).
			Select("bk_biz_id, table_id, default_storage = ? AS is_es", models.StorageTypeES).
			Where("bk_biz_id IN (?) AND default_storage IN (?) AND is_deleted = ? AND is_enable = ?", batch, []string{models.StorageTypeES, models.StorageTypeDoris}, false, true).
			Find(&rows).Error
		if err != nil {
			logger.Warnf("preload space ES/Doris tables failed: %v", err)
			continue
		}
		for _, id := range batch {
			s.logTables[id] = nil
		}
		for _, row := range rows {
			if s.logTables[row.BkBizId] == nil {
				s.logTables[row.BkBizId] = make(map[string][]string)
			}
			kind := models.StorageTypeDoris
			if row.IsES {
				kind = models.StorageTypeES
			}
			s.logTables[row.BkBizId][kind] = append(s.logTables[row.BkBizId][kind], row.TableId)
		}
	}
}

func (s *SpacePusher) preloadBkciTables(tenant string) {
	s.bkciCrossTables[tenant] = make(map[string][]string)
	for _, prefix := range []string{models.Bkci1001TableIdPrefix, models.P4SystemTableIdPrefixToBkCi} {
		rows, err := s.bkciPrefixTables(tenant, prefix)
		if err != nil {
			logger.Warnf("preload BKCI prefix %s for tenant %s failed: %v", prefix, tenant, err)
			continue
		}
		s.bkciCrossTables[tenant][prefix] = rows
	}
	ids, err := s.loadBkciLevelTables(tenant, models.SpaceTypeBKCI)
	if err != nil {
		logger.Warnf("preload BKCI platform tables for tenant %s failed: %v", tenant, err)
		return
	}
	s.bkciLevelTables[tenant] = ids
	var specialIDs []string
	for _, id := range ids {
		if slices.Contains(cfg.SpecialRtRouterAliasResultTableList, id) {
			specialIDs = append(specialIDs, id)
		}
	}
	aliases := make(map[string]string)
	for _, batch := range slicex.ChunkSlice(specialIDs, 0) {
		var rows []resulttable.ResultTable
		err := resulttable.NewResultTableQuerySet(mysql.GetDBSession().DB).
			Select(resulttable.ResultTableDBSchema.TableId, resulttable.ResultTableDBSchema.BkBizIdAlias).
			BkTenantIdEq(tenant).TableIdIn(batch...).All(&rows)
		if err != nil {
			logger.Warnf("preload BKCI aliases for tenant %s failed: %v", tenant, err)
			continue
		}
		for _, row := range rows {
			aliases[row.TableId] = row.BkBizIdAlias
		}
	}
	s.bkciAliases[tenant] = aliases
}

func loadBkciBizTableIDs() ([]string, error) {
	patterns := []string{models.SystemTableIdPrefix + "%"}
	for _, prefix := range cfg.BkciSpaceAccessPlugins {
		patterns = append(patterns, prefix+"%")
	}
	var rows []resulttable.ResultTable
	if err := resulttable.NewResultTableQuerySet(mysql.GetDBSession().DB).
		Select(resulttable.ResultTableDBSchema.TableId).TableIdsLike(patterns).All(&rows); err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(rows))
	for _, row := range rows {
		ids = append(ids, row.TableId)
	}
	return ids, nil
}

func (s *SpacePusher) findClusterDataIDs(ids []uint) ([]uint, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	excluded := s.clusterDataIDs
	if excluded == nil {
		excluded = make(map[uint]struct{})
		for _, batch := range slicex.ChunkSlice(ids, cfg.DefaultDBFilterSize) {
			var rows []bcs.BCSClusterInfo
			if err := mysql.GetDBSession().DB.Model(&bcs.BCSClusterInfo{}).
				Select("K8sMetricDataID, CustomMetricDataID").Where("K8sMetricDataID IN (?) OR CustomMetricDataID IN (?)", batch, batch).Find(&rows).Error; err != nil {
				return nil, err
			}
			for _, row := range rows {
				excluded[row.K8sMetricDataID] = struct{}{}
				excluded[row.CustomMetricDataID] = struct{}{}
			}
		}
	}
	result := make([]uint, 0)
	for _, id := range ids {
		if _, exists := excluded[id]; exists {
			result = append(result, id)
		}
	}
	return result, nil
}

// composeBksaasOtherTableIds 组装蓝鲸应用非集群数据
func (s *SpacePusher) composeBksaasOtherTableIds(bkTenantId, spaceType, spaceId string) (map[string]map[string]any, error) {
	logger.Infof("start to push bksaas other table_id, space_type [%s], space_id [%s]", spaceType, spaceId)
	options := optionx.NewOptions(map[string]any{"includePlatformDataId": false, "excludeClusterDataIDs": true})
	tableIdDataIdMap, err := s.GetSpaceTableIdDataId(bkTenantId, spaceType, spaceId, nil, nil, options)
	if err != nil {
		return nil, err
	}

	dataValues := make(map[string]map[string]any)
	if len(tableIdDataIdMap) == 0 {
		logger.Errorf("space_type [%s], space_id [%s] not found table_id and data_id", spaceType, spaceId)
		return dataValues, nil
	}
	tableIds := mapx.GetMapKeys(tableIdDataIdMap)
	// 只保留当前租户具备查询链路的结果表。
	tableIds, err = s.refineTableIds(bkTenantId, tableIds)
	if err != nil {
		return nil, err
	}
	for _, tid := range tableIds {
		// 针对非集群的数据，不限制过滤条件
		// dataValues[tid] = map[string]interface{}{"filters": []map[string]interface{}{}}
		options := FilterBuildContext{
			SpaceType: spaceType,
			SpaceId:   spaceId,
			TableId:   tid,
		}
		filters := s.buildFiltersByUsage(options, UsageComposeBksaasOtherTableIds)
		dataValues[tid] = map[string]any{"filters": filters}
	}

	// 二段式校验&补充
	dataValuesToRedis := make(map[string]map[string]any)
	for tid, values := range dataValues {
		reformattedTid := reformatTableId(tid)
		dataValuesToRedis[reformattedTid] = values
	}
	return dataValuesToRedis, nil
}

// composeAllTypeTableIds 组装指定全空间的可以访问的结果表数据
func (s *SpacePusher) composeAllTypeTableIds(spaceType, spaceId string) (map[string]map[string]any, error) {
	logger.Infof("start to push all type table_id, space_type: %s, space_id: %s", spaceType, spaceId)
	// 获取数据空间记录的ID
	// NOTE: ID 需要转换为负值
	dataValues := make(map[string]map[string]any)
	sp, err := s.lookupSpace(spaceType, spaceId)
	if err != nil {
		return dataValues, err
	}

	// format: {"table_id": {"filters": [{"bk_biz_id": "-id"}]}}
	for _, tid := range models.AllSpaceTableIds {
		// dataValues[tid] = map[string]interface{}{"filters": []map[string]interface{}{{"bk_biz_id": strconv.Itoa(-spaceObj.Id)}}}

		options := FilterBuildContext{
			SpaceType:      spaceType,
			SpaceId:        spaceId,
			TableId:        tid,
			ExtraStringVal: strconv.Itoa(-sp.Id),
			FilterAlias:    "bk_biz_id",
		}
		filters := s.buildFiltersByUsage(options, UsageComposeAllTypeTableIds)
		dataValues[tid] = map[string]any{"filters": filters}
	}
	// 二段式校验&补充
	dataValuesToRedis := make(map[string]map[string]any)
	for tid, values := range dataValues {
		reformattedTid := reformatTableId(tid)
		dataValuesToRedis[reformattedTid] = values
	}
	return dataValuesToRedis, nil
}

// ComposeApmAllTypeTableIdValuesBySpace 组装 APM 特殊空间类型的结果表数据（仅限 bkci 和 bksaas）
func (s *SpacePusher) ComposeApmAllTypeTableIdValuesBySpace(rtList []resulttable.ResultTable, spaceList []space.Space) SpaceTableIdValuesBySpace {
	valuesBySpace := make(SpaceTableIdValuesBySpace)
	apmRtListByTenant := make(map[string][]resulttable.ResultTable)
	for _, rt := range rtList {
		if !strings.HasPrefix(rt.TableId, "apm_global.") {
			continue
		}
		apmRtListByTenant[rt.BkTenantId] = append(apmRtListByTenant[rt.BkTenantId], rt)
	}

	for _, sp := range spaceList {
		if sp.SpaceTypeId != models.SpaceTypeBKCI && sp.SpaceTypeId != models.SpaceTypeBKSAAS {
			continue
		}
		apmRtList := apmRtListByTenant[sp.BkTenantId]
		if len(apmRtList) == 0 {
			continue
		}

		key := SpaceRouteKeyWithTenant(sp.BkTenantId, sp.SpaceTypeId, sp.SpaceId)
		if _, ok := valuesBySpace[key]; !ok {
			valuesBySpace[key] = make(SpaceTableIdValues)
		}
		for _, rt := range apmRtList {
			reformattedTableId := reformatTableId(rt.TableId)
			valuesBySpace[key][reformattedTableId] = s.composeApmAllTypeTableIdValue(sp, rt)
		}
	}
	return valuesBySpace
}

func (s *SpacePusher) composeApmAllTypeTableIdValue(sp space.Space, rt resulttable.ResultTable) map[string]any {
	options := FilterBuildContext{
		SpaceType:      sp.SpaceTypeId,
		SpaceId:        sp.SpaceId,
		TableId:        rt.TableId,
		ExtraStringVal: strconv.Itoa(-sp.Id),
		FilterAlias:    rt.BkBizIdAlias,
	}
	filters := s.buildFiltersByUsage(options, UsageComposeAllTypeTableIds)
	return map[string]any{"filters": filters}
}

// SpaceRedisClearer 清理空间路由缓存
type SpaceRedisClearer struct {
	redisClient *redis.Instance
	dbClient    *gorm.DB
}

// NewSpaceRedisClearer 创建 SpaceRedisClearer 对象
func NewSpaceRedisClearer() *SpaceRedisClearer {
	return &SpaceRedisClearer{
		redisClient: redis.GetStorageRedisInstance(),
		dbClient:    mysql.GetDBSession().DB,
	}
}

// ClearSpaceToRt 清理空间路由缓存
func (s *SpaceRedisClearer) ClearSpaceToRt() {
	logger.Info("start to clear space to rt router")
	// 获取redis中所有的空间Uid
	fields, err := s.redisClient.HKeys(cfg.SpaceToResultTableKey)
	if err != nil {
		logger.Errorf("clear space to rt router, get redis key error, %s", err)
		return
	}
	// 获取真实存在的空间
	var spaceList []space.Space
	if err := space.NewSpaceQuerySet(s.dbClient).Select(space.SpaceDBSchema.SpaceTypeId, space.SpaceDBSchema.SpaceId, space.SpaceDBSchema.BkTenantId).All(&spaceList); err != nil {
		logger.Errorf("clear space to rt router, get space list error, %s", err)
		return
	}
	var spaceUidList []string
	for _, spaceObj := range spaceList {
		// 多租户模式下，需要加上租户ID后缀
		if cfg.EnableMultiTenantMode {
			spaceUidList = append(spaceUidList, fmt.Sprintf("%s__%s|%s", spaceObj.SpaceTypeId, spaceObj.SpaceId, spaceObj.BkTenantId))
		} else {
			spaceUidList = append(spaceUidList, fmt.Sprintf("%s__%s", spaceObj.SpaceTypeId, spaceObj.SpaceId))
		}
	}
	// 获取存在于redis，而不在db中的数据，然后针对key进行删除
	fieldSet := slicex.StringList2Set(fields)
	spaceUidSet := slicex.StringList2Set(spaceUidList)
	diff := fieldSet.Difference(spaceUidSet)
	// r如果长度相同，则直接返回
	if diff.Cardinality() == 0 {
		logger.Info("space to rt router, redis key is equal db records")
		return
	}
	// 批量删除
	needDeleteSpaceUidList := slicex.StringSet2List(diff)
	logger.Info("start to delete space to rt router, space_uid_list: %v", needDeleteSpaceUidList)
	if err := s.redisClient.HDel(cfg.SpaceToResultTableKey, needDeleteSpaceUidList...); err != nil {
		logger.Errorf("clear space to rt router, delete redis key error, %s", err)
		return
	}

	logger.Info("clear space to rt router success")
}

// ClearDataLabelToRt 清理数据标签路由缓存
func (s *SpaceRedisClearer) ClearDataLabelToRt() {
	logger.Info("start to clear data label to rt router")
	// 获取redis中对应的fields
	fields, err := s.redisClient.HKeys(cfg.DataLabelToResultTableKey)
	if err != nil {
		logger.Errorf("clear data label to rt router, get redis key error, %s", err)
		return
	}
	// 同时保留旧标签和 Option 别名，并沿用各租户的 Redis key 格式。
	labelTableIds, err := getDataLabelTableIds(s.dbClient, nil, nil, nil)
	if err != nil {
		logger.Errorf("clear data label to rt router, get data label list error, %s", err)
		return
	}
	var datalabelList []string
	for label := range labelTableIds {
		datalabelList = append(datalabelList, label)
	}
	// 获取存在于redis，而不在db中的数据，然后针对key进行删除
	fieldSet := slicex.StringList2Set(fields)
	dataLabelSet := slicex.StringList2Set(datalabelList)
	diff := fieldSet.Difference(dataLabelSet)
	// 如果长度相同，则直接返回
	if diff.Cardinality() == 0 {
		logger.Info("data label to rt router, redis key is equal db records")
		return
	}
	// 批量删除
	needDeleteDataLabelList := slicex.StringSet2List(diff)
	logger.Info("start to delete data label to rt router, data_label_list: %v", needDeleteDataLabelList)
	if err := s.redisClient.HDel(cfg.DataLabelToResultTableKey, needDeleteDataLabelList...); err != nil {
		logger.Errorf("clear data label to rt router, delete redis key error, %s", err)
		return
	}

	logger.Info("clear data label to rt router success")
}

// ClearRtDetail 清理结果表详情
func (s *SpaceRedisClearer) ClearRtDetail() {
	logger.Info("start to clear rt detail")
	// 先完成一次 Redis HSCAN 遍历，再读取 DB 白名单。HSCAN 并非一致性快照，
	// 但在正常的“先提交 DB、后写 Redis”刷新顺序下，这样能缩小合法新 field 被误删的竞态窗口。
	// HSCAN 取代 HKEYS，限制大 hash 的单次执行时间和单次响应；这里仍会累计全部
	// redisFields，后续 validFields 也会全量驻留，因此整体峰值内存不是常量级。
	redisFields := make([]string, 0)
	var cursor uint64
	for {
		fields, nextCursor, err := s.redisClient.HScanFields(
			cfg.ResultTableDetailKey, cursor, int64(cfg.DefaultDBFilterSize),
		)
		if err != nil {
			logger.Errorf("clear rt detail, scan redis fields error, %s", err)
			return
		}
		redisFields = append(redisFields, fields...)
		cursor = nextCursor
		if cursor == 0 {
			break
		}
	}

	validFields := make(map[string]struct{})
	if err := loadResultTableDetailFields(s.dbClient, validFields); err != nil {
		logger.Errorf("clear rt detail, get rt list error, %s", err)
		return
	}

	// HDEL 每批最多 DefaultDBFilterSize 个参数，限制单条命令大小和阻塞时间。
	// HSCAN 可能返回重复 field，重复 HDEL 是幂等的；deletedCount 统计的是提交的候选数，
	// 不是 Redis 实际删除的唯一 field 数。
	deleteBatch := make([]string, 0, cfg.DefaultDBFilterSize)
	deletedCount := 0
	flushDeleteBatch := func() error {
		if len(deleteBatch) == 0 {
			return nil
		}
		if err := s.redisClient.HDel(cfg.ResultTableDetailKey, deleteBatch...); err != nil {
			return err
		}
		deletedCount += len(deleteBatch)
		deleteBatch = deleteBatch[:0]
		return nil
	}
	for _, field := range redisFields {
		if _, exists := validFields[field]; exists {
			continue
		}
		deleteBatch = append(deleteBatch, field)
		if len(deleteBatch) == cfg.DefaultDBFilterSize {
			if err := flushDeleteBatch(); err != nil {
				logger.Errorf("clear rt detail, delete redis key error, %s", err)
				return
			}
		}
	}
	if err := flushDeleteBatch(); err != nil {
		logger.Errorf("clear rt detail, delete redis key error, %s", err)
		return
	}
	if deletedCount == 0 {
		logger.Info("rt detail, redis key is equal db records")
		return
	}
	logger.Infof("clear rt detail success, deleted_count: %d", deletedCount)
}

// loadResultTableDetailFields 流式读取 RT 的必要列，只有启用且未删除的记录
// 进入 Redis field 白名单。
func loadResultTableDetailFields(
	db *gorm.DB,
	validFields map[string]struct{},
) error {
	rows, err := db.Table(resulttable.ResultTable{}.TableName()).
		Select("table_id, bk_tenant_id, is_deleted, is_enable").
		Rows()
	if err != nil {
		return err
	}
	defer rows.Close()

	for rows.Next() {
		var tableID string
		var tenantID sql.NullString
		var isDeleted, isEnable bool
		if err := rows.Scan(&tableID, &tenantID, &isDeleted, &isEnable); err != nil {
			return err
		}
		if isDeleted || !isEnable {
			continue
		}
		validFields[composeTenantRedisKey(tableID, tenantID.String)] = struct{}{}
		reformattedTableID := reformatTableId(tableID)
		if reformattedTableID != tableID {
			validFields[composeTenantRedisKey(reformattedTableID, tenantID.String)] = struct{}{}
		}
	}
	return rows.Err()
}
