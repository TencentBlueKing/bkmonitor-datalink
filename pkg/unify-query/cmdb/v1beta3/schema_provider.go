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
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/metric"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/utils/relation"
)

// SchemaProvider v1beta3 的 Schema 提供器接口
// 注意：此接口使用 v1beta3 的类型系统，与 relation.SchemaProvider 不同
type SchemaProvider interface {
	// GetResourcePrimaryKeys 获取资源类型的主键字段列表
	GetResourcePrimaryKeys(namespace string, resourceType ResourceType) []string
	// GetResourceFields 获取资源类型的所有已定义字段列表
	GetResourceFields(namespace string, resourceType ResourceType) []string
	// ListResourceTypes 列出指定 namespace 中已定义的资源类型
	ListResourceTypes(namespace string) []ResourceType
	// ListRelationSchemas 列出所有关联 Schema
	ListRelationSchemas(namespace string) []RelationSchema
}

// ResourceFieldTypeProvider is an optional SchemaProvider extension. Providers
// that do not expose field types retain the historical string-literal behavior.
type ResourceFieldTypeProvider interface {
	GetResourceFieldType(namespace string, resourceType ResourceType, field string) string
}

// ResourceFieldExcludeValuesProvider is an optional SchemaProvider extension: per field of a resource, the values
// that mean the field is missing (relation.FieldDefinition.ExcludeValues). Relation queries exclude them, so such
// rows form no node. Providers without it exclude nothing.
type ResourceFieldExcludeValuesProvider interface {
	GetResourceFieldExcludeValues(namespace string, resourceType ResourceType) map[string][]string
}

// ResourceSourceInferenceProvider is an optional SchemaProvider extension: resources that are never inferred from
// source_info when the source type is omitted (relation.ResourceDefinition.SkipSourceInference); callers name them.
// Providers without it infer every resource.
type ResourceSourceInferenceProvider interface {
	SkipsSourceInference(namespace string, resourceType ResourceType) bool
}

// SchemaProviderValidator lets adapters surface backend failures that the
// legacy, slice-only SchemaProvider interface cannot represent.
type SchemaProviderValidator interface {
	ValidateSchema(namespace string, resourceTypes ...ResourceType) error
}

// v1beta3SchemaProviderAdapter v1beta3 SchemaProvider 适配器
// 将 relation.SchemaProvider 的方法适配到 v1beta3 的类型系统
type v1beta3SchemaProviderAdapter struct {
	provider relation.SchemaProvider
}

var (
	defaultSchemaProviderMu sync.RWMutex
	defaultSchemaProvider   SchemaProvider = NewStaticSchemaProvider()
)

// InitSchemaProvider injects the relation schema provider initialized by the
// service layer. Passing nil falls back to the static default schema.
func InitSchemaProvider(provider relation.SchemaProvider) {
	nextProvider := SchemaProvider(NewStaticSchemaProvider())
	if provider != nil {
		nextProvider = NewSchemaProviderFromRelation(provider)
	}

	defaultSchemaProviderMu.Lock()
	defaultSchemaProvider = nextProvider
	defaultSchemaProviderMu.Unlock()

	modelMutex.Lock()
	model := defaultModel
	modelMutex.Unlock()
	if model != nil {
		model.SetSchemaProvider(nextProvider)
	}
}

func GetSchemaProvider() SchemaProvider {
	defaultSchemaProviderMu.RLock()
	defer defaultSchemaProviderMu.RUnlock()
	return defaultSchemaProvider
}

func init() {
	metric.SetRelationSchemaSnapshot(relationSchemaSnapshot)
}

// EffectiveSchema 返回当前 SchemaProvider 在 namespace 下的生效定义及来源；
// 外部注入的 Provider 不提供来源时返回 false。
func EffectiveSchema(namespace string) (relation.EffectiveSchema, bool) {
	inspector, ok := GetUnderlyingProvider(GetSchemaProvider()).(relation.SchemaSourceInspector)
	if !ok {
		return relation.EffectiveSchema{}, false
	}
	return inspector.EffectiveSchema(namespace), true
}

