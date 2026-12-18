// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package relation

// PodOwnerNone 是 kube-state-metrics 给没有 owner 的 Pod 写的 created_by_kind、created_by_name。
const PodOwnerNone = "<none>"

// defaultResourceDefinitions 默认资源定义，覆盖 CMDB、K8s、APM、应用版本等资源。
// Required=true 的字段为索引字段（主键），Required=false 的字段为扩展信息字段。
var defaultResourceDefinitions = []*ResourceDefinition{
	{
		Namespace: NamespaceAll,
		Name:      "system",
		Fields: []FieldDefinition{
			{Name: "bk_target_ip", Required: true},
		},
	},
	{
		Namespace: NamespaceAll,
		Name:      "datasource",
		Fields: []FieldDefinition{
			{Name: "bk_data_id", Required: true, Type: FieldTypeInteger},
		},
	},
	{
		Namespace: NamespaceAll,
		Name:      "node",
		Fields: []FieldDefinition{
			{Name: "bcs_cluster_id", Required: true},
			{Name: "node", Required: true},
		},
	},
	{
		// bcs_cluster 是 K8s 集群，主键只有 bcs_cluster_id，是所有 K8s 资源主键的子集，所以不参与源类型推断：
		// bk-monitor 的 KubernetesCMDBEnricher 有一类请求的 source_info 只够推断出集群，
		// 现在报无法推断；推断成集群后会拿到整个集群的主机，告警被挂到排第一的那台主机上。
		Namespace:           NamespaceAll,
		Name:                "bcs_cluster",
		SkipSourceInference: true,
		Fields: []FieldDefinition{
			{Name: "bcs_cluster_id", Required: true},
		},
	},
	{
		Namespace: NamespaceAll,
		Name:      "container",
		Fields: []FieldDefinition{
			{Name: "bcs_cluster_id", Required: true},
			{Name: "namespace", Required: true},
			{Name: "pod", Required: true},
			{Name: "container", Required: true},
			{Name: "version", Required: false},
		},
	},
	{
		Namespace: NamespaceAll,
		Name:      "pod",
		Fields: []FieldDefinition{
			{Name: "bcs_cluster_id", Required: true},
			{Name: "namespace", Required: true},
			{Name: "pod", Required: true},
		},
	},
	{
		// pod_owner 是 Pod 的直接 owner（kube_pod_info 的 created_by_kind、created_by_name），覆盖
		// ReplicaSet、StatefulSet、DaemonSet、Job 以外的 owner，例如直接管理 Pod 的 Deployment 和各类 CRD。
		// kube-state-metrics 给没有 owner 的 Pod 写 "<none>"，它不是实体。
		Namespace: NamespaceAll,
		Name:      "pod_owner",
		Fields: []FieldDefinition{
			{Name: "bcs_cluster_id", Required: true},
			{Name: "namespace", Required: true},
			{Name: "created_by_kind", Required: true, ExcludeValues: []string{PodOwnerNone}},
			{Name: "created_by_name", Required: true, ExcludeValues: []string{PodOwnerNone}},
		},
	},
	{
		Namespace: NamespaceAll,
		Name:      "job",
		Fields: []FieldDefinition{
			{Name: "bcs_cluster_id", Required: true},
			{Name: "namespace", Required: true},
			{Name: "job", Required: true},
		},
	},
	{
		Namespace: NamespaceAll,
		Name:      "replicaset",
		Fields: []FieldDefinition{
			{Name: "bcs_cluster_id", Required: true},
			{Name: "namespace", Required: true},
			{Name: "replicaset", Required: true},
		},
	},
	{
		Namespace: NamespaceAll,
		Name:      "deployment",
		Fields: []FieldDefinition{
			{Name: "bcs_cluster_id", Required: true},
			{Name: "namespace", Required: true},
			{Name: "deployment", Required: true},
		},
	},
	{
		Namespace: NamespaceAll,
		Name:      "daemonset",
		Fields: []FieldDefinition{
			{Name: "bcs_cluster_id", Required: true},
			{Name: "namespace", Required: true},
			{Name: "daemonset", Required: true},
		},
	},
	{
		Namespace: NamespaceAll,
		Name:      "statefulset",
		Fields: []FieldDefinition{
			{Name: "bcs_cluster_id", Required: true},
			{Name: "namespace", Required: true},
			{Name: "statefulset", Required: true},
		},
	},
	{
		Namespace: NamespaceAll,
		Name:      "service",
		Fields: []FieldDefinition{
			{Name: "bcs_cluster_id", Required: true},
			{Name: "namespace", Required: true},
			{Name: "service", Required: true},
		},
	},
	{
		Namespace: NamespaceAll,
		Name:      "ingress",
		Fields: []FieldDefinition{
			{Name: "bcs_cluster_id", Required: true},
			{Name: "namespace", Required: true},
			{Name: "ingress", Required: true},
		},
	},
	{
		Namespace: NamespaceAll,
		Name:      "k8s_address",
		Fields: []FieldDefinition{
			{Name: "bcs_cluster_id", Required: true},
			{Name: "address", Required: true},
		},
	},
	{
		Namespace: NamespaceAll,
		Name:      "domain",
		Fields: []FieldDefinition{
			{Name: "bcs_cluster_id", Required: true},
			{Name: "domain", Required: true},
		},
	},
	{
		Namespace: NamespaceAll,
		Name:      "apm_service",
		Fields: []FieldDefinition{
			{Name: "apm_application_name", Required: true},
			{Name: "apm_service_name", Required: true},
		},
	},
	{
		Namespace: NamespaceAll,
		Name:      "apm_service_instance",
		Fields: []FieldDefinition{
			{Name: "apm_application_name", Required: true},
			{Name: "apm_service_name", Required: true},
			{Name: "apm_service_instance_name", Required: true},
		},
	},
	{
		Namespace: NamespaceAll,
		Name:      "bklogconfig",
		Fields: []FieldDefinition{
			{Name: "bklogconfig_namespace", Required: true},
			{Name: "bklogconfig_name", Required: true},
		},
	},
	{
		Namespace: NamespaceAll,
		Name:      "business",
		Fields: []FieldDefinition{
			{Name: "bk_biz_id", Required: true, Type: FieldTypeInteger},
		},
	},
	{
		Namespace: NamespaceAll,
		Name:      "biz",
		Fields: []FieldDefinition{
			{Name: "bk_biz_id", Required: true, Type: FieldTypeInteger},
		},
	},
	{
		Namespace: NamespaceAll,
		Name:      "set",
		Fields: []FieldDefinition{
			{Name: "bk_set_id", Required: true, Type: FieldTypeInteger},
		},
	},
	{
		Namespace: NamespaceAll,
		Name:      "module",
		Fields: []FieldDefinition{
			{Name: "bk_module_id", Required: true, Type: FieldTypeInteger},
		},
	},
	{
		Namespace: NamespaceAll,
		Name:      "app_version",
		Fields: []FieldDefinition{
			{Name: "app_name", Required: true},
			{Name: "version", Required: true},
		},
	},
	{
		Namespace: NamespaceAll,
		Name:      "git_commit",
		Fields: []FieldDefinition{
			{Name: "git_repo", Required: true},
			{Name: "commit_id", Required: true},
		},
	},
	{
		Namespace: NamespaceAll,
		Name:      "p4_changelist",
		Fields: []FieldDefinition{
			{Name: "p4_port", Required: true},
			{Name: "changelist_id", Required: true},
		},
	},
	{
		Namespace: NamespaceAll,
		Name:      "svn_revision",
		Fields: []FieldDefinition{
			{Name: "svn_repo", Required: true},
			{Name: "revision", Required: true},
		},
	},
	{
		Namespace: NamespaceAll,
		Name:      "host",
		Fields: []FieldDefinition{
			{Name: "bk_host_id", Required: true, Type: FieldTypeInteger},
			{Name: "version", Required: false},
			{Name: "env_name", Required: false},
			{Name: "env_type", Required: false},
			{Name: "service_version", Required: false},
			{Name: "service_type", Required: false},
			// 主机名、物理位置与负载均衡：BMW 写进 host_info_relation 的标签（不经扩展字段白名单），
			// 读方按需经 topology_range 的 node_info_types 或 target_info_show 带回
			{Name: "bk_host_name", Required: false},
			{Name: "rack_id", Required: false},
			{Name: "rack_name", Required: false},
			{Name: "idc_unit_id", Required: false},
			{Name: "idc_unit_name", Required: false},
			{Name: "idc_id", Required: false},
			{Name: "sub_zone_id", Required: false},
			{Name: "sub_zone_name", Required: false},
			{Name: "idc_city_id", Required: false},
			{Name: "idc_city_name", Required: false},
			{Name: "clb_vip", Required: false},
		},
	},
}

