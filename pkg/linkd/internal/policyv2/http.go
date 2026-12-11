// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package policyv2

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
)

const maxHTTPRequestBytes = 4 << 20

// ValidateRequest 是 POST /api/v2/policies/validate 的 JSON 请求包。
type ValidateRequest struct {
	SchemaVersion int         `json:"schema_version,omitempty"`
	TenantID      string      `json:"bk_tenant_id,omitempty"`
	Kind          Kind        `json:"kind,omitempty"`
	Spec          PublishSpec `json:"spec"`
}

// ValidateResponse 是 POST /api/v2/policies/validate 的响应结构。
type ValidateResponse struct {
	Valid    bool              `json:"valid"`
	Compiled *CompiledSummary  `json:"compiled,omitempty"`
	Errors   []ValidationIssue `json:"errors,omitempty"`
}

// APIErrorResponse 是控制面 v2 接口统一 JSON 错误响应，不泄露底层凭据或原始载荷。
type APIErrorResponse struct {
	Code   string            `json:"code"`
	Error  string            `json:"error"`
	Issues []ValidationIssue `json:"issues,omitempty"`
}

// Handler 封装控制面 v2 策略管理、校验、试算与内部热目录拉取 HTTP 路由。
// 可直接作为独立 http.Handler 运行，也可通过 RegisterRoutes 挂载到既有 controlplane ServeMux。
type Handler struct {
	service *Service
	preview *PreviewService
	mux     *http.ServeMux
}

// NewHandler 构造控制面 v2 HTTP Handler；preview 为 nil 时自动基于 service 创建默认只读 PreviewService。
func NewHandler(service *Service, preview *PreviewService) *Handler {
	if preview == nil {
		preview = NewPreviewService(PreviewDeps{Service: service})
	}
	h := &Handler{
		service: service,
		preview: preview,
		mux:     http.NewServeMux(),
	}
	h.RegisterRoutes(h.mux)
	return h
}

// RegisterRoutes 将控制面 v2 全部策略端点挂载到指定 ServeMux。
func (h *Handler) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("PUT /api/v2/policies/{kind}/{id}", h.handlePutPolicy)
	mux.HandleFunc("GET /api/v2/policies/{kind}/{id}", h.handleGetPolicy)
	mux.HandleFunc("DELETE /api/v2/policies/{kind}/{id}", h.handleDeletePolicy)
	mux.HandleFunc("GET /api/v2/policies/{kind}/{id}/releases/{version}", h.handleGetRelease)
	mux.HandleFunc("GET /api/v2/policies", h.handleListPolicies)
	mux.HandleFunc("POST /api/v2/policies/validate", h.handleValidate)
	mux.HandleFunc("POST /api/v2/policies/preview", h.handlePreview)
	mux.HandleFunc("GET /internal/v2/policy-catalog", h.handleInternalCatalog)
}

// ServeHTTP 实现 http.Handler。
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.mux.ServeHTTP(w, r)
}

func (h *Handler) handlePutPolicy(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if h.service == nil {
		writeAPIError(w, ErrUnavailable)
		return
	}
	if err := allowOnlyQueryParams(r); err != nil {
		writeAPIError(w, err)
		return
	}
	raw, err := readLimitedBody(r)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	var req PublishRequest
	if err := decodeStrictJSONBytes(raw, &req); err != nil {
		writeAPIError(w, fmt.Errorf("%w: %w", ErrInvalid, err))
		return
	}
	pathKind := Kind(r.PathValue("kind"))
	pathID := r.PathValue("id")
	if req.Kind != "" && req.Kind != pathKind {
		writeAPIError(w, fmt.Errorf("%w: body kind %q does not match path kind %q", ErrInvalid, req.Kind, pathKind))
		return
	}
	if req.ID != "" && req.ID != pathID {
		writeAPIError(w, fmt.Errorf("%w: body id %q does not match path id %q", ErrInvalid, req.ID, pathID))
		return
	}
	req.Kind = pathKind
	req.ID = pathID

	release, err := h.service.Publish(r.Context(), req)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, release)
}

func (h *Handler) handleGetPolicy(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if h.service == nil {
		writeAPIError(w, ErrUnavailable)
		return
	}
	if err := allowOnlyQueryParams(r, "bk_tenant_id"); err != nil {
		writeAPIError(w, err)
		return
	}
	scope := Scope{
		TenantID: r.URL.Query().Get("bk_tenant_id"),
		Kind:     Kind(r.PathValue("kind")),
	}
	rec, err := h.service.Get(r.Context(), scope, r.PathValue("id"))
	if err != nil {
		writeAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, rec)
}

