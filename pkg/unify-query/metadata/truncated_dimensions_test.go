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

// 并发的子查询往同一处记，同名只留一个，不改变 Status；另一个输出、另一个请求各记各的。
func TestTruncatedDimensions(t *testing.T) {
	InitMetadata()
	request := WithQueryMetadata(InitHashID(context.Background()))
	first, second := WithStatusScope(WithNamedOutputScope(request, 0), 0), WithStatusScope(WithNamedOutputScope(request, 1), 1)
	var wait sync.WaitGroup
	begin := make(chan struct{})
	for _, dimension := range []string{"a", "b", "c", "d", "e", "f", "g", "h"} {
		wait.Add(1)
		go func() {
			defer wait.Done()
			<-begin
			AddTruncatedDimensions(first, dimension, "same")
			AddTruncatedDimensions(second, "path")
		}()
	}
	close(begin)
	wait.Wait()
	require.Equal(t, []string{"a", "b", "c", "d", "e", "f", "g", "h", "same"}, GetTruncatedDimensions(first))
	require.Equal(t, []string{"path"}, GetTruncatedDimensions(second))
	require.Nil(t, GetTruncatedDimensions(request))
	require.Nil(t, GetStatus(first))

	AddTruncatedDimensions(request, "host")
	require.Equal(t, []string{"host"}, GetTruncatedDimensions(request))
	require.Nil(t, GetTruncatedDimensions(InitHashID(context.Background())))
}
