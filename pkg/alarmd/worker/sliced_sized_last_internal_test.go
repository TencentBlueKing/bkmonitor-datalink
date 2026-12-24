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
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/inputslice"
)

// A slice read last for its size (deferForSize) is read after the others, as
// one the provider timed out the Slot before is, and once only; landing, it
// is not counted among the ones read last for a timeout (deferredRead,
// input_slices_deferred): read again with less held beside it, it may fit
// and land whole. One deferred for a timeout still is.
func TestASliceReadLastForItsSizeIsNoSliceDeferredForATimeout(t *testing.T) {
	tree, err := inputslice.NewCut([]string{"host"}, 2, inputslice.FixedCut("host"))
	if err != nil {
		t.Fatal(err)
	}
	pending := tree.Pending()
	sized, timedOut := pending[0], pending[1]
	reading := &sliceReading{tree: tree, deferred: map[string]bool{timedOut.Slice.Digest(): true}}
	if !reading.deferForSize(sized) || reading.deferForSize(sized) {
		t.Fatal("a slice let go for its size was not read last once, and once only")
	}
	if reading.deferForSize(timedOut) || reading.deferLeaf(sized) {
		t.Fatal("a slice read last already was put last again")
	}
	order := reading.pending()
	last := map[int]bool{order[len(order)-2].ID: true, order[len(order)-1].ID: true}
	if len(order) != len(pending) || !last[sized.ID] || !last[timedOut.ID] {
		t.Fatalf("slices in the order %v, want %d and %d last", order, sized.ID, timedOut.ID)
	}
	reading.landSliceRead(&sliceRead{}, sized)
	if reading.deferredRead != 0 {
		t.Fatalf("a slice read last for its size landed counted %d deferred for a timeout, want none", reading.deferredRead)
	}
	reading.landSliceRead(&sliceRead{}, timedOut)
	if reading.deferredRead != 1 {
		t.Fatalf("the slice deferred for a timeout landed counted %d, want 1", reading.deferredRead)
	}
}
