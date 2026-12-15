// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package handle

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"linkd/internal/internaltoken"
)

const defaultHTTPMaxBodyBytes int64 = 1 << 20

const dispositionOwnerPath = "/internal/handle/disposition-owner"
const failedHealPath = "/internal/handle/failed-heal"

// CallbackVerifier 校验外部系统回调请求的签名或可信身份。
type CallbackVerifier interface {
	Verify(r *http.Request, rawBody []byte) error
}

// HTTPHandlerOptions 配置内部 HTTP API 的认证与载荷上限。
type HTTPHandlerOptions struct {
	InternalTokens   *internaltoken.Toolkit
	CallbackVerifier CallbackVerifier
	MaxBodyBytes     int64
}

// HTTPHandler 提供 Handle 进程的内部 HTTP 接口：
// - POST /internal/handle/disposition-operation
// - POST /internal/handle/callbacks
type HTTPHandler struct {
	orch             *Orchestrator
	tokens           *internaltoken.Toolkit
	callbackVerifier CallbackVerifier
	maxBodyBytes     int64
	mux              *http.ServeMux
}

// NewHTTPHandler 构造内部 HTTP 路由处理器，可直接挂载到控制面或独立 handle 进程 HTTP Server。
func NewHTTPHandler(orch *Orchestrator, opts HTTPHandlerOptions) (*HTTPHandler, error) {
	if orch == nil {
		return nil, errors.New("handle http handler: orchestrator is required")
	}
	maxBytes := opts.MaxBodyBytes
	if maxBytes <= 0 {
		maxBytes = defaultHTTPMaxBodyBytes
	}
	h := &HTTPHandler{
		orch:             orch,
		tokens:           opts.InternalTokens,
		callbackVerifier: opts.CallbackVerifier,
		maxBodyBytes:     maxBytes,
		mux:              http.NewServeMux(),
	}
	h.mux.HandleFunc("POST /internal/handle/disposition-operation", h.handleDispositionOperation)
	h.mux.HandleFunc("GET "+dispositionOwnerPath, h.handleDispositionOwner)
	h.mux.HandleFunc("PUT "+dispositionOwnerPath, h.handleDispositionOwner)
	h.mux.HandleFunc("GET "+failedHealPath, h.handleFailedHeal)
	h.mux.HandleFunc("POST /internal/handle/callbacks", h.handleCallback)
	return h, nil
}

// ServeHTTP 实现 http.Handler。
func (h *HTTPHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.mux.ServeHTTP(w, r)
}

func (h *HTTPHandler) handleFailedHeal(w http.ResponseWriter, r *http.Request) {
	if !h.requireKACToken(w, r) {
		return
	}
	tenantID, alertID := r.URL.Query().Get("bk_tenant_id"), r.URL.Query().Get("alert_id")
	form, err := h.orch.failedHealForm(r.Context(), tenantID, alertID)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			writeJSONError(w, http.StatusNotFound, "not_found", "failed heal record not found")
		} else {
			writeJSONError(w, http.StatusServiceUnavailable, "unavailable", "failed heal record unavailable")
		}
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, form)
}

func (h *HTTPHandler) requireKACToken(w http.ResponseWriter, r *http.Request) bool {
	if h.tokens == nil {
		writeJSONError(w, http.StatusUnauthorized, "unauthorized", "internal token is required")
		return false
	}
	username, err := h.tokens.VerifyHeader(r.Header)
	if err != nil || username != "kac" {
		writeJSONError(w, http.StatusUnauthorized, "unauthorized", "invalid KAC internal token")
		return false
	}
	return true
}

