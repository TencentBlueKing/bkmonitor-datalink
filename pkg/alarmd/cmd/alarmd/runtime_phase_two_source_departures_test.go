// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2025 Tencent. All rights reserved.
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

// The Control Leader counts the strategies each round's publication took out by what took them out, and the round's
// lookups of the writer's departure marks by what each came to; a round that returned with neither counts nothing.
func TestTheControlLeaderCountsItsRemovalsAndItsMarkLookups(t *testing.T) {
	publication := controlplane.SnapshotPublicationRef{SnapshotRevision: "snapshot-1", PublicationEpoch: 1}
	reconciler := &fakeSourceReconciler{results: []controlplane.SourceRefreshResult{
		{Status: controlplane.SourceRefreshPublished, Observation: "observation-1", Publication: publication, Latest: publication,
			Removals: []controlplane.StrategyRemoval{
				{StrategyID: "1", Cause: controlplane.RemovalCauseDepartedMark},
				{StrategyID: "2", Cause: controlplane.RemovalCauseGraceExpired},
				{StrategyID: "3", Cause: controlplane.RemovalCauseDepartedMark},
			},
			DepartedMarkLookups: map[string]int{controlplane.DepartedMarkRemoved: 2, controlplane.DepartedMarkNone: 3}},
		{Status: controlplane.SourceRefreshUnchanged, Observation: "observation-1", Publication: publication, Latest: publication,
			DepartedMarkLookups: map[string]int{controlplane.DepartedMarkReadFailed: 1}},
		{Status: controlplane.SourceRefreshUnchanged, Observation: "observation-1", Publication: publication, Latest: publication},
	}}
	repository := &fakeProductionCatalogRepository{activationErr: controlplane.ErrActivationUnavailable,
		snapshot: controlplane.PublishedSnapshot{Publication: publication, QueryGroups: []controlplane.QueryGroup{{Identity: "query-group-1"}}}}
	activator := &fakeInitialScheduleActivator{state: controlplane.ActivationState{RecordRevision: 1, Current: publication}}
	var observations []observability.Observation
	control, recorder := newProductionControlWithRecorder(t, reconciler, repository, activator, &observations)
	for round := 0; round < 3; round++ {
		if _, err := control.Refresh(context.Background()); err != nil {
			t.Fatalf("round %d: Refresh() error = %v", round, err)
		}
	}
	for cause, want := range map[string]float64{controlplane.RemovalCauseDepartedMark: 2, controlplane.RemovalCauseGraceExpired: 1,
		controlplane.RemovalCauseWriterStatement: 0} {
		if got := counterValue(t, recorder, "alarmd_source_strategies_removed_total", map[string]string{"cause": cause}); got != want {
			t.Errorf("alarmd_source_strategies_removed_total{cause=%q} = %v, want %v", cause, got, want)
		}
	}
	for result, want := range map[string]float64{controlplane.DepartedMarkRemoved: 2, controlplane.DepartedMarkNone: 3,
		controlplane.DepartedMarkReadFailed: 1, controlplane.DepartedMarkStale: 0} {
		if got := counterValue(t, recorder, "alarmd_source_departed_mark_lookups_total", map[string]string{"result": result}); got != want {
			t.Errorf("alarmd_source_departed_mark_lookups_total{result=%q} = %v, want %v", result, got, want)
		}
	}
}
