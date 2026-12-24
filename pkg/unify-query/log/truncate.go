// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package log

import (
	"fmt"
	"unicode/utf8"
)

// maxTextBytes 是一段请求或查询文本写进日志和 Span 时保留的字节数。
const maxTextBytes = 16 * 1024

// Truncate 返回写进日志和 Span 的文本：超过上限时只保留前面的部分，不切开多字节字符，并注明原来的字节数。
func Truncate[T ~string | ~[]byte](text T) string {
	if len(text) <= maxTextBytes {
		return string(text)
	}
	cut := maxTextBytes
	for cut > 0 && !utf8.RuneStart(text[cut]) {
		cut--
	}
	return fmt.Sprintf("%s...(truncated, total=%d bytes)", string(text[:cut]), len(text))
}
