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
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDefaultSchemaPodOwner(t *testing.T) {
	provider := NewDefaultStaticSchemaProvider()
	owner, err := provider.GetResourceDefinition(NamespaceAll, "pod_owner")
	require.NoError(t, err)
	assert.Equal(t, []string{"bcs_cluster_id", "namespace", "created_by_kind", "created_by_name"}, owner.GetPrimaryKeys())
	excludes := map[string][]string{}
	for _, field := range owner.Fields {
		if field.ExcludeValues != nil {
			excludes[field.Name] = field.ExcludeValues
		}
	}
	assert.Equal(t, map[string][]string{"created_by_kind": {PodOwnerNone}, "created_by_name": {PodOwnerNone}}, excludes)

	rel, err := provider.GetRelationDefinition(NamespaceAll, "pod_with_pod_owner")
	require.NoError(t, err)
	assert.Equal(t, "pod", rel.FromResource)
	assert.Equal(t, "pod_owner", rel.ToResource)
	assert.True(t, rel.IsBelongsTo)
	assert.False(t, rel.IsDirectional)
	assert.Equal(t, "kube_pod_info", rel.Labels["metric_name"])
	assert.Equal(t, RelationCategoryStatic, ToRelationSchema(rel).Category)

	// 每个提供器持有自己的副本：改一个提供器里的取值不影响内置定义和别的提供器。
	owner.Fields[2].ExcludeValues[0] = "changed"
	again, err := NewDefaultStaticSchemaProvider().GetResourceDefinition(NamespaceAll, "pod_owner")
	require.NoError(t, err)
	assert.Equal(t, []string{PodOwnerNone}, again.Fields[2].ExcludeValues)
}

// 覆盖层（Redis）的定义按 JSON 读入，字段可以带 exclude_values；未写时为 nil（读方沿用内置取值），
// 显式空列表与内置不同。
func TestExcludeValuesOverlayDefinition(t *testing.T) {
	var declared ResourceDefinition
	require.NoError(t, json.Unmarshal([]byte(`{"name":"pod_owner","fields":[
		{"name":"bcs_cluster_id","required":true},{"name":"namespace","required":true},
		{"name":"created_by_kind","required":true,"exclude_values":["<none>"]},
		{"name":"created_by_name","required":true}]}`), &declared))
	assert.Equal(t, []string{PodOwnerNone}, declared.Fields[2].ExcludeValues)
	assert.Nil(t, declared.Fields[3].ExcludeValues)

	builtin, err := NewDefaultStaticSchemaProvider().GetResourceDefinition(NamespaceAll, "pod_owner")
	require.NoError(t, err)
	assert.True(t, SameResourceDefinition(&declared, builtin), "omitted exclude_values inherit the builtin ones")

	var cleared ResourceDefinition
	require.NoError(t, json.Unmarshal([]byte(`{"name":"pod_owner","fields":[
		{"name":"bcs_cluster_id","required":true},{"name":"namespace","required":true},
		{"name":"created_by_kind","required":true,"exclude_values":[]},
		{"name":"created_by_name","required":true}]}`), &cleared))
	assert.NotNil(t, cleared.Fields[2].ExcludeValues)
	assert.False(t, SameResourceDefinition(&cleared, builtin), "an explicit empty list differs from the builtin values")

	data, err := json.Marshal(builtin)
	require.NoError(t, err)
	var decoded ResourceDefinition
	require.NoError(t, json.Unmarshal(data, &decoded))
	assert.Equal(t, builtin.Fields, decoded.Fields, "exclude_values survive the overlay's JSON round trip")
}
