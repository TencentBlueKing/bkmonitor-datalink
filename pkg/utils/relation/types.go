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
	"errors"
	"fmt"
	"sort"
)

const (
	RedisKeyPrefix         = "bkmonitorv3:entity"
	KindResourceDefinition = "ResourceDefinition"
	KindRelationDefinition = "RelationDefinition"
	NamespaceAll           = "__all__"
)

type DirectionType int

const (
	DirectionTypeDirectional   DirectionType = 0
	DirectionTypeBidirectional DirectionType = 1
)

type FieldDefinition struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
	Required  bool   `json:"required"`
	Type      string `json:"type,omitempty"`
	// ExcludeValues 是表示「字段缺失」的取值，例如 kube-state-metrics 给没有 owner 的 Pod 写的
	// created_by_kind="<none>"。端点字段取这些值的关系序列不形成节点：关系查询在条件里排除它们，
	// 否则所有缺失同一字段的实体会经这个占位节点连到一起。覆盖层定义里为 nil 时沿用内置定义的取值，
	// 显式的空列表表示没有。
	ExcludeValues []string `json:"exclude_values,omitempty"`
}

const (
	FieldTypeString  = "string"
	FieldTypeInteger = "integer"
	FieldTypeNumber  = "number"
	FieldTypeBoolean = "boolean"
)

type ResourceDefinition struct {
	Namespace string                 `json:"namespace"`
	Name      string                 `json:"name"`
	Fields    []FieldDefinition      `json:"fields"`
	Labels    map[string]string      `json:"labels"`
	Spec      map[string]interface{} `json:"spec"`
	// SkipSourceInference 为 true 时，调用方省略源类型时不会从 source_info 推断成这个资源，必须显式给出。
	// 用于主键是其他资源主键子集的粗粒度资源（例如只有 bcs_cluster_id 的集群）：参与推断会把原来报
	// 「无法推断」的请求变成整个集群的展开。
	SkipSourceInference bool `json:"skip_source_inference,omitempty"`
}

func (rd *ResourceDefinition) GetPrimaryKeys() []string {
	keys := make([]string, 0)
	for _, field := range rd.Fields {
		if field.Required {
			keys = append(keys, field.Name)
		}
	}
	return keys
}

type RelationDefinition struct {
	Namespace     string                 `json:"namespace"`
	Name          string                 `json:"name"`
	FromResource  string                 `json:"from_resource"`
	ToResource    string                 `json:"to_resource"`
	Category      string                 `json:"category"`
	IsDirectional bool                   `json:"is_directional"`
	IsBelongsTo   bool                   `json:"is_belongs_to"`
	Labels        map[string]string      `json:"labels"`
	Spec          map[string]interface{} `json:"spec"`
	// ExplicitOnly 为 true 时，只有调用方在 allowed_relation_types 里写了这条关系的名字才使用：
	// 不进默认关系范围（不传 allowed_relation_types、只给 relation_groups 或类别都不算点名），
	// 不进兼容入口的路径枚举，也不进 v1beta1。
	ExplicitOnly bool `json:"explicit_only,omitempty"`
}

func (rd *RelationDefinition) GetRelationName() string {
	if rd.IsDirectional {
		return fmt.Sprintf("%s_to_%s_flow", rd.FromResource, rd.ToResource)
	}
	resources := []string{rd.FromResource, rd.ToResource}
	sort.Strings(resources)
	return fmt.Sprintf("%s_with_%s_relation", resources[0], resources[1])
}

func (rd *RelationDefinition) GetRequiredFields(fromResourceDef, toResourceDef *ResourceDefinition) []string {
	fields := make([]string, 0)
	if fromResourceDef != nil {
		fields = append(fields, fromResourceDef.GetPrimaryKeys()...)
	}
	if toResourceDef != nil {
		fields = append(fields, toResourceDef.GetPrimaryKeys()...)
	}
	return fields
}

var (
	ErrResourceDefinitionNotFound = errors.New("resource definition not found")
	ErrRelationDefinitionNotFound = errors.New("relation definition not found")
)

// SchemaChangeCallback is called when schema (resource or relation definitions) changes
// kind: "ResourceDefinition" or "RelationDefinition"
// namespace: the namespace that was changed
type SchemaChangeCallback func(kind, namespace string)

type SchemaProvider interface {
	Name() string
	ListNamespaces() ([]string, error)
	GetResourceDefinition(namespace, name string) (*ResourceDefinition, error)
	ListResourceDefinitions(namespace string) ([]*ResourceDefinition, error)
	ListAllResourceDefinitions() (map[string][]*ResourceDefinition, error)
	GetRelationDefinition(namespace, name string) (*RelationDefinition, error)
	ListRelationDefinitions(namespace string) ([]*RelationDefinition, error)
	ListAllRelationDefinitions() (map[string][]*RelationDefinition, error)
	GetResourcePrimaryKeys(resourceType ResourceType) []string
	GetRelationSchema(relationType RelationName) (*RelationSchema, error)
	ListRelationSchemas() []RelationSchema
	FindRelationByResourceTypes(namespace, fromResource, toResource string, directionType DirectionType) (*RelationDefinition, bool)

	// Subscribe registers a callback for schema change notifications
	// The callback will be invoked when resource or relation definitions are reloaded
	Subscribe(callback SchemaChangeCallback) error
}

type ResourceType string

type RelationName string

type RelationCategory string

const (
	RelationCategoryStatic  RelationCategory = "static"
	RelationCategoryDynamic RelationCategory = "dynamic"
)

type TraversalDirection string

const (
	DirectionOutbound TraversalDirection = "outbound"
	DirectionInbound  TraversalDirection = "inbound"
	DirectionBoth     TraversalDirection = "both"
)

type RelationSchema struct {
	RelationName  RelationName
	Category      RelationCategory
	FromType      ResourceType
	ToType        ResourceType
	IsDirectional bool
	IsBelongsTo   bool
	MetricName    string
	// ExplicitOnly 同 RelationDefinition.ExplicitOnly。
	ExplicitOnly bool
}

func ToResourceType(rd *ResourceDefinition) ResourceType {
	return ResourceType(rd.Name)
}

func ToRelationName(rd *RelationDefinition) RelationName {
	if rd.Namespace != "" {
		return RelationName(fmt.Sprintf("%s:%s", rd.Namespace, rd.Name))
	}
	return RelationName(rd.Name)
}

func ToRelationCategory(category string) RelationCategory {
	if category == "dynamic" {
		return RelationCategoryDynamic
	}
	return RelationCategoryStatic
}

func ToRelationSchema(rd *RelationDefinition) RelationSchema {
	metricName := ""
	if rd.Labels != nil {
		metricName = rd.Labels["metric_name"]
	}
	return RelationSchema{
		RelationName:  ToRelationName(rd),
		Category:      ToRelationCategory(rd.Category),
		FromType:      ResourceType(rd.FromResource),
		ToType:        ResourceType(rd.ToResource),
		IsDirectional: rd.IsDirectional,
		IsBelongsTo:   rd.IsBelongsTo,
		MetricName:    metricName,
		ExplicitOnly:  rd.ExplicitOnly,
	}
}