func relationSchemaSnapshot() (metric.RelationSchemaSnapshot, bool) {
	inspector, ok := GetUnderlyingProvider(GetSchemaProvider()).(relation.SchemaSourceInspector)
	if !ok {
		return metric.RelationSchemaSnapshot{}, false
	}
	counts := inspector.SourceCounts()
	status := inspector.OverlayStatus()
	snapshot := metric.RelationSchemaSnapshot{
		Counts:        make([]metric.RelationSchemaSourceCount, 0, len(counts)),
		OverlayLoaded: status.State == relation.OverlayStateLoaded,
		Failures:      status.Failures,
	}
	for _, count := range counts {
		snapshot.Counts = append(snapshot.Counts, metric.RelationSchemaSourceCount{Kind: count.Kind, Source: string(count.Source), Count: count.Count})
	}
	if status.LastSuccess != nil {
		snapshot.LastSuccess = *status.LastSuccess
	}
	return snapshot, true
}

var defaultResourceFieldTypes = buildDefaultResourceFieldTypes()

var defaultResourceFieldExcludeValues = buildDefaultResourceFieldExcludeValues()

func buildDefaultResourceFieldExcludeValues() map[ResourceType]map[string][]string {
	result := make(map[ResourceType]map[string][]string)
	for _, definition := range relation.DefaultResourceDefinitions() {
		resourceType := ResourceType(definition.Name)
		for _, field := range definition.Fields {
			if len(field.ExcludeValues) == 0 {
				continue
			}
			if result[resourceType] == nil {
				result[resourceType] = make(map[string][]string)
			}
			result[resourceType][field.Name] = append([]string(nil), field.ExcludeValues...)
		}
	}
	return result
}

func buildDefaultResourceFieldTypes() map[ResourceType]map[string]string {
	result := make(map[ResourceType]map[string]string)
	for _, definition := range relation.DefaultResourceDefinitions() {
		resourceType := ResourceType(definition.Name)
		for _, field := range definition.Fields {
			if field.Type == "" {
				continue
			}
			if result[resourceType] == nil {
				result[resourceType] = make(map[string]string)
			}
			result[resourceType][field.Name] = field.Type
		}
	}
	return result
}

func normalizeSchemaNamespace(namespace string) string {
	if namespace == "" {
		return relation.NamespaceAll
	}
	return namespace
}

func (a *v1beta3SchemaProviderAdapter) GetResourcePrimaryKeys(namespace string, resourceType ResourceType) []string {
	resourceDef := a.getResourceDefinition(namespace, resourceType)
	if resourceDef == nil {
		return []string{}
	}
	return resourceDef.GetPrimaryKeys()
}

func (a *v1beta3SchemaProviderAdapter) GetResourceFields(namespace string, resourceType ResourceType) []string {
	resourceDef := a.getResourceDefinition(namespace, resourceType)
	if resourceDef == nil {
		return []string{}
	}
	fields := make([]string, 0, len(resourceDef.Fields))
	for _, field := range resourceDef.Fields {
		fields = append(fields, field.Name)
	}
	return fields
}

func (a *v1beta3SchemaProviderAdapter) GetResourceFieldType(namespace string, resourceType ResourceType, fieldName string) string {
	resourceDef := a.getResourceDefinition(namespace, resourceType)
	if resourceDef != nil {
		for _, field := range resourceDef.Fields {
			if field.Name != fieldName {
				continue
			}
			if field.Type != "" {
				return field.Type
			}
			break
		}
	}
	return defaultResourceFieldTypes[resourceType][fieldName]
}

// GetResourceFieldExcludeValues 返回资源各字段表示缺失的取值。定义里该字段为 nil 时沿用内置定义的取值
// （与字段类型的补齐方式相同），显式的空列表表示不排除。
func (a *v1beta3SchemaProviderAdapter) GetResourceFieldExcludeValues(namespace string, resourceType ResourceType) map[string][]string {
	resourceDef := a.getResourceDefinition(namespace, resourceType)
	if resourceDef == nil {
		return nil
	}
	var result map[string][]string
	for _, field := range resourceDef.Fields {
		values := field.ExcludeValues
		if values == nil {
			values = defaultResourceFieldExcludeValues[resourceType][field.Name]
		}
		if len(values) == 0 {
			continue
		}
		if result == nil {
			result = make(map[string][]string)
		}
		result[field.Name] = append([]string(nil), values...)
	}
	return result
}

