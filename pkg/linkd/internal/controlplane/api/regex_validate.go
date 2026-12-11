// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for
// the specific language governing permissions and limitations under the License.

package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"unicode/utf8"

	"linkd/internal/textregexp"
)

const maxRegexPatterns = 64

// 64 patterns of 256 code points can each use 12 JSON bytes per code point.
const maxRegexRequestBytes = 256 << 10

var errInvalidRegexRequest = errors.New("invalid regex validation request")

type regexValidationItem struct {
	Index   int    `json:"index"`
	Valid   bool   `json:"valid"`
	Code    string `json:"code,omitempty"`
	Message string `json:"message,omitempty"`
}

type regexValidationResponse struct {
	Valid   bool                  `json:"valid"`
	Results []regexValidationItem `json:"results"`
}

func decodeRegexPatterns(body io.Reader) ([]*string, error) {
	decoder := json.NewDecoder(body)
	opening, err := decoder.Token()
	if err != nil || opening != json.Delim('{') {
		return nil, errInvalidRegexRequest
	}
	key, err := decoder.Token()
	if err != nil || key != "patterns" {
		return nil, errInvalidRegexRequest
	}
	var patterns []*string
	if err := decoder.Decode(&patterns); err != nil || len(patterns) == 0 || len(patterns) > maxRegexPatterns {
		return nil, errInvalidRegexRequest
	}
	// A single key is allowed. Go's struct decoder would overwrite duplicate keys.
	closing, err := decoder.Token()
	if err != nil || closing != json.Delim('}') {
		return nil, errInvalidRegexRequest
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return nil, errInvalidRegexRequest
	}
	for _, pattern := range patterns {
		if pattern == nil || len(*pattern) > 1024 || utf8.RuneCountInString(*pattern) > 256 {
			return nil, errInvalidRegexRequest
		}
	}
	return patterns, nil
}

func regexValidationHandler(w http.ResponseWriter, r *http.Request) {
	validateRegexBatch(w, r, textregexp.Compile)
}

func validateRegexBatch(w http.ResponseWriter, r *http.Request, compile func(string) (*textregexp.Expression, error)) {
	patterns, err := decodeRegexPatterns(http.MaxBytesReader(w, r.Body, maxRegexRequestBytes))
	if err != nil {
		if regexContextDone(w, r.Context()) {
			return
		}
		writeRegexError(w, http.StatusBadRequest, "invalid_request")
		return
	}

	result := regexValidationResponse{Valid: true, Results: make([]regexValidationItem, len(patterns))}
	for index, pattern := range patterns {
		if regexContextDone(w, r.Context()) {
			return
		}
		_, err := compile(*pattern)
		item := regexValidationItem{Index: index, Valid: err == nil}
		switch {
		case err == nil:
		case textregexp.IsSyntaxError(err):
			result.Valid = false
			item.Code = "invalid_regex"
			item.Message = "正则语法无效"
		default:
			if !regexContextDone(w, r.Context()) {
				writeRegexError(w, http.StatusInternalServerError, "regex_validation_failed")
			}
			return
		}
		result.Results[index] = item
	}
	if !regexContextDone(w, r.Context()) {
		output(w, result)
	}
}

func regexContextDone(w http.ResponseWriter, ctx context.Context) bool {
	err := ctx.Err()
	if errors.Is(err, context.DeadlineExceeded) {
		writeRegexError(w, http.StatusServiceUnavailable, "regex_validation_unavailable")
	}
	return err != nil
}

func writeRegexError(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	output(w, map[string]string{"code": code})
}
