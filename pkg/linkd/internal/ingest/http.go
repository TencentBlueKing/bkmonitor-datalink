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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
)

const (
	// RouteIngestEvents 是通用标准告警上报端点（支持单条与批量）。
	RouteIngestEvents = "POST /api/v2/ingest/events"
	// RouteSourceEvents 是按来源路径指定的标准告警上报端点（支持单条与批量）。
	RouteSourceEvents = "POST /api/v2/event-sources/{id}/events"
)

// Handler 提供 Linkd 2.0 统一标准告警 REST/HTTP 接入端点。
type Handler struct {
	service *Service
	mux     *http.ServeMux
}

// NewHandler 创建并注册标准告警 HTTP 路由。
func NewHandler(service *Service) (*Handler, error) {
	if service == nil {
		return nil, fmt.Errorf("ingest service is required")
	}
	h := &Handler{
		service: service,
		mux:     http.NewServeMux(),
	}
	h.RegisterRoutes(h.mux)
	return h, nil
}

// RegisterRoutes 将标准告警接入端点注册到既有 ServeMux（便于 Wave 2 直接挂载到统一网关）。
func (h *Handler) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc(RouteIngestEvents, h.handleGenericIngest)
	mux.HandleFunc(RouteSourceEvents, h.handleSourceIngest)
}

// ServeHTTP 实现 http.Handler。
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.mux.ServeHTTP(w, r)
}

type ingestSuccessResponse struct {
	Status        string             `json:"status"`
	EventSourceID string             `json:"event_source_id"`
	BKTenantID    string             `json:"bk_tenant_id"`
	Topic         string             `json:"topic"`
	Accepted      int                `json:"accepted"`
	Items         []IngestItemResult `json:"items"`
}

type ingestErrorResponse struct {
	ErrorCode     string `json:"error_code"`
	Message       string `json:"message"`
	EventSourceID string `json:"event_source_id,omitempty"`
	Accepted      int    `json:"accepted,omitempty"`
	FailedIndex   *int   `json:"failed_index,omitempty"`
}

func (h *Handler) handleGenericIngest(w http.ResponseWriter, r *http.Request) {
	h.handleIngest(w, r, "")
}

func (h *Handler) handleSourceIngest(w http.ResponseWriter, r *http.Request) {
	h.handleIngest(w, r, strings.TrimSpace(r.PathValue("id")))
}

func (h *Handler) handleIngest(w http.ResponseWriter, r *http.Request, pathSourceID string) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Body == nil {
		writeJSONError(w, http.StatusBadRequest, ingestErrorResponse{
			ErrorCode: "invalid_request",
			Message:   "request body is required",
		})
		return
	}
	defer func() { _ = r.Body.Close() }()

	maxBytes := h.service.Config().MaxRequestBytes
	limitedReader := http.MaxBytesReader(w, r.Body, maxBytes)
	body, err := io.ReadAll(limitedReader)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeJSONError(w, http.StatusRequestEntityTooLarge, ingestErrorResponse{
				ErrorCode: "payload_too_large",
				Message:   fmt.Sprintf("request body exceeds maximum %d bytes", maxBytes),
			})
			return
		}
		writeJSONError(w, http.StatusBadRequest, ingestErrorResponse{
			ErrorCode: "invalid_request",
			Message:   "failed to read request body",
		})
		return
	}

	headerSourceID := strings.TrimSpace(r.Header.Get(HeaderEventSourceID))
	querySourceID := strings.TrimSpace(r.URL.Query().Get("event_source_id"))
	headerTenantID := strings.TrimSpace(r.Header.Get(HeaderTenantID))

	sourceIDHint, err := mergeSourceIDHints(pathSourceID, headerSourceID, querySourceID)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, ingestErrorResponse{
			ErrorCode: "invalid_event_source_id",
			Message:   err.Error(),
		})
		return
	}

	parsed, err := decodeHTTPPayload(body, sourceIDHint, headerTenantID)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, ingestErrorResponse{
			ErrorCode: "invalid_request",
			Message:   err.Error(),
		})
		return
	}

	req := IngestRequest{
		EventSourceID: parsed.eventSourceID,
		BKTenantID:    parsed.bkTenantID,
		Credentials:   ExtractCredentials(r.Header),
		Events:        parsed.events,
	}

	result, err := h.service.Ingest(r.Context(), req)
	if err != nil {
		h.writeServiceError(w, err)
		return
	}

	writeJSON(w, http.StatusAccepted, ingestSuccessResponse{
		Status:        "accepted",
		EventSourceID: result.EventSourceID,
		BKTenantID:    result.BKTenantID,
		Topic:         result.Topic,
		Accepted:      result.Accepted,
		Items:         result.Items,
	})
}

