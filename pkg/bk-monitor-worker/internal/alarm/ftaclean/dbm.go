// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package ftaclean

import (
	"bytes"
	"io"
	"net"
	"net/http"
	"time"

	"github.com/cstockton/go-conv"

	json "github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/utils/jsonx"
)

type DbmRequest struct {
	Content string `json:"content" binding:"required"`
}

type DbmResponse struct {
	Command         string `json:"command"`
	QueryString     string `json:"query_string"`
	QueryDigestText string `json:"query_digest_text"`
	QueryDigestMd5  string `json:"query_digest_md5"`
	DbName          string `json:"db_name"`
	TableName       string `json:"table_name"`
	QueryLength     int    `json:"query_length"`
}

// ParseDbmSlowQuery 解析 sql 语句
func ParseDbmSlowQuery(url, content string, retry int) (*DbmResponse, error) {
	var resp *DbmResponse
	var err error

	delay := time.Millisecond * 100 // 初始重试 delay 100ms 重试时成倍增加
	for i := 0; i <= retry; i++ {
		resp, err = parseDbmSlowQuery(url, content)
		if err != nil {

			if i < retry {
				time.Sleep(delay)
			}
			delay = delay * 2
			continue
		}
		return resp, nil // 请求成功 返回结果
	}
	return nil, err
}

var (
	httpClient = &http.Client{
		Transport: &http.Transport{
			DialContext: (&net.Dialer{
				Timeout: time.Minute,
			}).DialContext,
			MaxIdleConns:        200,
			MaxIdleConnsPerHost: 100,
			IdleConnTimeout:     2 * time.Minute,
		},
	}
)

func parseDbmSlowQuery(url, content string) (*DbmResponse, error) {
	req := DbmRequest{Content: content}
	body, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}

	buf := bytes.NewBuffer(body)
	resp, err := httpClient.Post(url, "", buf)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	var dbmResponse DbmResponse
	if err := json.Unmarshal(b, &dbmResponse); err != nil {
		return nil, err
	}
	return &dbmResponse, nil
}

type DbmRecord struct {
	ResponseFieldName string
	Response          DbmResponse
	BodyFieldName     string
	Body              string
}

func dbmConverter(field, target, url string, retry int) func(any) (any, error) {
	return func(v any) (any, error) {
		if v == nil {
			return nil, nil
		}
		text, err := conv.DefaultConv.String(v)
		if err != nil {
			return nil, err
		}
		resp, err := ParseDbmSlowQuery(url, text, retry)
		if err != nil {
			return nil, err
		}
		return DbmRecord{ResponseFieldName: target, Response: *resp, BodyFieldName: field, Body: text}, nil
	}
}
