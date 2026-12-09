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
	"math"
	"strconv"
	"testing"
)

// A distinct count counts a key once however often it comes: five keys given three times each are five, read off
// the registers left empty, and a hundred thousand are within three standard errors, 10% (016 B9 section 4).
func TestADistinctCountCountsEachKeyOnceWithinItsError(t *testing.T) {
	var few distinctCount
	for round := 0; round < 3; round++ {
		for _, key := range []string{"a", "b", "c", "d", "e"} {
			few.add(key)
		}
	}
	if got := few.estimate(); got != 5 {
		t.Fatalf("five keys three times each: %d, want 5", got)
	}
	var many distinctCount
	const keys = 100_000
	for index := 0; index < keys; index++ {
		many.add(strconv.Itoa(index))
	}
	if got := float64(many.estimate()); math.Abs(got-keys)/keys > 0.10 {
		t.Fatalf("a hundred thousand keys: %.0f, want within 10%%", got)
	}
}
