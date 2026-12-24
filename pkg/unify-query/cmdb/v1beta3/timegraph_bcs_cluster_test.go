// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package v1beta3

import (
	"context"
	"sort"
	"strings"
	"testing"
	"time"

	pl "github.com/prometheus/prometheus/promql"
	"github.com/stretchr/testify/require"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/cmdb"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/query/structured"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/utils/relation"
)

// 本文件的期望来自规格与线上口径，不取自被测代码：集群资源 bcs_cluster 只有主键 bcs_cluster_id，省略源类型时
// 不参与推断（bk-monitor 的 KubernetesCMDBEnricher 只带集群 ID 的请求要继续报无法推断，不能变成整个集群
// 的主机）；节点到集群的关系 bcs_cluster_with_node 读 node_with_pod_relation，只在 allowed_relation_types 写了
// 它的名字时使用，默认关系范围、只给 relation_groups 或类别、兼容入口的路径枚举都不包含它。

func TestDefaultSchemaHasBcsCluster(t *testing.T) {
	provider := NewStaticSchemaProvider()
	require.Equal(t, []string{"bcs_cluster_id"}, provider.GetResourcePrimaryKeys(relation.NamespaceAll, "bcs_cluster"))
	skips, ok := provider.(ResourceSourceInferenceProvider)
	require.True(t, ok)
	// 业务空间没有单独的定义时回退到 __all__，与主键的取法一致。
	require.True(t, skips.SkipsSourceInference("bkcc__2", "bcs_cluster"))
	require.True(t, skips.SkipsSourceInference(relation.NamespaceAll, "bcs_cluster"))
	for _, resourceType := range []ResourceType{"node", "pod", "system", "not_defined"} {
		require.False(t, skips.SkipsSourceInference("bkcc__2", resourceType), resourceType)
	}

	want := RelationSchema{
		RelationType: "bcs_cluster_with_node", Category: RelationCategoryStatic,
		FromType: "node", ToType: "bcs_cluster", IsBelongsTo: true, MetricName: "node_with_pod_relation", ExplicitOnly: true,
	}
	var explicit []RelationSchema
	for _, schema := range provider.ListRelationSchemas("bkcc__2") {
		if schema.ExplicitOnly {
			explicit = append(explicit, schema)
		}
	}
	require.Equal(t, []RelationSchema{want}, explicit)
	got, err := provider.(*v1beta3SchemaProviderAdapter).GetRelationSchema("bcs_cluster_with_node")
	require.NoError(t, err)
	require.Equal(t, want, *got)
}

// bcsClusterFixture 是 node_with_pod_relation：cluster-a 的 node-1 上有 pod-1、pod-2，node-2 上有 pod-3；
// cluster-b 有一个同名的 node-1。node_with_system_relation 给 cluster-a 的两个节点各一台主机。
func bcsClusterFixture(frames []int64) *hopFetchFixture {
	fixture := newHopFetchFixture()
	pod := func(cluster, node, namespace, name string) {
		fixture.add("node_with_pod_relation", map[string]string{
			"bcs_cluster_id": cluster, "node": node, "namespace": namespace, "pod": name,
		}, frames...)
	}
	pod("cluster-a", "node-1", "ns-a", "pod-1")
	pod("cluster-a", "node-1", "ns-a", "pod-2")
	pod("cluster-a", "node-2", "ns-b", "pod-3")
	pod("cluster-b", "node-1", "ns-a", "pod-9")
	fixture.add("node_with_system_relation", map[string]string{"bcs_cluster_id": "cluster-a", "node": "node-1", "bk_target_ip": "192.0.2.11"}, frames...)
	fixture.add("node_with_system_relation", map[string]string{"bcs_cluster_id": "cluster-a", "node": "node-2", "bk_target_ip": "192.0.2.12"}, frames...)
	return fixture
}

func bcsClusterModel(backend *hopFetchBackend) *Model {
	return &Model{schemaProvider: NewStaticSchemaProvider(), timeGraphQueryReference: selectorQueryReference, timeGraphVMQueryWithPartial: backend.query}
}

func bcsClusterTopology(t *testing.T, request cmdb.SharedTopologyQuery) ([]string, []string) {
	t.Helper()
	frames := hopFetchFrames()
	backend := &hopFetchBackend{t: t, data: bcsClusterFixture(frames).data}
	result, err := bcsClusterModel(backend).QuerySharedTopology(initTimeGraphQueryTestEnvironment(), request)
	require.NoError(t, err)
	return podOwnerSnapshot(t, result)
}