// defaultRelationDefinitions 默认关联定义，覆盖 CMDB、K8s、APM、应用版本等资源间的关联。
// 归属关系（IsBelongsTo）的 from 是子、to 是父，属于 BELONG_TO 关系组；
// 静态关系的名字与指标名按两端类型的字母序生成，与 from/to 的顺序无关。
// 动态关系的指标名指向实际写入的指标：APM 服务之间与主机之间的调用取 BMW 常驻写入的
// 调用直方图的 _count；Pod 相关的三个只有 BMW 动态关系开关打开时写入的同名关系指标。
var defaultRelationDefinitions = []*RelationDefinition{
	{Namespace: NamespaceAll, Name: "node_with_system", FromResource: "node", ToResource: "system"},
	{Namespace: NamespaceAll, Name: "node_with_pod", FromResource: "pod", ToResource: "node", IsBelongsTo: true},
	// 节点所在的集群。部分部署的空间路由不到 kube_node_info，所以读 node_with_pod_relation：关系查询按两端主键
	// (bcs_cluster_id, node) 计数，得到的正是节点到集群的对应，只覆盖有 Pod 的节点。只在调用方显式点名时使用，
	// 原因同上面 bcs_cluster 的读数：集群是同集群所有节点的公共父节点，进了默认关系范围，从节点出发两跳就经集群
	// 连到同集群的全部节点，现有调用方拿到的邻域会扩成整个集群，与按集群推断是同一种错挂。
	{Namespace: NamespaceAll, Name: "bcs_cluster_with_node", FromResource: "node", ToResource: "bcs_cluster", IsBelongsTo: true, ExplicitOnly: true, Labels: map[string]string{"metric_name": "node_with_pod_relation"}},
	{Namespace: NamespaceAll, Name: "job_with_pod", FromResource: "pod", ToResource: "job", IsBelongsTo: true},
	{Namespace: NamespaceAll, Name: "container_with_pod", FromResource: "container", ToResource: "pod", IsBelongsTo: true},
	{Namespace: NamespaceAll, Name: "pod_with_replicaset", FromResource: "pod", ToResource: "replicaset", IsBelongsTo: true},
	{Namespace: NamespaceAll, Name: "pod_with_statefulset", FromResource: "pod", ToResource: "statefulset", IsBelongsTo: true},
	{Namespace: NamespaceAll, Name: "daemonset_with_pod", FromResource: "pod", ToResource: "daemonset", IsBelongsTo: true},
	// Pod 的直接 owner，取自 kube-state-metrics 的 kube_pod_info，不需要单独写关系指标。
	{Namespace: NamespaceAll, Name: "pod_with_pod_owner", FromResource: "pod", ToResource: "pod_owner", IsBelongsTo: true, Labels: map[string]string{"metric_name": "kube_pod_info"}},
	{Namespace: NamespaceAll, Name: "deployment_with_replicaset", FromResource: "replicaset", ToResource: "deployment", IsBelongsTo: true},
	{Namespace: NamespaceAll, Name: "pod_with_service", FromResource: "pod", ToResource: "service", IsBelongsTo: true},
	{Namespace: NamespaceAll, Name: "datasource_with_pod", FromResource: "datasource", ToResource: "pod"},
	{Namespace: NamespaceAll, Name: "datasource_with_node", FromResource: "datasource", ToResource: "node"},
	{Namespace: NamespaceAll, Name: "ingress_with_service", FromResource: "service", ToResource: "ingress", IsBelongsTo: true},
	{Namespace: NamespaceAll, Name: "k8s_address_with_service", FromResource: "k8s_address", ToResource: "service", IsBelongsTo: true},
	{Namespace: NamespaceAll, Name: "domain_with_service", FromResource: "domain", ToResource: "service"},
	{Namespace: NamespaceAll, Name: "apm_service_instance_with_system", FromResource: "system", ToResource: "apm_service_instance", IsBelongsTo: true},
	{Namespace: NamespaceAll, Name: "apm_service_instance_with_pod", FromResource: "pod", ToResource: "apm_service_instance", IsBelongsTo: true},
	{Namespace: NamespaceAll, Name: "apm_service_with_apm_service_instance", FromResource: "apm_service_instance", ToResource: "apm_service", IsBelongsTo: true},
	{Namespace: NamespaceAll, Name: "bklogconfig_with_datasource", FromResource: "bklogconfig", ToResource: "datasource"},
	{Namespace: NamespaceAll, Name: "business_with_set", FromResource: "set", ToResource: "business", IsBelongsTo: true},
	{Namespace: NamespaceAll, Name: "biz_with_set", FromResource: "set", ToResource: "biz", IsBelongsTo: true},
	{Namespace: NamespaceAll, Name: "module_with_set", FromResource: "module", ToResource: "set", IsBelongsTo: true},
	{Namespace: NamespaceAll, Name: "host_with_module", FromResource: "host", ToResource: "module", IsBelongsTo: true},
	{Namespace: NamespaceAll, Name: "host_with_system", FromResource: "host", ToResource: "system"},
	{Namespace: NamespaceAll, Name: "app_version_with_host", FromResource: "app_version", ToResource: "host"},
	{Namespace: NamespaceAll, Name: "app_version_with_container", FromResource: "app_version", ToResource: "container"},
	{Namespace: NamespaceAll, Name: "app_version_with_git_commit", FromResource: "app_version", ToResource: "git_commit"},
	{Namespace: NamespaceAll, Name: "app_version_with_p4_changelist", FromResource: "app_version", ToResource: "p4_changelist"},
	{Namespace: NamespaceAll, Name: "app_version_with_svn_revision", FromResource: "app_version", ToResource: "svn_revision"},
	{Namespace: NamespaceAll, Name: "pod_to_pod", FromResource: "pod", ToResource: "pod", Category: string(RelationCategoryDynamic), IsDirectional: true, Labels: map[string]string{"metric_name": "pod_to_pod_flow"}},
	{Namespace: NamespaceAll, Name: "pod_to_system", FromResource: "pod", ToResource: "system", Category: string(RelationCategoryDynamic), IsDirectional: true, Labels: map[string]string{"metric_name": "pod_to_system_flow"}},
	{Namespace: NamespaceAll, Name: "system_to_pod", FromResource: "system", ToResource: "pod", Category: string(RelationCategoryDynamic), IsDirectional: true, Labels: map[string]string{"metric_name": "system_to_pod_flow"}},
	{Namespace: NamespaceAll, Name: "system_to_system", FromResource: "system", ToResource: "system", Category: string(RelationCategoryDynamic), IsDirectional: true, Labels: map[string]string{"metric_name": "system_to_system_flow_count"}},
	{Namespace: NamespaceAll, Name: "service_to_service", FromResource: "service", ToResource: "service", Category: string(RelationCategoryDynamic), IsDirectional: true, Labels: map[string]string{"metric_name": "service_to_service_flow"}},
	{Namespace: NamespaceAll, Name: "apm_service_to_apm_service", FromResource: "apm_service", ToResource: "apm_service", Category: string(RelationCategoryDynamic), IsDirectional: true, Labels: map[string]string{"metric_name": "apm_service_to_apm_service_flow_count"}},
}