// SkipsSourceInference 返回资源是否不参与源类型推断，取法与主键相同：空间没有该资源的定义时回退到 __all__。
func (a *v1beta3SchemaProviderAdapter) SkipsSourceInference(namespace string, resourceType ResourceType) bool {
	resourceDef := a.getResourceDefinition(namespace, resourceType)
	return resourceDef != nil && resourceDef.SkipSourceInference
}

func (a *v1beta3SchemaProviderAdapter) ListResourceTypes(namespace string) []ResourceType {
	ns := normalizeSchemaNamespace(namespace)
	resourceDefs, err := a.provider.ListResourceDefinitions(ns)
	if err != nil {
		return nil
	}
	if len(resourceDefs) == 0 && ns != relation.NamespaceAll {
		resourceDefs, err = a.provider.ListResourceDefinitions(relation.NamespaceAll)
	}
	if err != nil {
		return nil
	}

	result := make([]ResourceType, 0, len(resourceDefs))
	seen := make(map[ResourceType]struct{}, len(resourceDefs))
	for _, resourceDef := range resourceDefs {
		if resourceDef == nil || resourceDef.Name == "" {
			continue
		}
		resourceType := ResourceType(resourceDef.Name)
		if _, ok := seen[resourceType]; ok {
			continue
		}
		seen[resourceType] = struct{}{}
		result = append(result, resourceType)
	}
	sort.Slice(result, func(i, j int) bool {
		return result[i] < result[j]
	})
	return result
}

func (a *v1beta3SchemaProviderAdapter) getResourceDefinition(namespace string, resourceType ResourceType) *relation.ResourceDefinition {
	ns := normalizeSchemaNamespace(namespace)
	resourceDef, err := a.provider.GetResourceDefinition(ns, string(resourceType))
	if err == nil {
		return resourceDef
	}
	if ns != relation.NamespaceAll && errors.Is(err, relation.ErrResourceDefinitionNotFound) {
		// v1beta3 优先使用 space 专属 schema；未下发专属定义时回退到 __all__，
		// 保持老静态 relation 配置仍可服务新增 route。
		resourceDef, err = a.provider.GetResourceDefinition(relation.NamespaceAll, string(resourceType))
		if err == nil {
			return resourceDef
		}
	}
	return nil
}

func (a *v1beta3SchemaProviderAdapter) ListRelationSchemas(namespace string) []RelationSchema {
	ns := normalizeSchemaNamespace(namespace)
	definitions, err := a.provider.ListRelationDefinitions(ns)
	if err != nil {
		return nil
	}
	if len(definitions) == 0 && ns != relation.NamespaceAll {
		// 空的 space schema 不应让 v1beta3 直接变成无路径，回退到 __all__。
		definitions, err = a.provider.ListRelationDefinitions(relation.NamespaceAll)
		if err != nil {
			definitions = nil
		}
	}
	schemas := make([]relation.RelationSchema, 0, len(definitions))
	for _, definition := range definitions {
		schema := relation.ToRelationSchema(definition)
		if schema.MetricName == "" && schema.IsDirectional {
			schema.MetricName = definition.GetRelationName()
		}
		schemas = append(schemas, schema)
	}
	result := make([]RelationSchema, len(schemas))
	for i, schema := range schemas {
		result[i] = RelationSchema{
			RelationType:  normalizeRelationName(schema.RelationName),
			Category:      RelationCategory(schema.Category),
			FromType:      ResourceType(schema.FromType),
			ToType:        ResourceType(schema.ToType),
			IsDirectional: schema.IsDirectional,
			IsBelongsTo:   schema.IsBelongsTo,
			MetricName:    schema.MetricName,
			ExplicitOnly:  schema.ExplicitOnly,
		}
	}
	// 路径和拓扑在输出前都会按资源与关系名重新排序，这里的顺序不决定优先级，
	// 只需与 provider 的列举顺序无关（Redis 定义的顺序不固定）。
	sort.SliceStable(result, func(i, j int) bool {
		left, right := result[i], result[j]
		if left.RelationType != right.RelationType {
			return left.RelationType < right.RelationType
		}
		if left.FromType != right.FromType {
			return left.FromType < right.FromType
		}
		if left.ToType != right.ToType {
			return left.ToType < right.ToType
		}
		return left.Category < right.Category
	})
	return result
}

