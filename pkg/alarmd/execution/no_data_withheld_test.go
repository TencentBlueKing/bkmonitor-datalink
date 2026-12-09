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

// A route that withholds no Plan's no-data encodes as every route did before
// the field: without it. One that does names its reason.
func TestARouteWithholdingNoNoDataEncodesWithoutTheField(t *testing.T) {
	plain, err := json.Marshal(execution.ProviderRouteFacts{ProviderRouteRef: "uq-route-v1"})
	if err != nil {
		t.Fatal(err)
	}
	if string(plain) != `{"ProviderRouteRef":"uq-route-v1","ResultTableIDs":null,"Attempts":null,"Status":null}` {
		t.Fatalf("a route withholding nothing encodes %s", plain)
	}
	withheld, err := json.Marshal(execution.ProviderRouteFacts{NoDataWithheld: execution.NoDataWithheldRealtimeChannelPending})
	if err != nil || !strings.Contains(string(withheld), `"NoDataWithheld":"realtime_channel_pending"`) {
		t.Fatalf("a withholding route encodes %s (%v)", withheld, err)
	}
}
