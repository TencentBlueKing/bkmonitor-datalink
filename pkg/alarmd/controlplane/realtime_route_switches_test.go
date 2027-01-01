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
	"bytes"
	"context"
	"encoding/json"
	"strconv"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/controlplane"
)

// A REAL_TIME item moved between its in-process and its polled read is counted once, in its direction, on the
// publication that moves it, against the last one the reconciler made in its term: a term's first publication is
// its baseline and counts nothing, a round that loses the publication to another counts nothing and is not what the
// next one compares with, and a round that publishes the same Catalog again counts nothing (016 B7 section 5).
func TestARealtimeItemsSwitchesAreCountedOnThePublicationAgainstTheOneBefore(t *testing.T) {
	ctx := context.Background()
	client := newControlplaneRedis(t)
	document := realThresholdDocuments(t)[1]
	for _, edit := range [][2]string{{`"agg_method":"avg"`, `"agg_method":"REAL_TIME"`}, {`"agg_dimension":["host"]`, `"agg_dimension":[]`}} {
		changed := bytes.Replace(document, []byte(edit[0]), []byte(edit[1]), 1)
		if bytes.Equal(changed, document) {
			t.Fatalf("the edit %q changed nothing: the fixture no longer carries what this test moves", edit[0])
		}
		document = changed
	}
	var decoded struct {
		ID    int64 `json:"id"`
		Items []struct {
			ID       int64  `json:"id"`
			QueryMD5 string `json:"query_md5"`
		} `json:"items"`
	}
	if err := json.Unmarshal(document, &decoded); err != nil || len(decoded.Items) != 1 {
		t.Fatalf("decode the fixture: %v (%d items)", err, len(decoded.Items))
	}
	id := strconv.FormatInt(decoded.ID, 10)
	if err := client.Set(ctx, "bkmonitor.cache.strategy_ids", "["+id+"]", 0).Err(); err != nil {
		t.Fatal(err)
	}
	if err := client.Set(ctx, "bkmonitor.cache.strategy_"+id, string(document), 0).Err(); err != nil {
		t.Fatal(err)
	}
	planner, err := controlplane.NewLegacyPrimaryQueryCompiler("uq-primary-v1", "UTC", testLegacyQueryRuntimeFacts())
	if err != nil {
		t.Fatal(err)
	}
	repository, err := controlplane.NewRedisCatalogRepository(client, "alarmd:control:realtime-switches", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	compiler, semantics := runtimePlanCompiler(t)
	// Another Leader's publication, put between a round's build and its publish when armed: the round loses it.
	raceArmed := false
	reconciler, err := controlplane.NewSourceReconciler(repository, compiler, semantics,
		func(catalog controlplane.Catalog) (controlplane.Catalog, error) {
			if !raceArmed {
				return catalog, nil
			}
			raceArmed = false
			_, _, publishErr := repository.PublishCatalog(ctx, validCatalog(t, 81))
			return catalog, publishErr
		})
	if err != nil {
		t.Fatal(err)
	}
	clock := time.Unix(1_700_000_000, 0)
	if err := reconciler.ConfigureClock(func() time.Time { return clock }); err != nil {
		t.Fatal(err)
	}
	admitted := true
	channel := controlplane.RealtimeChannelKey{Tenant: "tenant-a", ResultTable: "system.cpu"}
	item := controlplane.RealtimeItemRef{StrategyID: decoded.ID, ItemID: decoded.Items[0].ID, QueryMD5: decoded.Items[0].QueryMD5}
	if err := reconciler.ConfigureRealtimeInput(func(context.Context) controlplane.RealtimeInput {
		return routed(controlplane.RealtimeInput{Admission: controlplane.RealtimeInputAdmission{Admitted: admitted, Known: true},
			Channels: map[controlplane.RealtimeChannelKey]controlplane.RealtimeChannel{channel: {Key: channel, Topic: "inner_system_cpu",
				KafkaCluster: "kafka-inner", SchemaVersion: 1, SourceKind: "plugin_flat", Phase: "Ok",
				AppliedItems: []controlplane.RealtimeItemRef{item}, AppliedAt: clock.Add(-time.Hour)}}})
	}); err != nil {
		t.Fatal(err)
	}
	source := newRedisStrategySource(t, client)
	// settle runs rounds until one finds the publication unchanged, and sums what they counted; the items by route are
	// the last round's.
	settle := func(t *testing.T, step string) (switches controlplane.RealtimeRouteSwitches, baselines int) {
		t.Helper()
		for round := 0; round < 6; round++ {
			clock = clock.Add(time.Minute)
			result, err := reconciler.Refresh(ctx, source, planner)
			if err != nil {
				t.Fatalf("%s: Refresh() error = %v", step, err)
			}
			switches.ToRealtime += result.RealtimeSwitches.ToRealtime
			switches.ToPolled += result.RealtimeSwitches.ToPolled
			switches.Realtime, switches.Polled = result.RealtimeSwitches.Realtime, result.RealtimeSwitches.Polled
			if result.RealtimeSwitches.Baseline {
				baselines++
			}
			if result.Status == controlplane.SourceRefreshUnchanged {
				return switches, baselines
			}
		}
		t.Fatalf("%s: no round found the publication unchanged", step)
		return switches, baselines
	}
	for _, step := range []struct {
		name       string
		before     func()
		toRealtime int
		toPolled   int
		baselines  int
		realtime   int
	}{
		{name: "the term's first publication, the item read in process", before: func() {}, baselines: 1, realtime: 1},
		{name: "the gate closed", before: func() { admitted = false }, toPolled: 1},
		{name: "the gate open again", before: func() { admitted = true }, toRealtime: 1, realtime: 1},
		{name: "a new term", before: reconciler.StepDown, baselines: 1, realtime: 1},
		// A follower's tick forgets the term and clears the step-down mark: the next term starts over all the same.
		{name: "a term forgotten", before: reconciler.ForgetTerm, baselines: 1, realtime: 1},
	} {
		step.before()
		switches, baselines := settle(t, step.name)
		if switches.Realtime != step.realtime || switches.Polled != 1-step.realtime {
			t.Fatalf("%s: the publication's items %d read in process and %d polled, want %d and %d",
				step.name, switches.Realtime, switches.Polled, step.realtime, 1-step.realtime)
		}
		if switches.ToRealtime != step.toRealtime || switches.ToPolled != step.toPolled || baselines != step.baselines {
			t.Fatalf("%s: %+v and %d baselines, want %d to realtime, %d to polled, %d baselines",
				step.name, switches, baselines, step.toRealtime, step.toPolled, step.baselines)
		}
	}
	// A REAL_TIME item added mid-term, its channel not applying it yet so it is read polled, is no switch.
	added := realThresholdDocuments(t)[0]
	for _, edit := range [][2]string{{`"agg_method":"avg"`, `"agg_method":"REAL_TIME"`}, {`"agg_dimension":["host"]`, `"agg_dimension":[]`}} {
		added = bytes.Replace(added, []byte(edit[0]), []byte(edit[1]), 1)
	}
	var addedID struct {
		ID int64 `json:"id"`
	}
	if err := json.Unmarshal(added, &addedID); err != nil || addedID.ID == decoded.ID {
		t.Fatalf("the second fixture strategy %d (%v), want another than %d", addedID.ID, err, decoded.ID)
	}
	other := strconv.FormatInt(addedID.ID, 10)
	if err := client.Set(ctx, "bkmonitor.cache.strategy_"+other, string(added), 0).Err(); err != nil {
		t.Fatal(err)
	}
	if err := client.Set(ctx, "bkmonitor.cache.strategy_ids", "["+id+","+other+"]", 0).Err(); err != nil {
		t.Fatal(err)
	}
	if switches, baselines := settle(t, "an item added"); switches.ToRealtime != 0 || switches.ToPolled != 0 || baselines != 0 ||
		switches.Realtime != 1 || switches.Polled != 1 {
		t.Fatalf("an item added: %+v and %d baselines, want no switch, one item read in process and one polled", switches, baselines)
	}
	// The gate closes and the round that would publish it loses the publication: nothing counted. The next round
	// publishes the polled item over the other publication and counts the switch against the last one it made.
	admitted, raceArmed = false, true
	clock = clock.Add(time.Minute)
	lost, err := reconciler.Refresh(ctx, source, planner)
	if err != nil || lost.Status != controlplane.SourceRefreshPublicationConflict || lost.RealtimeSwitches != (controlplane.RealtimeRouteSwitches{}) {
		t.Fatalf("the round that lost the publication = (%+v, %v), want a conflict counting nothing", lost, err)
	}
	if switches, baselines := settle(t, "after the lost publication"); switches.ToPolled != 1 || switches.ToRealtime != 0 || baselines != 0 {
		t.Fatalf("after the lost publication: %+v and %d baselines, want the one switch to polled", switches, baselines)
	}
}