func clusterSource() cmdb.TopologySource {
	return cmdb.TopologySource{SourceType: "bcs_cluster", SourceInfo: cmdb.Matcher{"bcs_cluster_id": "cluster-a"}}
}

func nodeSource() cmdb.TopologySource {
	return cmdb.TopologySource{SourceType: "node", SourceInfo: cmdb.Matcher{"bcs_cluster_id": "cluster-a", "node": "node-1"}}
}

// 默认关系范围：不传 allowed_relation_types、只传 relation_groups=[BELONG_TO] 或只传类别时都没有这条关系；
// allowed_relation_types 写了它的名字时有，两个遍历视图都在，与关系组取交集时也保留。
func TestTopologyRelationsBcsClusterOnlyWhenNamed(t *testing.T) {
	model := bcsClusterModel(&hopFetchBackend{t: t})
	named := func(relations []cmdb.Relation) []string {
		var result []string
		for _, item := range relations {
			if item.RelationType == "bcs_cluster_with_node" {
				result = append(result, string(item.V[0])+"->"+string(item.V[1])+":"+item.Direction+":"+item.MetricName)
			}
		}
		sort.Strings(result)
		return result
	}
	for _, tc := range []struct {
		name       string
		categories []string
		allowed    []string
		groups     []string
		want       []string
	}{
		{name: "default"},
		{name: "belong-to-group", groups: []string{RelationGroupBelongTo}},
		{name: "both-groups", groups: []string{RelationGroupBelongTo, RelationGroupServiceCall}},
		{name: "static-category", categories: []string{string(RelationCategoryStatic)}},
		{name: "other-relation-named", allowed: []string{"node_with_pod"}},
		{name: "named", allowed: []string{"bcs_cluster_with_node"}, want: []string{
			"bcs_cluster->node:inbound:node_with_pod_relation", "node->bcs_cluster:outbound:node_with_pod_relation",
		}},
		{name: "named-with-group", allowed: []string{"bcs_cluster_with_node", "node_with_pod"}, groups: []string{RelationGroupBelongTo}, want: []string{
			"bcs_cluster->node:inbound:node_with_pod_relation", "node->bcs_cluster:outbound:node_with_pod_relation",
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := named(model.sharedTopologyRelations("space", tc.categories, tc.allowed, tc.groups, DirectionBoth))
			require.Equal(t, tc.want, got)
		})
	}
}

// 显式点名时，以集群为源走一跳得到它的节点（不含另一个集群的同名节点），以节点为源走一跳得到集群；
// 边是子到父的 bcs_cluster_with_node。
func TestTopologyBcsClusterWithNodeNamed(t *testing.T) {
	frames := hopFetchFrames()
	request := func(source cmdb.TopologySource) cmdb.SharedTopologyQuery {
		query := topologyRangeRequest(frames, 1, source)
		query.AllowedRelationTypes = []string{"bcs_cluster_with_node"}
		return query
	}
	wantEdges := []string{"bcs_cluster_with_node:node->bcs_cluster:outbound"}

	nodes, edges := bcsClusterTopology(t, request(clusterSource()))
	require.Equal(t, []string{
		"bcs_cluster:bcs_cluster_id=cluster-a",
		"node:bcs_cluster_id=cluster-a,node=node-1",
		"node:bcs_cluster_id=cluster-a,node=node-2",
	}, nodes)
	require.Equal(t, wantEdges, edges)

	nodes, edges = bcsClusterTopology(t, request(nodeSource()))
	require.Equal(t, []string{
		"bcs_cluster:bcs_cluster_id=cluster-a",
		"node:bcs_cluster_id=cluster-a,node=node-1",
	}, nodes)
	require.Equal(t, wantEdges, edges)

	// 与 node_with_pod 一起点名（两条关系读同一个指标）：从 pod-1 走两跳经节点到集群。
	query := topologyRangeRequest(frames, 2, podSource("pod-1"))
	query.AllowedRelationTypes = []string{"node_with_pod", "bcs_cluster_with_node"}
	nodes, edges = bcsClusterTopology(t, query)
	require.Equal(t, []string{
		"bcs_cluster:bcs_cluster_id=cluster-a",
		"node:bcs_cluster_id=cluster-a,node=node-1",
		"pod:bcs_cluster_id=cluster-a,namespace=ns-a,pod=pod-1",
		"pod:bcs_cluster_id=cluster-a,namespace=ns-a,pod=pod-2",
	}, nodes)
	require.Equal(t, []string{"bcs_cluster_with_node:node->bcs_cluster:outbound", "node_with_pod:pod->node:outbound"}, edges)
}

