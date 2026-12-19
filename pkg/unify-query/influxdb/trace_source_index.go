// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package influxdb

import (
	"context"
	"sort"
	"strings"
	"sync"
	"time"

	routerInfluxdb "github.com/TencentBlueKing/bkmonitor-datalink/pkg/utils/router/influxdb"
)

const defaultTraceRouteReloadCooldown = 5 * time.Second

// TraceAppKey 唯一标识一个 APM 应用的 Trace 路由正向索引键。
type TraceAppKey struct {
	BkTenantID string
	BkBizID    int
	AppName    string
}

// TraceRouteStatus 表示按应用查找 Trace 当前表归属的判定状态。
type TraceRouteStatus uint8

const (
	TraceRouteOK TraceRouteStatus = iota
	TraceRouteMissing
	TraceRouteConflict
)

// TraceAppRoute 记录某张 Redis result_table_detail field 为应用声明的当前表与历史表链。
type TraceAppRoute struct {
	Field       string
	TableID     string
	RouteTenant string
	IsShared    bool
	Source      routerInfluxdb.TraceSource
}

// traceSourceIndex 仅维护正向索引 (tenant, biz, app) -> 当前表与历史表链；
// byField 仅用于在单张 Redis field 更新或删除时精确撤回该 field 的贡献，不对外暴露按表反查接口。
type traceSourceIndex struct {
	mu             sync.RWMutex
	byApp          map[TraceAppKey]map[string]TraceAppRoute
	byField        map[string][]TraceAppKey
	cooldown       map[TraceAppKey]time.Time
	cooldownWindow time.Duration
	nowFunc        func() time.Time
}

func newTraceSourceIndex() *traceSourceIndex {
	return &traceSourceIndex{
		byApp:          make(map[TraceAppKey]map[string]TraceAppRoute),
		byField:        make(map[string][]TraceAppKey),
		cooldown:       make(map[TraceAppKey]time.Time),
		cooldownWindow: defaultTraceRouteReloadCooldown,
		nowFunc:        time.Now,
	}
}

func splitResultTableDetailField(field string) (tableID, routeTenant string) {
	idx := strings.LastIndex(field, "|")
	if idx < 0 {
		return field, ""
	}
	return field[:idx], field[idx+1:]
}

func (idx *traceSourceIndex) addFieldLocked(field string, detail *routerInfluxdb.ResultTableDetail) {
	if detail == nil || !detail.HasTraceSources || len(detail.TraceSources) == 0 {
		return
	}
	tableID, routeTenant := splitResultTableDetailField(field)
	if tableID == "" {
		tableID = detail.TableId
	}
	isShared := detail.IsShared || strings.HasPrefix(tableID, "apm_global.shared_")
	keys := make([]TraceAppKey, 0, len(detail.TraceSources))
	for _, src := range detail.TraceSources {
		if src.AppName == "" {
			continue
		}
		appKey := TraceAppKey{
			BkTenantID: src.BkTenantID,
			BkBizID:    src.BkBizID,
			AppName:    src.AppName,
		}
		if _, ok := idx.byApp[appKey]; !ok {
			idx.byApp[appKey] = make(map[string]TraceAppRoute)
		}
		historyCopy := append([]routerInfluxdb.TraceHistoryLink(nil), src.HistoryLinkInfo...)
		srcCopy := src
		srcCopy.HistoryLinkInfo = historyCopy
		idx.byApp[appKey][field] = TraceAppRoute{
			Field:       field,
			TableID:     tableID,
			RouteTenant: routeTenant,
			IsShared:    isShared,
			Source:      srcCopy,
		}
		keys = append(keys, appKey)
	}
	if len(keys) > 0 {
		idx.byField[field] = keys
	}
}

func (idx *traceSourceIndex) removeFieldLocked(field string) {
	keys, ok := idx.byField[field]
	if !ok {
		return
	}
	for _, key := range keys {
		if providers, exists := idx.byApp[key]; exists {
			delete(providers, field)
			if len(providers) == 0 {
				delete(idx.byApp, key)
			}
		}
	}
	delete(idx.byField, field)
}

// ReplaceAll 在完整全量扫描成功后原子替换内存正向索引。
func (idx *traceSourceIndex) ReplaceAll(snapshot map[string]*routerInfluxdb.ResultTableDetail) {
	nextByApp := make(map[TraceAppKey]map[string]TraceAppRoute)
	nextByField := make(map[string][]TraceAppKey)
	tmp := &traceSourceIndex{
		byApp:   nextByApp,
		byField: nextByField,
	}
	for field, detail := range snapshot {
		tmp.addFieldLocked(field, detail)
	}

	idx.mu.Lock()
	idx.byApp = nextByApp
	idx.byField = nextByField
	idx.mu.Unlock()
}

