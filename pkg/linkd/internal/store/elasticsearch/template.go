// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package elasticsearchstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
)

const (
	// legacyCompatibleSchemaVersion 是允许从 Linkd 1.x 平滑升级到 2.0 的上一代 ES schema 版本。
	legacyCompatibleSchemaVersion = 3
	// currentSchemaVersion 只在需要新建物理索引承载不兼容 mapping 变化时递增。
	currentSchemaVersion = 4
	// upgradeIndexSuffix 标记从 v3 存量桶平滑切分出的同周期 v4 写入桶后缀。
	upgradeIndexSuffix = "-v4"
	// flattenedIgnoreAbove 为最长四字节 UTF-8 字符预留 Lucene 单 term 上限，超长值仍保留在 _source。
	flattenedIgnoreAbove = 8191
	// whitespaceAnalyzerName 是 Linkd 2.0 中英文模糊与短语检索统一使用的分词器名称。
	whitespaceAnalyzerName = "split_by_whitespace_analyzer"
	totalFieldsLimit       = 1000
	managedByLinkd         = "linkd"

	entityEvent        = "event"
	entityAlert        = "alert"
	entityAlertHistory = "alert_history"
	entityAlertLog     = "alert_log"
)

type schemaMetadata struct {
	ManagedBy     string `json:"managed_by"`
	Entity        string `json:"entity"`
	Role          string `json:"role,omitempty"`
	SchemaVersion int    `json:"schema_version"`
	BucketDays    int    `json:"bucket_days,omitempty"`
	BucketStart   string `json:"bucket_start,omitempty"`
	BucketEnd     string `json:"bucket_end,omitempty"`
}

// TemplateSpec 定义一个 composable index template 的名称、匹配范围和显式 settings。
type TemplateSpec struct {
	// Name 是 composable index template 名称。
	Name string
	// IndexPatterns 是该模板覆盖的物理索引模式。
	IndexPatterns []string
	// Priority 用于解决多个匹配模板之间的优先级。
	Priority int
	// Settings 是随模板写入的显式索引设置。
	Settings map[string]any
	// Entity 标识模板承载的 Linkd 领域对象。
	Entity string
	// Role 区分同一领域结构的 active、history 和 log 等物理职责。
	Role string
	// BucketDays 非零时声明模板承载固定日数的 UTC 时间桶。
	BucketDays int
}

// SchemaConfig 分别配置 Event、Alert 与 AlertLog 的 index template。
type SchemaConfig struct {
	// Event 配置 Event 索引模板。
	Event TemplateSpec
	// Alert 配置 Alert 索引模板。
	Alert TemplateSpec
	// AlertHistory 配置终态 Alert 时间桶模板。
	AlertHistory TemplateSpec
	// AlertLog 配置 AlertLog 索引模板。
	AlertLog TemplateSpec
}

// Templates 按 Event、Alert、AlertLog 的固定顺序返回全部模板配置。
func (config SchemaConfig) Templates() []TemplateSpec {
	result := make([]TemplateSpec, 0, 4)
	for _, spec := range []TemplateSpec{config.Event, config.Alert, config.AlertHistory, config.AlertLog} {
		if spec.Name != "" {
			result = append(result, spec)
		}
	}
	return result
}

// EnsureSchema 幂等写入 Event、Alert 与 AlertLog 的 strict mapping 模板。
// bucket 索引创建和 alias 原子切换属于 Router 配套的索引生命周期管理，不由本方法猜测。
func (r *Repository) EnsureSchema(ctx context.Context, config SchemaConfig) error {
	for _, spec := range config.Templates() {
		var properties map[string]any
		switch spec.Entity {
		case entityEvent:
			properties = eventProperties()
		case entityAlert, entityAlertHistory:
			properties = alertProperties()
		case entityAlertLog:
			properties = alertLogProperties()
		default:
			return fmt.Errorf("ensure schema for unsupported entity %q", spec.Entity)
		}
		if err := r.putTemplate(ctx, spec, properties); err != nil {
			return fmt.Errorf("ensure %s index template: %w", spec.Entity, err)
		}
	}
	return nil
}