func (a *v1beta3SchemaProviderAdapter) ValidateSchema(namespace string, resourceTypes ...ResourceType) error {
	ns := normalizeSchemaNamespace(namespace)
	resourceDefs, err := a.provider.ListResourceDefinitions(ns)
	if err != nil {
		return fmt.Errorf("list resource definitions for namespace %q: %w", ns, err)
	}
	if len(resourceDefs) == 0 && ns != relation.NamespaceAll {
		if _, err := a.provider.ListResourceDefinitions(relation.NamespaceAll); err != nil {
			return fmt.Errorf("list fallback resource definitions: %w", err)
		}
	}
	relationDefs, err := a.provider.ListRelationDefinitions(ns)
	if err != nil {
		return fmt.Errorf("list relation definitions for namespace %q: %w", ns, err)
	}
	if len(relationDefs) == 0 && ns != relation.NamespaceAll {
		if _, err := a.provider.ListRelationDefinitions(relation.NamespaceAll); err != nil {
			return fmt.Errorf("list fallback relation definitions: %w", err)
		}
	}

	for _, resourceType := range resourceTypes {
		if resourceType == "" {
			continue
		}
		_, err := a.provider.GetResourceDefinition(ns, string(resourceType))
		if err == nil {
			continue
		}
		if !errors.Is(err, relation.ErrResourceDefinitionNotFound) {
			return fmt.Errorf("get resource definition %q from namespace %q: %w", resourceType, ns, err)
		}
		if ns == relation.NamespaceAll {
			continue
		}
		if _, fallbackErr := a.provider.GetResourceDefinition(relation.NamespaceAll, string(resourceType)); fallbackErr != nil && !errors.Is(fallbackErr, relation.ErrResourceDefinitionNotFound) {
			return fmt.Errorf("get fallback resource definition %q: %w", resourceType, fallbackErr)
		}
	}
	return nil
}

// GetRelationSchema 获取 v1beta3 格式的关联 Schema
func (a *v1beta3SchemaProviderAdapter) GetRelationSchema(relationType RelationType) (*RelationSchema, error) {
	relName := relation.RelationName(relationType)
	schema, err := a.provider.GetRelationSchema(relName)
	if err != nil {
		return nil, err
	}
	return &RelationSchema{
		RelationType:  normalizeRelationName(schema.RelationName),
		Category:      RelationCategory(schema.Category),
		FromType:      ResourceType(schema.FromType),
		ToType:        ResourceType(schema.ToType),
		IsDirectional: schema.IsDirectional,
		IsBelongsTo:   schema.IsBelongsTo,
		MetricName:    schema.MetricName,
		ExplicitOnly:  schema.ExplicitOnly,
	}, nil
}

func normalizeRelationName(name relation.RelationName) RelationType {
	relationName := string(name)
	if _, bareName, ok := strings.Cut(relationName, ":"); ok {
		relationName = bareName
	}
	return RelationType(relationName)
}

// NewSchemaProviderFromRelation 创建 v1beta3 SchemaProvider from relation.SchemaProvider
func NewSchemaProviderFromRelation(provider relation.SchemaProvider) SchemaProvider {
	return &v1beta3SchemaProviderAdapter{provider: provider}
}

// GetUnderlyingProvider 获取底层的 relation.SchemaProvider
func GetUnderlyingProvider(sp SchemaProvider) relation.SchemaProvider {
	if adapter, ok := sp.(*v1beta3SchemaProviderAdapter); ok {
		return adapter.provider
	}
	return nil
}
