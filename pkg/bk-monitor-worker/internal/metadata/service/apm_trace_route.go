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
	"cmp"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"github.com/jinzhu/gorm"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/internal/metadata/models/storage"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/utils/slicex"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/utils/logger"
)

const (
	apmSharedTablePrefix      = "apm_global.shared_"
	apmSharedTraceTablePrefix = "apm_global.shared_trace_"
	apmDefaultRouteTenant     = "system"
)

type apmTraceSourceRow struct {
	BkTenantID      string     `gorm:"column:bk_tenant_id"`
	BkBizID         int        `gorm:"column:bk_biz_id"`
	AppName         string     `gorm:"column:app_name"`
	ResultTableID   string     `gorm:"column:result_table_id"`
	IsEnabled       bool       `gorm:"column:is_enabled"`
	IsEnabledTrace  bool       `gorm:"column:is_enabled_trace"`
	HistoryLinkInfo string     `gorm:"column:history_link_info"`
	UpdateTime      *time.Time `gorm:"column:update_time"`
}

type apmRawHistoryLink struct {
	TableID    string `json:"table_id"`
	SwitchedAt int64  `json:"switched_at"`
	Retention  int    `json:"retention"`
}

type apmTraceHistoryLink struct {
	TableID     string `json:"table_id"`
	RouteTenant string `json:"route_tenant"`
	IsShared    bool   `json:"is_shared"`
	SwitchedAt  int64  `json:"switched_at"`
	Retention   int    `json:"retention"`
}

type apmTraceSource struct {
	BkTenantID      string                `json:"bk_tenant_id"`
	BkBizID         int                   `json:"bk_biz_id"`
	AppName         string                `json:"app_name"`
	IsActive        bool                  `json:"is_active"`
	Retention       int                   `json:"retention"`
	UpdatedAt       int64                 `json:"updated_at"`
	HistoryLinkInfo []apmTraceHistoryLink `json:"history_link_info"`
}

type apmTraceTableMeta struct {
	IsShared     bool
	TraceSources []apmTraceSource
}

func isAPMSharedTraceTable(tableID string) bool {
	return strings.HasPrefix(tableID, apmSharedTablePrefix)
}

func looksLikeAPMTraceTable(tableID string) bool {
	return strings.HasPrefix(tableID, apmSharedTraceTablePrefix) || strings.Contains(tableID, "_bkapm.trace_")
}

// loadAPMTraceSources 批量读取候选结果表对应的 APM Trace 应用归属与迁出历史。
// 查询 APM 表失败时直接返回错误，阻断本次写入以保留 Redis 旧值。
func loadAPMTraceSources(
	db *gorm.DB,
	bkTenantID string,
	candidateTableIDs []string,
	esMap map[string]storage.ESStorage,
	dorisMap map[string]storage.DorisStorage,
) (map[string]apmTraceTableMeta, error) {
	if len(candidateTableIDs) == 0 {
		return map[string]apmTraceTableMeta{}, nil
	}

	sortedTableIDs := uniqueSortedTableIDs(candidateTableIDs)
	var rows []apmTraceSourceRow
	for _, batch := range slicex.ChunkSlice(sortedTableIDs, resultTableDetailBatchSize) {
		var batchRows []apmTraceSourceRow
		err := db.Table("apm_tracedatasource AS ds").
			Select(`
				app.bk_tenant_id, ds.bk_biz_id, ds.app_name, ds.result_table_id,
				app.is_enabled, app.is_enabled_trace, ds.history_link_info, app.update_time`).
			Joins(`INNER JOIN apm_apmapplication AS app
				ON app.bk_biz_id = ds.bk_biz_id
				AND app.app_name = ds.app_name
				AND app.is_deleted = 0`).
			Where("ds.result_table_id IN (?)", batch).
			Find(&batchRows).Error
		if err != nil {
			return nil, err
		}
		rows = append(rows, batchRows...)
	}

	return resolveAPMTraceSources(bkTenantID, sortedTableIDs, rows, esMap, dorisMap), nil
}

