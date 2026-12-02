// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package elasticsearchstore

import (
	"fmt"
	"net/http"
	"testing"

	"linkd/internal/store/storetest"
)

func BenchmarkESNormalizeNewAlert(b *testing.B) {
	router, err := NewStaticRouter("linkd-test")
	if err != nil {
		b.Fatal(err)
	}
	repo, err := New(transportFunc(func(*http.Request) (*http.Response, error) {
		return nil, fmt.Errorf("unexpected http call")
	}), router, DefaultConfig())
	if err != nil {
		b.Fatal(err)
	}
	alert := storetest.Alert("tenant-1", "alert-0001", "event-0001", "fp-0001", "warning")
	b.ReportAllocs()
	for b.Loop() {
		normalized, err := repo.normalizeNewAlert(alert, true)
		if err != nil || normalized.AlertID != alert.AlertID {
			b.Fatalf("normalized=%#v err=%v", normalized, err)
		}
	}
}
