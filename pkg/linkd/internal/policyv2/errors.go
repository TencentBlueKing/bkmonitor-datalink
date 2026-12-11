// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package policyv2

import (
	"errors"
	"fmt"
	"strings"
)

var (
	// ErrInvalid 表示策略配置、请求参数或绑定摘要不满足静态契约。
	ErrInvalid = errors.New("invalid policy v2 request")
	// ErrNotFound 表示当前租户内的策略记录或指定 Release 版本不存在。
	ErrNotFound = errors.New("policy v2 not found")
	// ErrConflict 表示 CAS 版本冲突、幂等操作载荷不一致或不可变对象已存在。
	ErrConflict = errors.New("policy v2 version or operation conflict")
	// ErrAccess 表示跨租户访问或无权读取目标资产。
	ErrAccess = errors.New("policy v2 access denied")
	// ErrUnavailable 表示后端存储或依赖服务暂不可用。
	ErrUnavailable = errors.New("policy v2 dependency unavailable")
	// ErrTemplateVarMissing 表示模板变量缺失或为 null，调用方需按三值逻辑视为 Unknown。
	ErrTemplateVarMissing = errors.New("template variable missing")
)

// ValidationIssue 描述可精确定位到字段路径的单个静态校验错误。
type ValidationIssue struct {
	Path    string `json:"path"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

// ValidationError 汇总一次解析或静态编译过程中发现的全部校验错误。
// Unwrap 固定返回 ErrInvalid，便于上层统一使用 errors.Is(err, ErrInvalid) 归类。
type ValidationError struct {
	Issues []ValidationIssue `json:"issues"`
}

// Error 返回紧凑可读的错误摘要。
func (e *ValidationError) Error() string {
	if e == nil || len(e.Issues) == 0 {
		return ErrInvalid.Error()
	}
	parts := make([]string, 0, min(len(e.Issues), 5))
	for i := 0; i < len(e.Issues) && i < 5; i++ {
		issue := e.Issues[i]
		if issue.Path != "" {
			parts = append(parts, fmt.Sprintf("%s: %s", issue.Path, issue.Message))
		} else {
			parts = append(parts, issue.Message)
		}
	}
	if len(e.Issues) > 5 {
		parts = append(parts, fmt.Sprintf("... (%d more issues)", len(e.Issues)-5))
	}
	return fmt.Sprintf("%s: %s", ErrInvalid.Error(), strings.Join(parts, "; "))
}

// Unwrap 使 ValidationError 满足 errors.Is(err, ErrInvalid)。
func (e *ValidationError) Unwrap() error {
	return ErrInvalid
}

type issueCollector struct {
	issues []ValidationIssue
}

func (c *issueCollector) add(path, code, msg string) {
	c.issues = append(c.issues, ValidationIssue{
		Path:    path,
		Code:    code,
		Message: msg,
	})
}

func (c *issueCollector) addf(path, code, format string, args ...any) {
	c.add(path, code, fmt.Sprintf(format, args...))
}

func (c *issueCollector) err() error {
	if len(c.issues) == 0 {
		return nil
	}
	return &ValidationError{Issues: c.issues}
}