// EnsureIndex 幂等创建一个已经由模板覆盖的物理索引，并验证已有索引的领域 schema。
// 旧 schema 不会被自动删除或迁移，调用方必须先停止写入并显式重建索引。
func (r *Repository) EnsureIndex(ctx context.Context, index, entity string) error {
	if err := validateTarget("index", index); err != nil {
		return err
	}
	if err := validateEntity(entity); err != nil {
		return err
	}
	err := r.performJSON(ctx, http.MethodPut, "/"+index, nil, nil, nil)
	if err != nil {
		var responseErr *responseError
		if !errors.As(err, &responseErr) || responseErr.Type != "resource_already_exists_exception" {
			return fmt.Errorf("ensure elasticsearch index %q: %w", index, err)
		}
	}
	return r.verifyIndexSchema(ctx, index, entity)
}

func (r *Repository) verifyIndexSchema(ctx context.Context, index, entity string) error {
	var response map[string]struct {
		Mappings struct {
			Metadata   schemaMetadata            `json:"_meta"`
			Properties map[string]map[string]any `json:"properties"`
		} `json:"mappings"`
	}
	if err := r.performJSON(ctx, http.MethodGet, "/"+index+"/_mapping", nil, nil, &response); err != nil {
		return fmt.Errorf("verify elasticsearch index %q schema: %w", index, err)
	}
	item, ok := response[index]
	if !ok || len(response) != 1 {
		return fmt.Errorf("verify elasticsearch index %q schema: mapping response does not contain exactly that index", index)
	}
	metadata := item.Mappings.Metadata
	compatibleVersion := metadata.SchemaVersion == currentSchemaVersion ||
		(entity == entityAlertLog && metadata.SchemaVersion == legacyCompatibleSchemaVersion)
	if metadata.ManagedBy != managedByLinkd || metadata.Entity != entity || !compatibleVersion {
		return fmt.Errorf(
			"elasticsearch index %q has incompatible schema metadata (managed_by=%q, entity=%q, schema_version=%d); stop Linkd, delete the index, and restart to rebuild it",
			index,
			metadata.ManagedBy,
			metadata.Entity,
			metadata.SchemaVersion,
		)
	}
	if entity == entityEvent {
		if err := r.ensureEventEnrichmentMapping(ctx, index, item.Mappings.Properties); err != nil {
			return err
		}
		return r.ensureEventPolicyMapping(ctx, index, item.Mappings.Properties)
	}
	if entity == entityAlert || entity == entityAlertHistory {
		return r.ensureAlertPolicyMapping(ctx, index, item.Mappings.Properties)
	}
	return nil
}

func (r *Repository) putTemplate(
	ctx context.Context,
	spec TemplateSpec,
	properties map[string]any,
) error {
	if err := validateTemplateSpec(spec); err != nil {
		return err
	}
	settings := make(map[string]any, len(spec.Settings)+2)
	for k, v := range spec.Settings {
		settings[k] = v
	}
	if spec.Entity == entityEvent || spec.Entity == entityAlert || spec.Entity == entityAlertHistory {
		if _, exists := settings["index.mapping.total_fields.limit"]; !exists {
			settings["index.mapping.total_fields.limit"] = totalFieldsLimit
		}
		if _, exists := settings["analysis"]; !exists {
			settings["analysis"] = splitByWhitespaceAnalysis()
		}
	}
	metadata := schemaMetadata{
		ManagedBy: managedByLinkd, Entity: spec.Entity, Role: spec.Role,
		SchemaVersion: currentSchemaVersion, BucketDays: spec.BucketDays,
	}
	body, err := marshalRequest(map[string]any{
		"index_patterns": spec.IndexPatterns,
		"priority":       spec.Priority,
		"version":        currentSchemaVersion,
		"_meta":          metadata,
		"template": map[string]any{
			"settings": settings,
			"mappings": map[string]any{
				"dynamic":    "strict",
				"_meta":      metadata,
				"properties": properties,
			},
		},
	})
	if err != nil {
		return err
	}
	return r.performJSON(
		ctx,
		http.MethodPut,
		"/_index_template/"+url.PathEscape(spec.Name),
		nil,
		body,
		nil,
	)
}

