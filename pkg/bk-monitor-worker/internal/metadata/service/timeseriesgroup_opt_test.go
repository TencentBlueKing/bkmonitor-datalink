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
	"context"
	"reflect"
	"testing"

	gomonkey "github.com/agiledragon/gomonkey/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/internal/metadata/models/customreport"
)

func TestUpdateTimeSeriesMetricsWithContext_EarlyCancelAndWhitelistSkip(t *testing.T) {
	ts := &customreport.TimeSeriesGroup{
		CustomGroupBase:   customreport.CustomGroupBase{BkDataID: 1, TableID: "demo.base", IsEnable: true},
		BkTenantId:        "system",
		TimeSeriesGroupID: 10,
	}
	svc := NewTimeSeriesGroupSvc(ts)

	t.Run("canceled context returns immediately", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		updated, err := svc.UpdateTimeSeriesMetricsWithContext(ctx, "vm_rt", true, nil)
		assert.False(t, updated)
		assert.ErrorIs(t, err, context.Canceled)
	})

	t.Run("prefetched non-auto-discovery skips remote query", func(t *testing.T) {
		patches := gomonkey.NewPatches()
		defer patches.Reset()

		bkdataCalled := false
		redisCalled := false
		patches.ApplyMethod(reflect.TypeOf(&TimeSeriesGroupSvc{}), "QueryMetricAndDimensionWithContext",
			func(_ *TimeSeriesGroupSvc, _ context.Context, _ string) (*[]map[string]any, error) {
				bkdataCalled = true
				return nil, nil
			},
		)
		patches.ApplyPrivateMethod(reflect.TypeOf(&TimeSeriesGroupSvc{}), "getRedisData",
			func(_ *TimeSeriesGroupSvc, _ context.Context, _ int) ([]map[string]any, error) {
				redisCalled = true
				return nil, nil
			},
		)

		opts := &TimeSeriesMetricRefreshOptions{
			HasAutoDiscovery: true,
			IsAutoDiscovery:  false,
		}
		updated, err := svc.UpdateTimeSeriesMetricsWithContext(context.Background(), "vm_rt", true, opts)
		require.NoError(t, err)
		assert.False(t, updated)
		assert.False(t, bkdataCalled)
		assert.False(t, redisCalled)
	})

	t.Run("auto discovery disabled after remote read", func(t *testing.T) {
		patches := gomonkey.NewPatches()
		defer patches.Reset()
		fetched := false
		patches.ApplyMethodFunc(&TimeSeriesGroupSvc{}, "QueryMetricAndDimensionWithContext", func(context.Context, string) (*[]map[string]any, error) {
			fetched = true
			return &[]map[string]any{{"field_name": "m"}}, nil
		})
		checked := false
		patches.ApplyMethodFunc(&TimeSeriesGroupSvc{}, "IsAutoDiscovery", func() (bool, error) {
			require.True(t, fetched)
			checked = true
			return false, nil
		})
		updated, err := svc.UpdateTimeSeriesMetricsWithContext(context.Background(), "vm", true, &TimeSeriesMetricRefreshOptions{HasAutoDiscovery: true, IsAutoDiscovery: true})
		require.NoError(t, err)
		require.True(t, checked)
		require.False(t, updated)
	})

	t.Run("prefetched field whitelist filters redis metrics without db query", func(t *testing.T) {
		patches := gomonkey.NewPatches()
		defer patches.Reset()

		patches.ApplyPrivateMethod(reflect.TypeOf(&TimeSeriesGroupSvc{}), "getRedisData",
			func(_ *TimeSeriesGroupSvc, _ context.Context, _ int) ([]map[string]any, error) {
				return []map[string]any{
					{"field_name": "metric_keep"},
					{"field_name": "metric_drop"},
				}, nil
			},
		)

		var captured []map[string]any
		patches.ApplyPrivateMethod(reflect.TypeOf(&TimeSeriesGroupSvc{}), "updateMetrics",
			func(_ *TimeSeriesGroupSvc, _ context.Context, metricInfoList []map[string]any) (bool, error) {

				captured = metricInfoList
				return true, nil
			},
		)

		opts := &TimeSeriesMetricRefreshOptions{
			HasAutoDiscovery:  true,
			IsAutoDiscovery:   true,
			HasFieldWhitelist: true,
			FieldWhitelist:    []string{"metric_keep"},
		}
		updated, err := svc.UpdateTimeSeriesMetricsWithContext(context.Background(), "", false, opts)
		require.NoError(t, err)
		assert.True(t, updated)
		require.Len(t, captured, 1)
		assert.Equal(t, "metric_keep", captured[0]["field_name"])
	})
}
