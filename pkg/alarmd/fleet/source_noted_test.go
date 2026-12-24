// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package fleet

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// A noted object runs: it is not among the source's withheld groups, which say
// what kept strategies out, and it is in the notes beside them, its strategy a
// sample.
func TestANotedObjectIsInTheNotesAndNotAmongTheWithheld(t *testing.T) {
	facts := NewSourceFacts(time.Unix(1700000000, 0), map[string]int{"ACCEPTED": 2, "CONFIG_NOTED": 1, "CONFIG_REJECTED": 1}, []WithheldObject{
		{StrategyID: "11", Scope: "PLAN", Disposition: "CONFIG_NOTED", Reason: "REALTIME_CHANNEL_ABSENT"},
		{StrategyID: "12", Scope: "PLAN", Disposition: "CONFIG_REJECTED", Reason: "LEVEL_INVALID"},
	})
	if len(facts.Withheld) != 1 || facts.Withheld[0].Disposition != "CONFIG_REJECTED" || facts.Withheld[0].Reason != "LEVEL_INVALID" {
		t.Fatalf("withheld %+v, want only the rejected strategy", facts.Withheld)
	}
	if len(facts.Noted) != 1 || facts.Noted[0].Reason != "REALTIME_CHANNEL_ABSENT" || facts.Noted[0].Count != 1 ||
		len(facts.Noted[0].Samples) != 1 || facts.Noted[0].Samples[0].StrategyID != "11" {
		t.Fatalf("noted %+v, want the noted strategy under its reason", facts.Noted)
	}
	payload, err := json.Marshal(facts)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(payload), `"noted":[{`) {
		t.Fatalf("the published source has no noted groups: %s", payload)
	}
}