func validateTemplateSpec(spec TemplateSpec) error {
	if err := validateTarget("template name", spec.Name); err != nil {
		return err
	}
	if len(spec.IndexPatterns) == 0 {
		return fmt.Errorf("template %q index patterns must not be empty", spec.Name)
	}
	for _, pattern := range spec.IndexPatterns {
		if err := validateTarget("template index pattern", pattern); err != nil {
			return err
		}
	}
	if spec.Priority < 0 {
		return fmt.Errorf("template %q priority must not be negative", spec.Name)
	}
	if err := validateEntity(spec.Entity); err != nil {
		return fmt.Errorf("template %q: %w", spec.Name, err)
	}
	return nil
}

func validateEntity(entity string) error {
	if entity != entityEvent && entity != entityAlert && entity != entityAlertHistory && entity != entityAlertLog {
		return fmt.Errorf("elasticsearch schema entity is invalid: %q", entity)
	}
	return nil
}

func eventProperties() map[string]any {
	properties := map[string]any{
		"bk_tenant_id":         keywordProperty(),
		"bk_biz_id":            map[string]any{"type": "long"},
		"event_source_version": map[string]any{"type": "long"},
		"event_source_id":      keywordProperty(),
		"source_name":          keywordProperty(),
		"related_alert_ids":    keywordProperty(),
		"event_id":             keywordProperty(),
		"fingerprint":          keywordProperty(),
		"source_fact_digest":   keywordProperty(),
		"severity":             keywordProperty(),
		"action":               keywordProperty(),
		"title":                searchableTextProperty(),
		"content":              searchableTextProperty(),
		"object":               searchableTextProperty(),
		"evaluations": map[string]any{"type": "nested", "dynamic": "strict", "properties": map[string]any{
			"severity": keywordProperty(), "action": keywordProperty(), "action_reason": storedStringProperty(),
		}},
		"dimensions":      flattenedProperty(),
		"dimension_info":  searchableTextProperty(),
		"subject_system":  keywordProperty(),
		"subject_type":    keywordProperty(),
		"subject_id":      keywordProperty(),
		"subject_name":    searchableTextProperty(),
		"model_id":        keywordProperty(),
		"model_inst_id":   keywordProperty(),
		"model_name":      searchableTextProperty(),
		"strategy_id":     keywordProperty(),
		"strategy_name":   searchableTextProperty(),
		"item_id":         keywordProperty(),
		"item":            searchableTextProperty(),
		"metric_id":       searchableTextProperty(),
		"occurred_at":     dateNanosProperty(),
		"produced_at":     dateNanosProperty(),
		"received_at":     dateNanosProperty(),
		"create_at":       dateNanosProperty(),
		"source_event_id": keywordProperty(),
		"source_alert_id": keywordProperty(),
		"source_raw_data": opaqueObjectProperty(),
		"merge_origin":    opaqueObjectProperty(),
		"values":          opaqueObjectProperty(),
		"labels":          flattenedProperty(),
		"extra_data":      flattenedProperty(),
		"raw_overrides":   opaqueObjectProperty(),
		"enrich_trace":    opaqueObjectProperty(),
		"processing": strictObjectProperty(map[string]any{
			"policy_decision":    opaqueObjectProperty(),
			"active_alert_limit": opaqueObjectProperty(),
			"evaluations":        map[string]any{"type": "object", "enabled": false},
			"state":              keywordProperty(),
			"outcome":            keywordProperty(),
			"reason_code":        keywordProperty(),
			"processed_at":       dateNanosProperty(),
		}),
	}
	for name, property := range eventEnrichmentProperties() {
		properties[name] = property
	}
	return properties
}

