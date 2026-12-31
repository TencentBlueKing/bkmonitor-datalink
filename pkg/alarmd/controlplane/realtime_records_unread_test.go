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
	"context"
	"reflect"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/controlplane"
)

// notesOf are the details of the latest round's notes for reason.
func (rig *noneReadyRig) notesOf(reason string) []string {
	rig.t.Helper()
	audit, err := rig.repository.LoadLatestAudit(rig.ctx)
	if err != nil {
		rig.t.Fatal(err)
	}
	var details []string
	for _, disposition := range audit.Dispositions {
		if disposition.Reason == reason {
			details = append(details, disposition.Detail)
		}
	}
	return details
}

// A Leader whose first rounds cannot read the channel records publishes what was published: that they are not read says
// nothing of what they hold. Its rounds that read them find nothing to change, and records that are gone - read, and
// none - have the item polled as before.
func TestANewLeaderNotYetReadingTheChannelRecordsKeepsWhatWasPublished(t *testing.T) {
	rig := newNoneReadyRig(t)
	rig.admission = controlplane.RealtimeInputAdmission{Admitted: true, Known: true, BasereportAdmitted: true}
	groups, _ := rig.settled(rig.reconciler)
	if !readInProcess(groups) {
		t.Fatal("fixture: polled, want it read in process")
	}
	next := rig.nextLeader()
	records := rig.input
	configure := func(edit func(*controlplane.RealtimeInput)) {
		if err := next.ConfigureRealtimeInput(func(ctx context.Context) controlplane.RealtimeInput {
			input := records(ctx)
			input.Admission = rig.admission
			edit(&input)
			return input
		}); err != nil {
			t.Fatal(err)
		}
	}
	unread := func(input *controlplane.RealtimeInput) { input.Channels, input.ChannelsUnread = nil, true }
	for _, step := range []struct {
		name      string
		admission controlplane.RealtimeInputAdmission
		edit      func(*controlplane.RealtimeInput)
	}{
		{"the records not read", rig.admission, unread},
		{"nor a worker ready", controlplane.RealtimeInputAdmission{}, unread},
		{"the records read", rig.admission, func(*controlplane.RealtimeInput) {}},
	} {
		rig.admission = step.admission
		configure(step.edit)
		if kept, published := rig.settled(next); published != 0 || !reflect.DeepEqual(kept, groups) {
			t.Fatalf("%s: %d publications, read in process %t; want the Query Groups as they were", step.name, published, readInProcess(kept))
		}
	}
	configure(func(input *controlplane.RealtimeInput) { input.Channels = nil })
	if gone, published := rig.settled(next); readInProcess(gone) || published != 1 {
		t.Fatalf("the records gone: read in process %t after %d publications, want it polled after one", readInProcess(gone), published)
	}
	// Published polled, an item stays so while they are not read, and says what it waits for.
	next = rig.nextLeader()
	configure(unread)
	if polled, _ := rig.settled(next); readInProcess(polled) {
		t.Fatal("published polled, the records not read: read in process")
	}
	if got := rig.notesOf(controlplane.ReasonRealtimeChannelAbsent); !reflect.DeepEqual(got, []string{"the channel records are not read yet"}) {
		t.Fatalf("it says %q, want that the records are not read yet", got)
	}
}
