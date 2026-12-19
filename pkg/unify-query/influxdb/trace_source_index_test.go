package influxdb

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	miniredis "github.com/alicebob/miniredis/v2"
	goRedis "github.com/go-redis/redis/v8"
	"github.com/stretchr/testify/require"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/metadata"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/mock"
	innerRedis "github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/redis"
	routerInfluxdb "github.com/TencentBlueKing/bkmonitor-datalink/pkg/utils/router/influxdb"
)

func setupTraceRouterFixture(t *testing.T, kvPath string) (*miniredis.Miniredis, *goRedis.Client, *SpaceTsDbRouter) {
	t.Helper()
	mock.Init()
	ctx := metadata.InitHashID(context.Background())

	if globalSpaceTsDbRouter != nil {
		_ = globalSpaceTsDbRouter.Stop()
		globalSpaceTsDbRouter = nil
	}
	prevMultiTenant := MultiTenantMode
	MultiTenantMode = true
	t.Cleanup(func() {
		if globalSpaceTsDbRouter != nil {
			_ = globalSpaceTsDbRouter.Stop()
			globalSpaceTsDbRouter = nil
		}
		MultiTenantMode = prevMultiTenant
	})

	mr, err := miniredis.Run()
	require.NoError(t, err)
	t.Cleanup(mr.Close)

	client := goRedis.NewClient(&goRedis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })

	err = innerRedis.SetInstance(ctx, "bkmonitorv3:unify-query", "bkmonitorv3", &goRedis.UniversalOptions{
		Addrs: []string{mr.Addr()},
	})
	require.NoError(t, err)

	router, err := SetSpaceTsDbRouter(ctx, kvPath, "trace_index_test", "bkmonitorv3:spaces", 100, true)
	require.NoError(t, err)
	return mr, client, router
}

