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
	"sort"
	"strings"
	"testing"

	pl "github.com/prometheus/prometheus/promql"
	"github.com/stretchr/testify/require"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/cmdb"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/query/structured"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/utils/relation"
)

func TestDefaultSchemaHasPodOwner(t *testing.T) {
	provider := NewStaticSchemaProvider()
	require.Equal(t, []string{"bcs_cluster_id", "namespace", "created_by_kind", "created_by_name"},
		provider.GetResourcePrimaryKeys(relation.NamespaceAll, "pod_owner"))
	excludes, ok := provider.(ResourceFieldExcludeValuesProvider)
	require.True(t, ok)
	require.Equal(t, map[string][]string{
		"created_by_kind": {relation.PodOwnerNone},
		"created_by_name": {relation.PodOwnerNone},
	}, excludes.GetResourceFieldExcludeValues("bkcc__2", "pod_owner"))

	var found []RelationSchema
	for _, schema := range provider.ListRelationSchemas(relation.NamespaceAll) {
		if schema.RelationType == "pod_with_pod_owner" {
			found = append(found, schema)
		}
	}
	require.Equal(t, []RelationSchema{{
		RelationType: "pod_with_pod_owner", Category: RelationCategoryStatic,
		FromType: "pod", ToType: "pod_owner", IsBelongsTo: true, MetricName: "kube_pod_info",
	}}, found)
}

// 从 Pod 走一跳经 kube_pod_info 到它的直接 owner：节点只带 pod_owner 的四个主键，边是子到父的
// pod_with_pod_owner；默认关系范围里就有这条关系。
func TestTopologyPodOwnerOneHop(t *testing.T) {
	frames := hopFetchFrames()
	backend := &hopFetchBackend{t: t, data: podOwnerData(frames)}
	result := queryPodOwnerTopology(t, backend, "pod-b", 1)

	nodes, edges := podOwnerSnapshot(t, result)
	require.Equal(t, []string{
		"pod:bcs_cluster_id=cluster-a,namespace=ns-a,pod=pod-b",
		"pod_owner:bcs_cluster_id=cluster-a,created_by_kind=GameStatefulSet,created_by_name=game,namespace=ns-a",
	}, nodes)
	require.Equal(t, []string{"pod_with_pod_owner:pod->pod_owner:outbound"}, edges)
	requirePodOwnerExclusion(t, backend)
}

// 没有 owner 的 Pod（"<none>"）不出 owner 节点，也不经占位值在第 2 跳连到同 namespace 的其他无 owner Pod；
// 关系查询的条件里排除了占位值。
func TestTopologyPodOwnerNoneIsNotANode(t *testing.T) {
	frames := hopFetchFrames()
	backend := &hopFetchBackend{t: t, data: podOwnerData(frames)}
	result := queryPodOwnerTopology(t, backend, "pod-c", 2)

	nodes, edges := podOwnerSnapshot(t, result)
	for _, node := range nodes {
		require.NotContains(t, node, relation.PodOwnerNone)
		require.NotContains(t, node, "pod=pod-d")
	}
	require.Empty(t, edges)
	requirePodOwnerExclusion(t, backend)
}

// podOwnerData 是 kube-state-metrics 的 kube_pod_info：每个 Pod 一条序列，带着 host_ip、pod_ip、uid、node
// 这些关系不用的标签。pod-a 由 ReplicaSet 管理，pod-b 由一个 CRD 直接管理，pod-c、pod-d 没有 owner（"<none>"）
// 并在同一个 namespace。
func podOwnerData(frames []int64) map[string]pl.Matrix {
	fixture := newHopFetchFixture()
	add := func(pod, kind, name, ip string) {
		fixture.add("kube_pod_info", map[string]string{
			"bcs_cluster_id": "cluster-a", "namespace": "ns-a", "pod": pod,
			"created_by_kind": kind, "created_by_name": name,
			"host_ip": "192.0.2.10", "pod_ip": ip, "uid": "uid-" + pod, "node": "node-0",
		}, frames...)
	}
	add("pod-a", "ReplicaSet", "web-rs", "198.51.100.1")
	add("pod-b", "GameStatefulSet", "game", "198.51.100.2")
	add("pod-c", relation.PodOwnerNone, relation.PodOwnerNone, "198.51.100.3")
	add("pod-d", relation.PodOwnerNone, relation.PodOwnerNone, "198.51.100.4")
	return fixture.data
}

func queryPodOwnerTopology(t *testing.T, backend *hopFetchBackend, pod string, hops int) cmdb.SharedTopologyResult {
	t.Helper()
	frames := hopFetchFrames()
	model := &Model{schemaProvider: NewStaticSchemaProvider(), timeGraphQueryReference: selectorQueryReference, timeGraphVMQueryWithPartial: backend.query}
	result, err := model.QuerySharedTopology(initTimeGraphQueryTestEnvironment(), cmdb.SharedTopologyQuery{
		SpaceUID: "space",
		Sources: []cmdb.TopologySource{{SourceType: "pod", SourceInfo: cmdb.Matcher{
			"bcs_cluster_id": "cluster-a", "namespace": "ns-a", "pod": pod,
		}}},
		StartTime: frames[0] / 1000, EndTime: frames[len(frames)-1] / 1000, Step: "60s", MaxHops: hops,
	})
	require.NoError(t, err)
	return result
}

// podOwnerSnapshot 返回所有帧里节点（类型和维度）与边（关系、两端类型、方向）的并集，排序。
func podOwnerSnapshot(t *testing.T, result cmdb.SharedTopologyResult) ([]string, []string) {
	t.Helper()
	require.NotEmpty(t, result.Snapshots)
	nodeSet, edgeSet := map[string]bool{}, map[string]bool{}
	for _, snapshot := range result.Snapshots {
		types := map[uint64]cmdb.Resource{}
		for _, node := range snapshot.Nodes {
			types[node.ID] = node.ResourceType
			pairs := make([]string, 0, len(node.Dimensions))
			for key, value := range node.Dimensions {
				pairs = append(pairs, key+"="+value)
			}
			sort.Strings(pairs)
			nodeSet[string(node.ResourceType)+":"+strings.Join(pairs, ",")] = true
		}
		for _, edge := range snapshot.Edges {
			edgeSet[edge.RelationType+":"+string(types[edge.Source])+"->"+string(types[edge.Target])+":"+edge.Direction] = true
		}
	}
	keys := func(set map[string]bool) []string {
		result := make([]string, 0, len(set))
		for key := range set {
			result = append(result, key)
		}
		sort.Strings(result)
		return result
	}
	return keys(nodeSet), keys(edgeSet)
}

// requirePodOwnerExclusion 要求每次读 kube_pod_info 时，未给值的 owner 字段都排除空串和 "<none>"。
func requirePodOwnerExclusion(t *testing.T, backend *hopFetchBackend) {
	t.Helper()
	reads := 0
	for _, call := range backend.calls {
		if call.metric != "kube_pod_info" {
			continue
		}
		reads++
		excluded := map[string]bool{}
		for _, field := range call.conditions.FieldList {
			if field.DimensionName != "created_by_kind" && field.DimensionName != "created_by_name" {
				continue
			}
			if field.Operator == structured.ConditionNotEqual {
				require.Equal(t, []string{"", relation.PodOwnerNone}, field.Value)
				excluded[field.DimensionName] = true
			}
		}
		require.Equal(t, map[string]bool{"created_by_kind": true, "created_by_name": true}, excluded)
	}
	require.Positive(t, reads, "the relation is read from kube_pod_info")
}