// 不点名时，从节点出发两跳不出现集群节点，也不经集群连到同集群的 node-2；对照项 pod-1 说明
// node_with_pod_relation 照常读到了。
func TestTopologyBcsClusterWithNodeNotNamed(t *testing.T) {
	frames := hopFetchFrames()
	for _, tc := range []struct {
		name       string
		categories []string
		groups     []string
	}{
		{name: "default"},
		{name: "belong-to-group", groups: []string{RelationGroupBelongTo}},
		{name: "static-category", categories: []string{string(RelationCategoryStatic)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			query := topologyRangeRequest(frames, 2, nodeSource())
			query.AllowedCategories = tc.categories
			query.RelationGroups = tc.groups
			nodes, edges := bcsClusterTopology(t, query)
			require.Contains(t, nodes, "pod:bcs_cluster_id=cluster-a,namespace=ns-a,pod=pod-1")
			for _, node := range nodes {
				require.False(t, strings.HasPrefix(node, "bcs_cluster:"), node)
				require.NotContains(t, node, "node=node-2")
			}
			for _, edge := range edges {
				require.False(t, strings.HasPrefix(edge, "bcs_cluster_with_node:"), edge)
			}
		})
	}
}

// legacyBcsClusterModel 是兼容入口的假 VM：按下推条件过滤 bcsClusterFixture 的序列，在请求网格的每个点上
// 都有样本；reads 记录读取次数。
func legacyBcsClusterModel(t *testing.T, reads *int) *Model {
	data := bcsClusterFixture(hopFetchFrames()).data
	model := legacyRegressionModel(NewStaticSchemaProvider())
	model.timeGraphVMQuery = func(_ context.Context, q *structured.QueryTs, _ string, _ bool, start, end time.Time, step time.Duration) (pl.Matrix, error) {
		*reads++
		var timestamps []int64
		for at := start; !at.After(end); at = at.Add(step) {
			timestamps = append(timestamps, at.UnixMilli())
		}
		query := q.QueryList[0]
		var result pl.Matrix
		for _, series := range data[query.FieldName] {
			labels := make(map[string]string, len(series.Metric))
			for _, label := range series.Metric {
				labels[label.Name] = label.Value
			}
			result = append(result, filteredTimeGraphMatrix(t, contractMatrix(labels, timestamps...), query.Conditions)...)
		}
		return result, nil
	}
	return model
}

// 兼容入口省略源类型时：只有 bcs_cluster_id 仍然报无法推断，且没有读后端；带上 namespace、pod 时照旧推断成
// pod，并经 pod → node → system 只拿到这个 Pod 所在节点的主机。
func TestLegacyInferenceSkipsBcsCluster(t *testing.T) {
	const stamp, start, end = "1700000060", "1700000000", "1700000120"
	clusterOnly := cmdb.Matcher{"bcs_cluster_id": "cluster-a"}
	for _, target := range []cmdb.Resource{"system", ""} {
		reads := 0
		model := legacyBcsClusterModel(t, &reads)
		_, _, _, _, _, err := model.QueryResourceMatcher(initTimeGraphQueryTestEnvironment(), "", "space", stamp, target, "", clusterOnly, nil, false, nil)
		require.ErrorContains(t, err, "get resource error: resource is empty", "target %q", target)
		_, _, _, _, _, err = model.QueryResourceMatcherRange(initTimeGraphQueryTestEnvironment(), "", "space", "1m", start, end, target, "", clusterOnly, nil, false, nil)
		require.ErrorContains(t, err, "get resource error: resource is empty", "target %q", target)
		require.Zero(t, reads, "inference fails before any read")
	}

	reads := 0
	podInfo := cmdb.Matcher{"bcs_cluster_id": "cluster-a", "namespace": "ns-a", "pod": "pod-1"}
	gotType, gotSource, path, _, targets, err := legacyBcsClusterModel(t, &reads).QueryResourceMatcher(
		initTimeGraphQueryTestEnvironment(), "", "space", stamp, "system", "", podInfo, nil, false, nil,
	)
	require.NoError(t, err)
	require.Equal(t, cmdb.Resource("pod"), gotType)
	require.Equal(t, podInfo, gotSource)
	require.Equal(t, []string{"pod", "node", "system"}, path)
	require.Equal(t, cmdb.Matchers{{"bk_target_ip": "192.0.2.11"}}, targets)
}

