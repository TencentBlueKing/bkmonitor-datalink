// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package cmdbcache

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/mitchellh/mapstructure"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/internal/api/cmdb"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/internal/relation"
)

func TestPhysicalValue(t *testing.T) {
	for _, c := range []struct {
		in   any
		want string
	}{
		{nil, ""},
		{"", ""},
		{"  r-01 ", "r-01"},
		{float64(12), "12"},
		// 7 位以上的数字（JSON 解码成 float64）不能出科学计数法
		{float64(1234567), "1234567"},
		{12, "12"},
	} {
		assert.Equal(t, c.want, physicalValue("rack", c.in), fmt.Sprintf("%#v", c.in))
	}
}

// 非 nil 但转不出字符串的形状（列表、对象）当作没有值，按字段计数；能转的值不计数。
func TestPhysicalValueUnsupportedShapeCounted(t *testing.T) {
	counted := func(field string) float64 {
		return testutil.ToFloat64(physicalValueUnsupported.WithLabelValues(field))
	}
	vipBefore, unitBefore, rackBefore := counted("clb_vip"), counted("idc_unit_id"), counted("rack")

	assert.Equal(t, "", physicalValue("clb_vip", []any{"192.0.2.1", "192.0.2.2"}))
	assert.Equal(t, "", physicalValue("idc_unit_id", map[string]any{"id": 3}))
	assert.Equal(t, "rack-1", physicalValue("rack", "rack-1"))
	assert.Equal(t, "", physicalValue("rack", nil))

	assert.Equal(t, vipBefore+1, counted("clb_vip"))
	assert.Equal(t, unitBefore+1, counted("idc_unit_id"))
	assert.Equal(t, rackBefore, counted("rack"))

	// 经 CMDB 响应解码的同一条路径：clb_vip 配成列表类型时主机照常解码，这个字段没有值并计数
	raw := map[string]any{
		"host": map[string]any{"bk_host_id": 8, "bk_biz_id": 2, "rack": "rack-7", "clb_vip": []any{"192.0.2.1"}},
	}
	var info cmdb.ListBizHostsTopoDataInfo
	require.NoError(t, mapstructure.Decode(raw, &info))
	host := NewAlarmHostInfoByListBizHostsTopoDataInfo(&info)
	assert.Equal(t, "rack-7", host.Rack)
	assert.Equal(t, "", host.ClbVip)
	assert.Equal(t, vipBefore+2, counted("clb_vip"))
}

func TestNormalizeClbVips(t *testing.T) {
	got, truncated := normalizeClbVips("")
	assert.Equal(t, "", got)
	assert.False(t, truncated)

	got, truncated = normalizeClbVips(" 192.0.2.2 , ,192.0.2.1,192.0.2.2,")
	assert.Equal(t, "192.0.2.1,192.0.2.2", got)
	assert.False(t, truncated)

	got, truncated = normalizeClbVips(" , ")
	assert.Equal(t, "", got)
	assert.False(t, truncated)

	many := make([]string, 0, maxClbVips+1)
	for i := 0; i <= maxClbVips; i++ {
		many = append(many, fmt.Sprintf("203.0.113.%d", i+1))
	}
	got, truncated = normalizeClbVips(strings.Join(many, ","))
	assert.True(t, truncated)
	assert.Len(t, strings.Split(got, ","), maxClbVips)
}

func TestHostPhysicalLabels(t *testing.T) {
	full := &AlarmHostInfo{
		RackId: " r1 ", Rack: "rack-1",
		IdcUnitId: "u1", IdcUnitName: "unit-1",
		IdcId:     "i1",
		SubZoneId: "z1", SubZone: "zone-1",
		IdcCityId: "c1", IdcCityName: "city-1",
		ClbVip: "192.0.2.2,192.0.2.1",
	}
	assert.Equal(t, map[string]string{
		"rack_id": "r1", "rack_name": "rack-1",
		"idc_unit_id": "u1", "idc_unit_name": "unit-1",
		"idc_id":      "i1",
		"sub_zone_id": "z1", "sub_zone_name": "zone-1",
		"idc_city_id": "c1", "idc_city_name": "city-1",
		"clb_vip": "192.0.2.1,192.0.2.2",
	}, hostPhysicalLabels(full))

	assert.Nil(t, hostPhysicalLabels(&AlarmHostInfo{BkHostName: "only-name", RackId: " "}))
	assert.Equal(t, map[string]string{"clb_vip": "192.0.2.1"}, hostPhysicalLabels(&AlarmHostInfo{ClbVip: "192.0.2.1"}))
}

func TestPhysicalConflictChecker(t *testing.T) {
	c := newPhysicalConflictChecker()
	c.add(map[string]string{"rack_id": "r1", "idc_unit_id": "u1", "idc_id": "i1"})
	c.add(map[string]string{"rack_id": "r1", "idc_unit_id": "u1", "idc_id": "i1"})
	assert.Empty(t, c.counts)

	// 同一机架，机房单元不同
	c.add(map[string]string{"rack_id": "r1", "idc_unit_id": "u2"})
	assert.Equal(t, map[string]int{"idc_unit_id": 1}, c.counts)

	// 同一机房单元，机房不同
	c.add(map[string]string{"rack_id": "r9", "idc_unit_id": "u1", "idc_id": "i2"})
	assert.Equal(t, map[string]int{"idc_unit_id": 1, "idc_id": 1}, c.counts)

	// 链在机房单元处断开：机房不参与比较
	c2 := newPhysicalConflictChecker()
	c2.add(map[string]string{"rack_id": "r1", "idc_id": "i1"})
	c2.add(map[string]string{"rack_id": "r1", "idc_id": "i2"})
	assert.Empty(t, c2.counts)
}

