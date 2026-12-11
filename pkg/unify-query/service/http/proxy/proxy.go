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
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sync/atomic"

	"github.com/gin-gonic/gin"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/log"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/metadata"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/trace"
)

const (
	defaultProxyMaxBodyBytes = 4*1024*1024 + 64*1024
	defaultProxyMaxLogBytes  = 16 * 1024
)

type proxyGuardrailConfig struct {
	maxBodyBytes int
	maxLogBytes  int
	bypassFn     func(context.Context) bool
}

var proxyGuardrailSnapshot atomic.Pointer[proxyGuardrailConfig]

func init() {
	proxyGuardrailSnapshot.Store(&proxyGuardrailConfig{
		maxBodyBytes: defaultProxyMaxBodyBytes,
		maxLogBytes:  defaultProxyMaxLogBytes,
	})
}

// SetGuardrailConfig 由 service/http 同步代理入口的请求体/日志上限与豁免判定，避免循环依赖。
func SetGuardrailConfig(maxBodyBytes, maxLogBytes int, bypassFn func(context.Context) bool) {
	outerMax := maxBodyBytes
	if outerMax > 0 {
		// 给外层 {"path":...,"data":...} 封包预留 64 KiB 缓冲，内层 handler 仍按精确 maxBodyBytes 校验。
		outerMax += 64 * 1024
	}
	proxyGuardrailSnapshot.Store(&proxyGuardrailConfig{
		maxBodyBytes: outerMax,
		maxLogBytes:  maxLogBytes,
		bypassFn:     bypassFn,
	})
}

func getProxyGuardrailConfig() proxyGuardrailConfig {
	cfg := proxyGuardrailSnapshot.Load()
	if cfg == nil {
		return proxyGuardrailConfig{
			maxBodyBytes: defaultProxyMaxBodyBytes,
			maxLogBytes:  defaultProxyMaxLogBytes,
		}
	}
	return *cfg
}

func truncateProxyLog(raw []byte, maxBytes int) string {
	if maxBytes <= 0 || len(raw) <= maxBytes {
		return string(raw)
	}
	return fmt.Sprintf("%s...(truncated, total=%d bytes)", string(raw[:maxBytes]), len(raw))
}

type apiGwRequest struct {
	Path string          `json:"path"`
	Data json.RawMessage `json:"data"`
}

const (
	ContextKeyResponseData            = "responseData"
	ContextKeyResponseError           = "responseError"
	ContextConfigUnifyResponseProcess = "unify_response_process"
	ContextKeyProxiedPath             = "proxied_path"

	SuccessMessage = "success"
)

type apiGwResponse struct {
	c       *gin.Context `json:"-"`
	Result  bool         `json:"result"`
	Data    any          `json:"data"`
	Code    string       `json:"code,omitempty"`
	Message string       `json:"message"`
}

func (a *apiGwResponse) failed(msg error) {
	metadata.RecordRequestFailure(a.c.Request.Context(), msg)
	respBody := &apiGwResponse{
		Result:  false,
		Data:    nil,
		Message: msg.Error(),
	}
	if limitErr, ok := metadata.IsQueryLimitError(msg); ok {
		respBody.Code = limitErr.Code
	}
	WriteJSON(a.c.Request.Context(), a.c, metadata.FailureStatus(msg), respBody)
}

func (a *apiGwResponse) success(data any) {
	WriteJSON(a.c.Request.Context(), a.c, http.StatusOK, &apiGwResponse{
		Result:  true,
		Data:    data,
		Message: SuccessMessage,
	})
}

func HandleProxy(c *gin.Context) {
	var (
		ctx  = c.Request.Context()
		resp = &apiGwResponse{c: c}
		err  error
	)

	ctx, span := trace.NewSpan(ctx, "handler-proxy")
	c.Request = c.Request.WithContext(ctx)
	defer span.End(&err)
	defer runResponseCleanup(c)

	defer func() {
		if err != nil {
			_ = metadata.NewMessage(
				metadata.MsgHandlerAPI,
				"代理接口查询异常",
			).Error(ctx, err)
			resp.failed(err)
		}

		if writeErr := ResponseWriteError(c); err == nil && writeErr != nil {
			err = writeErr
		}
	}()

	span.Set("request-url", c.Request.URL.String())
	span.Set("request-header", c.Request.Header)
	query := &apiGwRequest{}
	_, decodeSpan := trace.NewSpan(ctx, "proxy-decode-request")
	cfg := getProxyGuardrailConfig()
	var rawBody []byte
	if cfg.maxBodyBytes > 0 {
		limit := int64(cfg.maxBodyBytes)
		rawBody, err = io.ReadAll(io.LimitReader(c.Request.Body, limit+1))
		if err == nil && int64(len(rawBody)) > limit {
			if cfg.bypassFn != nil && cfg.bypassFn(ctx) {
				var rest []byte
				rest, err = io.ReadAll(c.Request.Body)
				if err == nil {
					rawBody = append(rawBody, rest...)
				}
			} else {
				err = metadata.NewQueryLimitError(
					"max_body_bytes",
					fmt.Sprintf("proxy request body exceeds limit of %d bytes", cfg.maxBodyBytes),
				)
			}
		}
	} else {
		rawBody, err = io.ReadAll(c.Request.Body)
	}
	if err == nil {
		err = json.NewDecoder(bytes.NewReader(rawBody)).Decode(query)
	}
	decodeSpan.End(&err)
	if err != nil {
		return
	}
	c.Set(ContextConfigUnifyResponseProcess, true)
	handlers, exist := metadata.GetHandler(query.Path)
	if !exist {
		c.Status(http.StatusNotFound)
		return
	}
	log.Debugf(ctx, "api gw request path: %s, data: %s", query.Path, truncateProxyLog(query.Data, cfg.maxLogBytes))
	c.Set(ContextKeyProxiedPath, query.Path)
	c.Request.Body = io.NopCloser(bytes.NewReader(query.Data))
	for _, h := range handlers {
		h(c)
	}
	// handler 已按片段写出成功响应（含本外层），写出错误由 ResponseWriteError 带回。
	if responseStreamed(c) {
		return
	}
	responseError, hasError := c.Get(ContextKeyResponseError)
	responseData, _ := c.Get(ContextKeyResponseData)

	if hasError {
		apiErr, ok := responseError.(error)
		if !ok {
			apiErr = fmt.Errorf("response error type assertion failed, got: %T", responseError)
			err = apiErr
		} else {
			err = apiErr
		}
		return
	}
	resp.success(responseData)
}
