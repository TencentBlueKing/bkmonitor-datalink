// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package realtimecrosscheck

import (
	"testing"
	"time"
)

// A period asked again whose second question never comes - its group let go
// of - is forgotten once it is deferredKept old; a younger one is kept.
func TestAPeriodAskedAgainIsForgottenWhenItsSecondQuestionNeverComes(t *testing.T) {
	crosscheck := New(nil, nil)
	old := deferredPeriod{group: "qg-1", periodStart: 1000}
	young := deferredPeriod{group: "qg-2", periodStart: 1000 + int64(deferredKept/time.Second)}
	crosscheck.deferred[old], crosscheck.deferred[young] = struct{}{}, struct{}{}
	now := time.Unix(young.periodStart+30, 0)
	if crosscheck.takeDeferred(deferredPeriod{group: "qg-3", periodStart: 5}, now) {
		t.Fatal("a period never asked again read as asked again")
	}
	if _, kept := crosscheck.deferred[old]; kept {
		t.Fatal("a period deferredKept old is still remembered")
	}
	if _, kept := crosscheck.deferred[young]; !kept {
		t.Fatal("a younger period was forgotten")
	}
	if !crosscheck.takeDeferred(young, now) || len(crosscheck.deferred) != 0 {
		t.Fatalf("taking the younger period: %d left, want it taken", len(crosscheck.deferred))
	}
}
