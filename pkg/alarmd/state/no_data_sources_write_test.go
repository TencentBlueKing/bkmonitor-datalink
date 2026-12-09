// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package state

import (
	"context"
	"reflect"
	"sort"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// sourcesStatement is a piece's statement from its sources over its own record read at revision expected and version
// loaded: memory whole, written at the version after.
func sourcesStatement(t *testing.T, expected uint64, loaded execution.ApplyVersion, memory ...execution.NoDataGroupMemory,
) execution.PlanNoDataMutation {
	t.Helper()
	written := applyVersion()
	written.EvaluationTime += 60
	return noDataMutationFrom(t, execution.PlanNoDataMemoryUpdate{DerivedFrom: execution.NoDataRepresentationSources,
		LoadedApplyVersion: loaded, Identity: noDataIdentityV2(), ExpectedMarkerRevision: expected, ApplyVersion: written,
		ScheduleRevision: "plan-r1", RosterVersion: "TARGET_STATIC/1", PresentAsOf: noDataPresentAsOf + 60, Memory: memory})
}

func storedGroupKeys(t *testing.T, store *ExecutionStore) []string {
	t.Helper()
	snapshot := loadOneNoDataMemory(t, store)
	keys := make([]string, 0, len(snapshot.Groups))
	for _, group := range snapshot.Groups {
		keys = append(keys, group.GroupKey)
	}
	sort.Strings(keys)
	return keys
}

// A piece's statement from its sources replaces its own older record whole, at the revision it read, and leaves no
// group of the older record (016 B9 6.1, item 3); one whose record moved since is a conflict and writes nothing; one
// derived from no record still meets the older record as a conflict.
func TestAStatementFromAPiecesSourcesReplacesItsOwnOlderRecordWhole(t *testing.T) {
	backend := &casMemoryBackend{values: make(map[string][]byte)}
	store := generationStore(t, backend)
	ctx := context.Background()
	write := func(mutation execution.PlanNoDataMutation) execution.NoDataApplyItemResult {
		t.Helper()
		applied, err := store.ApplyNoData(ctx, execution.NoDataApplyRequest{Retention: planRetention(retentionEvery(5, time.Minute)),
			Contract: frozenRef(), Items: []execution.PlanNoDataMutation{mutation}})
		if err != nil {
			t.Fatal(err)
		}
		return applied.Items[0]
	}
	old := []execution.NoDataGroupMemory{{GroupKey: "old-a", LastSeen: 700, FirstAbsent: 940}, {GroupKey: "old-b", LastSeen: noDataPresentAsOf}}
	if got := write(noDataMutationV2(t, 0, old...)); got.Status != execution.NoDataApplied {
		t.Fatalf("the older record: %+v", got)
	}
	source := execution.NoDataGroupMemory{GroupKey: "source-c", LastSeen: 880, FirstAbsent: 940}

	moved := sourcesStatement(t, 2, applyVersion(), source)
	if got := write(moved); got.Status != execution.NoDataConflict {
		t.Fatalf("expecting revision 2 of a record at 1: %+v, want a conflict", got)
	}
	if got := write(sourcesStatement(t, 1, applyVersion(), source)); got.Status != execution.NoDataApplied {
		t.Fatalf("expecting the revision read: %+v, want applied", got)
	}
	if keys := storedGroupKeys(t, store); !reflect.DeepEqual(keys, []string{"source-c"}) {
		t.Fatalf("the record holds %v, want only the sources' group", keys)
	}
	if snapshot := loadOneNoDataMemory(t, store); snapshot.MarkerRevision != 2 || snapshot.PresentAsOf != noDataPresentAsOf+60 {
		t.Fatalf("the record is at revision %d, present as of %d; want 2 and the statement's", snapshot.MarkerRevision, snapshot.PresentAsOf)
	}
	later := applyVersion()
	later.EvaluationTime += 120
	fresh := noDataMutationFrom(t, execution.PlanNoDataMemoryUpdate{DerivedFrom: execution.NoDataRepresentationNone,
		Identity: noDataIdentityV2(), ApplyVersion: later, ScheduleRevision: "plan-r1", RosterVersion: "TARGET_STATIC/1",
		PresentAsOf: noDataPresentAsOf + 120, Memory: []execution.NoDataGroupMemory{source}})
	if got := write(fresh); got.Status != execution.NoDataConflict {
		t.Fatalf("a statement from no record over the record: %+v, want a conflict as ever", got)
	}
}

// A statement from a piece's sources names the record it replaces: without the version read or the revision
// expected, it is refused before it reaches a store.
func TestAStatementFromAPiecesSourcesNamesTheRecordItReplaces(t *testing.T) {
	for name, update := range map[string]execution.PlanNoDataMemoryUpdate{
		"no version":  {LoadedApplyVersion: execution.ApplyVersion{}, ExpectedMarkerRevision: 1},
		"no revision": {LoadedApplyVersion: applyVersion(), ExpectedMarkerRevision: 0},
	} {
		update.DerivedFrom, update.Identity, update.ApplyVersion = execution.NoDataRepresentationSources, noDataIdentityV2(), applyVersion()
		update.ScheduleRevision, update.RosterVersion, update.PresentAsOf = "plan-r1", "TARGET_STATIC/1", noDataPresentAsOf
		if _, err := execution.BuildPlanNoDataMutation(update); err == nil {
			t.Errorf("%s: built, want refused", name)
		}
	}
}
