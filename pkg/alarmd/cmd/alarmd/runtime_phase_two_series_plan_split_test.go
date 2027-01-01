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
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/config"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/controlplane"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/fleet"
	enginekafka "github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/kafka"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/ownership"
)

// seriesPlanReadings is a fleet store's readings by replica, and the replicas each read asked for.
type seriesPlanReadings struct {
	lists map[string]map[string]fleet.SeriesPlanReading
	err   error
	asked [][]string
}

func (store *seriesPlanReadings) LoadSeriesPlans(_ context.Context, replicas []string) (map[string]map[string]fleet.SeriesPlanReading, error) {
	store.asked = append(store.asked, append([]string(nil), replicas...))
	return store.lists, store.err
}

// A round takes each realtime group's reading from the replica the last ownership round settled as its owner,
// that one alone (016 B9 section 11, 3c): a group moved to a replica that has not reported it has none, whatever the
// replica it left still wrote; a group its owner did not report has none. Before an ownership round of this process,
// after its owners are older than a round of the Leader's, while the input is not admitted, or when the store cannot
// be read, no group has a reading.
func TestARoundTakesEachGroupsReadingFromItsCurrentOwnerAlone(t *testing.T) {
	clock := time.Unix(1_700_000_000, 0)
	gate := &readyWorkersGate{now: func() time.Time { return clock }, fresh: time.Minute}
	admitted := true
	round := newRealtimeInputRound(failingChannelsReader{}, "bkmonitorv3.strategy", func(context.Context) controlplane.RealtimeInputAdmission {
		return controlplane.RealtimeInputAdmission{Admitted: admitted, Known: true}
	}, nil)
	store := &seriesPlanReadings{lists: map[string]map[string]fleet.SeriesPlanReading{
		"pod-a": {"qg-a": {Observed: 10, Bound: 100}, "qg-b": {Observed: 999, Bound: 1}},
		"pod-b": {"qg-c": {Observed: 7, Bound: 0}},
	}}
	round.withSeriesPlans(store, gate.currentOwners, nil)
	if got := round.read(context.Background()).SeriesPlans; len(got) != 0 {
		t.Fatalf("before any ownership round: readings %v, want none", got)
	}
	gate.recordOwners(map[execution.QueryGroupIdentity]string{"qg-a": "pod-a", "qg-b": "pod-b", "qg-c": "pod-b", "qg-d": "pod-a"})
	want := map[execution.QueryGroupIdentity]controlplane.SeriesPlanReading{
		"qg-a": {Observed: 10, Bound: 100}, "qg-c": {Observed: 7, Bound: 0},
	}
	if got := round.read(context.Background()).SeriesPlans; !reflect.DeepEqual(got, want) {
		t.Fatalf("readings %v, want %v: qg-b moved to pod-b, which has not reported it, and qg-d unreported", got, want)
	}
	if asked := store.asked[len(store.asked)-1]; !reflect.DeepEqual(asked, []string{"pod-a", "pod-b"}) {
		t.Fatalf("the store was asked for %v, want each owner once", asked)
	}
	admitted = false
	if got := round.read(context.Background()).SeriesPlans; len(got) != 0 {
		t.Fatalf("the input not admitted: readings %v, want none", got)
	}
	admitted = true
	store.err = errors.New("fleet store unreachable")
	if got := round.read(context.Background()).SeriesPlans; len(got) != 0 {
		t.Fatalf("a store it cannot read: readings %v, want none", got)
	}
	store.err = nil
	clock = clock.Add(2 * time.Minute)
	if got := round.read(context.Background()).SeriesPlans; len(got) != 0 {
		t.Fatalf("owners older than a round of the Leader's: readings %v, want none", got)
	}
}

// The split gates are read on the ready set the realtime input's is (016 B9 section 11, 3c): the workers that do not
// declare the split contract, those that do not take their piece's series alone, and those that do not judge absence
// across pieces, each list its own; a ready set not known is said to be, and a round of an admitted input carries the
// gates.
func TestTheSplitGatesAreReadOnTheReadySetTheRealtimeInputIs(t *testing.T) {
	gate := &readyWorkersGate{now: time.Now}
	if got := gate.pieces(context.Background()); got.Known {
		t.Fatalf("no ready set: %+v, want it not known", got)
	}
	gate.record([]ownership.WorkerRegistration{
		{WorkerID: "worker-a", Capabilities: []string{ownership.CapabilityRealtimeInput, ownership.CapabilityShardAware,
			ownership.CapabilitySeriesHashPieces, ownership.CapabilityCrossPieceNoData}},
		{WorkerID: "worker-b", Capabilities: []string{ownership.CapabilityRealtimeInput, ownership.CapabilityShardAware,
			ownership.CapabilityCrossPieceNoData}},
		{WorkerID: "worker-c", Capabilities: []string{ownership.CapabilityRealtimeInput, ownership.CapabilitySeriesHashPieces}},
		{WorkerID: "worker-d", Capabilities: []string{ownership.CapabilityRealtimeInput, ownership.CapabilityShardAware,
			ownership.CapabilitySeriesHashPieces}},
	})
	want := controlplane.PieceSplitAdmission{Known: true, Ready: 4, ShardUnaware: []string{"worker-c"},
		PieceUnaware: []string{"worker-b"}, NoDataUnaware: []string{"worker-c", "worker-d"}}
	if got := gate.pieces(context.Background()); !reflect.DeepEqual(got, want) {
		t.Fatalf("split gates %+v, want %+v", got, want)
	}
	round := newRealtimeInputRound(failingChannelsReader{}, "bkmonitorv3.strategy", gate.realtimeInput, nil)
	round.pieces = gate.pieces
	if got := round.read(context.Background()); !got.Admission.Admitted || !reflect.DeepEqual(got.Pieces, want) {
		t.Fatalf("a round of the input: admission %+v, gates %+v; want it admitted with %+v", got.Admission, got.Pieces, want)
	}
}