func TestTraceSourceIndexLifecycleAndCrossTenantLookup(t *testing.T) {
	ctx := metadata.InitHashID(context.Background())
	kvPath := filepath.Join(t.TempDir(), "trace_router.db")
	mr, client, router := setupTraceRouterFixture(t, kvPath)

	sharedJSON := `{
		"storage_id": 27,
		"storage_type": "elasticsearch",
		"db": "trace_pool01",
		"measurement": "__default__",
		"source_type": "log",
		"is_shared": true,
		"trace_sources": [
			{
				"bk_tenant_id": "tenant_a",
				"bk_biz_id": 100,
				"app_name": "shop",
				"is_active": true,
				"retention": 7,
				"updated_at": 1796608800,
				"history_link_info": [
					{
						"table_id": "100_bkapm.trace_shop",
						"route_tenant": "tenant_a",
						"is_shared": false,
						"switched_at": 1796608800,
						"retention": 14
					}
				]
			}
		]
	}`
	exclusiveJSON := `{
		"storage_id": 40,
		"storage_type": "bk_sql",
		"db": "100_trace_cold",
		"measurement": "doris",
		"is_shared": false,
		"trace_sources": []
	}`
	staleJSON := `{
		"storage_id": 16,
		"storage_type": "elasticsearch",
		"db": "trace_stale",
		"measurement": "__default__",
		"is_shared": false,
		"trace_sources": [
			{
				"bk_tenant_id": "tenant_a",
				"bk_biz_id": 101,
				"app_name": "old_app",
				"is_active": true,
				"retention": 7,
				"updated_at": 1796600000,
				"history_link_info": []
			}
		]
	}`

	require.NoError(t, client.HSet(ctx, "bkmonitorv3:spaces:result_table_detail",
		"apm_global.shared_trace_0001|system", sharedJSON,
		"100_bkapm.trace_shop|tenant_a", exclusiveJSON,
		"101_bkapm.trace_old|tenant_a", staleJSON,
	).Err())

	// 1. 全量加载建立正向索引，并验证跨租户 GetResultTableByTenant 不改写请求用户租户
	require.True(t, router.loadRouter(ctx, routerInfluxdb.ResultTableDetailKey, false))

	shopKey := TraceAppKey{BkTenantID: "tenant_a", BkBizID: 100, AppName: "shop"}
	route, status := router.LookupTraceApp(ctx, shopKey)
	require.Equal(t, TraceRouteOK, status)
	require.NotNil(t, route)
	require.Equal(t, "apm_global.shared_trace_0001", route.TableID)
	require.Equal(t, "system", route.RouteTenant)
	require.True(t, route.IsShared)
	require.Len(t, route.Source.HistoryLinkInfo, 1)
	require.Equal(t, "tenant_a", route.Source.HistoryLinkInfo[0].RouteTenant)

	userCtx := metadata.InitHashID(context.Background())
	metadata.SetUser(userCtx, &metadata.User{TenantID: "tenant_a", SpaceUID: "bkcc__100"})
	sharedRT := router.GetResultTableByTenant(userCtx, "system", "apm_global.shared_trace_0001", false)
	require.NotNil(t, sharedRT)
	require.Equal(t, int64(27), sharedRT.StorageId)
	require.True(t, sharedRT.IsShared)
	require.True(t, sharedRT.HasTraceSources)
	require.Equal(t, "tenant_a", metadata.GetUser(userCtx).TenantID)

	// 2. 模拟重启复用同一 bbolt 文件（msgp 字节完全相同），全量扫描仍完整重建内存正向索引
	require.NoError(t, router.Stop())
	globalSpaceTsDbRouter = nil
	require.NoError(t, innerRedis.SetInstance(ctx, "bkmonitorv3:unify-query", "bkmonitorv3", &goRedis.UniversalOptions{
		Addrs: []string{mr.Addr()},
	}))
	router2, err := SetSpaceTsDbRouter(ctx, kvPath, "trace_index_test", "bkmonitorv3:spaces", 100, true)
	require.NoError(t, err)
	require.True(t, router2.loadRouter(ctx, routerInfluxdb.ResultTableDetailKey, false))
	route2, status2 := router2.LookupTraceApp(ctx, shopKey)
	require.Equal(t, TraceRouteOK, status2)
	require.NotNil(t, route2)
	require.Equal(t, "apm_global.shared_trace_0001", route2.TableID)

	// 3. Redis 删除陈旧 field 后再次全量加载：索引与 bbolt 同步清理，不残留
	require.NoError(t, client.HDel(ctx, "bkmonitorv3:spaces:result_table_detail", "101_bkapm.trace_old|tenant_a").Err())
	require.True(t, router2.loadRouter(ctx, routerInfluxdb.ResultTableDetailKey, false))
	_, oldStatus := router2.LookupTraceApp(ctx, TraceAppKey{BkTenantID: "tenant_a", BkBizID: 101, AppName: "old_app"})
	require.Equal(t, TraceRouteMissing, oldStatus)
	require.Nil(t, router2.GetResultTableByTenant(userCtx, "tenant_a", "101_bkapm.trace_old", true))

	// 4. ReloadByChannel 遇到 redis.Nil 时自动删除本地记录并撤回正向索引贡献
	require.NoError(t, client.HDel(ctx, "bkmonitorv3:spaces:result_table_detail", "apm_global.shared_trace_0001|system").Err())
	require.NoError(t, router2.ReloadByChannel(ctx, routerInfluxdb.ResultTableDetailChannelKey, "apm_global.shared_trace_0001|system"))
	_, afterDelStatus := router2.LookupTraceApp(ctx, shopKey)
	require.Equal(t, TraceRouteMissing, afterDelStatus)
	require.Nil(t, router2.GetResultTableByTenant(userCtx, "system", "apm_global.shared_trace_0001", true))

	// 5. 双当前表冲突：重读后若仍冲突返回 TraceRouteConflict；若 Redis 已收敛则重读后恢复 TraceRouteOK
	conflictExclusiveJSON := `{
		"storage_id": 40,
		"storage_type": "bk_sql",
		"db": "100_trace_cold",
		"measurement": "doris",
		"is_shared": false,
		"trace_sources": [
			{
				"bk_tenant_id": "tenant_a",
				"bk_biz_id": 100,
				"app_name": "shop",
				"is_active": true,
				"retention": 14,
				"updated_at": 1796608700,
				"history_link_info": []
			}
		]
	}`
	require.NoError(t, client.HSet(ctx, "bkmonitorv3:spaces:result_table_detail",
		"apm_global.shared_trace_0001|system", sharedJSON,
		"100_bkapm.trace_shop|tenant_a", conflictExclusiveJSON,
	).Err())
	require.True(t, router2.loadRouter(ctx, routerInfluxdb.ResultTableDetailKey, false))
	router2.ensureTraceIndex().cooldownWindow = time.Nanosecond

	_, conflictStatus := router2.LookupTraceApp(ctx, shopKey)
	require.Equal(t, TraceRouteConflict, conflictStatus)

	// Redis 侧旧表清空为 trace_sources: [] 后，再次查询触发重读并收敛到共享表
	require.NoError(t, client.HSet(ctx, "bkmonitorv3:spaces:result_table_detail",
		"100_bkapm.trace_shop|tenant_a", exclusiveJSON,
	).Err())
	time.Sleep(time.Millisecond)
	converged, convergedStatus := router2.LookupTraceApp(ctx, shopKey)
	require.Equal(t, TraceRouteOK, convergedStatus)
	require.NotNil(t, converged)
	require.Equal(t, "apm_global.shared_trace_0001", converged.TableID)
	_ = mr
}
