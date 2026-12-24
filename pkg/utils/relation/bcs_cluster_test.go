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
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// 期望来自规格：集群资源只有主键 bcs_cluster_id、不参与源类型推断；节点到集群的关系是归属关系，
// 读 node_with_pod_relation，只在显式点名时使用。两个标记要经过生产接线（DefaultStaticProviderConfig →
// RelationSchema → 静态提供器，及 Redis 提供器的内置层）原样到达读方。
func TestDefaultSchemaBcsCluster(t *testing.T) {
	// GetRelationSchema 的键：静态提供器按裸名查，Redis 提供器按带 namespace 的名字查。
	providers := map[string]struct {
		provider SchemaProvider
		key      RelationName
	}{
		"static": {NewDefaultStaticSchemaProvider(), "bcs_cluster_with_node"},
		"redis":  {NewRedisProvider(context.Background(), nil), "__all__:bcs_cluster_with_node"},
	}
	for name, item := range providers {
		provider := item.provider
		t.Run(name, func(t *testing.T) {
			cluster, err := provider.GetResourceDefinition(NamespaceAll, "bcs_cluster")
			require.NoError(t, err)
			assert.Equal(t, []string{"bcs_cluster_id"}, cluster.GetPrimaryKeys())
			assert.True(t, cluster.SkipSourceInference)
			node, err := provider.GetResourceDefinition(NamespaceAll, "node")
			require.NoError(t, err)
			assert.False(t, node.SkipSourceInference, "other resources keep taking part in inference")

			rel, err := provider.GetRelationDefinition(NamespaceAll, "bcs_cluster_with_node")
			require.NoError(t, err)
			assert.Equal(t, "node", rel.FromResource)
			assert.Equal(t, "bcs_cluster", rel.ToResource)
			assert.True(t, rel.IsBelongsTo)
			assert.False(t, rel.IsDirectional)
			assert.True(t, rel.ExplicitOnly)
			assert.Equal(t, "node_with_pod_relation", rel.Labels["metric_name"])

			schema, err := provider.GetRelationSchema(item.key)
			require.NoError(t, err)
			assert.True(t, schema.ExplicitOnly)
			assert.Equal(t, "node_with_pod_relation", schema.MetricName)
			explicit := []RelationName{}
			for _, item := range provider.ListRelationSchemas() {
				if item.ExplicitOnly {
					explicit = append(explicit, item.RelationName)
				}
			}
			assert.Equal(t, []RelationName{ToRelationName(rel)}, explicit)
		})
	}
}

// 覆盖层（Redis）的定义按 JSON 读入并整条覆盖内置：写了标记与内置一致；没写的覆盖会让集群重新参与推断、
// 关系进默认范围，诊断输出要把它报成与内置不同。
func TestBcsClusterFlagsOverlayDefinition(t *testing.T) {
	provider := NewDefaultStaticSchemaProvider()
	builtinResource, err := provider.GetResourceDefinition(NamespaceAll, "bcs_cluster")
	require.NoError(t, err)
	builtinRelation, err := provider.GetRelationDefinition(NamespaceAll, "bcs_cluster_with_node")
	require.NoError(t, err)

	var resource ResourceDefinition
	require.NoError(t, json.Unmarshal([]byte(`{"name":"bcs_cluster","skip_source_inference":true,
		"fields":[{"name":"bcs_cluster_id","required":true}]}`), &resource))
	assert.True(t, resource.SkipSourceInference)
	assert.True(t, SameResourceDefinition(&resource, builtinResource))
	resource.SkipSourceInference = false
	assert.False(t, SameResourceDefinition(&resource, builtinResource))

	var rel RelationDefinition
	require.NoError(t, json.Unmarshal([]byte(`{"name":"bcs_cluster_with_node","from_resource":"node",
		"to_resource":"bcs_cluster","is_belongs_to":true,"explicit_only":true,
		"labels":{"metric_name":"node_with_pod_relation"}}`), &rel))
	assert.True(t, rel.ExplicitOnly)
	assert.True(t, SameRelationDefinition(&rel, builtinRelation))
	rel.ExplicitOnly = false
	assert.False(t, SameRelationDefinition(&rel, builtinRelation))

	// 没有标记的定义序列化后不带这两个键，已有定义的 JSON 不变。
	node, err := provider.GetResourceDefinition(NamespaceAll, "node")
	require.NoError(t, err)
	data, err := json.Marshal(node)
	require.NoError(t, err)
	assert.NotContains(t, string(data), "skip_source_inference")
	nodeWithPod, err := provider.GetRelationDefinition(NamespaceAll, "node_with_pod")
	require.NoError(t, err)
	data, err = json.Marshal(nodeWithPod)
	require.NoError(t, err)
	assert.NotContains(t, string(data), "explicit_only")
}
