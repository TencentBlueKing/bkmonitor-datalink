// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package http

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/metadata"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/query/structured"
)

func withGuardrailSettings(t *testing.T, s queryGuardrailSettings) {
	t.Helper()
	prev := getQueryGuardrailSettings()
	copyVal := s
	queryGuardrailSettingsSnapshot.Store(&copyVal)
	t.Cleanup(func() {
		restore := prev
		queryGuardrailSettingsSnapshot.Store(&restore)
	})
}

func TestCountRegexBranches(t *testing.T) {
	require.Equal(t, 0, countRegexBranches(""))
	require.Equal(t, 1, countRegexBranches("192.0.2.1"))
	require.Equal(t, 3, countRegexBranches("192.0.2.1|192.0.2.2|192.0.2.3"))
	require.Equal(t, 1, countRegexBranches(`foo\|bar`))
	require.Equal(t, 2, countRegexBranches(`foo\\|bar`))
}

func TestTruncateForLog(t *testing.T) {
	withGuardrailSettings(t, queryGuardrailSettings{maxLogBytes: 10})
	require.Equal(t, "short", truncateForLog("short"))
	got := truncateForLog("0123456789abcdef")
	require.Equal(t, "0123456789...(truncated, total=16 bytes)", got)
}

func TestGuardrailDisabledByDefaultAllowsLargeBodyAndConditions(t *testing.T) {
	gin.SetMode(gin.TestMode)
	metadata.InitMetadata()

	defaults := defaultQueryGuardrailSettings()
	require.Equal(t, 0, defaults.maxBodyBytes)
	require.Equal(t, 0, defaults.maxConditionValues)
	require.Equal(t, 16*1024, defaults.maxLogBytes)
	withGuardrailSettings(t, *defaults)

	// 默认关闭时不拦截大请求体（例如超 4 MiB 空白常量请求）
	largePayload := strings.Repeat(" ", 5*1024*1024)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/query/ts", strings.NewReader(largePayload))
	ctx := metadata.InitHashID(context.Background())
	metadata.SetUser(ctx, &metadata.User{Key: "username:tester", SpaceUID: "bkcc__2"})

	raw, err := readBoundedRequestBody(ctx, c)
	require.NoError(t, err)
	require.Len(t, raw, len(largePayload))

	// 默认关闭时不拦截大条件值数，仅记录画像指标
	values := make([]string, 12000)
	for i := range values {
		values[i] = "192.0.2.1"
	}
	queryTs := &structured.QueryTs{
		QueryList: []*structured.Query{
			{
				Conditions: structured.Conditions{
					FieldList: []structured.ConditionField{
						{
							DimensionName: "bk_target_ip",
							Operator:      structured.ConditionEqual,
							Value:         values,
						},
					},
				},
			},
		},
	}
	require.NoError(t, validateQueryTsGuardrail(ctx, "/query/ts", queryTs))
}

func TestReadBoundedRequestBodyAndFeatureFlagBypass(t *testing.T) {
	gin.SetMode(gin.TestMode)
	metadata.InitMetadata()
	withGuardrailSettings(t, queryGuardrailSettings{
		maxBodyBytes:       32,
		maxConditionValues: 10,
		maxLogBytes:        1024,
	})

	payload := strings.Repeat("a", 64)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/query/ts", strings.NewReader(payload))
	ctx := metadata.InitHashID(context.Background())
	metadata.SetUser(ctx, &metadata.User{Key: "username:tester", SpaceUID: "bkcc__2"})

	_, err := readBoundedRequestBody(ctx, c)
	require.Error(t, err)
	limitErr, ok := metadata.IsQueryLimitError(err)
	require.True(t, ok)
	require.Equal(t, metadata.CodeQueryLimitExceeded, limitErr.Code)
	require.Equal(t, "max_body_bytes", limitErr.Reason)

	// 通过 featureFlag 豁免后应完整读出请求体
	prevBypass := checkQueryGuardrailBypass
	checkQueryGuardrailBypass = func(context.Context) bool { return true }
	defer func() {
		checkQueryGuardrailBypass = prevBypass
	}()

	c2, _ := gin.CreateTestContext(httptest.NewRecorder())
	c2.Request = httptest.NewRequest(http.MethodPost, "/query/ts", strings.NewReader(payload))
	raw, err := readBoundedRequestBody(ctx, c2)
	require.NoError(t, err)
	require.Equal(t, payload, string(raw))
}