// Each round's read of the realtime groups' readings says how it went (016 B9 section 11, 3c): owners_unknown before
// an ownership round of this process, failed when the fleet store cannot be read, ok otherwise; a round of an input
// not admitted reads nothing and says nothing. A group that should be split and is not is then a read that was not ok,
// or readings short of the split.
func TestEachReadOfTheSeriesPlanReadingsSaysHowItWent(t *testing.T) {
	gate := &readyWorkersGate{now: time.Now, fresh: time.Minute}
	admitted := true
	round := newRealtimeInputRound(failingChannelsReader{}, "bkmonitorv3.strategy", func(context.Context) controlplane.RealtimeInputAdmission {
		return controlplane.RealtimeInputAdmission{Admitted: admitted, Known: true}
	}, nil)
	store := &seriesPlanReadings{lists: map[string]map[string]fleet.SeriesPlanReading{"pod-a": {"qg-a": {Observed: 10, Bound: 100}}}}
	var heard []string
	round.withSeriesPlans(store, gate.currentOwners, func(result string) { heard = append(heard, result) })
	round.read(context.Background())
	gate.recordOwners(map[execution.QueryGroupIdentity]string{"qg-a": "pod-a"})
	round.read(context.Background())
	store.err = errors.New("fleet store unreachable")
	round.read(context.Background())
	admitted = false
	round.read(context.Background())
	want := []string{controlplane.SeriesPlanReadOwnersUnknown, controlplane.SeriesPlanReadOK, controlplane.SeriesPlanReadFailed}
	if !reflect.DeepEqual(heard, want) {
		t.Fatalf("reads heard as %v, want %v and nothing for the round not admitted", heard, want)
	}
}

// A ready set of workers of this build reading realtime input passes the split contract, the pieces' series gate and
// the gate for absence across pieces (016 B9 sections 6.2 and 11, item 4): a group whose readings call for pieces is
// split whether a Plan of it detects no-data or not - as TestASplitIsHeldWhileAReadyWorkerCannotTakeIt in controlplane
// has each of those admissions.
func TestAReadySetOfThisBuildSplitsThresholdsAndAbsenceAcrossPieces(t *testing.T) {
	reading := validGoAccessRuntimeConfig()
	reading.PhaseTwo.RealtimeInput = config.RealtimeInputConfig{Clusters: map[string]*config.KafkaClusterConfig{
		"kafka-inner": {Brokers: []string{"192.0.2.20:9092"}, SASL: enginekafka.SASLNone}}}
	at := time.Unix(1_700_000_000, 0)
	var workers []ownership.WorkerRegistration
	for _, id := range []string{"worker-a", "worker-b", "worker-c"} {
		registration, err := phaseTwoWorkerRegistration(reading, ownership.WorkerReady, at, nil, nil, viewStreamIdentity{})
		if err != nil {
			t.Fatal(err)
		}
		registration.WorkerID = id
		workers = append(workers, registration)
	}
	gate := &readyWorkersGate{now: time.Now}
	gate.record(workers)
	got := gate.pieces(context.Background())
	if !got.Known || got.Ready != 3 || len(got.ShardUnaware) != 0 || len(got.PieceUnaware) != 0 || len(got.NoDataUnaware) != 0 {
		t.Fatalf("the split gates %+v: want three ready workers none of which holds a split back", got)
	}
}

func TestColdBoundUsesTheExistingCommonShare(t *testing.T) {
	const share = 384 << 20
	gate := &readyWorkersGate{}
	for _, tt := range []struct {
		name  string
		other *ownership.WorkerLoad
		want  uint64
	}{
		{"same share", &ownership.WorkerLoad{RetainedShareBytes: share}, 48_865},
		{"old registration", nil, 0},
		{"missing share", &ownership.WorkerLoad{}, 0},
		{"different shares", &ownership.WorkerLoad{RetainedShareBytes: share / 2}, 0},
	} {
		gate.record([]ownership.WorkerRegistration{
			{WorkerID: "a", Load: &ownership.WorkerLoad{RetainedShareBytes: share}},
			{WorkerID: "b", Load: tt.other},
		})
		if got := gate.pieces(context.Background()).InitialBound; got != tt.want {
			t.Fatalf("%s: initial bound %d, want %d", tt.name, got, tt.want)
		}
	}
}
