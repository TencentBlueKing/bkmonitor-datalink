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
	"context"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

// 并发的子查询往同一处记，同名只留一个；另一个输出、另一个请求各记各的；没有开始记录时忽略。
func TestTruncatedDimensions(t *testing.T) {
	InitMetadata()
	request := WithTruncatedDimensions(InitHashID(context.Background()))
	first, second := WithNamedOutputScope(request, 0), WithNamedOutputScope(request, 1)
	var wait sync.WaitGroup
	for range 8 {
		wait.Add(1)
		go func() {
			defer wait.Done()
			AddTruncatedDimensions(first, "service", "host")
			AddTruncatedDimensions(second, "path")
		}()
	}
	wait.Wait()
	require.Equal(t, []string{"host", "service"}, GetTruncatedDimensions(first))
	require.Equal(t, []string{"path"}, GetTruncatedDimensions(second))
	require.Nil(t, GetTruncatedDimensions(request))

	AddTruncatedDimensions(context.Background(), "host")
	require.Nil(t, GetTruncatedDimensions(context.Background()))
}
