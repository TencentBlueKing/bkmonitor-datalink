// Copyright (C) 2017-2025 Tencent. All rights reserved.
// Licensed under the MIT License.

package main

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/go-redis/redis/v8"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/config"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/internal/redistest"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/metric"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/obchannel"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/redisfailure"
)

func lifecycleTestRecord(t *testing.T, replica string) (*lifecycleRecord, config.Config, redis.UniversalClient) {
	t.Helper()
	address, reader := startPhaseTwoRedis(t)
	cfg := config.Default()
	cfg.Redis.Address = address
	cfg.PhaseTwo.Worker.ID = replica
	record := newLifecycleRecord(cfg)
	t.Cleanup(record.close)
	// Read on a client of the test's own: the application closes the
	// record's when it stops.
	return record, cfg, reader
}

// Starts and stops outlive the process, read newest first and summed by
// replica: a clean stop by its reason, and a start straight after a start
// of the same name as an exit that left no stop. The record is bounded.
func TestTheLifecycleRecordOutlivesTheProcess(t *testing.T) {
	record, cfg, reader := lifecycleTestRecord(t, "pod-a")
	at := time.Date(2026, 9, 24, 6, 0, 0, 0, time.UTC)
	record.now = func() time.Time { at = at.Add(time.Second); return at }
	record.start()
	record.stop(lifecycleStopSignal, nil, &observability.SlotDrainFacts{
		Site: observability.SlotDrainSiteShutdown, Outcome: observability.SlotDrainDeadline, Waited: 3, Cancelled: 1, WaitMS: 10000,
	}, 0)
	other := *record
	other.replica = "pod-b"
	other.start()
	other.start() // pod-b's first process died without a stop
	other.stop(lifecycleStopWorkerStopped, errors.New("the worker stopped: "+strings.Repeat("x", 2*lifecycleErrorBytes)), nil, 0)

	reading, err := readLifecycle(context.Background(), reader, lifecycleRecordKey(cfg))
	if err != nil {
		t.Fatal(err)
	}
	if len(reading.Entries) != 5 || reading.Entries[0].Replica != "pod-b" || reading.Entries[0].Event != "stop" ||
		len(reading.Entries[0].Error) != lifecycleErrorBytes || reading.Entries[0].Build == "" {
		t.Fatalf("entries %+v, want five, newest first, the error bounded", reading.Entries)
	}
	// A stop carries how its Slots drained, read back after the Pod is gone.
	if drain := reading.Entries[3].Drain; reading.Entries[3].Replica != "pod-a" || drain == nil ||
		drain.Outcome != observability.SlotDrainDeadline || drain.Waited != 3 || drain.Cancelled != 1 || drain.WaitMS != 10000 {
		t.Fatalf("pod-a's stop = %+v, want its drain read back", reading.Entries[3])
	}
	if reading.Entries[0].Drain != nil {
		t.Fatalf("pod-b's stop = %+v, want no drain on a stop that ran none", reading.Entries[0])
	}
	byReplica := map[string]lifecycleReplica{}
	for _, summary := range reading.Replicas {
		byReplica[summary.Replica] = summary
	}
	if a := byReplica["pod-a"]; a.UncleanRestarts != 0 || a.LastEvent != "stop" || a.Stops[lifecycleStopSignal] != 1 {
		t.Fatalf("pod-a %+v", a)
	}
	if b := byReplica["pod-b"]; b.UncleanRestarts != 1 || b.LastEvent != "stop" || b.Stops[lifecycleStopWorkerStopped] != 1 {
		t.Fatalf("pod-b %+v, want one unclean restart", b)
	}
	for i := 0; i < lifecycleRecordEntries+10; i++ {
		record.start()
	}
	// Bounded in the store, not only in the read.
	if kept := reader.LLen(context.Background(), lifecycleRecordKey(cfg)).Val(); kept != lifecycleRecordEntries {
		t.Fatalf("%d entries kept, want %d", kept, lifecycleRecordEntries)
	}
	if ttl := reader.TTL(context.Background(), lifecycleRecordKey(cfg)).Val(); ttl <= 0 || ttl > lifecycleRecordTTL {
		t.Fatalf("ttl %v", ttl)
	}
}

