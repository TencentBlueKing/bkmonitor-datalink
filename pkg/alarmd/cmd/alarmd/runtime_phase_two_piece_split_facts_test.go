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
	"reflect"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/controlplane"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/fleet"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
)

// The source facts the Leader publishes keep each realtime Query Group's last split, round after round, with when it
// was made (016 B9 section 11, 3c): a round that splits one group again replaces its earlier split, and a round that
// splits none keeps them all.
func TestTheLeadersSourceFactsKeepEachRealtimeGroupsLastSplit(t *testing.T) {
	clock := time.Unix(1_700_000_000, 0).UTC()
	bundle := &phaseTwoWorkerBundle{dependencies: phaseTwoWorkerBundleDependencies{Now: func() time.Time { return clock }}}
	composition := controlplane.ComposeCatalog(controlplane.Catalog{})
	round := func(splits ...controlplane.RealtimePieceSplit) []fleet.RealtimePieceSplitFacts {
		t.Helper()
		bundle.mu.Lock()
		bundle.noteControlRoundLocked(phaseTwoControlRefreshResult{Status: phaseTwoControlHealthy, Composition: &composition,
			PieceSplits: splits})
		bundle.mu.Unlock()
		facts := bundle.sourceFleetFacts()
		if facts == nil {
			t.Fatal("no source facts after a composed round")
		}
		return facts.PieceSplits
	}
	first := clock
	round(controlplane.RealtimePieceSplit{QueryGroup: "qg-a", From: 1, To: 4, Reason: controlplane.RealtimePieceSplitObserved},
		controlplane.RealtimePieceSplit{QueryGroup: "qg-b", From: 1, To: 2, Reason: controlplane.RealtimePieceSplitObserved})
	clock = clock.Add(10 * time.Minute)
	round(controlplane.RealtimePieceSplit{QueryGroup: "qg-a", From: 4, To: 8, Reason: controlplane.RealtimePieceSplitNMaxZero})
	clock = clock.Add(10 * time.Minute)
	got := round()
	want := []fleet.RealtimePieceSplitFacts{
		{QueryGroup: "qg-a", From: 4, To: 8, Reason: controlplane.RealtimePieceSplitNMaxZero, At: first.Add(10 * time.Minute)},
		{QueryGroup: "qg-b", From: 1, To: 2, Reason: controlplane.RealtimePieceSplitObserved, At: first},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("the source facts' splits %+v, want %+v", got, want)
	}
}

// The control round hands on the splits its publication made, for the source facts to keep (016 B9 section 11, 3c).
func TestTheControlRoundHandsOnItsPublicationsSplits(t *testing.T) {
	publication := controlplane.SnapshotPublicationRef{SnapshotRevision: "snapshot-1", PublicationEpoch: 1}
	splits := []controlplane.RealtimePieceSplit{{QueryGroup: "qg-a", From: 1, To: 4, Reason: controlplane.RealtimePieceSplitObserved}}
	reconciler := &fakeSourceReconciler{results: []controlplane.SourceRefreshResult{
		{Status: controlplane.SourceRefreshPublished, Observation: "observation-1", Publication: publication, Latest: publication,
			PieceSplits: splits},
	}}
	repository := &fakeProductionCatalogRepository{activationErr: controlplane.ErrActivationUnavailable,
		snapshot: controlplane.PublishedSnapshot{Publication: publication, QueryGroups: []controlplane.QueryGroup{{Identity: "query-group-1"}}}}
	activator := &fakeInitialScheduleActivator{state: controlplane.ActivationState{RecordRevision: 1, Current: publication}}
	var observations []observability.Observation
	control, _ := newProductionControlWithRecorder(t, reconciler, repository, activator, &observations)
	result, err := control.Refresh(context.Background())
	if err != nil {
		t.Fatalf("Refresh() error = %v", err)
	}
	if !reflect.DeepEqual(result.PieceSplits, splits) {
		t.Fatalf("the round's splits %+v, want %+v", result.PieceSplits, splits)
	}
}
