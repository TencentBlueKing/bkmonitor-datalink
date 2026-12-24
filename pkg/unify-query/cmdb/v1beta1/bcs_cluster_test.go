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
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/influxdb"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/metadata"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/mock"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/tsdb/victoriaMetrics"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/utils/relation"
)

// 期望来自规格与线上口径，不取自被测代码：v1beta1 没有办法点名关系，节点到集群的 bcs_cluster_with_node
// 不进它的配置和图；集群 bcs_cluster 只有主键 bcs_cluster_id，不参与按查询条件判断源资源（bk-monitor 的
// KubernetesCMDBEnricher 只带集群 ID 的请求要继续报无法推断），显式给出时照常作为源。

// bcsClusterModels 返回两条生产接线的 model：未初始化 provider 时 GetModel 用的静态 configData，以及
// InitSchemaProvider 经 ConfigAdapter 从内置 SchemaProvider 构建的 model。
func bcsClusterModels(t *testing.T) map[string]cmdb.CMDB {
	t.Helper()
	resetGlobals()
	t.Cleanup(resetGlobals)
	ctx := context.Background()
	static, err := GetModel(ctx, "bkcc__2")
	require.NoError(t, err)
	InitSchemaProvider(relation.NewDefaultStaticSchemaProvider())
	adapted, err := GetModel(ctx, "bkcc__2")
	require.NoError(t, err)
	require.NotSame(t, static, adapted)
	return map[string]cmdb.CMDB{"config-data": static, "schema-provider": adapted}
}

// noBackendRead 执行一次期望在取数之前就失败的查询。测试环境没有可用的查询引擎，取数会 panic；
// 把它变成这条用例的失败，不中断整个包。
func noBackendRead(t *testing.T, query func() error) error {
	t.Helper()
	var err error
	func() {
		defer func() {
			if r := recover(); r != nil {
				t.Fatalf("the query reached the backend: %v", r)
			}
		}()
		err = query()
	}()
	return err
}

func bcsClusterContext() context.Context {
	ctx := metadata.InitHashID(context.Background())
	influxdb.MockSpaceRouter(ctx)
	metadata.SetUser(ctx, &metadata.User{SpaceUID: influxdb.SpaceUid, SkipSpace: "skip"})
	return ctx
}

// 省略源类型：只有 bcs_cluster_id 时仍然报无法推断；带上 namespace、pod 时推断成 pod，照常查到节点。
// 显式给 bcs_cluster 时它是源，主键照常解析；v1beta1 里它没有关系，所以没有到 node 的路径。
func TestV1beta1SourceInferenceSkipsBcsCluster(t *testing.T) {
	mock.Init()
	const timestamp = "1693973987"
	mock.Vm.Set(map[string]any{
		"query:1693973987count by (bcs_cluster_id, node) (a)": victoriaMetrics.Data{
			ResultType: victoriaMetrics.VectorType,
			Result: []victoriaMetrics.Series{{
				Metric: map[string]string{"bcs_cluster_id": "BCS-K8S-00000", "node": "node-1"},
				Value:  []any{1693973987, "1"},
			}},
		},
	})
	for name, model := range bcsClusterModels(t) {
		t.Run(name, func(t *testing.T) {
			clusterOnly := cmdb.Matcher{"bcs_cluster_id": "BCS-K8S-00000"}
			for _, target := range []cmdb.Resource{"node", "system", ""} {
				_, _, _, _, _, err := model.QueryResourceMatcher(bcsClusterContext(), "", influxdb.SpaceUid, timestamp, target, "", clusterOnly, nil, false, nil)
				require.ErrorContains(t, err, "get resource error: resource is empty", "target %q", target)
				_, _, _, _, _, err = model.QueryResourceMatcherRange(bcsClusterContext(), "", influxdb.SpaceUid, "1m", timestamp, timestamp, target, "", clusterOnly, nil, false, nil)
				require.ErrorContains(t, err, "get resource error: resource is empty", "target %q", target)
			}

			podInfo := cmdb.Matcher{"bcs_cluster_id": "BCS-K8S-00000", "namespace": "ns-a", "pod": "pod-1"}
			source, sourceInfo, path, target, targets, err := model.QueryResourceMatcher(bcsClusterContext(), "", influxdb.SpaceUid, timestamp, "node", "", podInfo, nil, false, nil)
			require.NoError(t, err)
			require.Equal(t, cmdb.Resource("pod"), source)
			require.Equal(t, podInfo, sourceInfo)
			require.Equal(t, []string{"pod", "node"}, path)
			require.Equal(t, cmdb.Resource("node"), target)
			require.Equal(t, cmdb.Matchers{{"bcs_cluster_id": "BCS-K8S-00000", "node": "node-1"}}, targets)

			// 显式源：范围入口在失败时也回报源与源主键，可以看到 bcs_cluster 被当作源、主键是 bcs_cluster_id。
			// 只查源本身时 v1beta1 与任何没有 Info 字段的资源一样没有可查的表达式；查 node 时没有路径。
			source, sourceInfo, _, _, _, err = model.QueryResourceMatcherRange(bcsClusterContext(), "", influxdb.SpaceUid, "1m", timestamp, timestamp, "", "bcs_cluster", clusterOnly, nil, false, nil)
			require.Error(t, err)
			require.NotContains(t, err.Error(), "resource is empty")
			require.Equal(t, cmdb.Resource("bcs_cluster"), source)
			require.Equal(t, clusterOnly, sourceInfo)
			err = noBackendRead(t, func() error {
				_, _, _, _, _, err := model.QueryResourceMatcher(bcsClusterContext(), "", influxdb.SpaceUid, timestamp, "node", "bcs_cluster", clusterOnly, nil, false, nil)
				return err
			})
			require.ErrorContains(t, err, "empty paths with bcs_cluster => node")
		})
	}
}

