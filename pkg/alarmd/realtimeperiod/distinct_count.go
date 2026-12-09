// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package realtimeperiod

import (
	"hash/fnv"
	"math"
	"math/bits"
)

// distinctCountBits is the register index width of a distinctCount: 2^10
// registers, 1 KiB, a standard error near 3.3% (016 B9 section 4).
const distinctCountBits = 10

// distinctCount estimates how many distinct keys it was given, a
// HyperLogLog: what a period refused, counted once a (series, Plan) however
// many of its points came.
type distinctCount struct {
	registers [1 << distinctCountBits]uint8
}

// add counts key: its hash's top bits pick a register, which keeps the
// longest run of leading zeros the rest of a hash it picked has shown.
func (count *distinctCount) add(key string) {
	hash := fnv.New64a()
	_, _ = hash.Write([]byte(key))
	mixed := mix64(hash.Sum64())
	register := mixed >> (64 - distinctCountBits)
	rest := mixed<<distinctCountBits | 1<<(distinctCountBits-1)
	if rank := uint8(bits.LeadingZeros64(rest)) + 1; rank > count.registers[register] {
		count.registers[register] = rank
	}
}

// estimate is how many distinct keys count was given: the harmonic mean of
// its registers, or, while many are still empty, the count their emptiness
// says (linear counting), which is exact for a few keys.
func (count *distinctCount) estimate() uint64 {
	const registers = 1 << distinctCountBits
	alpha := 0.7213 / (1 + 1.079/registers)
	sum, empty := 0.0, 0
	for _, rank := range count.registers {
		sum += math.Ldexp(1, -int(rank))
		if rank == 0 {
			empty++
		}
	}
	estimate := alpha * registers * registers / sum
	if estimate <= 2.5*registers && empty > 0 {
		estimate = registers * math.Log(float64(registers)/float64(empty))
	}
	return uint64(math.Round(estimate))
}

// mix64 is MurmurHash3's 64-bit finalizer: FNV-1a's low bits change little
// between keys that differ at their end, and the register is picked from the
// top ones, so every bit is mixed across all of them first.
func mix64(key uint64) uint64 {
	key ^= key >> 33
	key *= 0xff51afd7ed558ccd
	key ^= key >> 33
	key *= 0xc4ceb9fe1a85ec53
	key ^= key >> 33
	return key
}
