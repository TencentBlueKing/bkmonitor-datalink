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
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestTruncate(t *testing.T) {
	const limit = 16 * 1024
	whole := strings.Repeat("a", limit)
	for _, tc := range []struct{ name, text, want string }{
		{name: "empty"},
		{name: "at the limit", text: whole, want: whole},
		{name: "one over", text: whole + "b", want: whole + "...(truncated, total=16385 bytes)"},
		// 16384 = 3×5461 + 1：第 5462 个汉字从最后一个字节开始，整个去掉。
		{name: "Chinese", text: strings.Repeat("中", 5462), want: strings.Repeat("中", 5461) + "...(truncated, total=16386 bytes)"},
		{name: "a character that ends at the limit", text: strings.Repeat("a", limit-3) + "中b", want: strings.Repeat("a", limit-3) + "中...(truncated, total=16385 bytes)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, Truncate(tc.text))
			require.Equal(t, tc.want, Truncate([]byte(tc.text)))
		})
	}
}