// DefaultStaticProviderConfig 返回包含完整默认 schema 的 StaticProviderConfig。
// unify-query 和 bk-monitor-worker 在 static 模式下都应使用此配置初始化 SchemaProvider。
func DefaultStaticProviderConfig() StaticProviderConfig {
	resourcePrimaryKeys := make(map[string][]string, len(defaultResourceDefinitions))
	for _, rd := range defaultResourceDefinitions {
		var keys []string
		for _, f := range rd.Fields {
			if f.Required {
				keys = append(keys, f.Name)
			}
		}
		resourcePrimaryKeys[rd.Name] = keys
	}

	relationSchemas := make([]RelationSchema, 0, len(defaultRelationDefinitions))
	for _, rd := range defaultRelationDefinitions {
		schema := ToRelationSchema(rd)
		relationSchemas = append(relationSchemas, RelationSchema{
			// Keep the static provider's historical lookup key. Namespace is
			// selected by the provider map, while RelationName is the bare
			// relation name in the default config.
			RelationName:  RelationName(rd.Name),
			Category:      schema.Category,
			FromType:      schema.FromType,
			ToType:        schema.ToType,
			IsDirectional: schema.IsDirectional,
			IsBelongsTo:   schema.IsBelongsTo,
			MetricName:    schema.MetricName,
			ExplicitOnly:  schema.ExplicitOnly,
		})
	}

	return StaticProviderConfig{
		ResourceDefinitions: defaultResourceDefinitions,
		ResourcePrimaryKeys: resourcePrimaryKeys,
		RelationSchemas:     relationSchemas,
	}
}

// NewDefaultStaticSchemaProvider creates a StaticSchemaProvider from the single default static schema config.
func NewDefaultStaticSchemaProvider() *StaticSchemaProvider {
	return NewStaticSchemaProvider(DefaultStaticProviderConfig())
}

// DefaultResourceDefinitions 返回默认资源定义列表（含 Info 字段）。
// 供需要完整 FieldDefinition 信息（包括非主键字段）的组件使用。
func DefaultResourceDefinitions() []*ResourceDefinition {
	return defaultResourceDefinitions
}

// DefaultRelationDefinitions 返回默认关联定义列表。
func DefaultRelationDefinitions() []*RelationDefinition {
	return defaultRelationDefinitions
}