// preBcsClusterProvider 是这次改动之前的默认 Schema：内置定义去掉 bcs_cluster 与 bcs_cluster_with_node，
// 按名字去掉，不依赖被测的标记。
func preBcsClusterProvider() SchemaProvider {
	var resources []*relation.ResourceDefinition
	for _, definition := range relation.DefaultResourceDefinitions() {
		if definition.Name != "bcs_cluster" {
			resources = append(resources, definition)
		}
	}
	var relations []relation.RelationSchema
	for _, definition := range relation.DefaultRelationDefinitions() {
		if definition.Name == "bcs_cluster_with_node" {
			continue
		}
		schema := relation.ToRelationSchema(definition)
		schema.RelationName = relation.RelationName(definition.Name)
		relations = append(relations, schema)
	}
	return NewSchemaProviderFromRelation(relation.NewStaticSchemaProvider(relation.StaticProviderConfig{
		ResourceDefinitions: resources, RelationSchemas: relations,
	}))
}

// 兼容入口的路径枚举：从 pod、node 到 system 的路径集合与改动前的 Schema 相同；从 node 到 bcs_cluster 没有路径。
// 两种配置：兼容入口（静态类别、不限跳数、旧路径约束）与 PathFinder 的默认配置。
func TestPathFinderSkipsExplicitOnlyRelations(t *testing.T) {
	finders := map[string]func(SchemaProvider) *PathFinder{
		"legacy": func(provider SchemaProvider) *PathFinder {
			return NewPathFinder(WithSchemaProvider(provider), WithAllowedCategories(RelationCategoryStatic),
				WithDynamicDirection(DirectionBoth), WithMaxHops(int(^uint(0)>>1)), WithNamespace("bkcc__2"), WithLegacyPathConstraints())
		},
		"default": func(provider SchemaProvider) *PathFinder {
			return NewPathFinder(WithSchemaProvider(provider), WithNamespace("bkcc__2"))
		},
	}
	keys := func(paths []resourcePath) []string {
		result := make([]string, 0, len(paths))
		for _, path := range paths {
			result = append(result, resourcePathSortKey(path))
		}
		sort.Strings(result)
		return result
	}
	for name, finder := range finders {
		t.Run(name, func(t *testing.T) {
			for _, source := range []ResourceType{"pod", "node"} {
				want, err := finder(preBcsClusterProvider()).FindAllPaths(source, "system", nil)
				require.NoError(t, err)
				got, err := finder(NewStaticSchemaProvider()).FindAllPaths(source, "system", nil)
				require.NoError(t, err)
				require.NotEmpty(t, got)
				require.Equal(t, keys(want), keys(got), "%s -> system", source)
			}
			_, err := finder(NewStaticSchemaProvider()).FindAllPaths("node", "bcs_cluster", nil)
			require.ErrorContains(t, err, "empty paths with node => bcs_cluster")
			_, err = finder(NewStaticSchemaProvider()).FindAllPaths("bcs_cluster", "node", nil)
			require.ErrorContains(t, err, "empty paths with bcs_cluster => node")
		})
	}
}

// 兼容入口显式要 node → bcs_cluster 时没有路径，与改动前一样报错，不读后端。
func TestLegacyEntryHasNoPathToBcsCluster(t *testing.T) {
	reads := 0
	_, _, _, _, _, err := legacyBcsClusterModel(t, &reads).QueryResourceMatcher(
		initTimeGraphQueryTestEnvironment(), "", "space", "1700000060", "bcs_cluster", "node",
		cmdb.Matcher{"bcs_cluster_id": "cluster-a", "node": "node-1"}, nil, false, nil,
	)
	require.ErrorContains(t, err, "empty paths with node => bcs_cluster")
	require.Zero(t, reads)
}
