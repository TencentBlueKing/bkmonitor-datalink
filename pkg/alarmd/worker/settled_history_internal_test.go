// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package worker

import (
	"math"
	"testing"
)

// A settled history takes half the Slot's share, a quarter of it where the
// Slot is read in slices, and leaves a quarter of the pool to the other
// Slots; a byte past any of these is not held, and refuses nothing.
func TestASettledHistoryTakesNoMoreThanASlotCanSpare(t *testing.T) {
	const pool = uint64(1 << 20)
	const share = pool / 4 * 3
	for name, test := range map[string]struct {
		slices     *sliceReading
		own, other uint64
		fits       uint64
	}{
		"half the share":                         {nil, 1000, 0, share/2 - 1000},
		"a quarter of it, read in slices":        {&sliceReading{}, 0, 0, share / 4},
		"half of it when it cannot be sliced":    {&sliceReading{unsliceable: true}, 0, 0, share / 2},
		"three quarters of the pool with others": {nil, 1000, pool/4*3 - 5000, 4000},
		"none with the pool that full":           {nil, 0, pool / 4 * 3, 0},
	} {
		co, stream := namedOutputStream(pool, test.own)
		co.reservations.retainedBytes += test.other
		stream.slices = test.slices
		before := co.reservations.retainedBytes
		// In two parts: what is held of a history counts once.
		if first := test.fits / 2; !stream.TakeSettled(first) || !stream.TakeSettled(test.fits-first) {
			t.Errorf("%s: %d bytes were not held", name, test.fits)
		}
		if stream.TakeSettled(1) {
			t.Errorf("%s: a byte past %d was held", name, test.fits)
		}
		if held := co.reservations.retainedBytes - before; held != test.fits || stream.retainedByPhase[retainPhaseInput] != test.own+test.fits {
			t.Errorf("%s: the pool has %d bytes more and the input %d, want %d", name, held, stream.retainedByPhase[retainPhaseInput], test.fits)
		}
		stream.GiveSettled(math.MaxUint64)
		if co.reservations.retainedBytes != before || stream.retainedByPhase[retainPhaseInput] != test.own || stream.settledHeld != 0 {
			t.Errorf("%s: given back, the pool is at %d and the input at %d", name, co.reservations.retainedBytes, stream.retainedByPhase[retainPhaseInput])
		}
		// A group's bound is learned from its Slots' peaks: a history let go
		// is no part of what its series need.
		if stream.phasePeak[retainPhaseInput] != 0 || stream.peakRetained != 0 {
			t.Errorf("%s: a history let go left the Slot's peak at %d, its input's at %d", name, stream.peakRetained, stream.phasePeak[retainPhaseInput])
		}
	}
}
