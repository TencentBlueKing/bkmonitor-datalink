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
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/controlplane"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// noneReadyRig is the realtime split harness, its rounds' admission and channel the case's: strategy 1002 a REAL_TIME
// item its channel applied, 1001 a polled one beside it.
type noneReadyRig struct {
	*realtimeSplitHarness
	admission controlplane.RealtimeInputAdmission
	kind      string
}

func newNoneReadyRig(t *testing.T) *noneReadyRig {
	t.Helper()
	rig := &noneReadyRig{realtimeSplitHarness: newRealtimeSplitHarness(t)}
	rig.configure(rig.reconciler)
	return rig
}

func (rig *noneReadyRig) configure(reconciler *controlplane.SourceReconciler) {
	rig.t.Helper()
	if err := reconciler.ConfigureRealtimeInput(func(ctx context.Context) controlplane.RealtimeInput {
		input := rig.input(ctx)
		input.Admission = rig.admission
		for key, channel := range input.Channels {
			if rig.kind != "" {
				channel.SourceKind = rig.kind
				input.Channels[key] = channel
			}
		}
		return input
	}); err != nil {
		rig.t.Fatal(err)
	}
}

// settled runs reconciler's rounds until one finds the publication unchanged, and returns that publication's Query
// Groups and how many publications were made on the way.
func (rig *noneReadyRig) settled(reconciler *controlplane.SourceReconciler) ([]controlplane.QueryGroup, int) {
	rig.t.Helper()
	published := 0
	for round := 0; round < 6; round++ {
		rig.clock = rig.clock.Add(time.Minute)
		result, err := reconciler.Refresh(rig.ctx, rig.source, rig.planner)
		if err != nil {
			rig.t.Fatal(err)
		}
		if result.Status == controlplane.SourceRefreshPublished {
			published++
			continue
		}
		snapshot, err := loadPublishedSnapshot(rig.ctx, rig.repository, result.Latest)
		if err != nil {
			rig.t.Fatal(err)
		}
		return snapshot.QueryGroups, published
	}
	rig.t.Fatal("no round found the publication unchanged")
	return nil, 0
}

// nextLeader is a process that has made no round yet, over the same store.
func (rig *noneReadyRig) nextLeader() *controlplane.SourceReconciler {
	rig.t.Helper()
	next, err := controlplane.NewSourceReconciler(rig.repository, rig.compiler, rig.semantics)
	if err != nil {
		rig.t.Fatal(err)
	}
	if err := next.ConfigureClock(func() time.Time { return rig.clock }); err != nil {
		rig.t.Fatal(err)
	}
	rig.configure(next)
	return next
}

func readInProcess(groups []controlplane.QueryGroup) bool {
	return len(realtimeGroupsOf(controlplane.Catalog{QueryGroups: groups})) != 0
}

// A round with no worker to ask - none ready, or the registry not read - publishes every REAL_TIME item the way it was
// last published, whatever way that was: in process where the workers there were could read it, polled where one could
// not, where its topic failed to decode, where its field was no metric. The Query Groups are those published, on the
// Leader's rounds and on the first rounds of the next one alike, so the worker that comes next goes on with what the
// one before ran; what is published anew says only that a polled item now waits for a worker to be ready.
func TestARoundWithNoReadyWorkerKeepsEachRealtimeItemAsItWasPublished(t *testing.T) {
	topic := controlplane.RealtimeTopicKey{Cluster: "kafka-inner", Topic: "inner_system_cpu"}
	open := controlplane.RealtimeInputAdmission{Admitted: true, Known: true, BasereportAdmitted: true}
	with := func(edit func(*controlplane.RealtimeInputAdmission)) controlplane.RealtimeInputAdmission {
		admission := open
		edit(&admission)
		return admission
	}
	for name, before := range map[string]struct {
		admission controlplane.RealtimeInputAdmission
		kind      string
		inProcess bool
	}{
		"read in process":                {admission: open, inProcess: true},
		"a host basic item read so":      {admission: open, kind: contract.RealtimeSourceBasereport, inProcess: true},
		"polled for a worker without it": {admission: controlplane.RealtimeInputAdmission{Known: true, Unaware: []string{"worker-old"}}},
		"polled for its topic not decoded": {admission: with(func(a *controlplane.RealtimeInputAdmission) {
			a.DecodeFailing = map[controlplane.RealtimeTopicKey]controlplane.RealtimeDecodeHold{
				topic: {Cluster: topic.Cluster, Topic: topic.Topic, Reason: "decode_failed"}}
		})},
		"polled for a host basic gate": {admission: with(func(a *controlplane.RealtimeInputAdmission) {
			a.BasereportAdmitted, a.BasereportUnaware = false, []string{"worker-old"}
		}), kind: contract.RealtimeSourceBasereport},
		"polled for a field no metric": {admission: with(func(a *controlplane.RealtimeInputAdmission) {
			a.MetricFields = map[controlplane.RealtimeTopicKey][]controlplane.RealtimeMetricFieldsReport{topic: {{Worker: "worker-a"}}}
		}), kind: contract.RealtimeSourceBasereport},
	} {
		t.Run(name, func(t *testing.T) {
			rig := newNoneReadyRig(t)
			rig.admission, rig.kind = before.admission, before.kind
			groups, _ := rig.settled(rig.reconciler)
			if readInProcess(groups) != before.inProcess {
				t.Fatalf("fixture: read in process %t, want %t", readInProcess(groups), before.inProcess)
			}
			rig.admission = controlplane.RealtimeInputAdmission{}
			for leader, reconciler := range map[string]*controlplane.SourceReconciler{
				"the same Leader": rig.reconciler, "the next Leader": rig.nextLeader()} {
				kept, published := rig.settled(reconciler)
				if !reflect.DeepEqual(kept, groups) || before.inProcess && published != 0 {
					t.Fatalf("%s with no worker ready made %d publications, read in process %t; want the Query Groups as they were",
						leader, published, readInProcess(kept))
				}
			}
			// The worker that is ready next says what is read in process, as before.
			rig.admission, rig.kind = open, ""
			if after, _ := rig.settled(rig.reconciler); !readInProcess(after) {
				t.Fatal("a ready set that all declares it: the item is polled, want it read in process")
			}
		})
	}
}

