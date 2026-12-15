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
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/controlplane"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/fleet"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/metric"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/saltswitch"
)

// The source facts the Leader publishes name each table whose salt switchover its last read held open past an hour,
// and each record that read refused (016 section 5.7), each list at most fleet.MaxSaltSwitchoverTables long with the
// rest counted: a switchover whose to is never written has every polled Plan of its table skipped, and this is where
// one read tells it. A round that read none keeps what the last said; one that read the hash empty clears them.
func TestTheLeadersSourceFactsNameTheSwitchoversOpenPastAnHourAndTheRecordsRefused(t *testing.T) {
	clock := time.Unix(1_700_000_000, 0).UTC()
	bundle := &phaseTwoWorkerBundle{dependencies: phaseTwoWorkerBundleDependencies{Now: func() time.Time { return clock }}}
	composition := controlplane.ComposeCatalog(controlplane.Catalog{})
	round := func(health *saltswitch.Health) *fleet.SourceFacts {
		t.Helper()
		bundle.mu.Lock()
		bundle.noteControlRoundLocked(phaseTwoControlRefreshResult{Status: phaseTwoControlHealthy, Composition: &composition,
			SaltSwitchovers: health})
		bundle.mu.Unlock()
		facts := bundle.sourceFleetFacts()
		if facts == nil {
			t.Fatal("no source facts after a composed round")
		}
		return facts
	}
	open := make([]saltswitch.Open, 0, fleet.MaxSaltSwitchoverTables+1)
	for index := range fleet.MaxSaltSwitchoverTables + 1 {
		open = append(open, saltswitch.Open{Table: fmt.Sprintf("tenant|system.t%03d", index), Kind: "enable", From: 1_699_990_000})
	}
	readAt := clock.Add(-30 * time.Second)
	facts := round(&saltswitch.Health{OpenLong: open, Malformed: []string{"system.load", "tenant|system.net"},
		ReadAt: readAt, LastRead: saltswitch.ReadFailed})
	if facts.SaltSwitchoversReadAt == nil || !facts.SaltSwitchoversReadAt.Equal(readAt) || facts.SaltSwitchoversLastRead != saltswitch.ReadFailed {
		t.Fatalf("read at %v, latest %q; want %v and failed: the lists' age said beside them", facts.SaltSwitchoversReadAt,
			facts.SaltSwitchoversLastRead, readAt)
	}
	if len(facts.SaltSwitchoversOpenLong) != fleet.MaxSaltSwitchoverTables || facts.SaltSwitchoversOpenLongOmitted != 1 ||
		facts.SaltSwitchoversOpenLong[0] != (fleet.SaltSwitchoverOpenFacts{Table: "tenant|system.t000", Kind: "enable", From: 1_699_990_000}) {
		t.Fatalf("open past an hour %d listed, %d omitted, first %+v; want %d listed and 1 omitted, the first table first",
			len(facts.SaltSwitchoversOpenLong), facts.SaltSwitchoversOpenLongOmitted, facts.SaltSwitchoversOpenLong, fleet.MaxSaltSwitchoverTables)
	}
	if !reflect.DeepEqual(facts.SaltSwitchoversMalformed, []string{"system.load", "tenant|system.net"}) || facts.SaltSwitchoversMalformedOmitted != 0 {
		t.Fatalf("records refused %v (%d omitted), want both fields", facts.SaltSwitchoversMalformed, facts.SaltSwitchoversMalformedOmitted)
	}
	if kept := round(nil); len(kept.SaltSwitchoversOpenLong) != fleet.MaxSaltSwitchoverTables || len(kept.SaltSwitchoversMalformed) != 2 {
		t.Fatalf("a round that read none: %d open, %d refused; want the last read's kept", len(kept.SaltSwitchoversOpenLong),
			len(kept.SaltSwitchoversMalformed))
	}
	if cleared := round(&saltswitch.Health{}); cleared.SaltSwitchoversOpenLong != nil || cleared.SaltSwitchoversOpenLongOmitted != 0 ||
		cleared.SaltSwitchoversMalformed != nil || cleared.SaltSwitchoversReadAt != nil || cleared.SaltSwitchoversLastRead != "" {
		t.Fatalf("a read with none: %+v %d %v; want nothing named", cleared.SaltSwitchoversOpenLong,
			cleared.SaltSwitchoversOpenLongOmitted, cleared.SaltSwitchoversMalformed)
	}
}

// The control round reads the switchovers its Leader holds, once a round, and hands on what they said for the source
// facts to name (016 section 5.7); a control without them reads none.
func TestTheControlRoundHandsOnTheSwitchoversItsLeaderRead(t *testing.T) {
	publication := controlplane.SnapshotPublicationRef{SnapshotRevision: "snapshot-1", PublicationEpoch: 1}
	health := saltswitch.Health{OpenLong: []saltswitch.Open{{Table: "tenant|system.mem", Kind: "enable", From: 1_699_990_000}},
		Malformed: []string{"tenant|system.net"}}
	for _, cell := range []struct {
		name string
		read func(context.Context, time.Time) saltswitch.Health
		want *saltswitch.Health
	}{
		{name: "read", read: func(context.Context, time.Time) saltswitch.Health { return health }, want: &health},
		{name: "none"},
	} {
		t.Run(cell.name, func(t *testing.T) {
			reconciler := &fakeSourceReconciler{results: []controlplane.SourceRefreshResult{
				{Status: controlplane.SourceRefreshPublished, Observation: "observation-1", Publication: publication, Latest: publication},
			}}
			repository := &fakeProductionCatalogRepository{activationErr: controlplane.ErrActivationUnavailable,
				snapshot: controlplane.PublishedSnapshot{Publication: publication, QueryGroups: []controlplane.QueryGroup{{Identity: "query-group-1"}}}}
			activator := &fakeInitialScheduleActivator{state: controlplane.ActivationState{RecordRevision: 1, Current: publication}}
			control, err := newProductionPhaseTwoControl(productionPhaseTwoControlDependencies{
				Source: fakeStrategySource{}, Planner: fakePrimaryQueryCompiler{}, Reconciler: reconciler,
				Activator: activator, Repository: repository, Schedules: &fakeScheduleProjection{},
				Progress: &fakeProductionProgressReader{}, Recorder: metric.NewRecorder(metric.BuildInfo{}),
				Observer:        observability.ObserverFunc(func(context.Context, observability.Observation) {}),
				SaltSwitchovers: cell.read,
			})
			if err != nil {
				t.Fatal(err)
			}
			result, err := control.Refresh(context.Background())
			if err != nil {
				t.Fatalf("Refresh() error = %v", err)
			}
			if !reflect.DeepEqual(result.SaltSwitchovers, cell.want) {
				t.Fatalf("the round's switchovers %+v, want %+v", result.SaltSwitchovers, cell.want)
			}
		})
	}
}
