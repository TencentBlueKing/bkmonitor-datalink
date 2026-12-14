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

	"github.com/stretchr/testify/require"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/cmdb"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/metadata"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/mock"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/query/structured"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/utils/relation"
)

// v1beta1 从 Pod 到它的直接 owner 读 kube_pod_info（关系声明的指标名），未给值的 owner 字段排除空串和 "<none>"。
func TestMakeQueryPodOwnerExcludesNone(t *testing.T) {
	mock.Init()
	updateResourceConfig(configData)
	ctx := metadata.InitHashID(context.Background())
	queryMaker := &QueryFactory{
		Path:         []string{"pod", "pod_owner"},
		Source:       "pod",
		Target:       "pod_owner",
		IndexMatcher: cmdb.Matcher{"bcs_cluster_id": "cluster1", "namespace": "ns1", "pod": "pod1"},
	}
	queryTs, err := queryMaker.MakeQueryTs()
	require.NoError(t, err)
	require.Len(t, queryTs.QueryList, 1)
	query := queryTs.QueryList[0]
	require.Equal(t, "kube_pod_info", query.FieldName)

	excluded := map[string][]string{}
	for _, field := range query.Conditions.FieldList {
		if field.Operator == structured.ConditionNotEqual {
			excluded[field.DimensionName] = field.Value
		}
	}
	require.Equal(t, map[string][]string{
		"created_by_kind": {"", relation.PodOwnerNone},
		"created_by_name": {"", relation.PodOwnerNone},
	}, excluded)

	promQL, err := queryTs.ToPromQL(ctx)
	require.NoError(t, err)
	require.Contains(t, promQL, `kube_pod_info{`)
	require.Contains(t, promQL, `created_by_kind!~"^(|<none>)$"`)
	require.Contains(t, promQL, `created_by_name!~"^(|<none>)$"`)
	require.Contains(t, promQL, `pod="pod1"`)

	// 其余静态关系的指标名不变。
	require.Equal(t, "pod_with_replicaset_relation", RelationMetric("replicaset", "pod"))
	require.Equal(t, "kube_pod_info", RelationMetric("pod_owner", "pod"))
}

// 覆盖层定义的字段没有声明缺失取值（nil）时沿用内置的取值；显式的空列表表示不排除。
func TestConvertResourceDefinitionExcludeValuesFallback(t *testing.T) {
	inherited := convertResourceDefinition(&relation.ResourceDefinition{Name: "pod_owner", Fields: []relation.FieldDefinition{
		{Name: "bcs_cluster_id", Required: true}, {Name: "namespace", Required: true},
		{Name: "created_by_kind", Required: true}, {Name: "created_by_name", Required: true},
	}})
	require.Equal(t, map[string][]string{
		"created_by_kind": {relation.PodOwnerNone},
		"created_by_name": {relation.PodOwnerNone},
	}, inherited.Exclude)

	cleared := convertResourceDefinition(&relation.ResourceDefinition{Name: "pod_owner", Fields: []relation.FieldDefinition{
		{Name: "bcs_cluster_id", Required: true}, {Name: "namespace", Required: true},
		{Name: "created_by_kind", Required: true, ExcludeValues: []string{}}, {Name: "created_by_name", Required: true, ExcludeValues: []string{}},
	}})
	require.Empty(t, cleared.Exclude)
}
