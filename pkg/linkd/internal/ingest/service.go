// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package ingest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"

	"linkd/internal/domain"
)

// IngestRequest 表示经过传输层拆包后的统一批次接入请求。
type IngestRequest struct {
	EventSourceID string
	BKTenantID    string
	Credentials   AuthCredentials
	Events        []json.RawMessage
}

// IngestItemResult 描述单条被成功接收入队的事件摘要。
type IngestItemResult struct {
	Index         int    `json:"index"`
	PartitionKey  string `json:"partition_key"`
	Fingerprint   string `json:"fingerprint,omitempty"`
	SourceEventID string `json:"event_id,omitempty"`
	SourceAlertID string `json:"source_alert_id,omitempty"`
}

// IngestResult 描述整批成功接入的结果摘要。
type IngestResult struct {
	EventSourceID string             `json:"event_source_id"`
	BKTenantID    string             `json:"bk_tenant_id"`
	Topic         string             `json:"topic"`
	Accepted      int                `json:"accepted"`
	Items         []IngestItemResult `json:"items"`
}

// IngestError 是带有稳定错误码和失败位置的结构化接入错误，
// 不包含任何 Token 原值或原始告警正文。
type IngestError struct {
	Code          string
	Message       string
	EventSourceID string
	Accepted      int
	FailedIndex   *int
	Err           error
}

// Error 返回安全的错误描述。
func (e *IngestError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	if e.Err != nil {
		return e.Err.Error()
	}
	return e.Code
}

// Unwrap 暴露底层错误链以便使用 errors.Is/As 判断。
func (e *IngestError) Unwrap() error { return e.Err }

// Service 编排来源路由解析、鉴权、整批预校验与 Kafka 发布。
type Service struct {
	resolver  SourceResolver
	publisher Publisher
	config    Config
	logger    *slog.Logger
}

// NewService 构造统一标准告警接入服务；logger 可为 nil。
func NewService(resolver SourceResolver, publisher Publisher, cfg Config, logger *slog.Logger) (*Service, error) {
	if resolver == nil {
		return nil, fmt.Errorf("ingest source resolver is required")
	}
	if publisher == nil {
		return nil, fmt.Errorf("ingest publisher is required")
	}
	cfg = cfg.WithDefaults()
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return &Service{
		resolver:  resolver,
		publisher: publisher,
		config:    cfg,
		logger:    logger,
	}, nil
}

// Config 返回当前生效的接入配置副本。
func (s *Service) Config() Config {
	return s.config
}

