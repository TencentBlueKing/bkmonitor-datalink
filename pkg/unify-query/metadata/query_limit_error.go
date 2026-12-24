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
	"errors"
	"fmt"
)

const (
	// CodeQueryLimitExceeded 表示查询超出平台保护上限，调用方不应重试并应引导收敛查询范围。
	CodeQueryLimitExceeded = "QUERY_LIMIT_EXCEEDED"
)

// QueryLimitError 描述命中查询保护护栏的客户端错误。
// FailureStatus 会将其统一映射为 HTTP 400（非后端故障），HTTP 层可读取 Code 字段透传结构化错误码。
type QueryLimitError struct {
	Code    string
	Reason  string
	Message string
}

func NewQueryLimitError(reason, message string) *QueryLimitError {
	return &QueryLimitError{
		Code:    CodeQueryLimitExceeded,
		Reason:  reason,
		Message: message,
	}
}

func (e *QueryLimitError) Error() string {
	if e == nil {
		return ""
	}
	if e.Message != "" {
		return e.Message
	}
	if e.Reason != "" {
		return fmt.Sprintf("query limit exceeded: %s", e.Reason)
	}
	return "query limit exceeded"
}

// IsQueryLimitError 从错误链中提取 QueryLimitError。
func IsQueryLimitError(err error) (*QueryLimitError, bool) {
	var limitErr *QueryLimitError
	if errors.As(err, &limitErr) && limitErr != nil {
		return limitErr, true
	}
	return nil, false
}