func TestHostToRelationInfosPhysicalAttributes(t *testing.T) {
	m := &HostAndTopoCacheManager{}
	infos := m.HostToRelationInfos([]*AlarmHostInfo{
		{BkBizId: 2, BkHostId: 1, BkHostName: "h1", RackId: "r1", IdcUnitId: "u1", ClbVip: "192.0.2.1"},
		{BkBizId: 2, BkHostId: 2, BkHostName: "h2"},
		{BkBizId: 2, BkHostId: 3, RackId: "r3"},
	})
	byID := map[string]map[string]string{}
	for _, info := range infos {
		if info.Resource == "host" {
			byID[info.ID] = info.Attributes
			// 物理标签不进 Expands：没有 version_meta 的主机仍然没有自有扩展，可以继承上层
			assert.Nil(t, info.Expands["host"], info.ID)
		}
	}
	assert.Equal(t, map[string]string{"bk_host_name": "h1", "rack_id": "r1", "idc_unit_id": "u1", "clb_vip": "192.0.2.1"}, byID["1"])
	assert.Nil(t, byID["2"])
	assert.Equal(t, map[string]string{"rack_id": "r3"}, byID["3"])

	// 没有物理标签的主机，序列化结果里不出现 attributes
	for _, info := range infos {
		if info.ID == "2" && info.Resource == "host" {
			raw, err := json.Marshal(info)
			require.NoError(t, err)
			assert.NotContains(t, string(raw), "attributes")
		}
	}
}

// 端到端：主机没有 version_meta、靠集群继承版本扩展，带物理字段后，host_info_relation 仍带继承来的版本，
// 物理标签和主机名合进同一条。物理标签若塞进 Expands["host"]，主机会变成自有扩展、不再继承，这里会拦住。
func TestHostPhysicalLabelsKeepInheritedExpands(t *testing.T) {
	const bizID = 97 // 只在本用例使用，全局构建器里按业务过滤
	m := &HostAndTopoCacheManager{}
	hosts := []*AlarmHostInfo{{
		BkBizId: bizID, BkHostId: 17001, BkHostName: "h17", RackId: "r17", ClbVip: "192.0.2.2,192.0.2.1",
		TopoLinks: map[string][]map[string]any{
			"module|17": {{"bk_obj_id": "module", "bk_inst_id": 17}, {"bk_obj_id": "set", "bk_inst_id": 5101}},
		},
	}}
	builder := relation.GetRelationMetricsBuilder()
	// 全局构建器在同一测试进程里共用：用例结束清掉本用例写入的业务 97 资源，
	// 不影响后面不按业务过滤、比对全部指标的用例
	t.Cleanup(func() {
		builder.ClearResourceWithID(bizID, relation.Set, "5101")
		builder.ClearResourceWithID(bizID, relation.Host, "17001")
	})
	ctx := context.Background()
	require.NoError(t, builder.BuildInfosCache(ctx, bizID, relation.Set, []*relation.Info{{
		ID: "5101", Resource: relation.Set, Label: map[string]string{"bk_set_id": "5101"},
		Expands: map[string]map[string]string{relation.Host: {"version": "v-set"}},
	}}))
	require.NoError(t, builder.BuildInfosCache(ctx, bizID, relation.Host, m.HostToRelationInfos(hosts)))

	var got []string
	for _, line := range strings.Split(builder.String(), "\n") {
		if strings.HasPrefix(line, "host_info_relation{") && strings.Contains(line, `bk_biz_id="97"`) {
			got = append(got, line)
		}
	}
	assert.Equal(t, []string{
		`host_info_relation{bk_biz_id="97",bk_host_id="17001",bk_host_name="h17",clb_vip="192.0.2.1,192.0.2.2",rack_id="r17",version="v-set"} 1`,
	}, got)
}

func TestListBizHostsTopoPhysicalFieldsDecode(t *testing.T) {
	// CMDB 自定义属性可能是数字：按 any 接收，整页照常解码
	raw := map[string]any{
		"host": map[string]any{
			"bk_host_id": 7, "rack_id": "r7", "rack": "rack-7",
			"idc_id": float64(301), "idc_city_id": 11, "clb_vip": "192.0.2.1, 192.0.2.2",
		},
	}
	var info cmdb.ListBizHostsTopoDataInfo
	require.NoError(t, mapstructure.Decode(raw, &info))
	host := NewAlarmHostInfoByListBizHostsTopoDataInfo(&info)
	assert.Equal(t, "rack-7", host.Rack)
	assert.Equal(t, "301", host.IdcId)
	assert.Equal(t, "11", host.IdcCityId)
	assert.Equal(t, "", host.SubZoneId)
	assert.Equal(t, "192.0.2.1, 192.0.2.2", host.ClbVip)

	// 缓存里没有值的物理字段不出现，主机缓存内容与之前相同
	cached, err := json.Marshal(&AlarmHostInfo{BkHostId: 8})
	require.NoError(t, err)
	for _, key := range []string{`"rack"`, `"idc_unit_id"`, `"idc_id"`, `"sub_zone_id"`, `"sub_zone"`, `"idc_city_id"`, `"idc_city_name"`, `"clb_vip"`} {
		assert.NotContains(t, string(cached), key)
	}
}
