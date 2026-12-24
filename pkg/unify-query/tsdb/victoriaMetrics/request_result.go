// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package victoriaMetrics

import (
	"net/http"
	"regexp"
	"strings"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/metadata"
)

// vmAnswer 是 vmQuery 能解码的应答：每种应答都要给出体内的 result、code、message 和错误详情，体内报的失败才不会被算成成功。
// vmQuery 只收这个接口，新加一种应答类型却没实现它，就编译不过。
type vmAnswer interface {
	bodyStatus() (result bool, code, message, detail string)
}

func (r *VmResponse) bodyStatus() (bool, string, string, string) {
	return r.Result, r.Code, r.Message, r.Errors.Error
}

func (r *VmLableValuesResponse) bodyStatus() (bool, string, string, string) {
	return r.Result, r.Code, r.Message, r.Errors.Error
}

func (r *VmSeriesResponse) bodyStatus() (bool, string, string, string) {
	return r.Result, r.Code, r.Message, r.Errors.Error
}

// vmRequestResult 是一次 VM 请求的最终结果：HTTP 层失败时就是那个错误；HTTP 层成功时，网关可能在
// 应答体里报失败（result 为假，或者 code 不是 OK），这时返回 BackendBodyError。
func vmRequestResult(err error, data vmAnswer) error {
	if err != nil {
		return err
	}
	return vmBodyFailure(data)
}

// vmBodyFailure 是应答体里报的失败，没有报失败时为 nil。
func vmBodyFailure(data vmAnswer) error {
	result, code, message, detail := data.bodyStatus()
	if result && code == OK {
		return nil
	}
	return &metadata.BackendBodyError{Code: code, Message: message, Status: vmBodyFailureStatus(code, detail)}
}

// vmFailureWords 是查询引擎从 VictoriaMetrics 的报错里选 1532704 到 1532709 时找的字，vmQuotedText 是报错里带引号的
// 部分，连同前面的标签名。引擎在整段报错里找，报错又带着查询原文，所以查询名里有 timeout 时，函数不支持也会得到超时的码。
var (
	vmFailureWords = regexp.MustCompile(`\b(?:timeout|timed out)\b|unexpected end of stream on Connection|Connection reset|` +
		`Failed to connect to|concurrent requests are already executed`)
	vmQuotedText = regexp.MustCompile(`(?:\w+(?:=~|!~|!=|=))?"(?:[^"\\]|\\.)*"`)
)

// vmBodyFailureStatus 是查询引擎的业务码等价的 HTTP 状态码，0 是没认出来。
//
// 只认 VictoriaMetrics 专用的 15327xx，和只有新一代引擎才有的 1532510：15327xx 在两代查询引擎里含义相同，而 15320xx 段同一个码含义不同，
// 例如 1532016 在一代里是连接超时，在另一代里是 SQL 过长。样本数、内存、序列数超限（1532701 到 1532703）
// 要改查询才行，不在其中。
func vmBodyFailureStatus(code, detail string) int {
	var status int
	switch code {
	case "1532707", // 读超时
		"1532708": // 连接超时；VictoriaMetrics 执行超过 -search.maxQueryDuration 也是这个码
		status = http.StatusGatewayTimeout
	case "1532704", // 连接中断
		"1532705", // 连不上
		"1532706", // 连接被重置
		"1532709": // 并发请求数超限
		status = http.StatusBadGateway
	case "1532510":
		// 调用 VictoriaMetrics 接口失败的总称，也包括它拒绝查询（例如点数过多）。查询引擎自己的请求没有拿到
		// 可读的应答时（连不上、读不成 JSON），详情以这段固定文字开头；应答过大也以它开头，那要改查询才行。
		tooLarge := isResponseBodyTooLarge(detail) || strings.Contains(detail, "Content length exceeds")
		if strings.HasPrefix(detail, "http client error.") && !tooLarge {
			return http.StatusBadGateway
		}
		return 0
	default:
		return 0
	}
	if !vmFailureWords.MatchString(vmQuotedText.ReplaceAllString(detail, "")) {
		return 0
	}
	return status
}