func (h *Handler) handleDeletePolicy(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if h.service == nil {
		writeAPIError(w, ErrUnavailable)
		return
	}
	if err := allowOnlyQueryParams(r); err != nil {
		writeAPIError(w, err)
		return
	}
	raw, err := readLimitedBody(r)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	var req DeleteRequest
	if err := decodeStrictJSONBytes(raw, &req); err != nil {
		writeAPIError(w, fmt.Errorf("%w: %w", ErrInvalid, err))
		return
	}
	pathKind := Kind(r.PathValue("kind"))
	pathID := r.PathValue("id")
	if req.Kind != "" && req.Kind != pathKind {
		writeAPIError(w, fmt.Errorf("%w: body kind %q does not match path kind %q", ErrInvalid, req.Kind, pathKind))
		return
	}
	if req.ID != "" && req.ID != pathID {
		writeAPIError(w, fmt.Errorf("%w: body id %q does not match path id %q", ErrInvalid, req.ID, pathID))
		return
	}
	req.Kind = pathKind
	req.ID = pathID

	release, err := h.service.Delete(r.Context(), req)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, release)
}

func (h *Handler) handleGetRelease(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if h.service == nil {
		writeAPIError(w, ErrUnavailable)
		return
	}
	if err := allowOnlyQueryParams(r, "bk_tenant_id"); err != nil {
		writeAPIError(w, err)
		return
	}
	version, err := strconv.ParseInt(r.PathValue("version"), 10, 64)
	if err != nil || version < 1 {
		writeAPIError(w, fmt.Errorf("%w: invalid release version", ErrInvalid))
		return
	}
	scope := Scope{
		TenantID: r.URL.Query().Get("bk_tenant_id"),
		Kind:     Kind(r.PathValue("kind")),
	}
	release, err := h.service.GetRelease(r.Context(), scope, r.PathValue("id"), version)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, release)
}

func (h *Handler) handleListPolicies(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if h.service == nil {
		writeAPIError(w, ErrUnavailable)
		return
	}
	if err := allowOnlyQueryParams(r, "bk_tenant_id", "kind", "after", "limit"); err != nil {
		writeAPIError(w, err)
		return
	}
	q := r.URL.Query()
	limit := DefaultPageSize
	if rawLimit := q.Get("limit"); rawLimit != "" {
		n, err := strconv.Atoi(rawLimit)
		if err != nil {
			writeAPIError(w, fmt.Errorf("%w: invalid limit", ErrInvalid))
			return
		}
		limit = n
	}
	result, err := h.service.List(r.Context(), Scope{
		TenantID: q.Get("bk_tenant_id"),
		Kind:     Kind(q.Get("kind")),
	}, q.Get("after"), limit)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (h *Handler) handleValidate(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if err := allowOnlyQueryParams(r); err != nil {
		writeAPIError(w, err)
		return
	}
	raw, err := readLimitedBody(r)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		writeAPIError(w, fmt.Errorf("%w: empty request body", ErrInvalid))
		return
	}

	var policy Policy
	var opts CompileOptions

	ct := strings.ToLower(r.Header.Get("Content-Type"))
	if strings.Contains(ct, "yaml") || trimmed[0] != '{' {
		policy, err = ParsePolicyYAML(trimmed)
		if err != nil {
			writeValidateFailure(w, err)
			return
		}
	} else {
		// 同时支持标准发布包形态 { schema_version, bk_tenant_id, kind, spec: { policy, field_bindings, bindings_digest } }
		// 以及直接提交纯 Policy AST JSON。
		rawMap, derr := decodeStrictObjectMap(trimmed)
		if derr != nil {
			writeValidateFailure(w, fmt.Errorf("%w: %w", ErrInvalid, derr))
			return
		}
		if _, hasAPIVer := rawMap["apiVersion"]; hasAPIVer {
			policy, err = ParsePolicyJSON(trimmed)
			if err != nil {
				writeValidateFailure(w, err)
				return
			}
		} else {
			var req ValidateRequest
			if err := decodeStrictJSONBytes(trimmed, &req); err != nil {
				writeValidateFailure(w, fmt.Errorf("%w: %w", ErrInvalid, err))
				return
			}
			if req.SchemaVersion != 0 && req.SchemaVersion != SchemaVersion {
				writeValidateFailure(w, fmt.Errorf("%w: schema_version must be %d", ErrInvalid, SchemaVersion))
				return
			}
			if req.Kind != "" && req.Spec.Policy.Kind != req.Kind {
				writeValidateFailure(w, fmt.Errorf("%w: kind %q does not match spec.policy.kind %q", ErrInvalid, req.Kind, req.Spec.Policy.Kind))
				return
			}
			policy = req.Spec.Policy
			opts = CompileOptions{
				FieldBindings:         req.Spec.FieldBindings,
				BindingsDigest:        req.Spec.BindingsDigest,
				RequireFieldBindings:  len(req.Spec.FieldBindings) > 0,
				RequireBindingsDigest: req.Spec.BindingsDigest != "",
			}
		}
	}

	summary, err := Validate(policy, opts)
	if err != nil {
		writeValidateFailure(w, err)
		return
	}
	writeJSON(w, http.StatusOK, ValidateResponse{
		Valid:    true,
		Compiled: &summary,
	})
}

