// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package controlplane_test

import (
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/controlplane"
)

// A table being taken off its channel - its record's phase Detaching, its applied items cleared, as the strategy cache's
// publisher withdraws a table - has no channel to read: its REAL_TIME items are polled as REALTIME_CHANNEL_ABSENT, as a
// table with no record is, however long past their strategies' update. Not pending and then missing, which says a
// channel that stays has failed to apply them; and not read in process off a record still naming them applied.
func TestARealtimeItemOfATableBeingDetachedIsPolledAsItsChannelAbsent(t *testing.T) {
	strategy := defaultRealtimeStrategy(1001)
	detaching := func(items ...controlplane.RealtimeItemRef) map[controlplane.RealtimeChannelKey]controlplane.RealtimeChannel {
		channels := appliedChannel(items...)
		for key, channel := range channels {
			channel.Phase = "Detaching"
			channels[key] = channel
		}
		return channels
	}
	missing := time.Unix(1700000000, 0).Add(controlplane.RealtimeChannelMissingAfter).UTC()
	for _, cell := range []struct {
		name     string
		channels map[controlplane.RealtimeChannelKey]controlplane.RealtimeChannel
		now      time.Time
	}{
		{"its items cleared", detaching(), realtimeNow},
		{"its items cleared, past the time they would be missing", detaching(), missing},
		{"its items still named", detaching(strategy.ref()), realtimeNow},
	} {
		catalog := buildRealtimeCatalog(t, routed(controlplane.RealtimeInput{Admission: admitted(), Channels: cell.channels}), cell.now, strategy)
		if notes := realtimeNotes(catalog); len(notes) != 1 || notes[controlplane.ReasonRealtimeChannelAbsent] != 1 {
			t.Errorf("%s: notes %v, want one %s", cell.name, notes, controlplane.ReasonRealtimeChannelAbsent)
		}
	}
}