func (h *Handler) writeServiceError(w http.ResponseWriter, err error) {
	var ingestErr *IngestError
	if !errors.As(err, &ingestErr) {
		writeJSONError(w, http.StatusInternalServerError, ingestErrorResponse{
			ErrorCode: "internal_error",
			Message:   "internal ingest error",
		})
		return
	}

	status := http.StatusBadRequest
	switch {
	case errors.Is(ingestErr, ErrSourceNotFound):
		status = http.StatusNotFound
	case errors.Is(ingestErr, ErrUnauthorized):
		status = http.StatusUnauthorized
	case errors.Is(ingestErr, ErrSourceDisabled):
		status = http.StatusForbidden
	case ingestErr.Code == "source_resolve_failed",
		ingestErr.Code == "publish_unavailable",
		errors.Is(ingestErr, ErrPublisherClosed),
		errors.Is(ingestErr, context.Canceled),
		errors.Is(ingestErr, context.DeadlineExceeded):
		status = http.StatusServiceUnavailable
	case ingestErr.Code == "publish_failed":
		status = http.StatusBadGateway
	}

	writeJSONError(w, status, ingestErrorResponse{
		ErrorCode:     ingestErr.Code,
		Message:       ingestErr.Message,
		EventSourceID: ingestErr.EventSourceID,
		Accepted:      ingestErr.Accepted,
		FailedIndex:   ingestErr.FailedIndex,
	})
}

type decodedHTTPPayload struct {
	eventSourceID string
	bkTenantID    string
	events        []json.RawMessage
}

// decodeHTTPPayload 支持三种标准请求形态：
// 1) 批量信封对象：{"event_source_id": "...", "bk_tenant_id": "...", "events": [...]}
// 2) 单条事件对象：{"title": "...", "evaluations": [...], ...}
// 3) 事件数组：[{"title": "...", ...}, ...]
func decodeHTTPPayload(body []byte, sourceIDHint, tenantIDHint string) (decodedHTTPPayload, error) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return decodedHTTPPayload{}, fmt.Errorf("request body must not be empty")
	}
	if err := validateJSONDocument(trimmed); err != nil {
		return decodedHTTPPayload{}, err
	}

	switch trimmed[0] {
	case '[':
		var items []json.RawMessage
		if err := json.Unmarshal(trimmed, &items); err != nil {
			return decodedHTTPPayload{}, fmt.Errorf("decode events array: %w", err)
		}
		sourceID := sourceIDHint
		if sourceID == "" && len(items) > 0 {
			inferred, err := extractEventSourceIDFromObject(items[0])
			if err != nil {
				return decodedHTTPPayload{}, err
			}
			sourceID = inferred
		}
		return decodedHTTPPayload{
			eventSourceID: sourceID,
			bkTenantID:    tenantIDHint,
			events:        items,
		}, nil

	case '{':
		var top map[string]json.RawMessage
		if err := json.Unmarshal(trimmed, &top); err != nil {
			return decodedHTTPPayload{}, fmt.Errorf("decode JSON object: %w", err)
		}
		if rawEvents, isEnvelope := top["events"]; isEnvelope {
			for key := range top {
				if key != "event_source_id" && key != "bk_tenant_id" && key != "events" {
					return decodedHTTPPayload{}, fmt.Errorf("batch envelope contains unknown field %q", key)
				}
			}
			envSourceID, err := decodeOptionalString(top, "event_source_id")
			if err != nil {
				return decodedHTTPPayload{}, err
			}
			sourceID, err := mergeSourceIDHints(sourceIDHint, envSourceID, "")
			if err != nil {
				return decodedHTTPPayload{}, err
			}
			envTenantID, err := decodeOptionalString(top, "bk_tenant_id")
			if err != nil {
				return decodedHTTPPayload{}, err
			}
			tenantID, err := mergeTenantHint(tenantIDHint, envTenantID)
			if err != nil {
				return decodedHTTPPayload{}, err
			}
			if isJSONNull(rawEvents) {
				return decodedHTTPPayload{}, fmt.Errorf("events must be a JSON array")
			}
			var items []json.RawMessage
			if err := json.Unmarshal(rawEvents, &items); err != nil {
				return decodedHTTPPayload{}, fmt.Errorf("events must be a JSON array")
			}
			return decodedHTTPPayload{
				eventSourceID: sourceID,
				bkTenantID:    tenantID,
				events:        items,
			}, nil
		}

		// 单条事件对象
		eventSourceID, err := decodeOptionalString(top, "event_source_id")
		if err != nil {
			return decodedHTTPPayload{}, err
		}
		sourceID, err := mergeSourceIDHints(sourceIDHint, eventSourceID, "")
		if err != nil {
			return decodedHTTPPayload{}, err
		}
		return decodedHTTPPayload{
			eventSourceID: sourceID,
			bkTenantID:    tenantIDHint,
			events:        []json.RawMessage{trimmed},
		}, nil

	default:
		return decodedHTTPPayload{}, fmt.Errorf("request body must be a JSON object or array")
	}
}

func extractEventSourceIDFromObject(raw json.RawMessage) (string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return "", nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &fields); err != nil {
		return "", nil
	}
	return decodeOptionalString(fields, "event_source_id")
}

func mergeSourceIDHints(values ...string) (string, error) {
	var resolved string
	for _, value := range values {
		if value == "" {
			continue
		}
		if resolved != "" && resolved != value {
			return "", fmt.Errorf("conflicting event_source_id values: %q vs %q", resolved, value)
		}
		resolved = value
	}
	return resolved, nil
}

func mergeTenantHint(headerTenant, bodyTenant string) (string, error) {
	if headerTenant != "" && bodyTenant != "" && headerTenant != bodyTenant {
		return "", fmt.Errorf("conflicting bk_tenant_id values between header (%q) and body (%q)", headerTenant, bodyTenant)
	}
	if bodyTenant != "" {
		return bodyTenant, nil
	}
	return headerTenant, nil
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeJSONError(w http.ResponseWriter, status int, payload ingestErrorResponse) {
	writeJSON(w, status, payload)
}
