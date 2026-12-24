// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package v1beta1

import (
	"context"
	"testing"

	"github.com/prometheus/prometheus/model/labels"
	pl "github.com/prometheus/prometheus/promql"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/cmdb"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/influxdb"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/metadata"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/mock"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/tsdb/victoriaMetrics"
)

func series(lbs labels.Labels, ts ...int64) pl.Series {
	points := make([]pl.Point, 0, len(ts))
	for _, t := range ts {
		points = append(points, pl.Point{T: t, V: 1})
	}
	return pl.Series{Metric: lbs, Points: points}
}

func TestMergeTargetInfo(t *testing.T) {
	index := []string{"bk_host_id"}
	info := []string{"rack_id", "idc_unit_id", "bk_host_name"}

	t.Run("two info series of one target in one step merge per field", func(t *testing.T) {
		main := pl.Matrix{series(labels.FromStrings("bk_host_id", "101"), 1000)}
		infoMatrix := pl.Matrix{
			series(labels.FromStrings("bk_host_id", "101", "rack_id", "r-1", "idc_unit_id", "u-9"), 1000),
			series(labels.FromStrings("bk_host_id", "101", "rack_id", "r-2", "idc_unit_id", "u-1"), 1000),
		}
		got := mergeTargetInfo(main, infoMatrix, index, info)
		// 按字段取字典序较大的值：rack_id 取 r-2、idc_unit_id 取 u-9，两组混在一起（与 v1beta3 节点属性规则相同）
		require.Len(t, got, 1)
		assert.Equal(t, labels.FromStrings("bk_host_id", "101", "idc_unit_id", "u-9", "rack_id", "r-2"), got[0].Metric)
		assert.Equal(t, []pl.Point{{T: 1000, V: 1}}, got[0].Points)
	})

	t.Run("inner join drops points without info, empty values are not set", func(t *testing.T) {
		main := pl.Matrix{
			series(labels.FromStrings("bk_host_id", "101"), 1000, 2000),
			series(labels.FromStrings("bk_host_id", "102"), 1000),
		}
		infoMatrix := pl.Matrix{
			series(labels.FromStrings("bk_host_id", "101", "rack_id", "r-1", "bk_host_name", ""), 1000),
		}
		got := mergeTargetInfo(main, infoMatrix, index, info)
		require.Len(t, got, 1)
		assert.Equal(t, labels.FromStrings("bk_host_id", "101", "rack_id", "r-1"), got[0].Metric)
		assert.Equal(t, []pl.Point{{T: 1000, V: 1}}, got[0].Points)
	})

	t.Run("info change splits the target into series ordered by labels", func(t *testing.T) {
		main := pl.Matrix{series(labels.FromStrings("bk_host_id", "101"), 1000, 2000)}
		infoMatrix := pl.Matrix{
			series(labels.FromStrings("bk_host_id", "101", "rack_id", "r-2"), 2000),
			series(labels.FromStrings("bk_host_id", "101", "rack_id", "r-1"), 1000),
		}
		got := mergeTargetInfo(main, infoMatrix, index, info)
		require.Len(t, got, 2)
		assert.Equal(t, labels.FromStrings("bk_host_id", "101", "rack_id", "r-1"), got[0].Metric)
		assert.Equal(t, []pl.Point{{T: 1000, V: 1}}, got[0].Points)
		assert.Equal(t, labels.FromStrings("bk_host_id", "101", "rack_id", "r-2"), got[1].Metric)
		assert.Equal(t, []pl.Point{{T: 2000, V: 1}}, got[1].Points)
	})

	t.Run("composite keys do not collide", func(t *testing.T) {
		two := []string{"bcs_cluster_id", "node"}
		main := pl.Matrix{series(labels.FromStrings("bcs_cluster_id", "ab", "node", "c"), 1000)}
		infoMatrix := pl.Matrix{series(labels.FromStrings("bcs_cluster_id", "a", "node", "bc", "rack_id", "r-1"), 1000)}
		assert.Empty(t, mergeTargetInfo(main, infoMatrix, two, info))
	})
}