func (h *HTTPHandler) handleDispositionOwner(w http.ResponseWriter, r *http.Request) {
	if !h.requireKACToken(w, r) {
		return
	}

	identity := struct {
		TenantID string `json:"bk_tenant_id"`
		AlertID  string `json:"alert_id"`
		Owner    string `json:"owner"`
	}{TenantID: r.URL.Query().Get("bk_tenant_id"), AlertID: r.URL.Query().Get("alert_id")}
	var owner string
	var err error
	if r.Method == http.MethodPut {
		raw, err := readBoundedBody(w, r, h.maxBodyBytes)
		if err != nil {
			writeJSONError(w, http.StatusRequestEntityTooLarge, "payload_too_large", "request body exceeds limit")
			return
		}
		identity.TenantID, identity.AlertID = "", ""
		if err := json.Unmarshal(raw, &identity); err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid_json", "invalid request payload")
			return
		}
		owner, err = h.orch.ownership.BindOwner(r.Context(), identity.TenantID, identity.AlertID, identity.Owner)
		if err != nil {
			writeOrchestratorError(w, err)
			return
		}
	} else {
		owner, err = h.orch.ownership.Owner(r.Context(), identity.TenantID, identity.AlertID)
		if err != nil {
			writeOrchestratorError(w, err)
			return
		}
	}
	identity.Owner = owner
	writeJSON(w, http.StatusOK, identity)
}

func (h *HTTPHandler) handleDispositionOperation(w http.ResponseWriter, r *http.Request) {
	if h.tokens != nil {
		username, err := h.tokens.VerifyHeader(r.Header)
		if err != nil {
			writeJSONError(w, http.StatusUnauthorized, "unauthorized", "invalid internal token")
			return
		}
		r = r.WithContext(internaltoken.WithUsername(r.Context(), username))
	}

	raw, err := readBoundedBody(w, r, h.maxBodyBytes)
	if err != nil {
		writeJSONError(w, http.StatusRequestEntityTooLarge, "payload_too_large", "request body exceeds limit")
		return
	}

	var req DispositionOperationRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_json", "invalid request payload")
		return
	}

	resp, err := h.orch.ApplyDispositionOperation(r.Context(), req)
	if err != nil {
		writeOrchestratorError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (h *HTTPHandler) handleCallback(w http.ResponseWriter, r *http.Request) {
	raw, err := readBoundedBody(w, r, h.maxBodyBytes)
	if err != nil {
		writeJSONError(w, http.StatusRequestEntityTooLarge, "payload_too_large", "request body exceeds limit")
		return
	}

	if h.callbackVerifier != nil {
		if err := h.callbackVerifier.Verify(r, raw); err != nil {
			writeJSONError(w, http.StatusUnauthorized, "invalid_signature", "callback verification failed")
			return
		}
	} else if h.tokens != nil {
		if _, err := h.tokens.VerifyHeader(r.Header); err != nil {
			writeJSONError(w, http.StatusUnauthorized, "unauthorized", "invalid internal token")
			return
		}
	}

	var evt CallbackEvent
	if err := json.Unmarshal(raw, &evt); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_json", "invalid callback payload")
		return
	}

	resp, err := h.orch.HandleCallback(r.Context(), evt)
	if err != nil {
		writeOrchestratorError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func readBoundedBody(w http.ResponseWriter, r *http.Request, limit int64) ([]byte, error) {
	reader := http.MaxBytesReader(w, r.Body, limit)
	defer func() { _ = reader.Close() }()
	return io.ReadAll(reader)
}

func writeOrchestratorError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrInvalidInput):
		writeJSONError(w, http.StatusBadRequest, "invalid_input", err.Error())
	case errors.Is(err, ErrForbidden):
		writeJSONError(w, http.StatusForbidden, "forbidden", err.Error())
	case errors.Is(err, ErrNotFound):
		writeJSONError(w, http.StatusNotFound, "not_found", err.Error())
	case errors.Is(err, ErrOperationConflict), errors.Is(err, ErrInvalidStateTransition), errors.Is(err, ErrAlertAlreadyClosed):
		writeJSONError(w, http.StatusConflict, "conflict", err.Error())
	case errors.Is(err, ErrOwnershipPending), errors.Is(err, ErrOperationPending):
		writeJSONError(w, http.StatusServiceUnavailable, "result_pending", err.Error())
	case errors.Is(err, ErrLeaseBusy):
		writeJSONError(w, http.StatusServiceUnavailable, "lease_busy", err.Error())
	default:
		writeJSONError(w, http.StatusInternalServerError, "internal_error", "internal handle error")
	}
}

func writeJSONError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]any{
		"ok":      false,
		"code":    code,
		"message": message,
	})
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
