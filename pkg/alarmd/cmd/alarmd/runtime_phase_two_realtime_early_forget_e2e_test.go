// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package main

import (
	"errors"
	"testing"
)

// The Worker's early judge, bound where its realtime input shows it Slots and lets go of its groups, forgets a group
// let go of: the group's period's Slot, read as a point of the group crossed, is read again when the group, held
// again in the same period, crosses again. Unbound - the judge not stored where the input reaches it - or the
// group's let-go not wired to the input, the Slot read before is kept for a group the Worker held no longer, and the
// group's period as it is held again takes it for its own without reading it (016 B6 section 7b). A count of the
// reads in steady state cannot tell either apart: a group never shown a Slot takes its first read for confirmed.
func TestAnEarlyJudgeReadsAGroupsPeriodAgainOnceTheGroupIsLetGoOfAndHeldAgain(t *testing.T) {
	full := openRealtimeSwitchFull(t, false)
	full.warmPolled(full.onlyGroup())
	group, boundary := full.toRealtime()
	full.realtimeSlot(group, boundary, 10)
	reads := func() float64 {
		return counterValue(t, full.metrics, "alarmd_realtime_early_slot_reads_total", map[string]string{"result": "read"})
	}
	kept := func() float64 {
		return counterValue(t, full.metrics, "alarmd_realtime_early_slot_reads_total", map[string]string{"result": "kept"})
	}
	before := reads() + kept()
	// The period of the Slot at boundary+60, [boundary, boundary+60): a crossing reads its Slot.
	full.reader.Load().point(90, (boundary+10)*1000)
	full.await("the crossing came by its period's Slot", func() bool { return reads()+kept() > before })
	if read := reads(); read != 1 {
		full.diagnose()
		t.Fatalf("the group's first crossing read its period's Slot %v times, want once", read)
	}

	// The lease lost: the group let go of at once.
	full.worker.mu.RLock()
	lifecycle := full.worker.runners[group]
	full.worker.mu.RUnlock()
	if lifecycle == nil {
		full.diagnose()
		t.Fatalf("the Worker runs no %s", group)
	}
	held := full.held()
	full.worker.detachLostQueryGroup(group, lifecycle, errors.New("fixture: lease lost"))
	// Held again in the same period: the Slot at boundary+60 due, the period not yet closed by its watermark.
	full.clock.Store(boundary + 62)
	full.rounds()
	full.slot()
	full.await("the Worker holds the realtime Query Group again", func() bool { return full.held() > held })
	// Nothing between the hold and the point makes the judge keep the group's period: a Slot the input reads now
	// is shown to the judge (SlotContract), which only confirms a period it keeps, and it keeps none of the group
	// once forgotten. So the point's is a read whether or not a Slot is read in between.
	full.reader.Load().point(90, (boundary+40)*1000)
	full.await("the crossing held again came by its period's Slot", func() bool { return reads()+kept() > before+1 })
	if read := reads(); read != 2 {
		full.diagnose()
		t.Fatalf("the period's Slot read %v times (kept %v), want read again for the group held again: the Slot "+
			"read before it was let go is not its", read, kept())
	}
}
