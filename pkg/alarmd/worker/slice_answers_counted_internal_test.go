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
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/inputslice"
)

// A Slot whose window ends keeps its shape while the slices still out come
// back, each on its own goroutine: how many were answered is read under their
// lock. Only the race detector tells.
func TestTheSlicesAnsweredAreReadWhileOthersComeBack(t *testing.T) {
	tree, err := inputslice.New([]string{"host"}, 2, "host")
	if err != nil {
		t.Fatal(err)
	}
	reading := &sliceReading{tree: tree, now: time.Now}
	back := make(chan struct{})
	go func() {
		defer close(back)
		reading.noteBack(inputslice.Leaf{ID: 1}, execution.QueryExecutionCompletion{}, nil)
	}()
	(&SlotExecutionCoordinator{}).shapeCutShort(reading, slicedReading{}, []string{"host"}, true, &slicedReading{})
	<-back
	if reading.answered != 1 {
		t.Fatalf("%d slices answered, want 1", reading.answered)
	}
}
