// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.

package v1beta3

import "github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/cmdb"

// TimeGraphResourceConfig 保存内存图中识别和呈现资源节点所需的字段。
type TimeGraphResourceConfig struct {
	Name  cmdb.Resource
	Index cmdb.Index
	Info  cmdb.Index
	// Exclude 是主键字段表示缺失的取值（relation.FieldDefinition.ExcludeValues）：以该资源为端点的
	// 关系查询在条件里排除它们，这些序列不形成节点。
	Exclude map[string][]string
}

// TimeGraphRelationConfig 描述生成一条图边所需的指标和关系身份。
type TimeGraphRelationConfig struct {
	Resources     []cmdb.Resource
	RelationType  string
	MetricName    string
	Category      string
	IsDirectional bool
}

// TimeGraphConfig 是 TimeGraph 使用的命名空间级配置快照。
// 单次查询内保持不变，避免并发 schema 重载在查询中途改变节点身份规则。
type TimeGraphConfig struct {
	Resource []TimeGraphResourceConfig
	Relation []TimeGraphRelationConfig
}

func (m *Model) timeGraphConfig(namespace string) *TimeGraphConfig {
	return buildTimeGraphConfig(m.getSchemaProvider(), namespace)
}

func buildTimeGraphConfig(provider SchemaProvider, namespace string) *TimeGraphConfig {
	config := &TimeGraphConfig{}
	excludes, _ := provider.(ResourceFieldExcludeValuesProvider)

	for _, resourceType := range provider.ListResourceTypes(namespace) {
		primaryKeys := provider.GetResourcePrimaryKeys(namespace, resourceType)
		fields := provider.GetResourceFields(namespace, resourceType)
		primarySet := make(map[string]struct{}, len(primaryKeys))
		for _, field := range primaryKeys {
			primarySet[field] = struct{}{}
		}
		info := make(cmdb.Index, 0, len(fields))
		for _, field := range fields {
			if _, ok := primarySet[field]; !ok {
				info = append(info, field)
			}
		}
		var exclude map[string][]string
		if excludes != nil {
			for field, values := range excludes.GetResourceFieldExcludeValues(namespace, resourceType) {
				// 只有主键字段参与关系查询的条件。
				if _, ok := primarySet[field]; !ok || len(values) == 0 {
					continue
				}
				if exclude == nil {
					exclude = make(map[string][]string)
				}
				exclude[field] = values
			}
		}
		config.Resource = append(config.Resource, TimeGraphResourceConfig{
			Name:    cmdb.Resource(resourceType),
			Index:   append(cmdb.Index(nil), primaryKeys...),
			Info:    info,
			Exclude: exclude,
		})
	}

	for _, schema := range provider.ListRelationSchemas(namespace) {
		config.Relation = append(config.Relation, TimeGraphRelationConfig{
			Resources: []cmdb.Resource{
				cmdb.Resource(schema.FromType),
				cmdb.Resource(schema.ToType),
			},
			RelationType:  string(schema.RelationType),
			MetricName:    schema.MetricName,
			Category:      string(schema.Category),
			IsDirectional: schema.IsDirectional,
		})
	}

	return config
}