// An item never published - a deployment's first round, its workers not ready yet - is polled until a worker is there
// to say it can be read in process, and says why. One a worker without the capability joins is polled as ever.
func TestAnItemNeverPublishedIsPolledUntilAWorkerIsReady(t *testing.T) {
	rig := newNoneReadyRig(t)
	rig.clock = rig.clock.Add(time.Minute)
	first, err := rig.reconciler.Refresh(rig.ctx, rig.source, rig.planner)
	if err != nil || first.Status != controlplane.SourceRefreshPublished {
		t.Fatalf("the first round: (%+v, %v), want it published", first, err)
	}
	if groups, _ := rig.settled(rig.reconciler); readInProcess(groups) {
		t.Fatal("no worker ready and none before: read in process, want it polled")
	}
	audit, err := rig.repository.LoadLatestAudit(rig.ctx)
	if err != nil {
		t.Fatal(err)
	}
	said := ""
	for _, disposition := range audit.Dispositions {
		if disposition.Reason == controlplane.ReasonRealtimeInputHeld {
			said = disposition.Detail
		}
	}
	if said != "no ready worker is known yet" {
		t.Fatalf("the polled item says %q, want that no ready worker is known yet", said)
	}
	rig.admission = controlplane.RealtimeInputAdmission{Admitted: true, Known: true}
	if groups, published := rig.settled(rig.reconciler); !readInProcess(groups) || published != 1 {
		t.Fatalf("a worker ready: read in process %t after %d publications, want it so after one", readInProcess(groups),
			published)
	}
	rig.admission = controlplane.RealtimeInputAdmission{Known: true, Unaware: []string{"worker-old"}}
	if groups, published := rig.settled(rig.reconciler); readInProcess(groups) || published != 1 {
		t.Fatalf("a worker without it joined: read in process %t after %d publications, want it polled after one",
			readInProcess(groups), published)
	}
}

// What stays of a publication on a round with no worker to ask is the item, by its query: a strategy edited meanwhile
// over the same query stays read in process and with its new threshold, and one given another query is an item never
// published, polled until a worker is ready though its channel is applied - what the last workers read of the old one
// says nothing of the new.
func TestAnItemEditedWithNoWorkerReadyIsReadAsItsQueryWasPublished(t *testing.T) {
	published := defaultRealtimeStrategy(1001)
	threshold, query, other := published, published, defaultRealtimeStrategy(1002)
	threshold.updatedAt++
	threshold.algorithm = `{"level":1,"type":"Threshold","config":[[{"method":"gte","threshold":7}]]}`
	query.updatedAt++
	query.queryMD5 = "query-1001-edited"
	query.conditions = `[{"key":"ip","method":"eq","value":["127.0.0.2"]}]`
	input := routed(controlplane.RealtimeInput{Admission: admitted(),
		Channels: appliedChannel(published.ref(), query.ref(), other.ref())})
	lastGood := publishedAs(buildRealtimeOver(t, input, nil, published.source()))
	for name, test := range map[string]struct {
		edited    realtimeStrategy
		inProcess bool
	}{"its threshold": {threshold, true}, "its query": {query, false}, "a strategy added": {other, false}} {
		t.Run(name, func(t *testing.T) {
			inProcess := func(catalog controlplane.Catalog) bool {
				return slices.ContainsFunc(realtimeGroupsOf(catalog), func(group controlplane.QueryGroup) bool {
					return slices.ContainsFunc(group.Plans, func(plan controlplane.FrozenPlan) bool {
						return plan.Identity.StrategyID == fmt.Sprint(test.edited.id)
					})
				})
			}
			nobody := input
			nobody.Admission = controlplane.RealtimeInputAdmission{}
			catalog := buildRealtimeOver(t, nobody.DecidedForTest(t, lastGood), lastGood, test.edited.source())
			if got := inProcess(catalog); got != test.inProcess {
				t.Fatalf("no worker ready: read in process %t, want %t", got, test.inProcess)
			}
			want := buildRealtimeOver(t, input, lastGood, test.edited.source())
			if !inProcess(want) {
				t.Fatal("fixture: polled with a worker ready")
			}
			if test.inProcess && !reflect.DeepEqual(catalog.QueryGroups, want.QueryGroups) {
				t.Fatal("no worker ready: published otherwise than the round of a ready worker publishes the edit")
			}
		})
	}
}

