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
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestQueryLimitErrorWrappingAndStatus(t *testing.T) {
	ctx := InitHashID(context.Background())
	base := NewQueryLimitError("max_condition_values", "too many values")
	wrapped := NewMessage(MsgQueryTs, "请求体无效").Error(ctx, base)

	got, ok := IsQueryLimitError(wrapped)
	require.True(t, ok)
	require.Equal(t, CodeQueryLimitExceeded, got.Code)
	require.Equal(t, "max_condition_values", got.Reason)
	require.Equal(t, http.StatusBadRequest, FailureStatus(wrapped))
}
