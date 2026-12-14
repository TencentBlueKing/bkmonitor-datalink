// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package controlplane

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// realtimeShapeCasesSHA256 is the digest of the realtime shape cases both sides read (016 B12 section 6): the
// channel publisher's collection pins the same one. A change to the cases changes B12, this digest and the
// publisher's in one change.
const realtimeShapeCasesSHA256 = "5ac363d6e71761359a4d977e79dc6f50f79ece440e4313e4ef6146f906ac93f3"

// Each shared realtime shape case - an item of a strategy document, with the reason and detail the static rules give
// it, or none where it is read in process (016 B12 section 3) - is judged by the realtime candidate as the case says:
// the expectation is the contract's, not this build's.
func TestEachSharedRealtimeShapeCaseIsJudgedAsTheContractSays(t *testing.T) {
	raw, err := os.ReadFile("testdata/realtime_shape_cases.json")
	if err != nil {
		t.Fatal(err)
	}
	if sum := sha256.Sum256(raw); hex.EncodeToString(sum[:]) != realtimeShapeCasesSHA256 {
		t.Fatalf("the shared cases digest to %x, pinned %s: change B12 and both sides' digests with them", sum, realtimeShapeCasesSHA256)
	}
	var shared struct {
		Strategy struct {
			ID     int64  `json:"id"`
			Tenant string `json:"bk_tenant_id"`
		} `json:"strategy"`
		Cases []struct {
			Name   string          `json:"name"`
			Item   json.RawMessage `json:"item"`
			Expect []string        `json:"expect"`
		} `json:"cases"`
	}
	if err := json.Unmarshal(raw, &shared); err != nil {
		t.Fatal(err)
	}
	if len(shared.Cases) == 0 {
		t.Fatal("no shared case")
	}
	source := SourceStrategy{SourceID: fmt.Sprint(shared.Strategy.ID),
		Document: json.RawMessage(fmt.Sprintf(`{"id":%d,"update_time":1700000000}`, shared.Strategy.ID)),
		Identity: SourceIdentity{TenantID: shared.Strategy.Tenant, BusinessID: "2", SpaceScope: "bkcc__2"}}
	for _, shape := range shared.Cases {
		t.Run(shape.Name, func(t *testing.T) {
			var item legacyItem
			if err := json.Unmarshal(shape.Item, &item); err != nil {
				t.Fatalf("the case's item does not decode: %v", err)
			}
			// The static rules read the item alone; the polled Plan is only what an item read in process is built on,
			// a minute's schedule as the polled compile gives a REAL_TIME item of a minute.
			polled := FrozenPlan{ScheduleSpec: execution.ScheduleSpec{EvaluationIntervalSeconds: 60, Timezone: "Asia/Shanghai"}}
			candidate, err := compileRealtimeCandidate(source, item, polled, time.Unix(1700000000, 0).UTC())
			if err != nil {
				t.Fatal(err)
			}
			if candidate == nil {
				t.Fatal("not read as a REAL_TIME item")
			}
			var got []string
			if candidate.reason != "" {
				got = []string{candidate.reason, candidate.detail}
			}
			if !slices.Equal(got, shape.Expect) {
				t.Fatalf("judged %q, the contract says %q", got, shape.Expect)
			}
		})
	}
}