// v1beta1 的配置里没有只在显式点名时使用的关系，节点到集群没有指标映射；pod、node 到 system 的路径与改动前的
// 配置（去掉 bcs_cluster 资源）相同，node 到 bcs_cluster 没有路径。
func TestV1beta1ConfigSkipsExplicitOnlyRelations(t *testing.T) {
	adapterConfig, err := NewConfigAdapter(relation.NewDefaultStaticSchemaProvider()).GetConfigForNamespace(context.Background(), relation.NamespaceAll)
	require.NoError(t, err)
	for name, cfg := range map[string]*Config{"config-data": buildConfigData(), "schema-provider": adapterConfig} {
		t.Run(name, func(t *testing.T) {
			for _, r := range cfg.Relation {
				require.NotEqual(t, "bcs_cluster_with_node", r.RelationType)
				require.NotContains(t, r.Resources, cmdb.Resource("bcs_cluster"), r.RelationType)
			}
			var cluster *ResourceConf
			for i := range cfg.Resource {
				if cfg.Resource[i].Name == "bcs_cluster" {
					cluster = &cfg.Resource[i]
				}
			}
			require.NotNil(t, cluster)
			require.Equal(t, cmdb.Index{"bcs_cluster_id"}, cluster.Index)
			require.True(t, cluster.SkipSourceInference)

			previous := &Config{Relation: cfg.Relation}
			for _, resource := range cfg.Resource {
				if resource.Name != "bcs_cluster" {
					previous.Resource = append(previous.Resource, resource)
				}
			}
			t.Cleanup(func() { updateResourceConfig(configData) })
			before, err := newModel(context.Background(), previous)
			require.NoError(t, err)
			after, err := newModel(context.Background(), cfg)
			require.NoError(t, err)
			ctx := context.Background()
			for _, source := range []cmdb.Resource{"pod", "node"} {
				want, err := before.getPaths(ctx, source, "system", nil)
				require.NoError(t, err)
				got, err := after.getPaths(ctx, source, "system", nil)
				require.NoError(t, err)
				require.Equal(t, want, got, "%s -> system", source)
			}
			_, err = after.getPaths(ctx, "node", "bcs_cluster", nil)
			require.ErrorContains(t, err, "empty paths with node => bcs_cluster")
			require.Equal(t, "bcs_cluster_with_node_relation", RelationMetric("node", "bcs_cluster"))
		})
	}
}

// 兼容入口显式要 node → bcs_cluster 时没有路径，两条接线都报 empty paths。
func TestV1beta1NoPathToBcsCluster(t *testing.T) {
	mock.Init()
	for name, model := range bcsClusterModels(t) {
		t.Run(name, func(t *testing.T) {
			err := noBackendRead(t, func() error {
				_, _, _, _, _, err := model.QueryResourceMatcher(bcsClusterContext(), "", influxdb.SpaceUid, "1693973987", "bcs_cluster", "node",
					cmdb.Matcher{"bcs_cluster_id": "BCS-K8S-00000", "node": "node-1"}, nil, false, nil)
				return err
			})
			require.ErrorContains(t, err, "empty paths with node => bcs_cluster")
		})
	}
}
