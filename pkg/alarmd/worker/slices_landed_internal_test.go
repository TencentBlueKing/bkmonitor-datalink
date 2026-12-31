// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2025 Tencent. All rights reserved.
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

// A Slot completes once every slice of its tree landed: with one left it
// fails and names how many, however it came to its end. A Slot read whole has
// none to leave.
func TestASlotWithASliceLeftUnreadDoesNotComplete(t *testing.T) {
	tree, err := inputslice.New([]string{"host"}, 3, "")
	if err != nil {
		t.Fatal(err)
	}
	reading := &sliceReading{tree: tree, dimensions: []string{"host"}}
	stream := &streamedExecution{slotStream: &slotStream{slices: reading}}
	leaves := tree.Pending()
	for index, leaf := range leaves {
		if err := stream.everySliceLanded(); err == nil {
			t.Fatalf("%d of %d slices landed and the Slot completes", index, len(leaves))
		}
		if last := reading.landSliceRead(&stream.slice, leaf); last != (index == len(leaves)-1) {
			t.Fatalf("slice %d of %d landed: last %t", index+1, len(leaves), last)
		}
	}
	if err := stream.everySliceLanded(); err != nil {
		t.Fatalf("every slice landed: %v", err)
	}
	reading.tree = nil
	if err := stream.everySliceLanded(); err != nil {
		t.Fatalf("a Slot read whole: %v", err)
	}
}
