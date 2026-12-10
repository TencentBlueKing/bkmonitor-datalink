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
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/dlclark/regexp2/v2/syntax"

	"linkd/internal/config"
	"linkd/internal/internaltoken"
	"linkd/internal/textregexp"
)

const regexRoute = "/api/v1/regex/validate"

func regexPolicyHandler() http.Handler {
	return (&API{Config: config.DispatchConfig{JWT: config.JWTConfig{SecretKey: "secret"}, WorkerToken: "worker"}}).Handler()
}

func TestRegexValidationBatch(t *testing.T) {
	handler := regexPolicyHandler()
	for _, tc := range []struct {
		name     string
		patterns []string
	}{
		{"mixed", []string{`(?<tag>CPU)`, `(?<=告警)😀`, `(a)\1`, ``, "a\x00b", "(", `(?P<tag>CPU)`, "("}},
		{"valid", []string{strings.Repeat("😀", 256)}},
		{"invalid", []string{"(", "["}},
		{"max batch", strings.Split(strings.TrimSpace(strings.Repeat("CPU ", 64)), " ")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			payload, err := json.Marshal(map[string][]string{"patterns": tc.patterns})
			if err != nil {
				t.Fatal(err)
			}
			r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, regexRoute, strings.NewReader(string(payload)))
			r.Header.Set(internaltoken.HeaderName, testJWT(t, "secret"))
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r)
			if w.Code != http.StatusOK {
				t.Fatalf("status=%d: %s", w.Code, w.Body.String())
			}
			var result regexValidationResponse
			if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
				t.Fatal(err)
			}
			if len(result.Results) != len(tc.patterns) {
				t.Fatalf("got %d results, want %d", len(result.Results), len(tc.patterns))
			}
			allValid := true
			for index, pattern := range tc.patterns {
				_, err := textregexp.Compile(pattern)
				valid := err == nil
				allValid = allValid && valid
				item := result.Results[index]
				if item.Index != index || item.Valid != valid {
					t.Fatalf("index %d: %+v, compiler error %v", index, item, err)
				}
				if !valid && (item.Code != "invalid_regex" || item.Message != "正则语法无效") {
					t.Fatalf("wrong invalid result: %+v", item)
				}
				if valid && (item.Code != "" || item.Message != "") {
					t.Fatalf("unexpected diagnostics: %+v", item)
				}
			}
			if result.Valid != allValid {
				t.Fatalf("valid=%v want=%v", result.Valid, allValid)
			}
		})
	}
}

func TestRegexValidationRejectsInvalidRequestBeforeCompile(t *testing.T) {
	for _, body := range []string{
		`{}`, `null`, `{"patterns":[]}`, `{"patterns":null}`, `{"patterns":"a"}`, `{"patterns":["a",1]}`,
		`{"patterns":["a",null]}`, `{"patterns":["a"],"extra":true}`, `{"Patterns":["a"]}`,
		`{"patterns":["a"],"\u0070atterns":["b"]}`, `{"patterns":["a"]} {}`,
		`{"patterns":["a"`, `{"patterns":[` + strings.Repeat(`"a",`, 64) + `"b"]}`,
		`{"patterns":["a","` + strings.Repeat("😀", 257) + `"]}`,
		`{"patterns":["a"]}` + strings.Repeat(" ", maxRegexRequestBytes),
	} {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, regexRoute, strings.NewReader(body))
		w := httptest.NewRecorder()
		validateRegexBatch(w, r, func(string) (*textregexp.Expression, error) {
			t.Fatal("invalid batch reached compiler")
			return nil, nil
		})
		if w.Code != http.StatusBadRequest || strings.TrimSpace(w.Body.String()) != `{"code":"invalid_request"}` {
			t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
		}
	}
}

func TestRegexValidationManagementAuth(t *testing.T) {
	handler := regexPolicyHandler()
	for _, tc := range []struct {
		jwt, worker string
		status      int
	}{
		{"", "", http.StatusUnauthorized},
		{testJWT(t, "wrong"), "", http.StatusUnauthorized},
		{"", "Bearer worker", http.StatusUnauthorized},
		{testJWT(t, "secret"), "", http.StatusOK},
	} {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, regexRoute, strings.NewReader(`{"patterns":["a"]}`))
		r.Header.Set(internaltoken.HeaderName, tc.jwt)
		r.Header.Set("Authorization", tc.worker)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != tc.status {
			t.Fatalf("status=%d want=%d", w.Code, tc.status)
		}
	}
}

func TestRegexValidationInternalErrorDropsPartialResults(t *testing.T) {
	for _, failure := range []error{errors.New("private diagnostic"), &syntax.Error{Code: syntax.ErrInternalError, Expr: "private diagnostic"}} {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, regexRoute, strings.NewReader(`{"patterns":["(","a","b"]}`))
		w := httptest.NewRecorder()
		calls := 0
		validateRegexBatch(w, r, func(pattern string) (*textregexp.Expression, error) {
			calls++
			if calls == 1 {
				return textregexp.Compile(pattern)
			}
			return nil, failure
		})
		if calls != 2 || w.Code != http.StatusInternalServerError || strings.TrimSpace(w.Body.String()) != `{"code":"regex_validation_failed"}` {
			t.Fatalf("calls=%d status=%d body=%s", calls, w.Code, w.Body.String())
		}
	}
}

func TestRegexValidationDeadlineAndCancel(t *testing.T) {
	expired, end := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer end()
	r := httptest.NewRequestWithContext(expired, http.MethodPost, regexRoute, strings.NewReader(`{"patterns":["a"]}`))
	w := httptest.NewRecorder()
	validateRegexBatch(w, r, func(string) (*textregexp.Expression, error) {
		t.Fatal("expired request reached compiler")
		return nil, nil
	})
	if w.Code != http.StatusServiceUnavailable || strings.TrimSpace(w.Body.String()) != `{"code":"regex_validation_unavailable"}` {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r = httptest.NewRequestWithContext(ctx, http.MethodPost, regexRoute, strings.NewReader(`{"patterns":["a","b"]}`))
	w = httptest.NewRecorder()
	calls := 0
	validateRegexBatch(w, r, func(pattern string) (*textregexp.Expression, error) {
		calls++
		cancel()
		return textregexp.Compile(pattern)
	})
	if calls != 1 || w.Body.Len() != 0 {
		t.Fatalf("calls=%d body=%s", calls, w.Body.String())
	}
}
