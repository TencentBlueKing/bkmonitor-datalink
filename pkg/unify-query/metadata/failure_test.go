// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package metadata

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"syscall"
	"testing"

	promPromql "github.com/prometheus/prometheus/promql"
	"github.com/stretchr/testify/require"
)

// A text joined from several routes keeps its words and still answers for
// each route's own error.
func TestErrorWithCausesKeepsTheTextAndEveryCause(t *testing.T) {
	timeout := fmt.Errorf("route b: %w", context.DeadlineExceeded)
	refused := errors.New("route a: parse error")
	err := ErrorWithCauses("query error: route a: parse error query error: route b: context deadline exceeded", refused, nil, timeout)

	require.Equal(t, "query error: route a: parse error query error: route b: context deadline exceeded", err.Error())
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.ErrorIs(t, err, refused)
	require.NotErrorIs(t, ErrorWithCauses("context deadline exceeded"), context.DeadlineExceeded,
		"the words alone are not a timeout")
}

// refused is the error a request to a closed port gets from the HTTP client.
func refused() error {
	return &url.Error{Op: "Post", URL: "http://backend.example.test/", Err: &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}}
}

func TestFailureStatus(t *testing.T) {
	cases := map[string]struct {
		err  error
		want int
	}{
		"a deadline anywhere in the chain": {err: NewMessage(MsgQueryTs, "查询异常").Error(context.Background(),
			ErrorWithCauses("query error: x", fmt.Errorf("x: %w", context.DeadlineExceeded))), want: http.StatusGatewayTimeout},
		"the query engine's own timeout": {err: fmt.Errorf("engine: %w", promPromql.ErrQueryTimeout("query execution")), want: http.StatusGatewayTimeout},
		"a caller that cancelled":        {err: fmt.Errorf("x: %w", context.Canceled), want: http.StatusBadRequest},
		"a request refused as written":   {err: errors.New("1:10: parse error"), want: http.StatusBadRequest},

		"a backend refusing the connection": {err: fmt.Errorf("查询异常: %w", refused()), want: http.StatusBadGateway},
		"a backend answering 503":           {err: ErrorWithCauses("http code error", &BackendStatusError{Status: 503}), want: http.StatusBadGateway},
		"a backend refusing this service's credentials (401)": {
			err: ErrorWithCauses("http code error", &BackendStatusError{Status: 401}), want: http.StatusBadGateway},
		"a backend refusing this service's access (403)": {
			err: ErrorWithCauses("http code error", &BackendStatusError{Status: 403}), want: http.StatusBadGateway},
		"a backend under its own load (429)": {
			err: ErrorWithCauses("http code error", &BackendStatusError{Status: 429}), want: http.StatusBadGateway},
		"an address that does not parse":  {err: &url.Error{Op: "parse", URL: "::", Err: errors.New("missing protocol scheme")}, want: http.StatusBadRequest},
		"a backend answering 400":         {err: ErrorWithCauses("http code error", &BackendStatusError{Status: 400}), want: http.StatusBadRequest},
		"a backend answering 404":         {err: ErrorWithCauses("http code error", &BackendStatusError{Status: 404}), want: http.StatusBadRequest},
		"a cancelled request on the wire": {err: &url.Error{Op: "Post", URL: "http://backend.example.test/", Err: context.Canceled}, want: http.StatusBadRequest},
		"one route refused, another failed": {err: ErrorWithCauses("query error: a query error: b",
			ErrorWithCauses("a", &BackendStatusError{Status: 400}), fmt.Errorf("b: %w", refused())), want: http.StatusBadGateway},
		"one route failed, another timed out": {err: ErrorWithCauses("query error: a query error: b",
			fmt.Errorf("a: %w", refused()), fmt.Errorf("b: %w", context.DeadlineExceeded)), want: http.StatusGatewayTimeout},
		"words alone of a refused connection": {err: errors.New("dial tcp: connection refused"), want: http.StatusBadRequest},

		// A read or write past its deadline is a timeout, not a failed backend: net.Error.Timeout() is true.
		"a read that passed its i/o deadline": {err: &url.Error{Op: "Post", URL: "http://backend.example.test/",
			Err: &net.OpError{Op: "read", Net: "tcp", Err: os.ErrDeadlineExceeded}}, want: http.StatusGatewayTimeout},
		"an i/o deadline wrapped by the caller": {err: fmt.Errorf("查询异常: %w", os.ErrDeadlineExceeded), want: http.StatusGatewayTimeout},
		"one route refused, another passed its i/o deadline": {err: ErrorWithCauses("query error: a query error: b",
			fmt.Errorf("a: %w", refused()), fmt.Errorf("b: %w", &net.OpError{Op: "read", Net: "tcp", Err: os.ErrDeadlineExceeded})),
			want: http.StatusGatewayTimeout},

		// A failure a backend states in a 200 body answers with the status its code was recognized as.
		"a failed backend stated in the body": {err: fmt.Errorf("查询异常: %w", &BackendBodyError{Code: "1", Status: http.StatusBadGateway}), want: http.StatusBadGateway},
		"a timeout stated in the body":        {err: fmt.Errorf("查询异常: %w", &BackendBodyError{Code: "1", Status: http.StatusGatewayTimeout}), want: http.StatusGatewayTimeout},
		"a code that was not recognized":      {err: fmt.Errorf("查询异常: %w", &BackendBodyError{Code: "1"}), want: http.StatusBadRequest},
		"no code at all":                      {err: &BackendBodyError{Message: "error parsing query"}, want: http.StatusBadRequest},
		"one route refused in the body, another failed in the body": {err: ErrorWithCauses("a b",
			&BackendBodyError{Code: "1"}, &BackendBodyError{Code: "2", Status: http.StatusBadGateway}), want: http.StatusBadGateway},
		"one route failed in the body, another timed out in the body": {err: ErrorWithCauses("a b",
			&BackendBodyError{Code: "1", Status: http.StatusBadGateway}, &BackendBodyError{Code: "2", Status: http.StatusGatewayTimeout}),
			want: http.StatusGatewayTimeout},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, c.want, FailureStatus(c.err))
		})
	}
}