func alertProperties() map[string]any {
	properties := map[string]any{
		"alert_id":             keywordProperty(),
		"bk_tenant_id":         keywordProperty(),
		"bk_biz_id":            map[string]any{"type": "long"},
		"event_source_version": map[string]any{"type": "long"},
		"event_source_id":      keywordProperty(),
		"source_name":          keywordProperty(),
		"fingerprint":          keywordProperty(),
		"title":                searchableTextProperty(),
		"content":              searchableTextProperty(),
		"object":               searchableTextProperty(),
		"severity":             keywordProperty(),
		"dimensions":           flattenedProperty(),
		"dimension_info":       searchableTextProperty(),
		"subject_system":       keywordProperty(),
		"subject_type":         keywordProperty(),
		"subject_id":           keywordProperty(),
		"subject_name":         searchableTextProperty(),
		"model_id":             keywordProperty(),
		"model_inst_id":        keywordProperty(),
		"model_name":           searchableTextProperty(),
		"strategy_id":          keywordProperty(),
		"strategy_name":        searchableTextProperty(),
		"item_id":              keywordProperty(),
		"item":                 searchableTextProperty(),
		"metric_id":            searchableTextProperty(),
		"source_event_id":      keywordProperty(),
		"source_alert_id":      keywordProperty(),
		"labels":               flattenedProperty(),
		"extra_data":           flattenedProperty(),
		"status":               keywordProperty(),
		"latest_event_id":      keywordProperty(),
		"last_occurred_at":     dateNanosProperty(),
		"ingested_at":          dateNanosProperty(),
		"update_at":            dateNanosProperty(),
		"trigger_event_id":     keywordProperty(),
		"begin_at":             dateNanosProperty(),
		"create_at":            dateNanosProperty(),
		"end_at":               dateNanosProperty(),
		"end_type":             keywordProperty(),
		"end_reason":           searchableTextProperty(),
		"enrich_status":        keywordProperty(),
		"enrich":               opaqueObjectProperty(),
		"raw_overrides":        opaqueObjectProperty(),
		"enrich_trace":         opaqueObjectProperty(),
	}
	for k, v := range alertPolicyProperties() {
		properties[k] = v
	}
	return properties
}

func alertLogProperties() map[string]any {
	return map[string]any{
		"log_id":         keywordProperty(),
		"bk_tenant_id":   keywordProperty(),
		"alert_id":       keywordProperty(),
		"operator_kind":  keywordProperty(),
		"operation_kind": keywordProperty(),
		"params":         opaqueObjectProperty(),
		"created_time":   dateNanosProperty(),
	}
}

func searchableTextProperty() map[string]any {
	return map[string]any{
		"type":     "text",
		"analyzer": whitespaceAnalyzerName,
		"norms":    false,
		"fields": map[string]any{
			"keyword": map[string]any{
				"type":         "keyword",
				"ignore_above": flattenedIgnoreAbove,
			},
		},
	}
}

func splitByWhitespaceAnalysis() map[string]any {
	return map[string]any{
		"char_filter": map[string]any{
			whitespaceAnalyzerName: map[string]any{
				"type":        "pattern_replace",
				"pattern":     "(.+?)",
				"replacement": "$1 ",
			},
		},
		"analyzer": map[string]any{
			whitespaceAnalyzerName: map[string]any{
				"type":        "custom",
				"char_filter": []string{whitespaceAnalyzerName},
				"tokenizer":   "whitespace",
				"filter":      []string{"lowercase"},
			},
		},
	}
}

func keywordProperty() map[string]any {
	return map[string]any{"type": "keyword"}
}