// Why the application stopped, from how its run ended.
func TestTheStopReasonFollowsHowTheRunEnded(t *testing.T) {
	for _, tc := range []struct {
		signalled, bundle, http bool
		want                    string
	}{
		{true, false, false, lifecycleStopSignal},
		{false, true, false, lifecycleStopWorkerStopped},
		{false, false, true, lifecycleStopHTTPStopped},
	} {
		if got := lifecycleStopReason(tc.signalled, tc.bundle, tc.http); got != tc.want {
			t.Errorf("signalled %v bundle %v http %v: %s, want %s", tc.signalled, tc.bundle, tc.http, got, tc.want)
		}
	}
}

// The application writes its start and, on a signal, its stop, with the Slots
// it leaves to be sent again: one refused before the signal and one after it,
// which no scrape of the process reads.
func TestTheApplicationWritesItsStartAndStop(t *testing.T) {
	record, rcfg, reader := lifecycleTestRecord(t, "pod-app")
	cfg := validGoAccessRuntimeConfig()
	health := newPhaseTwoApplicationHealth()
	control := &fakePhaseTwoControl{queryGroups: []execution.QueryGroupIdentity{"query-group-1"}}
	runner := newFakePhaseTwoQueryGroup()
	owner := &fakePhaseTwoOwnership{assigned: []execution.QueryGroupIdentity{"query-group-1"}, runner: runner}
	bundle := mustPhaseTwoWorkerBundle(t, cfg, health, control, owner)
	listener := &fakeHTTPRuntime{}
	recorder := metric.NewRecorder(metric.BuildInfo{})
	refused := func() {
		recorder.Observe(context.Background(), observability.Observation{
			Component: observability.ComponentState, Stage: observability.StageOutputUnapplied,
			Result: observability.ResultFailed, ReasonCode: contract.ReasonOwnershipStaleFence})
	}
	listener.run = func(ctx context.Context, _ string, _ time.Duration) error {
		<-ctx.Done()
		time.Sleep(200 * time.Millisecond) // fixed-wait: a Slot refused while the stop is under way, not as it begins
		refused()
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	dependencies := phaseTwoApplicationDependencies{
		goRuntime:    noGoRuntime,
		configureCPU: func() (string, error) { return "cpu_quota", nil },
		openBundle: func(context.Context, config.Config, *metric.Recorder, *observability.Logger, *phaseTwoApplicationHealth) (*phaseTwoWorkerBundle, error) {
			return bundle, nil
		},
		newHTTP: func(*metric.Recorder, observability.HealthSource, httpSurface) (httpRuntime, error) {
			return listener, nil
		},
		lifecycle: func(config.Config) *lifecycleRecord { return record },
	}
	done := make(chan error, 1)
	go func() {
		done <- runPhaseTwoApplicationWithDependencies(ctx, cfg, recorder, observability.Discard(observability.ComponentRuntime), dependencies)
	}()
	waitSignal(t, runner.leaseStarted, "query-group lease maintenance")
	refused()
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	reading, err := readLifecycle(context.Background(), reader, lifecycleRecordKey(rcfg))
	if err != nil {
		t.Fatal(err)
	}
	if len(reading.Entries) != 2 || reading.Entries[1].Event != "start" || reading.Entries[0].Event != "stop" ||
		reading.Entries[0].Reason != lifecycleStopSignal || reading.Entries[0].Replica != "pod-app" {
		t.Fatalf("entries %+v, want a start then a stop on the signal", reading.Entries)
	}
	if start, stop := reading.Entries[1].OutputUnapplied, reading.Entries[0].OutputUnapplied; start != nil || stop == nil || *stop != 2 {
		t.Fatalf("Slots left to be sent again: %v at the start and %v at the stop, want none said and both counted", start, stop)
	}
}

// A start or stop the store did not take is reported by why: the record is
// what later reads as an unclean restart, and a write that never landed
// must be told from one that did.
func TestALifecycleWriteTheStoreDidNotTakeSaysWhy(t *testing.T) {
	dead := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1", MaxRetries: -1, DialTimeout: 200 * time.Millisecond})
	t.Cleanup(func() { _ = dead.Close() })
	var heard []string
	record := &lifecycleRecord{client: dead, key: "alarmd.lifecycle", replica: "replica", build: "test", now: time.Now,
		failed: func(reason string) { heard = append(heard, reason) }}
	record.start()
	if len(heard) != 1 || heard[0] != redisfailure.ConnectionRefused {
		t.Fatalf("heard %v, want one connection_refused", heard)
	}
}

// The record's script on a real server, with the record's own key and
// arguments: it adds the entry, keeps the list to its bound and renews its
// life, on a cold, warm and flushed script cache, and a server that refuses
// it reaches the record's failure count as the server's refusal.
func TestTheLifecycleRecordScriptRunsAsTheRecordCallsIt(t *testing.T) {
	const key = "alarmd:lifecycle"
	const entry = `{"event":"start"}`
	newRecord := func(client *redis.Client, failed func(string)) *lifecycleRecord {
		return &lifecycleRecord{client: client, key: key, replica: "pod-a", build: "test", now: time.Now, failed: failed}
	}
	redistest.CheckScriptSite(t, redistest.ScriptSite{
		// A full list, so the trim has one to cut.
		Prepare: func(t *testing.T, client *redis.Client) {
			for i := 0; i < lifecycleRecordEntries; i++ {
				if err := client.LPush(context.Background(), key, "older").Err(); err != nil {
					t.Fatal(err)
				}
			}
		},
		Call: func(client *redis.Client) error {
			return newRecord(client, nil).append(context.Background(), []byte(entry))
		},
		Written: func(t *testing.T, client *redis.Client) {
			ctx := context.Background()
			entries := client.LRange(ctx, key, 0, -1).Val()
			if len(entries) != lifecycleRecordEntries || entries[0] != entry || entries[len(entries)-1] != "older" {
				t.Fatalf("entries %d, newest first %v; want %d, the new one first", len(entries), entries[:1], lifecycleRecordEntries)
			}
			if ttl := client.TTL(ctx, key).Val(); ttl <= lifecycleRecordTTL-time.Minute || ttl > lifecycleRecordTTL {
				t.Fatalf("ttl %v, want the record's %v", ttl, lifecycleRecordTTL)
			}
		},
		Refused: func(t *testing.T, client *redis.Client, _ error) {
			var reasons []string
			newRecord(client, func(reason string) { reasons = append(reasons, reason) }).start()
			if len(reasons) != 1 || reasons[0] != redisfailure.ServerError {
				t.Fatalf("a refused write counted %v, want one %s", reasons, redisfailure.ServerError)
			}
		},
	})
}

// changes.list as wired: the replica's starts and stops from the lifecycle
// record and the channel's change receipts, written by their own writers
// under their own keys, read by any replica.
func TestChangesReadTheLifecycleRecordAndTheChannelsReceiptsAsWired(t *testing.T) {
	record, cfg, reader := lifecycleTestRecord(t, "pod-a")
	at := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	record.now = func() time.Time { at = at.Add(time.Second); return at }
	record.start()
	record.stop(lifecycleStopSignal, nil, nil, 0)
	binding := ChannelBinding{EnvironmentID: "env-a"}
	writer := obchannel.NewSREReceipts(reader, sreKeyPrefix(cfg, binding)+"receipts", nil, nil)
	writer.Record(obchannel.SREAction{Op: obchannel.OpSetImage, Kind: "Deployment", Namespace: "ns", Name: "uq", Result: obchannel.SREResultDone, At: at.Add(time.Second)})

	out := changesOperation(cfg, binding, reader).Run(context.Background(), obchannel.Params{})
	answer, ok := out.Value.(obchannel.ChangesAnswer)
	if out.Error != nil || !ok || !out.Complete {
		t.Fatalf("outcome %+v", out)
	}
	var kinds []string
	for _, row := range answer.Rows {
		kinds = append(kinds, row.Kind+":"+row.Pod+row.Op)
	}
	if strings.Join(kinds, ",") != "release:workload.set_image,stop:pod-a,start:pod-a" || answer.Rows[1].StopReason != lifecycleStopSignal || answer.Rows[2].Build == "" {
		t.Fatalf("rows %v %+v", kinds, answer.Rows)
	}
	if answer.Coverage.Lifecycle.Cap != lifecycleRecordEntries || answer.Coverage.Lifecycle.Kept != 2 {
		t.Fatalf("lifecycle reach %+v", answer.Coverage.Lifecycle)
	}
	if out := changesOperation(cfg, binding, nil).Run(context.Background(), obchannel.Params{}); out.Complete {
		t.Fatal("no runtime store, and the answer says it is complete")
	}
}
