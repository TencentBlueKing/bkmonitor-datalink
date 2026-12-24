// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package relation

import (
	"context"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/utils/mocker"
)

func hostLink(moduleID, setID string) Link {
	return Link{
		{Resource: Module, ID: moduleID, Label: map[string]string{"bk_module_id": moduleID}},
		{Resource: Set, ID: setID, Label: map[string]string{"bk_set_id": setID}},
	}
}

// 主机的属性标签（物理位置等）合进它唯一的一条 host_info_relation：自有扩展、继承扩展、都没有三种情况，
// 继承来的版本标签不能丢；没有属性标签的主机输出不变。期望值手写。
func TestHostInfoRelationMergesAttributes(t *testing.T) {
	mocker.InitTestDBConfig("../../dist/bmw.yaml")

	rmb := newRelationMetricsBuilder()
	ctx := context.Background()
	require.NoError(t, rmb.BuildInfosCache(ctx, 2, Set, []*Info{
		// 集群 3001 给下面的主机配了版本扩展，3009 没配
		{ID: "3001", Resource: Set, Label: map[string]string{"bk_set_id": "3001"},
			Expands: map[string]map[string]string{Host: {"version": "v-set"}}},
		{ID: "3009", Resource: Set, Label: map[string]string{"bk_set_id": "3009"}},
	}))
	require.NoError(t, rmb.BuildInfosCache(ctx, 2, Host, []*Info{
		// 自有扩展 + 属性
		{ID: "1001", Resource: Host, Label: map[string]string{"bk_host_id": "1001"},
			Expands:    map[string]map[string]string{Host: {"version": "v-own", "bk_host_name": "h1"}},
			Attributes: map[string]string{"rack_id": "r1", "bk_host_name": "h1"},
			Links:      []Link{hostLink("2001", "3001")}},
		// 继承扩展 + 属性：版本来自集群，属性和主机名合进同一条
		{ID: "1002", Resource: Host, Label: map[string]string{"bk_host_id": "1002"},
			Attributes: map[string]string{"rack_id": "r2", "clb_vip": "192.0.2.1,192.0.2.2", "bk_host_name": "h2"},
			Links:      []Link{hostLink("2001", "3001")}},
		// 都没有 + 属性：单独写一条
		{ID: "1003", Resource: Host, Label: map[string]string{"bk_host_id": "1003"},
			Attributes: map[string]string{"rack_id": "r3"},
			Links:      []Link{hostLink("2009", "3009")}},
		// 都没有、无属性：不写
		{ID: "1004", Resource: Host, Label: map[string]string{"bk_host_id": "1004"},
			Links: []Link{hostLink("2009", "3009")}},
		// 继承扩展、无属性：与之前相同
		{ID: "1005", Resource: Host, Label: map[string]string{"bk_host_id": "1005"},
			Links: []Link{hostLink("2001", "3001")}},
		// version_meta 只有非白名单键：TransformExpands 留下空的 Expands["host"]，再补上主机名，算自有扩展，不继承
		{ID: "1006", Resource: Host, Label: map[string]string{"bk_host_id": "1006"},
			Expands:    map[string]map[string]string{Host: {"bk_host_name": "h6"}},
			Attributes: map[string]string{"rack_id": "r6", "bk_host_name": "h6"},
			Links:      []Link{hostLink("2001", "3001")}},
	}))

	var got []string
	for _, line := range strings.Split(rmb.String(), "\n") {
		if strings.HasPrefix(line, "host_info_relation{") {
			got = append(got, line)
		}
	}
	sort.Strings(got)
	assert.Equal(t, []string{
		`host_info_relation{bk_biz_id="2",bk_host_id="1001",bk_host_name="h1",rack_id="r1",version="v-own"} 1`,
		`host_info_relation{bk_biz_id="2",bk_host_id="1002",bk_host_name="h2",clb_vip="192.0.2.1,192.0.2.2",rack_id="r2",version="v-set"} 1`,
		`host_info_relation{bk_biz_id="2",bk_host_id="1003",rack_id="r3"} 1`,
		`host_info_relation{bk_biz_id="2",bk_host_id="1005",version="v-set"} 1`,
		`host_info_relation{bk_biz_id="2",bk_host_id="1006",bk_host_name="h6",rack_id="r6"} 1`,
	}, got)
}

// 反例：属性标签里误带主键、业务和扩展字段时，不能改掉序列身份和扩展值；三种情况各一条。
func TestHostInfoRelationAttributesDoNotOverrideIdentity(t *testing.T) {
	mocker.InitTestDBConfig("../../dist/bmw.yaml")

	bad := func(rack string) map[string]string {
		return map[string]string{"bk_host_id": "999", "bk_biz_id": "999", "version": "v-bad", "rack_id": rack}
	}
	rmb := newRelationMetricsBuilder()
	ctx := context.Background()
	require.NoError(t, rmb.BuildInfosCache(ctx, 3, Set, []*Info{
		{ID: "6205", Resource: Set, Label: map[string]string{"bk_set_id": "6205"},
			Expands: map[string]map[string]string{Host: {"version": "v-set"}}},
		{ID: "3109", Resource: Set, Label: map[string]string{"bk_set_id": "3109"}},
	}))
	require.NoError(t, rmb.BuildInfosCache(ctx, 3, Host, []*Info{
		{ID: "6201", Resource: Host, Label: map[string]string{"bk_host_id": "6201"},
			Expands:    map[string]map[string]string{Host: {"version": "v-own"}},
			Attributes: bad("r1"), Links: []Link{hostLink("6204", "6205")}},
		{ID: "6202", Resource: Host, Label: map[string]string{"bk_host_id": "6202"},
			Attributes: bad("r2"), Links: []Link{hostLink("6204", "6205")}},
		{ID: "6203", Resource: Host, Label: map[string]string{"bk_host_id": "6203"},
			Attributes: bad("r3"), Links: []Link{hostLink("2109", "3109")}},
	}))

	var got []string
	for _, line := range strings.Split(rmb.String(), "\n") {
		if strings.HasPrefix(line, "host_info_relation{") {
			got = append(got, line)
		}
	}
	sort.Strings(got)
	assert.Equal(t, []string{
		`host_info_relation{bk_biz_id="3",bk_host_id="6201",rack_id="r1",version="v-own"} 1`,
		`host_info_relation{bk_biz_id="3",bk_host_id="6202",rack_id="r2",version="v-set"} 1`,
		// 没有扩展时 version 不是序列身份或扩展值，属性里带了就照写；主键和业务仍是原值
		`host_info_relation{bk_biz_id="3",bk_host_id="6203",rack_id="r3",version="v-bad"} 1`,
	}, got)
}
