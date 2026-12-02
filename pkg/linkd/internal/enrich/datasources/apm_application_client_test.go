// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 蓝鲸监控 (BlueKing - Monitor) available.
// Copyright (C) 2026 Tencent. All rights reserved.
// Licensed under the MIT License.

package datasources

import (
	"context"
	"errors"
	"reflect"
	"testing"

	redis "github.com/redis/go-redis/v9"
	"linkd/internal/enrich"
	"linkd/internal/enrich/models"
)

type apmApplicationCacheStub func(context.Context, string) *redis.StringCmd

func (f apmApplicationCacheStub) Get(ctx context.Context, key string) *redis.StringCmd {
	return f(ctx, key)
}

func TestAPMApplicationClientUsesKingeyeCacheKeys(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		label, tenant, name, key, value string
		global                          bool
		want                            models.APMApplication
	}{
		{
			label:  "stored name",
			tenant: "system", name: "Order-API",
			key:   "kapm:linkd:application:v1:system:biz:42:Order-API",
			value: `{"application_id":17,"bk_biz_id":42,"application_alias":"订单中心","bk_tenant_id":"system"}`,
			want:  models.APMApplication{TenantID: "system", ID: 17, Name: "Order-API", Alias: "订单中心", BKBizID: 42},
		},
		{
			label:  "global normalized name returns actual business and allows empty alias",
			tenant: "system", name: "order_api", global: true,
			key:   "kapm:linkd:application:v1:system:global:order_api",
			value: `{"application_id":17,"bk_biz_id":70,"application_alias":"","bk_tenant_id":"system"}`,
			want:  models.APMApplication{TenantID: "system", ID: 17, Name: "order_api", BKBizID: 70},
		},
		{
			label:  "UTF-8 and delimiters use the publisher's encoding",
			tenant: "tenant:乙", name: "aZ09-._~:/+% 中",
			key:   "kapm:linkd:application:v1:tenant%3A%E4%B9%99:biz:42:aZ09-._~%3A%2F%2B%25%20%E4%B8%AD",
			value: `{"application_id":17,"bk_biz_id":42,"application_alias":"","bk_tenant_id":"tenant:乙"}`,
			want:  models.APMApplication{TenantID: "tenant:乙", ID: 17, Name: "aZ09-._~:/+% 中", BKBizID: 42},
		},
	} {
		t.Run(tc.label, func(t *testing.T) {
			calls := 0
			client := NewAPMApplicationClient(apmApplicationCacheStub(func(_ context.Context, key string) *redis.StringCmd {
				calls++
				if key != tc.key {
					t.Fatalf("GET %q, want %q", key, tc.key)
				}
				return redis.NewStringResult(tc.value, nil)
			}))
			got, err := client.FindAPMApplications(t.Context(), tc.tenant, 42, tc.name, tc.global)
			if err != nil || !reflect.DeepEqual(got, []models.APMApplication{tc.want}) || calls != 1 {
				t.Fatalf("applications=%#v, error=%v, GET calls=%d", got, err, calls)
			}
		})
	}
}

func TestAPMApplicationClientClassifiesEmptyAndInvalidResults(t *testing.T) {
	t.Parallel()
	redisErr := context.DeadlineExceeded
	for _, tc := range []struct {
		name, value string
		global      bool
		getErr      error
		wantErr     error
	}{
		{name: "missing", getErr: redis.Nil},
		{name: "redis timeout", getErr: redisErr, wantErr: redisErr},
		{name: "global ambiguity", value: `{"status":"ambiguous"}`, global: true, wantErr: enrich.ErrInvalidDataSourceResponse},
		{name: "invalid match", value: `{"status":"invalid_match"}`, wantErr: enrich.ErrInvalidDataSourceResponse},
		{name: "unknown status", value: `{"status":"unknown"}`, wantErr: enrich.ErrInvalidDataSourceResponse},
		{name: "invalid JSON", value: `{"application_id":`, wantErr: enrich.ErrInvalidDataSourceResponse},
		{name: "different tenant", value: `{"application_id":17,"bk_biz_id":42,"application_alias":"","bk_tenant_id":"other"}`, global: true, wantErr: enrich.ErrInvalidDataSourceResponse},
		{name: "different business", value: `{"application_id":17,"bk_biz_id":70,"application_alias":"","bk_tenant_id":"system"}`, wantErr: enrich.ErrInvalidDataSourceResponse},
		{name: "missing application ID", value: `{"bk_biz_id":42,"application_alias":"","bk_tenant_id":"system"}`, wantErr: enrich.ErrInvalidDataSourceResponse},
		{name: "string application ID", value: `{"application_id":"17","bk_biz_id":42,"application_alias":"","bk_tenant_id":"system"}`, wantErr: enrich.ErrInvalidDataSourceResponse},
		{name: "nonpositive business", value: `{"application_id":17,"bk_biz_id":0,"application_alias":"","bk_tenant_id":"system"}`, global: true, wantErr: enrich.ErrInvalidDataSourceResponse},
		{name: "missing alias", value: `{"application_id":17,"bk_biz_id":42,"bk_tenant_id":"system"}`, wantErr: enrich.ErrInvalidDataSourceResponse},
		{name: "null alias", value: `{"application_id":17,"bk_biz_id":42,"application_alias":null,"bk_tenant_id":"system"}`, wantErr: enrich.ErrInvalidDataSourceResponse},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := NewAPMApplicationClient(apmApplicationCacheStub(func(_ context.Context, _ string) *redis.StringCmd {
				return redis.NewStringResult(tc.value, tc.getErr)
			}))
			apps, err := client.FindAPMApplications(t.Context(), "system", 42, "order_api", tc.global)
			if len(apps) != 0 || !errors.Is(err, tc.wantErr) {
				t.Fatalf("applications=%#v, error=%v, want no applications and %v", apps, err, tc.wantErr)
			}
		})
	}
}

func TestAPMApplicationClientPropagatesCancellation(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	client := NewAPMApplicationClient(apmApplicationCacheStub(func(gotCtx context.Context, _ string) *redis.StringCmd {
		if gotCtx != ctx {
			t.Fatal("GET did not receive the caller's context")
		}
		cancel()
		return redis.NewStringResult("", redis.Nil)
	}))
	if apps, err := client.FindAPMApplications(ctx, "system", 42, "order_api", false); len(apps) != 0 || !errors.Is(err, context.Canceled) {
		t.Fatalf("applications=%#v, error=%v, want cancellation", apps, err)
	}
}
