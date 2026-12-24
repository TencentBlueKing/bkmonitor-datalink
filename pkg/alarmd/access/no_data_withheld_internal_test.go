// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package access

import (
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// A provider's completion saying why its Plan withholds no-data is trusted
// only with a reason of the closed set: a word minted elsewhere is refused,
// not handed to a worker that would read it as one it knows.
func TestACompletionWithholdingNoDataIsTrustedOnlyWithAKnownReason(t *testing.T) {
	completion := execution.ProviderCompletion{Ref: "ref", PhysicalQuery: "digest", Completeness: execution.CompletenessFull,
		DataState: execution.DataStateEmpty}
	if !trustedProviderCompletion("digest", completion) {
		t.Fatal("fixture: the plain completion is not trusted")
	}
	for _, reason := range execution.NoDataWithheldReasons() {
		completion.RouteFacts.NoDataWithheld = reason
		if !trustedProviderCompletion("digest", completion) {
			t.Fatalf("a completion withholding no-data as %q is refused", reason)
		}
	}
	completion.RouteFacts.NoDataWithheld = "channel_pending"
	if trustedProviderCompletion("digest", completion) {
		t.Fatal("a completion withholding no-data for a reason of no closed set is trusted")
	}
}
