// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package api

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"linkd/internal/store"
)

const maxV2SearchRequestBytes int64 = 1 << 20

type v2ErrorBody struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type v2ErrorEnvelope struct {
	Error v2ErrorBody `json:"error"`
}

func (a *API) searchEventsV2(v2Store store.V2Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		var query store.EventSearchV2Query
		if err := decodeAlertQuery(w, r, maxV2SearchRequestBytes, &query); err != nil {
			writeV2DecodeError(w, err)
			return
		}
		if strings.TrimSpace(query.BKTenantID) == "" {
			writeV2Error(w, http.StatusBadRequest, "invalid_argument", "bk_tenant_id is required")
			return
		}
		normalized, err := query.Normalize()
		if err != nil {
			writeV2Error(w, http.StatusBadRequest, "invalid_argument", err.Error())
			return
		}
		result, err := v2Store.SearchEventsV2(r.Context(), normalized)
		if err != nil {
			writeV2SearchError(w, err)
			return
		}
		if result.Items == nil {
			result.Items = []store.StoredEvent{}
		}
		output(w, result)
	}
}

func (a *API) searchAlertsV2(v2Store store.V2Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		var query store.AlertSearchV2Query
		if err := decodeAlertQuery(w, r, maxV2SearchRequestBytes, &query); err != nil {
			writeV2DecodeError(w, err)
			return
		}
		if strings.TrimSpace(query.BKTenantID) == "" {
			writeV2Error(w, http.StatusBadRequest, "invalid_argument", "bk_tenant_id is required")
			return
		}
		normalized, err := query.Normalize()
		if err != nil {
			writeV2Error(w, http.StatusBadRequest, "invalid_argument", err.Error())
			return
		}
		result, err := v2Store.SearchAlertsV2(r.Context(), normalized)
		if err != nil {
			writeV2SearchError(w, err)
			return
		}
		if result.Items == nil {
			result.Items = []store.StoredAlert{}
		}
		output(w, result)
	}
}

func writeV2DecodeError(w http.ResponseWriter, err error) {
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		writeV2Error(w, http.StatusRequestEntityTooLarge, "payload_too_large", "search request body exceeds limit")
		return
	}
	writeV2Error(w, http.StatusBadRequest, "invalid_json", "invalid search request payload")
}

func writeV2SearchError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, store.ErrInvalidArgument), errors.Is(err, store.ErrInvalidCursor):
		writeV2Error(w, http.StatusBadRequest, "invalid_argument", err.Error())
	case errors.Is(err, context.DeadlineExceeded):
		writeV2Error(w, http.StatusGatewayTimeout, "timeout", "search request timed out")
	case errors.Is(err, context.Canceled):
		writeV2Error(w, http.StatusServiceUnavailable, "canceled", "search request canceled")
	default:
		writeV2Error(w, http.StatusInternalServerError, "internal_error", "search request failed")
	}
}

func writeV2Error(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	output(w, v2ErrorEnvelope{
		Error: v2ErrorBody{
			Code:    code,
			Message: message,
		},
	})
}
