// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package scheduler

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/ownership"
)

// A source whose own fenced write the owner fence refused - the read hold's freeze, refused as a moved content scope
// or a stale owner - tells the local check as a refused begin does, at the Runner's clock, so the next attempt asks
// the store and the store's answer refreshes the lease; a source that failed for any other reason tells it nothing.
// The round is the ownership rejection either way it is refused.
func TestASourceWriteTheFenceRefusedTellsTheLocalCheck(t *testing.T) {
	for _, cell := range []struct {
		err  error
		told int
	}{
		{fmt.Errorf("read hold: %w", ownership.ErrContentScopeMoved), 1},
		{fmt.Errorf("read hold: %w", ownership.ErrStaleFence), 1},
		{errors.New("fixture: catalog unavailable"), 0},
	} {
		clock := newMutableClock(time.Unix(200, 0))
		slot := frozenSlot("query-group-1")
		flights, err := NewFlightCoordinatorWithRecovery(testRecoveryLimits(), clock.Now)
		if err != nil {
			t.Fatal(err)
		}
		session := &countingSession{fakeSession: &fakeSession{fence: slot.Dispatch.OwnerFence}}
		runner, err := NewRunner("query-group-1", session, &fakeSlotSource{slot: slot, err: cell.err}, &failingExecutor{}, flights, clock.Now)
		if err != nil {
			t.Fatal(err)
		}
		local := &scriptedLocal{reason: ownership.LocalCheckPass, fence: slot.Dispatch.OwnerFence}
		runner.WithLocalOwnership(local, func(string, string) {})
		_, _, _ = runner.RunOne(context.Background())
		if len(local.refused) != cell.told || (cell.told == 1 && !local.refused[0].Equal(clock.Now())) {
			t.Fatalf("%v: the local check was told %v, want %d at %v", cell.err, local.refused, cell.told, clock.Now())
		}
	}
}
