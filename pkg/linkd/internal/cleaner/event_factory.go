// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package cleaner

import (
	"encoding/json"
	"fmt"

	"linkd/internal/config"
	"linkd/internal/domain"
	"linkd/internal/runtimeconfig"
)

// SeverityResolver 根据来源取值和 EventSource 配置生成 Linkd 标准 severity。
type SeverityResolver interface {
	Resolve(source config.EventSource, global config.SeverityConfig, sourceValue string) (string, error)
}

// FingerprintResolver 根据已经展开的 Event 字段和 EventSource 配置生成 fingerprint。
type FingerprintResolver interface {
	Resolve(source config.EventSource, event domain.Event) (string, error)
}

// DefaultSeverityResolver 实现 Linkd 默认的来源 severity 解析规则。
type DefaultSeverityResolver struct{}

// Resolve 按 mapping、全局同名、来源默认和全局默认的顺序解析 severity。
func (DefaultSeverityResolver) Resolve(
	source config.EventSource,
	global config.SeverityConfig,
	sourceValue string,
) (string, error) {
	return source.MapSeverity(sourceValue, global)
}

// DefaultFingerprintResolver 实现 EventSource field/fields fingerprint 规则。
type DefaultFingerprintResolver struct{}

// Resolve 从已经展开的 Event 稳定字段计算 fingerprint。
func (DefaultFingerprintResolver) Resolve(source config.EventSource, event domain.Event) (string, error) {
	return computeFingerprint(event, source)
}

// EventFactory 把来源 Cleaner 生成的 EventDraft 补全为受领域约束保护的 Event。
// 具体 Cleaner 不能覆盖租户、来源、Event ID、fingerprint、标准 severity、接收时间或原始 payload。
type EventFactory struct {
	source              config.EventSource
	severity            config.SeverityConfig
	runtimeSeverity     *runtimeconfig.Severity
	severityResolver    SeverityResolver
	fingerprintResolver FingerprintResolver
}

// NewDynamicEventFactory 让来源长期运行时读取最新等级，保留已删除的来源映射以便落库后拒绝。
func NewDynamicEventFactory(source config.EventSource, state *runtimeconfig.Severity) (*EventFactory, error) {
	if source.Storage.Type == config.StorageTypeInternalMerge {
		return nil, fmt.Errorf("internal merge source has no cleaner")
	}
	if state == nil {
		return nil, fmt.Errorf("severity state is required")
	}
	snapshot := state.SeveritySnapshot()
	if err := config.ValidateRuntimeSource(source, snapshot.Severity, snapshot.Enabled); err != nil {
		return nil, err
	}
	return &EventFactory{source: source.WithDefaults(), severity: snapshot.Severity, runtimeSeverity: state, severityResolver: DefaultSeverityResolver{}, fingerprintResolver: DefaultFingerprintResolver{}}, nil
}

// NewEventFactory 使用 Linkd 默认 resolver 创建 EventFactory。
func NewEventFactory(source config.EventSource, severity config.SeverityConfig) (*EventFactory, error) {
	return NewEventFactoryWithResolvers(
		source,
		severity,
		DefaultSeverityResolver{},
		DefaultFingerprintResolver{},
	)
}

// NewNormalizationFactory 复用正式 Build 规则，仅要求标准化配置，供无消息消费的调试使用。
// 工厂不持有存储或输出端口；输入 RecordID 和 ReceivedAt 必须由调试样本固定。
func NewNormalizationFactory(source config.EventSource, severity config.SeverityConfig) (*EventFactory, error) {
	source = source.WithDefaults()
	severity = severity.WithDefaults()
	if err := severity.Validate(); err != nil {
		return nil, err
	}
	if err := source.ValidateNormalization(severity); err != nil {
		return nil, err
	}
	return &EventFactory{source: source, severity: severity, severityResolver: DefaultSeverityResolver{}, fingerprintResolver: DefaultFingerprintResolver{}}, nil
}

// NewEventFactoryWithResolvers 使用显式 resolver 创建 EventFactory。
// resolver 只覆盖配置驱动算法，不改变 EventFactory 独占的系统字段。
func NewEventFactoryWithResolvers(
	source config.EventSource,
	severity config.SeverityConfig,
	severityResolver SeverityResolver,
	fingerprintResolver FingerprintResolver,
) (*EventFactory, error) {
	source = source.WithDefaults()
	if source.Storage.Type == config.StorageTypeInternalMerge {
		return nil, fmt.Errorf("internal merge source has no cleaner")
	}
	severity = severity.WithDefaults()
	if err := config.ValidateEventSources([]config.EventSource{source}, severity); err != nil {
		return nil, fmt.Errorf("create event factory: %w", err)
	}
	if severityResolver == nil {
		return nil, fmt.Errorf("create event factory: severity resolver is required")
	}
	if fingerprintResolver == nil {
		return nil, fmt.Errorf("create event factory: fingerprint resolver is required")
	}
	return &EventFactory{
		source: source, severity: severity,
		severityResolver: severityResolver, fingerprintResolver: fingerprintResolver,
	}, nil
}

// Build 使用信封和 EventDraft 构造新的 Event，并执行统一规范化和领域终检。
func (f *EventFactory) Build(message RawEventMessage, draft EventDraft) (domain.Event, error) {
	return f.build(message, draft, false)
}

