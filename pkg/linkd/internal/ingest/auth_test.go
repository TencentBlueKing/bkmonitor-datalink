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
	"net/http"
	"strings"
	"testing"

	"linkd/internal/logging"
)

func TestExtractCredentialsAndAuthenticate(t *testing.T) {
	t.Parallel()

	const expected = "tok-alpha-987654"
	authRoute := SourceRoute{
		EventSourceID: "src_auth",
		BKTenantID:    "tenant-a",
		Enabled:       true,
		Topic:         "linkd_events",
		Token:         expected,
	}

	cases := []struct {
		name       string
		route      SourceRoute
		headers    http.Header
		wantErr    bool
		wantReason string
	}{
		{
			name:    "valid bearer token",
			route:   authRoute,
			headers: http.Header{"Authorization": {"Bearer " + expected}},
		},
		{
			name:    "case insensitive bearer scheme",
			route:   authRoute,
			headers: http.Header{"Authorization": {"bearer " + expected}},
		},
		{
			name:    "valid x-source-token header",
			route:   authRoute,
			headers: http.Header{HeaderSourceToken: {expected}},
		},
		{
			name:  "matching bearer and x-source-token",
			route: authRoute,
			headers: http.Header{
				"Authorization":   {"Bearer " + expected},
				HeaderSourceToken: {expected},
			},
		},
		{
			name:       "conflicting bearer and x-source-token",
			route:      authRoute,
			headers:    http.Header{"Authorization": {"Bearer " + expected}, HeaderSourceToken: {"other-tok"}},
			wantErr:    true,
			wantReason: "conflicting_auth_headers",
		},
		{
			name:       "malformed authorization scheme",
			route:      authRoute,
			headers:    http.Header{"Authorization": {"Basic dXNlcjpwYXNz"}},
			wantErr:    true,
			wantReason: "malformed_auth_header",
		},
		{
			name:       "missing token when auth required",
			route:      authRoute,
			headers:    http.Header{},
			wantErr:    true,
			wantReason: "missing_token",
		},
		{
			name:       "wrong token",
			route:      authRoute,
			headers:    http.Header{HeaderSourceToken: {"wrong-token"}},
			wantErr:    true,
			wantReason: "invalid_token",
		},
		{
			name: "fail closed when source token empty and anonymous disabled",
			route: SourceRoute{
				EventSourceID:  "src_fail_closed",
				Enabled:        true,
				Topic:          "linkd_events",
				AllowAnonymous: false,
			},
			headers:    http.Header{HeaderSourceToken: {"any-token"}},
			wantErr:    true,
			wantReason: "source_token_not_configured",
		},
		{
			name: "anonymous allowed without token",
			route: SourceRoute{
				EventSourceID:  "src_anon",
				Enabled:        true,
				Topic:          "linkd_events",
				AllowAnonymous: true,
			},
			headers: http.Header{},
		},
		{
			name: "anonymous allowed with configured token omitted by caller",
			route: SourceRoute{
				EventSourceID:  "src_anon_optional",
				Enabled:        true,
				Topic:          "linkd_events",
				Token:          expected,
				AllowAnonymous: true,
			},
			headers: http.Header{},
		},
		{
			name: "anonymous with configured token rejects mismatched explicit token",
			route: SourceRoute{
				EventSourceID:  "src_anon_optional",
				Enabled:        true,
				Topic:          "linkd_events",
				Token:          expected,
				AllowAnonymous: true,
			},
			headers:    http.Header{"Authorization": {"Bearer wrong-secret"}},
			wantErr:    true,
			wantReason: "invalid_token",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			creds := ExtractCredentials(tc.headers)
			reason, err := Authenticate(tc.route, creds)
			if tc.wantErr {
				if !errors.Is(err, ErrUnauthorized) {
					t.Fatalf("expected ErrUnauthorized, got %v", err)
				}
				if reason != tc.wantReason {
					t.Fatalf("reason=%q, want %q", reason, tc.wantReason)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected auth error: %v", err)
			}
		})
	}
}

func TestAuthFailureNeverLeaksRawTokenToLogs(t *testing.T) {
	t.Parallel()

	const (
		configuredSecret = "super-secret-configured-999"
		callerSecret     = "caller-leaked-attempt-777"
	)

	var logBuf bytes.Buffer
	logger, err := logging.New(logging.Config{Level: logging.LevelDebug, Format: logging.FormatJSON}, &logBuf)
	if err != nil {
		t.Fatalf("create logger: %v", err)
	}

	resolver, err := NewMemorySourceResolver(SourceRoute{
		EventSourceID: "src_secure",
		BKTenantID:    "tenant-sec",
		Enabled:       true,
		Topic:         "linkd_sec_events",
		Token:         configuredSecret,
	})
	if err != nil {
		t.Fatalf("create resolver: %v", err)
	}

	svc, err := NewService(resolver, NewMemoryPublisher(), Config{}, logger)
	if err != nil {
		t.Fatalf("create service: %v", err)
	}

	_, err = svc.Ingest(context.Background(), IngestRequest{
		EventSourceID: "src_secure",
		Credentials:   AuthCredentials{Token: callerSecret},
		Events:        []json.RawMessage{json.RawMessage(`{"title":"CPU","severity":"critical","action":"triggered"}`)},
	})
	if !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized, got %v", err)
	}

	logged := logBuf.String()
	if strings.Contains(logged, configuredSecret) || strings.Contains(logged, callerSecret) {
		t.Fatalf("log output leaked raw token: %s", logged)
	}
	if strings.Contains(err.Error(), configuredSecret) || strings.Contains(err.Error(), callerSecret) {
		t.Fatalf("error message leaked raw token: %s", err.Error())
	}
	if !strings.Contains(logged, `"operation":"authenticate"`) || !strings.Contains(logged, `"reason_code":"invalid_token"`) {
		t.Fatalf("expected structured auth failure log, got: %s", logged)
	}
}
