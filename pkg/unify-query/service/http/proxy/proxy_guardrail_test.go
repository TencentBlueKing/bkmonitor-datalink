// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/metadata"
)

func TestHandleProxyPreservesQueryLimitCode(t *testing.T) {
	gin.SetMode(gin.TestMode)

	limitPath := "/test/proxy-limit-code"
	metadata.AddHandler(limitPath, func(c *gin.Context) {
		c.Set(ContextKeyResponseError, metadata.NewQueryLimitError("max_condition_values", "too many condition values"))
	})

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/proxy", strings.NewReader(`{"path":"`+limitPath+`","data":{}}`))
	HandleProxy(c)

	require.Equal(t, http.StatusBadRequest, w.Code)
	var body struct {
		Result  bool   `json:"result"`
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	require.False(t, body.Result)
	require.Equal(t, metadata.CodeQueryLimitExceeded, body.Code)
	require.Contains(t, body.Message, "too many condition values")

	// 常规错误仍省略 code 字段以保持向后兼容。
	plainPath := "/test/proxy-plain-error"
	metadata.AddHandler(plainPath, func(c *gin.Context) {
		c.Set(ContextKeyResponseError, errors.New("plain error"))
	})
	w2 := httptest.NewRecorder()
	c2, _ := gin.CreateTestContext(w2)
	c2.Request = httptest.NewRequest(http.MethodPost, "/proxy", strings.NewReader(`{"path":"`+plainPath+`","data":{}}`))
	HandleProxy(c2)

	require.Equal(t, http.StatusBadRequest, w2.Code)
	require.NotContains(t, w2.Body.String(), `"code"`)
}

func TestHandleProxyEnforcesOuterBodyLimit(t *testing.T) {
	gin.SetMode(gin.TestMode)
	prev := getProxyGuardrailConfig()
	proxyGuardrailSnapshot.Store(&proxyGuardrailConfig{
		maxBodyBytes: 32,
		maxLogBytes:  16,
		bypassFn:     func(context.Context) bool { return false },
	})
	t.Cleanup(func() {
		restore := prev
		proxyGuardrailSnapshot.Store(&restore)
	})

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/proxy", strings.NewReader(`{"path":"/query/ts","data":"`+strings.Repeat("x", 64)+`"}`))
	HandleProxy(c)

	require.Equal(t, http.StatusBadRequest, w.Code)
	var body struct {
		Result bool   `json:"result"`
		Code   string `json:"code"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	require.False(t, body.Result)
	require.Equal(t, metadata.CodeQueryLimitExceeded, body.Code)
}
