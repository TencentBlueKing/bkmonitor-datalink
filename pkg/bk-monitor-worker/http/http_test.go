// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package http

import (
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/internal/alarm/sourcepush"
)

func TestWebEventRoutes(t *testing.T) {
	web := NewHTTPService(&sourcepush.Receiver{})
	for _, tc := range []struct {
		method, path string
		status       int
	}{
		{"POST", "/event/plugin_12", 503},
		{"POST", "/event/plugin_12/", 503},
		{"GET", "/event/plugin_12", 404},
		{"POST", "/event/", 404},
		{"POST", "/event/plugin_12/extra", 404},
		{"POST", "/bmw/event/plugin_12/", 404},
	} {
		resp := httptest.NewRecorder()
		web.ServeHTTP(resp, httptest.NewRequest(tc.method, tc.path, nil))
		require.Equal(t, tc.status, resp.Code, tc.path)
		if tc.status == 503 {
			require.NotEmpty(t, resp.Header().Get("X-Request-ID"))
		}
	}
}
