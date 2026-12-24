// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package execution_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// A route with no event written early encodes as it did before there were
// any (016 B5 section 3).
func TestARouteWithNoEarlyEventEncodesWithoutThem(t *testing.T) {
	plain, err := json.Marshal(execution.ProviderRouteFacts{ProviderRouteRef: "uq-route-v1"})
	if err != nil || strings.Contains(string(plain), "EarlyEvents") {
		t.Fatalf("a route with no early event encodes %s (%v)", plain, err)
	}
	early, err := json.Marshal(execution.ProviderRouteFacts{EarlyEvents: map[string]execution.EarlyEventFact{"r": {EventID: "e", SamePoint: true}}})
	if err != nil || !strings.Contains(string(early), `"EarlyEvents":{"r":{"EventID":"e","SamePoint":true}}`) {
		t.Fatalf("a route with an early event encodes %s (%v)", early, err)
	}
}
