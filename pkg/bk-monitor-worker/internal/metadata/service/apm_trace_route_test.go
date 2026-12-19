package service

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/internal/metadata/models/storage"
)

func TestResolveAPMTraceSources(t *testing.T) {
	updatedAt := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	dorisExpire := 15

	tests := []struct {
		name              string
		bkTenantID        string
		candidateTableIDs []string
		rows              []apmTraceSourceRow
		esMap             map[string]storage.ESStorage
		dorisMap          map[string]storage.DorisStorage
		want              map[string]apmTraceTableMeta
	}{
		{
			name:              "普通租户接入 system 共享表并保留历史独享表路由租户",
			bkTenantID:        "system",
			candidateTableIDs: []string{"apm_global.shared_trace_0001"},
			rows: []apmTraceSourceRow{
				{
					BkTenantID:      "tenant_a",
					BkBizID:         100,
					AppName:         "shop",
					ResultTableID:   "apm_global.shared_trace_0001",
					IsEnabled:       true,
					IsEnabledTrace:  true,
					HistoryLinkInfo: `[{"table_id":"100_bkapm.trace_shop","switched_at":1796608800,"retention":14}]`,
					UpdateTime:      &updatedAt,
				},
				{
					BkTenantID:      "system",
					BkBizID:         2,
					AppName:         "pay",
					ResultTableID:   "apm_global.shared_trace_0001",
					IsEnabled:       true,
					IsEnabledTrace:  true,
					HistoryLinkInfo: `[]`,
					UpdateTime:      &updatedAt,
				},
			},
			esMap: map[string]storage.ESStorage{
				"apm_global.shared_trace_0001": {TableID: "apm_global.shared_trace_0001", Retention: 7},
			},
			want: map[string]apmTraceTableMeta{
				"apm_global.shared_trace_0001": {
					IsShared: true,
					TraceSources: []apmTraceSource{
						{
							BkTenantID:      "system",
							BkBizID:         2,
							AppName:         "pay",
							IsActive:        true,
							Retention:       7,
							UpdatedAt:       updatedAt.Unix(),
							HistoryLinkInfo: []apmTraceHistoryLink{},
						},
						{
							BkTenantID: "tenant_a",
							BkBizID:    100,
							AppName:    "shop",
							IsActive:   true,
							Retention:  7,
							UpdatedAt:  updatedAt.Unix(),
							HistoryLinkInfo: []apmTraceHistoryLink{
								{
									TableID:     "100_bkapm.trace_shop",
									RouteTenant: "tenant_a",
									IsShared:    false,
									SwitchedAt:  1796608800,
									Retention:   14,
								},
							},
						},
					},
				},
			},
		},
		{
			name:              "共享表全部应用迁出后保持 is_shared=true 且 trace_sources 为空切片",
			bkTenantID:        "system",
			candidateTableIDs: []string{"apm_global.shared_trace_0002"},
			esMap: map[string]storage.ESStorage{
				"apm_global.shared_trace_0002": {TableID: "apm_global.shared_trace_0002", Retention: 7},
			},
			want: map[string]apmTraceTableMeta{
				"apm_global.shared_trace_0002": {
					IsShared:     true,
					TraceSources: []apmTraceSource{},
				},
			},
		},
		{
			name:              "独享表过滤其他租户、保留停用应用 is_active=false 并回退 Doris expire_days",
			bkTenantID:        "tenant_a",
			candidateTableIDs: []string{"100_bkapm.trace_shop", "normal.logs"},
			rows: []apmTraceSourceRow{
				{
					BkTenantID:      "tenant_a",
					BkBizID:         100,
					AppName:         "shop",
					ResultTableID:   "100_bkapm.trace_shop",
					IsEnabled:       true,
					IsEnabledTrace:  false,
					HistoryLinkInfo: `[{"table_id":"apm_global.shared_trace_0001","switched_at":1796605200,"retention":7}]`,
					UpdateTime:      &updatedAt,
				},
				{
					BkTenantID:     "tenant_b",
					BkBizID:        102,
					AppName:        "foreign",
					ResultTableID:  "100_bkapm.trace_shop",
					IsEnabled:      true,
					IsEnabledTrace: true,
				},
			},
			dorisMap: map[string]storage.DorisStorage{
				"100_bkapm.trace_shop": {TableID: "100_bkapm.trace_shop", ExpireDays: &dorisExpire},
			},
			want: map[string]apmTraceTableMeta{
				"100_bkapm.trace_shop": {
					IsShared: false,
					TraceSources: []apmTraceSource{
						{
							BkTenantID: "tenant_a",
							BkBizID:    100,
							AppName:    "shop",
							IsActive:   false,
							Retention:  15,
							UpdatedAt:  updatedAt.Unix(),
							HistoryLinkInfo: []apmTraceHistoryLink{
								{
									TableID:     "apm_global.shared_trace_0001",
									RouteTenant: "system",
									IsShared:    true,
									SwitchedAt:  1796605200,
									Retention:   7,
								},
							},
						},
					},
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := resolveAPMTraceSources(tt.bkTenantID, tt.candidateTableIDs, tt.rows, tt.esMap, tt.dorisMap)
			require.Equal(t, tt.want, got)
			for _, meta := range got {
				assert.NotNil(t, meta.TraceSources)
			}
		})
	}
}