func (h *Handler) handlePreview(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if h.preview == nil {
		writeAPIError(w, ErrUnavailable)
		return
	}
	if err := allowOnlyQueryParams(r); err != nil {
		writeAPIError(w, err)
		return
	}
	raw, err := readLimitedBody(r)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	var req PreviewRequest
	if err := decodeStrictJSONBytes(raw, &req); err != nil {
		writeAPIError(w, fmt.Errorf("%w: %w", ErrInvalid, err))
		return
	}
	resp, err := h.preview.Preview(r.Context(), req)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (h *Handler) handleInternalCatalog(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if h.service == nil {
		writeAPIError(w, ErrUnavailable)
		return
	}
	// 允许 kind 重复传参或逗号分隔，拒绝未登记查询键。
	for key, vals := range r.URL.Query() {
		if key == "bk_tenant_id" {
			if len(vals) != 1 {
				writeAPIError(w, fmt.Errorf("%w: duplicate bk_tenant_id query parameter", ErrInvalid))
				return
			}
			continue
		}
		if key != "kind" {
			writeAPIError(w, fmt.Errorf("%w: unsupported query parameter %q", ErrInvalid, key))
			return
		}
	}

	q := r.URL.Query()
	tenantID := q.Get("bk_tenant_id")
	var kinds []Kind
	for _, rawKind := range q["kind"] {
		for _, part := range strings.Split(rawKind, ",") {
			p := strings.TrimSpace(part)
			if p != "" {
				kinds = append(kinds, Kind(p))
			}
		}
	}

	catalog, err := h.service.ListActiveReleases(r.Context(), tenantID, kinds...)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, catalog)
}

func allowOnlyQueryParams(r *http.Request, allowed ...string) error {
	set := make(map[string]struct{}, len(allowed))
	for _, k := range allowed {
		set[k] = struct{}{}
	}
	for k, vals := range r.URL.Query() {
		if _, ok := set[k]; !ok || len(vals) != 1 {
			return fmt.Errorf("%w: invalid query parameter %q", ErrInvalid, k)
		}
	}
	return nil
}

func readLimitedBody(r *http.Request) ([]byte, error) {
	if r.Body == nil {
		return nil, fmt.Errorf("%w: missing request body", ErrInvalid)
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxHTTPRequestBytes+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > maxHTTPRequestBytes {
		return nil, fmt.Errorf("%w: request body exceeds %d bytes", ErrInvalid, maxHTTPRequestBytes)
	}
	return raw, nil
}

func writeValidateFailure(w http.ResponseWriter, err error) {
	var verr *ValidationError
	if errors.As(err, &verr) {
		writeJSON(w, http.StatusBadRequest, ValidateResponse{
			Valid:  false,
			Errors: verr.Issues,
		})
		return
	}
	writeJSON(w, http.StatusBadRequest, ValidateResponse{
		Valid: false,
		Errors: []ValidationIssue{{
			Path:    "",
			Code:    "invalid_request",
			Message: err.Error(),
		}},
	})
}

func writeAPIError(w http.ResponseWriter, err error) {
	status := http.StatusInternalServerError
	code := "internal_error"
	msg := http.StatusText(status)
	var issues []ValidationIssue

	var verr *ValidationError
	if errors.As(err, &verr) {
		status = http.StatusBadRequest
		code = "validation_failed"
		msg = verr.Error()
		issues = verr.Issues
	} else {
		switch {
		case errors.Is(err, ErrInvalid):
			status = http.StatusBadRequest
			code = "invalid_request"
			msg = err.Error()
		case errors.Is(err, ErrAccess):
			status = http.StatusForbidden
			code = "access_denied"
			msg = "access denied"
		case errors.Is(err, ErrNotFound):
			status = http.StatusNotFound
			code = "not_found"
			msg = "policy or release not found"
		case errors.Is(err, ErrConflict):
			status = http.StatusConflict
			code = "conflict"
			msg = err.Error()
		case errors.Is(err, ErrUnavailable):
			status = http.StatusServiceUnavailable
			code = "service_unavailable"
			msg = "policy service dependency unavailable"
		case errors.Is(err, context.DeadlineExceeded):
			status = http.StatusGatewayTimeout
			code = "gateway_timeout"
			msg = "request timed out"
		case errors.Is(err, context.Canceled):
			status = http.StatusRequestTimeout
			code = "request_canceled"
			msg = "request canceled"
		}
	}

	writeJSON(w, status, APIErrorResponse{
		Code:   code,
		Error:  msg,
		Issues: issues,
	})
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	body, err := json.Marshal(payload)
	if err != nil {
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}