// A group split into pieces keeps them on a round with no worker to ask, its readings gone with its workers.
func TestARoundWithNoReadyWorkerKeepsAGroupsPieces(t *testing.T) {
	first := defaultRealtimeStrategy(1001)
	input := routed(controlplane.RealtimeInput{Admission: admitted(), Channels: appliedChannel(first.ref()), Pieces: everyWorkerSplits})
	unsplit := buildRealtimeOver(t, input, nil, first.source())
	group := realtimeGroupsOf(unsplit)[0]
	split := input
	split.SeriesPlans = map[execution.QueryGroupIdentity]controlplane.SeriesPlanReading{group.Identity: {Observed: 300_000, Bound: 100_000}}
	four := publishedAs(buildRealtimeOver(t, split, publishedAs(unsplit), first.source()))
	nobody := routed(controlplane.RealtimeInput{Channels: input.Channels}).DecidedForTest(t, four)
	wantPieces(t, "no worker ready", buildRealtimeOver(t, nobody, four, first.source()), group, 4, "1001")
}

// An item detected over several inputs that was published stays in the Catalog on a round with no worker to ask; one
// that was not - new, or published before as an item of one input - is withheld until a worker is ready.
func TestARoundWithNoReadyWorkerKeepsAPublishedMultiDetectItem(t *testing.T) {
	strategy := multiDetectStrategy(t)
	single := twoThresholdStrategiesWithDelay(t, 0)[0]
	build := func(admission controlplane.MultiDetectAdmission, lastGood *controlplane.PublishedSnapshot, source controlplane.SourceStrategy) (int, string) {
		t.Helper()
		catalog, err := controlplane.BuildCatalog(context.Background(), controlplane.BuildRequest{Planner: globalBusinessPlanner(t),
			Strategies: []controlplane.SourceStrategy{source}, LastGood: lastGood, MultiDetect: admission})
		if err != nil {
			t.Fatal(err)
		}
		plans, withheld := 0, ""
		for _, group := range catalog.QueryGroups {
			plans += len(group.Plans)
		}
		for _, disposition := range catalog.Dispositions {
			if disposition.Reason == "MULTI_DETECT_NOT_ENABLED" {
				withheld = disposition.Detail
			}
		}
		return plans, withheld
	}
	publish := func(source controlplane.SourceStrategy) *controlplane.PublishedSnapshot {
		t.Helper()
		catalog, err := controlplane.BuildCatalog(context.Background(), controlplane.BuildRequest{Planner: globalBusinessPlanner(t),
			Strategies: []controlplane.SourceStrategy{source}, MultiDetect: controlplane.MultiDetectAdmission{Admitted: true, Known: true}})
		if err != nil || len(catalog.QueryGroups) == 0 {
			t.Fatalf("fixture: %d Query Groups, %v", len(catalog.QueryGroups), err)
		}
		return publishedAs(catalog)
	}
	nobody := controlplane.MultiDetectAdmission{}
	if plans, withheld := build(nobody, publish(strategy), strategy); plans != 1 || withheld != "" {
		t.Fatalf("published, no worker ready: %d Plans, withheld %q; want its Plan kept", plans, withheld)
	}
	for name, lastGood := range map[string]*controlplane.PublishedSnapshot{"never published": nil, "published over one input": publish(single)} {
		if plans, withheld := build(nobody, lastGood, strategy); plans != 0 || !strings.Contains(withheld, "held: no ready worker is known yet") {
			t.Fatalf("%s, no worker ready: %d Plans, withheld %q; want it held", name, plans, withheld)
		}
	}
	old := controlplane.MultiDetectAdmission{Known: true, Unaware: []string{"worker-old"}}
	if plans, withheld := build(old, publish(strategy), strategy); plans != 0 || !strings.Contains(withheld, "worker-old") {
		t.Fatalf("published, a worker without it ready: %d Plans, withheld %q; want it held for the worker", plans, withheld)
	}
}
