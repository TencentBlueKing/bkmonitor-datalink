// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package sourcepull

import (
	"bytes"
	"context"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"strings"
)

type requestVars map[string]string

func (v requestVars) render(value string) string {
	for key, replacement := range v {
		value = strings.ReplaceAll(value, "{{"+key+"}}", replacement)
	}
	return value
}

func (cfg *pullConfig) request(ctx context.Context, vars requestVars) (*http.Request, error) {
	var payload io.Reader

	// 是否需要特殊注入Content-Type的header
	var contentType string
	var strPayload string

	// 1. 处理 Request Body
	switch cfg.Body.DataType {
	case "form_data":
		// form data 需使用 multipart 生成请求payload
		buffer := &bytes.Buffer{}
		writer := multipart.NewWriter(buffer)
		for _, kvPair := range cfg.Body.Params {
			if kvPair.IsEnabled {
				if err := writer.WriteField(kvPair.Key, vars.render(kvPair.Value)); err != nil {
					return nil, err
				}
			}
		}
		if err := writer.Close(); err != nil {
			return nil, err
		}
		payload = buffer
		contentType = writer.FormDataContentType()
	case "x_www_form_urlencoded":
		// 形如 a=b&c=d
		data := url.Values{}
		for _, kvPair := range cfg.Body.Params {
			if kvPair.IsEnabled {
				data.Add(kvPair.Key, vars.render(kvPair.Value))
			}
		}

		strPayload = data.Encode()
		payload = strings.NewReader(strPayload)
		contentType = "application/x-www-form-urlencoded"
	default:
		// 其余情况都是直接解析 Content 字段内容，如json
		strPayload = vars.render(cfg.Body.Content)
		payload = strings.NewReader(strPayload)
		contentType = cfg.contentType()
	}

	// 2. 生成request对象
	request, err := http.NewRequestWithContext(ctx, cfg.Method, cfg.URL, payload)
	if err != nil {
		return nil, err
	}

	// 3. 注入 URL 参数
	query := request.URL.Query()
	for _, kvPair := range cfg.Params {
		if kvPair.IsEnabled {
			query.Add(kvPair.Key, vars.render(kvPair.Value))
		}
	}
	request.URL.RawQuery = query.Encode()

	// 4. 根据数据类型类型，增加默认请求头
	if contentType != "" {
		request.Header.Add("Content-Type", contentType)
	}

	// 5. 处理鉴权
	switch cfg.Authorize.Type {
	case "basic_auth":
		// Basic Auth鉴权参数组装
		request.SetBasicAuth(cfg.Authorize.Option.UserName, cfg.Authorize.Option.Password)
	case "bearer_token":
		// bearertoken鉴权组装
		bearer := "Bearer " + cfg.Authorize.Option.Token
		request.Header.Add("Authorization", bearer)
	case "tencent_auth":
		// 通用的腾讯云API的鉴权
		setTencentAuth(request, cfg.Authorize.Option.TencentAuth, strPayload)
	}

	// 6. 注入用户自定义请求头
	for _, kvPair := range cfg.Headers {
		if kvPair.IsEnabled {
			request.Header.Set(kvPair.Key, vars.render(kvPair.Value))
		}
	}

	return request, nil
}

func (cfg *pullConfig) contentType() string {
	// 获取post请求的content_type
	var contentType string
	switch cfg.Body.ContentType {
	case "text":
		contentType = "text/plain"
	case "html":
		contentType = "text/html"
	case "xml":
		contentType = "application/xml"
	case "json":
		contentType = "application/json; charset=utf-8"
	}
	return contentType
}