func resolveAPMTraceSources(
	bkTenantID string,
	candidateTableIDs []string,
	rows []apmTraceSourceRow,
	esMap map[string]storage.ESStorage,
	dorisMap map[string]storage.DorisStorage,
) map[string]apmTraceTableMeta {
	rowsByTable := make(map[string][]apmTraceSourceRow)
	traceTableSet := make(map[string]struct{})
	for _, tableID := range candidateTableIDs {
		if looksLikeAPMTraceTable(tableID) {
			traceTableSet[tableID] = struct{}{}
		}
	}
	for _, row := range rows {
		rowsByTable[row.ResultTableID] = append(rowsByTable[row.ResultTableID], row)
		traceTableSet[row.ResultTableID] = struct{}{}
	}
	if len(traceTableSet) == 0 {
		return map[string]apmTraceTableMeta{}
	}

	result := make(map[string]apmTraceTableMeta, len(traceTableSet))
	for _, tableID := range candidateTableIDs {
		if _, isTrace := traceTableSet[tableID]; !isTrace {
			continue
		}
		isShared := isAPMSharedTraceTable(tableID)
		matched := make([]apmTraceSourceRow, 0, len(rowsByTable[tableID]))
		for _, row := range rowsByTable[tableID] {
			if !isShared && row.BkTenantID != bkTenantID {
				continue
			}
			matched = append(matched, row)
		}
		if len(matched) == 0 {
			result[tableID] = apmTraceTableMeta{
				IsShared:     isShared,
				TraceSources: []apmTraceSource{},
			}
			continue
		}

		retention := resolveCurrentTraceRetention(bkTenantID, tableID, esMap, dorisMap)
		sources := make([]apmTraceSource, 0, len(matched))
		for _, row := range matched {
			var updatedAt int64
			if row.UpdateTime != nil && !row.UpdateTime.IsZero() {
				updatedAt = row.UpdateTime.Unix()
			}
			sources = append(sources, apmTraceSource{
				BkTenantID:      row.BkTenantID,
				BkBizID:         row.BkBizID,
				AppName:         row.AppName,
				IsActive:        row.IsEnabled && row.IsEnabledTrace,
				Retention:       retention,
				UpdatedAt:       updatedAt,
				HistoryLinkInfo: parseAPMTraceHistoryLinks(row.BkTenantID, row.HistoryLinkInfo),
			})
		}
		slices.SortFunc(sources, func(a, b apmTraceSource) int {
			return cmp.Or(
				cmp.Compare(a.BkTenantID, b.BkTenantID),
				cmp.Compare(a.BkBizID, b.BkBizID),
				cmp.Compare(a.AppName, b.AppName),
			)
		})
		result[tableID] = apmTraceTableMeta{
			IsShared:     isShared,
			TraceSources: sources,
		}
	}
	return result
}

func resolveCurrentTraceRetention(
	bkTenantID, tableID string,
	esMap map[string]storage.ESStorage,
	dorisMap map[string]storage.DorisStorage,
) int {
	if es, ok := esMap[tableID]; ok && es.Retention > 0 {
		return es.Retention
	}
	if doris, ok := dorisMap[tableID]; ok && doris.ExpireDays != nil && *doris.ExpireDays > 0 {
		return *doris.ExpireDays
	}
	logger.Warnf("compose apm trace sources: retention missing, tenant [%s], table_id [%s]", bkTenantID, tableID)
	return 0
}

func parseAPMTraceHistoryLinks(appTenantID, raw string) []apmTraceHistoryLink {
	links := []apmTraceHistoryLink{}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "null" {
		return links
	}
	var parsed []apmRawHistoryLink
	if err := json.Unmarshal([]byte(trimmed), &parsed); err != nil {
		logger.Warnf("compose apm trace sources: invalid history_link_info skipped, err [%s]", err)
		return links
	}
	for _, item := range parsed {
		if item.TableID == "" {
			continue
		}
		itemIsShared := isAPMSharedTraceTable(item.TableID)
		routeTenant := appTenantID
		if itemIsShared {
			routeTenant = apmDefaultRouteTenant
		}
		links = append(links, apmTraceHistoryLink{
			TableID:     item.TableID,
			RouteTenant: routeTenant,
			IsShared:    itemIsShared,
			SwitchedAt:  item.SwitchedAt,
			Retention:   item.Retention,
		})
	}
	return links
}