func TestHandlerQueryTsGuardrailReturnsStructuredErrorCode(t *testing.T) {
	gin.SetMode(gin.TestMode)
	metadata.InitMetadata()
	withGuardrailSettings(t, queryGuardrailSettings{
		maxBodyBytes:       1024 * 1024,
		maxConditionValues: 3,
		maxLogBytes:        256,
	})

	body := map[string]any{
		"query_list": []map[string]any{
			{
				"table_id":       "system.cpu_summary",
				"field_name":     "usage",
				"reference_name": "a",
				"conditions": map[string]any{
					"field_list": []map[string]any{
						{
							"field_name": "bk_target_ip",
							"op":         structured.ConditionRegEqual,
							"value":      []string{"192.0.2.1|192.0.2.2|192.0.2.3|192.0.2.4"},
						},
					},
				},
			},
		},
		"metric_merge": "a",
		"start_time":   "1700000000",
		"end_time":     "1700000300",
		"step":         "60s",
	}
	raw, err := json.Marshal(body)
	require.NoError(t, err)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	ctx := metadata.InitHashID(context.Background())
	metadata.SetUser(ctx, &metadata.User{Key: "username:tester", SpaceUID: "bkcc__2"})
	c.Request = httptest.NewRequest(http.MethodPost, "/query/ts", bytes.NewReader(raw)).WithContext(ctx)

	HandlerQueryTs(c)

	require.Equal(t, http.StatusBadRequest, w.Code)
	var errResp ErrResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &errResp))
	require.Equal(t, metadata.CodeQueryLimitExceeded, errResp.Code)
	require.Contains(t, errResp.Err, "bk_target_ip")
}

func TestErrResponseOmitsCodeForRegularErrors(t *testing.T) {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	ctx := metadata.InitHashID(context.Background())
	c.Request = httptest.NewRequest(http.MethodPost, "/query/ts", nil).WithContext(ctx)

	(&response{c: c}).failed(ctx, ErrPromParse)
	require.Equal(t, http.StatusBadRequest, w.Code)
	require.NotContains(t, w.Body.String(), `"code"`)
}

func TestInfoAndLabelHandlersRejectQueryLimitInsteadOfEmptySuccess(t *testing.T) {
	gin.SetMode(gin.TestMode)
	metadata.InitMetadata()
	withGuardrailSettings(t, queryGuardrailSettings{
		maxBodyBytes:       1024 * 1024,
		maxConditionValues: 3,
		maxLogBytes:        256,
	})

	infoBody := map[string]any{
		"table_id": "system.cpu_summary",
		"metric":   "usage",
		"keys":     []string{"bk_target_ip"},
		"start":    "1700000000",
		"end":      "1700000300",
		"conditions": map[string]any{
			"field_list": []map[string]any{
				{
					"field_name": "bk_target_ip",
					"op":         structured.ConditionRegEqual,
					"value":      []string{"192.0.2.1|192.0.2.2|192.0.2.3|192.0.2.4"},
				},
			},
		},
	}
	raw, err := json.Marshal(infoBody)
	require.NoError(t, err)

	infoHandlers := []struct {
		name    string
		path    string
		handler gin.HandlerFunc
	}{
		{name: "field_keys", path: "/query/ts/info/field_keys", handler: HandlerFieldKeys},
		{name: "tag_keys", path: "/query/ts/info/tag_keys", handler: HandlerTagKeys},
		{name: "tag_values", path: "/query/ts/info/tag_values", handler: HandlerTagValues},
		{name: "series", path: "/query/ts/info/series", handler: HandlerSeries},
		{name: "field_map", path: "/query/ts/info/field_map", handler: HandlerFieldMap},
	}

	for _, tc := range infoHandlers {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			ctx := metadata.InitHashID(context.Background())
			metadata.SetUser(ctx, &metadata.User{Key: "username:tester", SpaceUID: "bkcc__2"})
			c.Request = httptest.NewRequest(http.MethodPost, tc.path, bytes.NewReader(raw)).WithContext(ctx)

			tc.handler(c)

			require.Equal(t, http.StatusBadRequest, w.Code)
			var errResp ErrResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &errResp))
			require.Equal(t, metadata.CodeQueryLimitExceeded, errResp.Code)
		})
	}

	// 验证 captureQueryLimitError 只捕获 QueryLimitError，不影响普通多路局部容错。
	var mu sync.Mutex
	var captured error
	captureQueryLimitError(&mu, &captured, errors.New("transient backend error"))
	require.Nil(t, captured)
	limitErr := metadata.NewQueryLimitError("vm_max_condition_num", "too many vm conditions")
	captureQueryLimitError(&mu, &captured, limitErr)
	require.Equal(t, limitErr, captured)
}
