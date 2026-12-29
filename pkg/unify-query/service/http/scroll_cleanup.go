package http

import (
	"context"
	"fmt"

	"github.com/spf13/cast"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/metadata"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/query/structured"
	redisUtil "github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/redis"
)

// 保持已发布版本的会话键，升级和回滚后仍能读取同一次下载的最新游标。
// query 是 JSON 对象，会话与锁的首个 Redis hash tag 相同。
func scrollSessionKey(user *metadata.User, query string, flags metadata.EffectiveQueryFlags) string {
	key := fmt.Sprintf("%s:%s", user.Name, query)
	if flags.DorisDirectQuery {
		key += ":doris_direct_query=true"
	}
	if flags.VMDirectQuery {
		key += ":vm_direct_query=true"
	}
	return key
}

// 普通路由保留旧版分支键；只有同表、同 StorageID 同时访问两种 ES 来源时才区分游标。
func scrollSliceKey(query *metadata.Query, nativeESRoutes map[string]bool) string {
	key := query.TableUUID()
	route := *query
	route.SliceID = ""
	if query.StorageType == metadata.ElasticsearchStorageType && query.SourceType == structured.BkData && nativeESRoutes[route.TableUUID()] {
		key += "|bkdata"
	}
	return key
}

// checkLegacyBkSqlScrollSlices 拦截旧版跨表 scroll 会话续读：
// 当查询计划需要按 PaginationDB 隔离 BKSQL 目标，但 Redis 会话仍保存旧基础键分片时，
// 旧分片进度无法拆分到多张物理表，且旧分片会阻止 session.Done() 返回 true。
func checkLegacyBkSqlScrollSlices(queries metadata.QueryReference, session *redisUtil.ScrollSession) error {
	var checkErr error
	queries.Range("", func(query *metadata.Query) {
		if checkErr != nil || query == nil || query.QueryBackend == metadata.DorisStorageType || query.PaginationDB == "" {
			return
		}
		for i := 0; i < session.SliceLength(); i++ {
			baseQry := *query
			baseQry.SliceID = cast.ToString(i)
			baseKey := baseQry.BaseTableUUID()
			if session.HasSlice(baseKey) {
				checkErr = fmt.Errorf("ambiguous legacy scroll slice %s across multiple BKSQL targets, please restart export with clear_cache", baseKey)
				return
			}
		}
	})
	return checkErr
}

// setScrollTarget 首次遇到 ES 分片时保存清理路由，随后随会话一起持久化。
// 已保存的目标保持不变，确保回收仍使用该游标所属的存储和空间。
func setScrollTarget(ctx context.Context, slice *redisUtil.SliceStatus, query *metadata.Query) {
	if query.StorageType != metadata.ElasticsearchStorageType || slice.ScrollTarget != nil {
		return
	}
	user := metadata.GetUser(ctx)
	slice.ScrollTarget = &redisUtil.ElasticsearchScrollTarget{
		StorageID: query.StorageID, SourceType: query.SourceType,
		SpaceUID: user.SpaceUID, TenantID: user.TenantID,
	}
}
