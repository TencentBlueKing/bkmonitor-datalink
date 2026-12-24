// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 蓝鲸监控 (BlueKing - Monitor) available.
// Copyright (C) 2026 Tencent. All rights reserved.
// Licensed under the MIT License.

package datasources

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"

	redis "github.com/redis/go-redis/v9"
	"linkd/internal/enrich"
	"linkd/internal/enrich/models"
)

var _ enrich.APMApplicationReader = (*APMApplicationClient)(nil)

const apmApplicationCachePrefix = "kapm:linkd:application:v1:"

// APMApplicationCache 只允许读取 Kingeye 发布的 APM 应用结果。
type APMApplicationCache interface {
	Get(context.Context, string) *redis.StringCmd
}

type apmApplicationCacheValue struct {
	TenantID string  `json:"bk_tenant_id"`
	ID       int64   `json:"application_id"`
	Alias    *string `json:"application_alias"`
	BKBizID  int64   `json:"bk_biz_id"`
	Status   *string `json:"status"`
}

// APMApplicationClient 从 Kingeye Redis 读取租户内的 APM 应用身份。
type APMApplicationClient struct {
	cache APMApplicationCache
}

// NewAPMApplicationClient 绑定只读缓存连接，连接所有权保留在调用方。
func NewAPMApplicationClient(cache APMApplicationCache) *APMApplicationClient {
	return &APMApplicationClient{cache: cache}
}

// FindAPMApplications 根据租户、业务范围和原查找名读取至多一个发布结果。
// 全局业务使用命中应用的实际所属业务。未发布或不存在的 key 返回空结果。
func (c *APMApplicationClient) FindAPMApplications(ctx context.Context, tenantID string, bizID int64, name string, global bool) ([]models.APMApplication, error) {
	if ctx == nil {
		return nil, fmt.Errorf("find APM applications: context must not be nil")
	}
	if tenantID == "" {
		return nil, fmt.Errorf("find APM applications: tenant ID is required")
	}
	if bizID <= 0 {
		return nil, fmt.Errorf("find APM applications: positive business ID is required")
	}
	if name == "" {
		return nil, fmt.Errorf("find APM applications: name is required")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	scope := "global:"
	if !global {
		scope = "biz:" + strconv.FormatInt(bizID, 10) + ":"
	}
	key := apmApplicationCachePrefix + encodeAPMCacheKeySegment(tenantID) + ":" + scope + encodeAPMCacheKeySegment(name)
	raw, err := c.cache.Get(ctx, key).Result()
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, ctxErr
	}
	if errors.Is(err, redis.Nil) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read APM application cache: %w", err)
	}

	var value apmApplicationCacheValue
	if err := json.Unmarshal([]byte(raw), &value); err != nil {
		// JSON 解码错误可能含响应原文，日志只记录响应类别。
		return nil, fmt.Errorf("%w: malformed APM application cache value", enrich.ErrInvalidDataSourceResponse)
	}
	if value.Status != nil {
		switch *value.Status {
		case "ambiguous":
			return nil, fmt.Errorf("%w: APM application name is ambiguous in global business", enrich.ErrInvalidDataSourceResponse)
		case "invalid_match":
			return nil, fmt.Errorf("%w: APM application identity does not match query", enrich.ErrInvalidDataSourceResponse)
		default:
			return nil, fmt.Errorf("%w: unknown APM application cache status", enrich.ErrInvalidDataSourceResponse)
		}
	}
	if value.TenantID != tenantID || value.ID <= 0 || value.BKBizID <= 0 || (!global && value.BKBizID != bizID) || value.Alias == nil {
		return nil, fmt.Errorf("%w: invalid APM application cache identity or alias", enrich.ErrInvalidDataSourceResponse)
	}
	return []models.APMApplication{{
		TenantID: value.TenantID,
		ID:       value.ID,
		Name:     name,
		Alias:    *value.Alias,
		BKBizID:  value.BKBizID,
	}}, nil
}

func encodeAPMCacheKeySegment(value string) string {
	// Python urllib.parse.quote 使用 %20 编码空格，保留 RFC 3986 的非保留字符。
	return strings.ReplaceAll(url.QueryEscape(value), "+", "%20")
}
