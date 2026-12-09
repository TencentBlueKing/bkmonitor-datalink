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
	"context"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/controlplane"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
)

// The Control Leader writes each realtime Query Group a successful publication split into more pieces as a line of its
// own - the group, the pieces it had and has, and why - and counts it by why (016 B9 section 11, 3c): a split is not
// joined back, so the line is what says later why a group has the pieces it has. A round with no split writes none.
func TestTheControlLeaderWritesEachPieceSplitAndCountsItByReason(t *testing.T) {
	publication := controlplane.SnapshotPublicationRef{SnapshotRevision: "snapshot-1", PublicationEpoch: 1}
	splits := []controlplane.RealtimePieceSplit{
		{QueryGroup: "qg-a", From: 1, To: 4, Reason: controlplane.RealtimePieceSplitObserved},
		{QueryGroup: "qg-b", From: 4, To: 8, Reason: controlplane.RealtimePieceSplitNMaxZero},
	}
	reconciler := &fakeSourceReconciler{results: []controlplane.SourceRefreshResult{
		{Status: controlplane.SourceRefreshPublished, Observation: "observation-1", Publication: publication, Latest: publication,
			PieceSplits: splits},
		{Status: controlplane.SourceRefreshUnchanged, Observation: "observation-2", Publication: publication, Latest: publication},
	}}
	repository := &fakeProductionCatalogRepository{activationErr: controlplane.ErrActivationUnavailable,
		snapshot: controlplane.PublishedSnapshot{Publication: publication, QueryGroups: []controlplane.QueryGroup{{Identity: "query-group-1"}}}}
	activator := &fakeInitialScheduleActivator{state: controlplane.ActivationState{RecordRevision: 1, Current: publication}}
	var observations []observability.Observation
	control, recorder := newProductionControlWithRecorder(t, reconciler, repository, activator, &observations)
	lines := func() []observability.RealtimePieceSplitFacts {
		var found []observability.RealtimePieceSplitFacts
		for _, observation := range observations {
			if observation.Stage == observability.StageRealtimePieceSplit && observation.RealtimePieceSplit != nil {
				found = append(found, *observation.RealtimePieceSplit)
			}
		}
		return found
	}
	for round := 0; round < 2; round++ {
		if _, err := control.Refresh(context.Background()); err != nil {
			t.Fatalf("Refresh() error = %v", err)
		}
	}
	want := []observability.RealtimePieceSplitFacts{
		{QueryGroup: "qg-a", From: 1, To: 4, Reason: controlplane.RealtimePieceSplitObserved},
		{QueryGroup: "qg-b", From: 4, To: 8, Reason: controlplane.RealtimePieceSplitNMaxZero},
	}
	if got := lines(); len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("split lines %+v, want %+v, one a split and none from the round without", got, want)
	}
	for _, reason := range controlplane.RealtimePieceSplitReasons() {
		if got := counterValue(t, recorder, "alarmd_realtime_piece_splits_total", map[string]string{"reason": reason}); got != 1 {
			t.Errorf("alarmd_realtime_piece_splits_total{reason=%q} = %v, want 1", reason, got)
		}
	}
}