func (f *EventFactory) build(message RawEventMessage, draft EventDraft, payloadValidated bool) (domain.Event, error) {
	if message.RecordID == "" {
		return domain.Event{}, fmt.Errorf("raw event record id is required")
	}
	if message.ReceivedAt.IsZero() {
		return domain.Event{}, fmt.Errorf("raw event received_at is required")
	}
	tenantID := draft.BKTenantID
	if f.source.RelatedTenantID != "" {
		tenantID = f.source.RelatedTenantID
	} else {
		if message.BKTenantID != "" && draft.BKTenantID != "" && message.BKTenantID != draft.BKTenantID {
			return domain.Event{}, fmt.Errorf("event tenant mismatch: payload=%q envelope=%q", draft.BKTenantID, message.BKTenantID)
		}
		if tenantID == "" {
			tenantID = message.BKTenantID
		}
	}
	if tenantID == "" {
		return domain.Event{}, fmt.Errorf("event tenant is required")
	}
	if !payloadValidated {
		if err := validateJSONObject(message.Payload); err != nil {
			return domain.Event{}, err
		}
	}
	var sourceRawData domain.JSONObject
	if err := json.Unmarshal(message.Payload, &sourceRawData); err != nil {
		return domain.Event{}, fmt.Errorf("preserve source payload: %w", err)
	}
	evaluations := make([]domain.EventEvaluation, len(draft.Evaluations))
	severityConfig := f.severity
	dynamic := false
	if f.runtimeSeverity != nil {
		snapshot := f.runtimeSeverity.SeveritySnapshot()
		severityConfig = snapshot.Severity
		dynamic = snapshot.Enabled
	}
	for index, evaluation := range draft.Evaluations {
		// __ALL__ 表达关闭范围，不能经过来源映射或回退为默认等级；
		// 后续领域校验确保该保留标记只用于 closed。
		if evaluation.Severity == domain.SeverityAll {
			evaluations[index] = evaluation
			continue
		}
		severity, err := f.severityResolver.Resolve(f.source, severityConfig, evaluation.Severity)
		// 动态等级模式保留无法识别的标准等级，交由 Lifecycle 落 rejected；
		// 不能在删除等级时把旧事件悄悄降为全局默认等级。
		if dynamic && evaluation.Severity != "" {
			if mapped, ok := f.source.SeverityMapping[evaluation.Severity]; ok {
				severity = mapped
				err = nil
			} else if f.source.DefaultSeverity == "" {
				severity = evaluation.Severity
				err = nil
			}
		}
		if err != nil {
			return domain.Event{}, err
		}
		evaluation.Severity = severity
		evaluations[index] = evaluation
	}
	receivedAt := message.ReceivedAt.Round(0).UTC()
	producedAt := draft.ProducedAt
	if producedAt.IsZero() {
		producedAt = receivedAt
	}
	occurredAt := draft.OccurredAt
	if occurredAt.IsZero() {
		occurredAt = receivedAt
	}
	// 来源可能用同一编号表示触发和恢复，Kafka 同毫秒也可能有多条记录。
	// 使用稳定 RecordID 区分输入，保留来源编号供回查；重放同一记录不会另造业务身份。
	eventID, err := domain.GenerateEventID(tenantID, f.source.EventSourceID, message.RecordID, receivedAt)
	if err != nil {
		return domain.Event{}, err
	}
	event := domain.Event{
		EventSourceVersion: f.source.Version,
		BKTenantID:         tenantID,
		BKBizID:            draft.BKBizID,
		EventSourceID:      f.source.EventSourceID,
		SourceName:         draft.SourceName,
		EventID:            eventID,
		Title:              draft.Title,
		Content:            draft.Content,
		Object:             draft.Object,
		Evaluations:        evaluations,
		Dimensions:         draft.Dimensions.Clone(),
		DimensionInfo:      draft.DimensionInfo,
		SubjectSystem:      draft.SubjectSystem,
		SubjectType:        draft.SubjectType,
		SubjectID:          draft.SubjectID,
		SubjectName:        draft.SubjectName,
		ModelID:            draft.ModelID,
		ModelInstID:        draft.ModelInstID,
		ModelName:          draft.ModelName,
		StrategyID:         draft.StrategyID,
		StrategyName:       draft.StrategyName,
		ItemID:             draft.ItemID,
		Item:               draft.Item,
		MetricID:           draft.MetricID,
		OccurredAt:         occurredAt,
		ProducedAt:         producedAt,
		ReceivedAt:         receivedAt,
		CreateAt:           receivedAt,
		SourceEventID:      draft.SourceEventID,
		SourceAlertID:      draft.SourceAlertID,
		SourceRawData:      sourceRawData,
		Labels:             draft.Labels.Clone(),
		ExtraData:          draft.ExtraData.Clone(),
		Values:             draft.Values.Clone(),
	}
	if primary, ok := domain.SelectPrimaryEvaluation(evaluations, severityPriorityMap(severityConfig)); ok {
		event.Severity = primary.Severity
		event.Action = primary.Action
	}
	if draft.Fingerprint != nil {
		event.Fingerprint = *draft.Fingerprint
	} else {
		event.Fingerprint, err = f.fingerprintResolver.Resolve(f.source, event)
	}
	if err != nil {
		return domain.Event{}, err
	}
	normalized, err := event.Normalize()
	if err != nil {
		return domain.Event{}, fmt.Errorf("normalize Event: %w", err)
	}
	// 仅在 Cleaner 初建时固化原始来源事实摘要，后续 Enrich 覆写本体字段时严禁重算覆盖。
	normalized.SourceFactDigest = normalized.ComputeSourceFactDigest()
	if err := domain.ValidateNormalizedNewEvent(normalized); err != nil {
		return domain.Event{}, fmt.Errorf("validate new Event: %w", err)
	}
	return normalized, nil
}

func severityPriorityMap(cfg config.SeverityConfig) map[string]int {
	if len(cfg.Levels) == 0 {
		return nil
	}
	priorities := make(map[string]int, len(cfg.Levels))
	for _, level := range cfg.Levels {
		priorities[level.Name] = level.Priority
	}
	return priorities
}