// Ingest 执行完整的来源解析 → 鉴权 → 启停检查 → 整批校验 → 顺序发布流程。
// 任一条事件校验失败时整批拒绝，不会向 Kafka 产生部分写入。
func (s *Service) Ingest(ctx context.Context, req IngestRequest) (IngestResult, error) {
	if err := domain.ValidateIdentityPart("event_source_id", req.EventSourceID, 32); err != nil {
		return IngestResult{}, &IngestError{
			Code:    "invalid_event_source_id",
			Message: err.Error(),
			Err:     err,
		}
	}

	route, err := s.resolver.Resolve(ctx, req.EventSourceID)
	if err != nil {
		if errors.Is(err, ErrSourceNotFound) {
			return IngestResult{}, &IngestError{
				Code:          "source_not_found",
				Message:       "event source not found",
				EventSourceID: req.EventSourceID,
				Err:           ErrSourceNotFound,
			}
		}
		s.logWarn(ctx, "resolve_source", "source_resolve_failed", "", req.EventSourceID, err)
		return IngestResult{}, &IngestError{
			Code:          "source_resolve_failed",
			Message:       "failed to resolve event source",
			EventSourceID: req.EventSourceID,
			Err:           err,
		}
	}

	// 先鉴权再检查启停，避免未认证调用方探测来源启停状态；日志绝不输出 Token 原值。
	if reasonCode, authErr := Authenticate(route, req.Credentials); authErr != nil {
		s.logWarn(ctx, "authenticate", reasonCode, route.BKTenantID, route.EventSourceID, authErr)
		return IngestResult{}, &IngestError{
			Code:          "unauthorized",
			Message:       "invalid or missing source authentication",
			EventSourceID: route.EventSourceID,
			Err:           ErrUnauthorized,
		}
	}

	if !route.Enabled {
		return IngestResult{}, &IngestError{
			Code:          "source_disabled",
			Message:       "event source is disabled",
			EventSourceID: route.EventSourceID,
			Err:           ErrSourceDisabled,
		}
	}

	if len(req.Events) == 0 {
		return IngestResult{}, &IngestError{
			Code:          "empty_batch",
			Message:       "events batch must contain at least 1 event",
			EventSourceID: route.EventSourceID,
		}
	}
	if len(req.Events) > s.config.MaxBatchSize {
		return IngestResult{}, &IngestError{
			Code:          "batch_limit_exceeded",
			Message:       fmt.Sprintf("events batch size %d exceeds maximum %d", len(req.Events), s.config.MaxBatchSize),
			EventSourceID: route.EventSourceID,
		}
	}

	// 整批预校验：保证输入缺陷不会在 Kafka 产生部分成功状态。
	prepared := make([]PreparedEvent, len(req.Events))
	batchTenant := route.BKTenantID
	for i, raw := range req.Events {
		ev, prepErr := PrepareEvent(raw, route, req.BKTenantID, s.config)
		if prepErr != nil {
			idx := i
			return IngestResult{}, &IngestError{
				Code:          "invalid_event",
				Message:       fmt.Sprintf("event[%d]: %v", i, prepErr),
				EventSourceID: route.EventSourceID,
				FailedIndex:   &idx,
				Err:           prepErr,
			}
		}
		if batchTenant == "" {
			batchTenant = ev.BKTenantID
		} else if ev.BKTenantID != batchTenant {
			idx := i
			return IngestResult{}, &IngestError{
				Code:          "invalid_event",
				Message:       fmt.Sprintf("event[%d]: bk_tenant_id %q differs from batch tenant %q", i, ev.BKTenantID, batchTenant),
				EventSourceID: route.EventSourceID,
				FailedIndex:   &idx,
			}
		}
		prepared[i] = ev
	}

	publishCtx, cancel := context.WithTimeout(ctx, s.config.PublishTimeout)
	defer cancel()

	headerPub, supportsHeaders := s.publisher.(HeaderPublisher)
	items := make([]IngestItemResult, 0, len(prepared))
	for i, ev := range prepared {
		var pubErr error
		if supportsHeaders {
			headers := map[string]string{
				"bk_tenant_id":    ev.BKTenantID,
				"event_source_id": ev.EventSourceID,
			}
			pubErr = headerPub.PublishWithHeaders(publishCtx, route.Topic, ev.PartitionKey, ev.Payload, headers)
		} else {
			pubErr = s.publisher.Publish(publishCtx, route.Topic, ev.PartitionKey, ev.Payload)
		}
		if pubErr != nil {
			idx := i
			code := "publish_failed"
			if errors.Is(pubErr, ErrPublisherClosed) || errors.Is(pubErr, context.Canceled) || errors.Is(pubErr, context.DeadlineExceeded) {
				code = "publish_unavailable"
			}
			s.logWarn(ctx, "publish", code, ev.BKTenantID, ev.EventSourceID, pubErr,
				"accepted", len(items), "failed_index", i)
			return IngestResult{}, &IngestError{
				Code:          code,
				Message:       fmt.Sprintf("failed to publish event[%d]", i),
				EventSourceID: route.EventSourceID,
				Accepted:      len(items),
				FailedIndex:   &idx,
				Err:           pubErr,
			}
		}
		items = append(items, IngestItemResult{
			Index:         i,
			PartitionKey:  ev.PartitionKey,
			Fingerprint:   ev.Fingerprint,
			SourceEventID: ev.SourceEventID,
			SourceAlertID: ev.SourceAlertID,
		})
	}

	if s.logger != nil {
		s.logger.DebugContext(ctx, "ingest events accepted",
			"module", "ingest",
			"operation", "publish",
			"bk_tenant_id", batchTenant,
			"event_source_id", route.EventSourceID,
			"accepted", len(items),
		)
	}

	return IngestResult{
		EventSourceID: route.EventSourceID,
		BKTenantID:    batchTenant,
		Topic:         route.Topic,
		Accepted:      len(items),
		Items:         items,
	}, nil
}

func (s *Service) logWarn(ctx context.Context, operation, reasonCode, tenantID, sourceID string, err error, extra ...any) {
	if s.logger == nil {
		return
	}
	args := []any{
		"module", "ingest",
		"operation", operation,
		"reason_code", reasonCode,
		"event_source_id", sourceID,
		"error", err,
	}
	if tenantID != "" {
		args = append(args, "bk_tenant_id", tenantID)
	}
	args = append(args, extra...)
	s.logger.WarnContext(ctx, "ingest request rejected or failed", args...)
}