// FailureClass reads only the types in the error chain, and a backend sample limit names the failure even when
// other routes were canceled or timed out after it.
func TestFailureClass(t *testing.T) {
	limit := &BackendSampleLimitError{Message: "cannot select more than -search.maxSamplesPerQuery=1000000000 samples"}
	for _, test := range []struct {
		name string
		err  error
		want string
	}{
		{"sample limit", limit, FailureClassVMMaxSamples},
		{"wrapped sample limit", fmt.Errorf("query failed: %w", limit), FailureClassVMMaxSamples},
		{"sample limit beside a canceled route", ErrorWithCauses("a; b", context.Canceled, limit), FailureClassVMMaxSamples},
		{"sample limit beside a timed out route", ErrorWithCauses("a; b", context.DeadlineExceeded, limit), FailureClassVMMaxSamples},
		{"deadline", fmt.Errorf("vm: %w", context.DeadlineExceeded), FailureClassTimeout},
		{"engine timeout", promPromql.ErrQueryTimeout("query timed out"), FailureClassTimeout},
		{"a timeout stated in the body", fmt.Errorf("vm: %w", &BackendBodyError{Code: "1", Status: http.StatusGatewayTimeout}), FailureClassTimeout},
		{"sample limit beside a timeout stated in the body", ErrorWithCauses("a; b", &BackendBodyError{Code: "1", Status: http.StatusGatewayTimeout}, limit), FailureClassVMMaxSamples},
		{"canceled", fmt.Errorf("vm: %w", context.Canceled), FailureClassCanceled},
		{"backend text alone", errors.New("cannot select more than -search.maxSamplesPerQuery=1000000000 samples"), FailureClassOther},
		{"other", errors.New("bad request"), FailureClassOther},
		{"nil", nil, FailureClassOther},
	} {
		t.Run(test.name, func(t *testing.T) {
			require.Equal(t, test.want, FailureClass(test.err))
		})
	}
	// The sample limit keeps the backend's text and the status it had before it was typed.
	require.Equal(t, limit.Message, limit.Error())
	require.Equal(t, http.StatusBadRequest, FailureStatus(fmt.Errorf("query failed: %w", limit)))
}