// UpsertField 按单个 Redis field 先撤回旧贡献，再写入新贡献。
func (idx *traceSourceIndex) UpsertField(field string, detail *routerInfluxdb.ResultTableDetail) {
	idx.mu.Lock()
	idx.removeFieldLocked(field)
	idx.addFieldLocked(field, detail)
	idx.mu.Unlock()
}

// DeleteField 撤回指定 Redis field 的所有正向索引贡献。
func (idx *traceSourceIndex) DeleteField(field string) {
	idx.mu.Lock()
	idx.removeFieldLocked(field)
	idx.mu.Unlock()
}

func (idx *traceSourceIndex) lookup(key TraceAppKey) []TraceAppRoute {
	idx.mu.RLock()
	providers := idx.byApp[key]
	if len(providers) == 0 {
		idx.mu.RUnlock()
		return nil
	}
	routes := make([]TraceAppRoute, 0, len(providers))
	for _, route := range providers {
		route.Source.HistoryLinkInfo = append([]routerInfluxdb.TraceHistoryLink(nil), route.Source.HistoryLinkInfo...)
		routes = append(routes, route)
	}
	idx.mu.RUnlock()

	sort.Slice(routes, func(i, j int) bool {
		return routes[i].Field < routes[j].Field
	})
	return routes
}

func (idx *traceSourceIndex) allowReload(key TraceAppKey) bool {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	now := idx.nowFunc()
	if last, ok := idx.cooldown[key]; ok && now.Sub(last) < idx.cooldownWindow {
		return false
	}
	idx.cooldown[key] = now
	return true
}

func (r *SpaceTsDbRouter) ensureTraceIndex() *traceSourceIndex {
	r.traceIndexOnce.Do(func() {
		r.traceIndex = newTraceSourceIndex()
	})
	return r.traceIndex
}

// LookupTraceApp 按 (bk_tenant_id, bk_biz_id, app_name) 查找当前表及迁出历史表链。
// 发现同一应用同时挂在多张当前表时，按冷却窗口定向重读相关 Redis field 以促成迁移收敛；
// 若仍未收敛则返回 TraceRouteConflict。
func (r *SpaceTsDbRouter) LookupTraceApp(ctx context.Context, key TraceAppKey) (*TraceAppRoute, TraceRouteStatus) {
	idx := r.ensureTraceIndex()
	routes := idx.lookup(key)
	if len(routes) == 1 {
		return &routes[0], TraceRouteOK
	}

	if len(routes) > 1 {
		if r.router != nil && idx.allowReload(key) {
			for _, route := range routes {
				_ = r.ReloadByChannel(ctx, routerInfluxdb.ResultTableDetailChannelKey, route.Field)
			}
			routes = idx.lookup(key)
		}
		switch len(routes) {
		case 1:
			return &routes[0], TraceRouteOK
		case 0:
			return nil, TraceRouteMissing
		default:
			return nil, TraceRouteConflict
		}
	}

	// 零归属：允许按冷却时间执行一次外部定向刷新（例如旧表先清空、新表通知在途场景）
	if r.zeroOwnerReloadHook != nil && idx.allowReload(key) {
		r.zeroOwnerReloadHook(ctx, key)
		routes = idx.lookup(key)
		switch len(routes) {
		case 1:
			return &routes[0], TraceRouteOK
		case 0:
			return nil, TraceRouteMissing
		default:
			return nil, TraceRouteConflict
		}
	}
	return nil, TraceRouteMissing
}

// GetResultTableByTenant 按表自身的路由租户直接读取 ResultTableDetail，不修改请求上下文中的用户租户。
// 用于普通租户访问 default("system") 共享表或跨租户历史表场景。
func (r *SpaceTsDbRouter) GetResultTableByTenant(
	ctx context.Context, routeTenant string, tableID string, ignoreKeyNotFound bool,
) *routerInfluxdb.ResultTableDetail {
	key := tableID
	if MultiTenantMode && routeTenant != "" {
		key = tableID + "|" + routeTenant
	}
	genericRet := r.Get(ctx, routerInfluxdb.ResultTableDetailKey, key, true, ignoreKeyNotFound)
	if genericRet != nil {
		return genericRet.(*routerInfluxdb.ResultTableDetail)
	}
	return nil
}