// target_info_show 带关联路径：主查询和 info 查询分开执行、在代码里合并。同一主机一个步长里有两条
// Info 值不同的 info 序列（换机架的切换时刻），改动前 group_left 报重复，现在按字段取较大的值。
func TestModel_TargetInfoShowRangeJoinsInCode(t *testing.T) {
	mock.Init()
	ctx := metadata.InitHashID(context.Background())
	influxdb.MockSpaceRouter(ctx)

	start, end, step := "1693973987", "1693974407", "2m"
	const t1, t2 = 1693973987, 1693974107
	hostInfo := "bk_host_id, version, env_name, env_type, service_version, service_type, bk_host_name, rack_id, rack_name, idc_unit_id, idc_unit_name, idc_id, sub_zone_id, sub_zone_name, idc_city_id, idc_city_name, clb_vip"
	mock.Vm.Set(map[string]any{
		// 源的主键补全（getIndexMatcher）
		"query:1693973987count by (bk_target_ip) (a)": victoriaMetrics.Data{
			ResultType: victoriaMetrics.VectorType,
			Result: []victoriaMetrics.Series{
				{Metric: map[string]string{"bk_target_ip": "192.0.2.10"}, Value: []any{t1, "1"}},
			},
		},
		"query_range:16939739871693974407120count by (bk_host_id) (count_over_time(a[2m]))": victoriaMetrics.Data{
			ResultType: victoriaMetrics.MatrixType,
			Result: []victoriaMetrics.Series{
				{Metric: map[string]string{"bk_host_id": "101"}, Values: []victoriaMetrics.Value{{t1, "1"}, {t2, "1"}}},
				{Metric: map[string]string{"bk_host_id": "102"}, Values: []victoriaMetrics.Value{{t1, "1"}, {t2, "1"}}},
			},
		},
		"query_range:16939739871693974407120count by (" + hostInfo + ") (count_over_time(a[2m]))": victoriaMetrics.Data{
			ResultType: victoriaMetrics.MatrixType,
			Result: []victoriaMetrics.Series{
				{Metric: map[string]string{"bk_host_id": "101", "rack_id": "r-1", "idc_unit_id": "u-9"}, Values: []victoriaMetrics.Value{{t1, "1"}, {t2, "1"}}},
				{Metric: map[string]string{"bk_host_id": "101", "rack_id": "r-2", "idc_unit_id": "u-1"}, Values: []victoriaMetrics.Value{{t2, "1"}}},
				{Metric: map[string]string{"bk_host_id": "102", "rack_id": "r-3", "bk_host_name": "web-3"}, Values: []victoriaMetrics.Value{{t1, "1"}}},
			},
		},
	})

	ctx = metadata.InitHashID(ctx)
	metadata.SetUser(ctx, &metadata.User{SpaceUID: influxdb.SpaceUid, SkipSpace: "skip"})
	checkTelemetry := observeLegacyQuery(t, "range", "success")
	_, _, path, target, rets, err := testModel.QueryResourceMatcherRange(ctx, "", influxdb.SpaceUid, step, start, end,
		"host", "system", cmdb.Matcher{"bk_target_ip": "192.0.2.10"}, nil, true, nil)
	require.NoError(t, err)
	assert.Equal(t, []string{"system", "host"}, path)
	assert.Equal(t, cmdb.Resource("host"), target)
	assert.Equal(t, []cmdb.MatchersWithTimestamp{
		{
			Timestamp: t1 * 1000,
			Matchers: cmdb.Matchers{
				{"bk_host_id": "101", "idc_unit_id": "u-9", "rack_id": "r-1"},
				{"bk_host_id": "102", "bk_host_name": "web-3", "rack_id": "r-3"},
			},
		},
		{
			// 101：两条 info 序列按字段取较大的值（rack_id r-2、idc_unit_id u-9）；102 这一步没有 info，和 group_left 一样不输出
			Timestamp: t2 * 1000,
			Matchers:  cmdb.Matchers{{"bk_host_id": "101", "idc_unit_id": "u-9", "rack_id": "r-2"}},
		},
	}, rets)
	checkTelemetry(path, 3)
}