func storedStringProperty() map[string]any {
	return map[string]any{"type": "keyword", "index": false, "doc_values": false}
}

func dateNanosProperty() map[string]any {
	return map[string]any{"type": "date_nanos"}
}

func flattenedProperty() map[string]any {
	return map[string]any{"type": "flattened", "ignore_above": flattenedIgnoreAbove}
}

func opaqueObjectProperty() map[string]any {
	return map[string]any{"type": "object", "enabled": false}
}

func strictObjectProperty(properties map[string]any) map[string]any {
	return map[string]any{"type": "object", "dynamic": "strict", "properties": properties}
}

func marshalRequest(value any) ([]byte, error) {
	body, err := json.Marshal(value)
	if err != nil {
		return nil, fmt.Errorf("encode elasticsearch request: %w", err)
	}
	return body, nil
}

// ensureEventEnrichmentMapping 只在已验证归属和 schema 的物理 Event 索引上追加缺失字段。
// 模板更新不影响既有索引；不删除数据、不修改已有类型，也不将不兼容 schema 自动视为可升级。
func (r *Repository) ensureEventEnrichmentMapping(ctx context.Context, index string, properties map[string]map[string]any) error {
	expected := eventEnrichmentProperties()
	missing := map[string]any{}
	for field, wanted := range expected {
		existing, ok := properties[field]
		if !ok {
			missing[field] = wanted
			continue
		}
		for key, value := range wanted {
			if existing[key] != value {
				return fmt.Errorf("event index %q has incompatible enrichment mapping for %s", index, field)
			}
		}
	}
	if len(missing) == 0 {
		return nil
	}
	body, err := json.Marshal(map[string]any{"properties": missing})
	if err != nil {
		return err
	}
	if err := r.performJSON(ctx, http.MethodPut, "/"+index+"/_mapping", nil, body, nil); err != nil {
		return fmt.Errorf("add event enrichment mapping: %w", err)
	}
	return nil
}

func eventEnrichmentProperties() map[string]map[string]any {
	return map[string]map[string]any{
		"enrich_status":         keywordProperty(),
		"enrich":                opaqueObjectProperty(),
		"enriched_at":           dateNanosProperty(),
		"enrich_config_digest":  keywordProperty(),
		"enrich_policy_id":      keywordProperty(),
		"enrich_policy_version": {"type": "long"},
		"enrich_source_version": {"type": "long"},
	}
}

// ensureEventPolicyMapping 为已验证的既有索引追加不参与搜索的裁决上下文，保留全部已有字段。
func (r *Repository) ensureEventPolicyMapping(ctx context.Context, index string, properties map[string]map[string]any) error {
	processing := properties["processing"]
	if typ, ok := processing["type"]; ok && typ != "object" {
		return fmt.Errorf("incompatible processing mapping")
	}
	missing := map[string]any{}
	roots := map[string]any{}
	if current, exists := properties["merge_origin"]; exists {
		if !mappingContains(current, opaqueObjectProperty()) {
			return fmt.Errorf("incompatible merge origin mapping")
		}
	} else {
		roots["merge_origin"] = opaqueObjectProperty()
	}
	nested, _ := processing["properties"].(map[string]any)
	for _, name := range []string{"policy_decision"} {
		if current, exists := nested[name]; exists {
			field, ok := current.(map[string]any)
			if !ok || field["type"] != "object" || field["enabled"] != false {
				return fmt.Errorf("incompatible %s mapping", name)
			}
		} else {
			missing[name] = opaqueObjectProperty()
		}
	}
	if len(missing) == 0 && len(roots) == 0 {
		return nil
	}
	if len(missing) > 0 {
		roots["processing"] = map[string]any{"properties": missing}
	}
	body, err := json.Marshal(map[string]any{"properties": roots})
	if err != nil {
		return err
	}
	return r.performJSON(ctx, http.MethodPut, "/"+index+"/_mapping", nil, body, nil)
}
