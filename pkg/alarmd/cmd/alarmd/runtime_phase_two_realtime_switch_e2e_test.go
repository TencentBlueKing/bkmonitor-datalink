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
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-redis/redis/v8"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/config"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/controlplane"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/internal/testwait"
	enginekafka "github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/kafka"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/metric"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/ownership"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeinput"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeperiod"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeruntime"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/roles"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/scheduler"
)

const (
	switchHost      = "127.0.0.1"
	switchTopic     = "inner_system_cpu"
	switchCluster   = "kafka-inner"
	switchStrategy  = "101"
	switchThreshold = 80
	// switchSecondMetric is a metric of the switch's table beside usage.
	switchSecondMetric = "memory"
)

// switchReader is the realtime topic's reader as the Worker opens it: the case hands it the messages, and it reports
// its one partition caught up to the latest event time handed over - or, once fallen behind, not at its high
// watermark, so its watermark is that event time less L and does not follow the clock.
type switchReader struct {
	mu     sync.Mutex
	handle func(realtimeinput.Message)
	hosts  []string
	// vmLabels has each row carry, beside its host, the two dimensions the platform's realtime rows carry and leave
	// out of a REAL_TIME item's dimensions.
	vmLabels   bool
	offset     int64
	maxEventMs int64
	behind     bool
	// gap is the stretch of the topic the reader could not read, as it reports one.
	gap *realtimeinput.CoverageGap
	// hostBasic has each message be a host basic table's, one wide row a host, read by the decoder the reader was
	// opened with: the rows handed over are what it decodes.
	hostBasic bool
	decode    realtimeinput.Decoder
	// disks has each host be a disk of one target (realtimeSwitchSeries).
	disks bool
	// metrics are the metrics each host reports, each of them the value handed over.
	metrics []string
}

// fallBehind has the reader report its partition behind its high watermark from now on.
func (reader *switchReader) fallBehind() {
	reader.mu.Lock()
	defer reader.mu.Unlock()
	reader.behind = true
}

// catchUp has the reader report its partition read to its high watermark again, missing gap of it, nil for none.
func (reader *switchReader) catchUp(gap *realtimeinput.CoverageGap) {
	reader.mu.Lock()
	defer reader.mu.Unlock()
	reader.behind, reader.gap = false, gap
}

// Register places no partition for a group taken over: each is placed by from and read for it, no catch-up opened.
func (reader *switchReader) Register(add func()) map[int32]realtimeinput.Position {
	add()
	return nil
}

func (reader *switchReader) Progress(time.Time, time.Duration) map[int32]realtimeinput.PartitionProgress {
	reader.mu.Lock()
	defer reader.mu.Unlock()
	return map[int32]realtimeinput.PartitionProgress{0: {MaxEventTimeMs: reader.maxEventMs, CaughtUp: !reader.behind, Ready: true,
		Gap: reader.gap}}
}

func (reader *switchReader) RefreshPartitions() error { return nil }

func (reader *switchReader) ForgetDecodeGaps(time.Time) {}

func (reader *switchReader) ListedPartitions() int32 { return 1 }

func (reader *switchReader) SetPartitions(map[int32]bool) {}

func (reader *switchReader) DecodeFailing(time.Time) (realtimeinput.DecodeFailing, bool) {
	return realtimeinput.DecodeFailing{}, false
}

func (reader *switchReader) Close() error { return nil }

// point hands over one point of each of the switch's series at the event time given, in one message.
func (reader *switchReader) point(value float64, eventMs int64) {
	reader.mu.Lock()
	reader.offset++
	offset := reader.offset
	if eventMs > reader.maxEventMs {
		reader.maxEventMs = eventMs
	}
	handle, hosts, vmLabels := reader.handle, reader.hosts, reader.vmLabels
	hostBasic, decode, disks, metrics := reader.hostBasic, reader.decode, reader.disks, reader.metrics
	reader.mu.Unlock()
	if hostBasic {
		rows, err := decode.Decode(hostBasicSwitchMessage(hosts, value, eventMs))
		handle(realtimeinput.Message{Partition: 0, Offset: offset, CreateTime: time.UnixMilli(eventMs), Rows: rows, Err: err})
		return
	}
	rows := make([]realtimeinput.Row, 0, len(hosts)*len(metrics))
	for _, host := range hosts {
		dimensions, value, eventMs := `{"host":"`+host+`"}`, value, eventMs
		if vmLabels {
			dimensions = `{"host":"` + host + `","bk_cmdb_level":"","bk_supplier_id":0}`
		}
		if disks {
			dimensions = `{"disk_name":"` + host + `","model_id":"cw-Host","model_inst_id":"8"}`
		}
		for _, metric := range metrics {
			rows = append(rows, realtimeinput.Row{Metric: &metric, Value: &value, EventTimeMs: &eventMs, Dimensions: &dimensions})
		}
	}
	handle(realtimeinput.Message{Partition: 0, Offset: offset, CreateTime: time.UnixMilli(eventMs), Rows: rows})
}

// realtimeSwitchFull is the full pipeline a REAL_TIME item switches its read on: a Control process, and a Worker
// reading realtime input through a reader the case feeds, its polled read answered by a query service the case
// answers. Both run on one clock the case moves.
type realtimeSwitchFull struct {
	t       *testing.T
	cfg     config.Config
	clock   *atomic.Int64
	redis   *redis.Client
	control *phaseTwoWorkerBundle
	worker  *phaseTwoWorkerBundle
	sink    *recordingPhaseTwoEventSink
	metrics *metric.Recorder
	polled  atomic.Value // float64: the value the query service answers
	failing atomic.Bool  // the query service answers nothing: 503
	reader  atomic.Pointer[switchReader]
	// hosts are the item's series, one per host; vmLabels has the query service answer each series with the labels
	// VictoriaMetrics adds to a series as an unaggregated query returns it, beside the series' own.
	hosts    []string
	hostsMu  sync.Mutex
	vmLabels bool
	// hostBasic has the table's channel be a host basic table's, its reader handing over host basic messages.
	hostBasic bool
	// disks has each host be a disk of one target, the query service answering its series by the target identity and
	// the disk (realtimeSwitchSeries).
	disks bool
	// salted has the query service answer each series of vmLabels with the salt label too, as a salted table's.
	salted atomic.Bool
	// bkdb has the query service answer each series of vmLabels with __bk_db__ too, as the computing platform's
	// VictoriaMetrics answers.
	bkdb bool
	// zone has the query service answer each series of vmLabels with zone too: a label the storage holds and the
	// cleaned stream does not, outside the dataset contract's list.
	zone bool
	// lines are the Worker's observations that are not a success, for the diagnosis.
	linesMu sync.Mutex
	lines   []observability.Observation
	// openWorker opens and starts a Worker process of the ID given, on what the first runs on, as full's Worker: its
	// metrics and its reader are its own.
	openWorker func(id string)
	// killed are the Workers a case let go of as killed: nothing they do after is the case's.
	killed map[*phaseTwoWorkerBundle]bool
}

// switchStrategyDocument is the full-flow fixture strategy as a REAL_TIME item over 80 that triggers on two of five
// periods: one period's crossing before a switch and one after it alert only if the trigger count runs on across it.
func switchStrategyDocument(t *testing.T) []byte {
	t.Helper()
	var document map[string]any
	if err := json.Unmarshal(realtimeStrategyDocument(t), &document); err != nil {
		t.Fatal(err)
	}
	document["detects"].([]any)[0].(map[string]any)["trigger_config"] = map[string]any{"count": 2, "check_window": 5}
	out, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// openRealtimeSwitchFull opens the pipeline with the table's channel record written before either process starts,
// applying the item or not, so the first publication is the steady one.
func openRealtimeSwitchFull(t *testing.T, applying bool) *realtimeSwitchFull {
	t.Helper()
	return openRealtimeSwitchFullOf(t, applying, []string{switchHost}, false)
}

// openRealtimeSwitchFullOf is openRealtimeSwitchFull over one series per host, the query service answering each with
// VictoriaMetrics' own labels too when vmLabels is set.
func openRealtimeSwitchFullOf(t *testing.T, applying bool, hosts []string, vmLabels bool) *realtimeSwitchFull {
	t.Helper()
	return openRealtimeSwitchFullWith(t, applying, hosts, vmLabels, false)
}

// openRealtimeSwitchFullWith is openRealtimeSwitchFullOf, the table a host basic one where hostBasic is set.
func openRealtimeSwitchFullWith(t *testing.T, applying bool, hosts []string, vmLabels, hostBasic bool) *realtimeSwitchFull {
	t.Helper()
	return openRealtimeSwitchFullOver(t, applying, switchStrategyDocument(t), realtimeSwitchSeries{hosts: hosts, vmLabels: vmLabels,
		hostBasic: hostBasic})
}

// realtimeSwitchSeries is what the query service and the topic answer the pipeline: one series per host, with
// VictoriaMetrics' own labels too where vmLabels is set, a host basic table's where hostBasic is; or, where disks is
// set, one series per host taken as a disk of one target - model_id and model_inst_id the same, disk_name each host.
type realtimeSwitchSeries struct {
	hosts               []string
	vmLabels, hostBasic bool
	disks               bool
	bkdb                bool
	zone                bool
	// metrics are the metrics each host reports, usage alone where empty; the query service answers any it is asked for,
	// switchSecondMetric with one more than the rest.
	metrics []string
	// everyRole has one process take every role, as a deployment of one Pod runs it: the Worker is the Control process.
	everyRole bool
	// configure changes the configuration both processes open with, nil for none.
	configure func(full *realtimeSwitchFull, cfg *config.Config)
	// opened is given the Worker before it starts, external its external dependencies before it opens.
	opened   func(*phaseTwoWorkerBundle)
	external func(*phaseTwoProductionExternalDependencies)
}

// openRealtimeSwitchFullOver opens the pipeline over document as the strategy and series as what is read.
func openRealtimeSwitchFullOver(t *testing.T, applying bool, document []byte, answers realtimeSwitchSeries) *realtimeSwitchFull {
	t.Helper()
	hosts, vmLabels, hostBasic := answers.hosts, answers.vmLabels, answers.hostBasic
	metrics := answers.metrics
	if len(metrics) == 0 {
		metrics = []string{"usage"}
	}
	address, redisClient := startPhaseTwoRedis(t)
	ctx := context.Background()
	full := &realtimeSwitchFull{t: t, clock: &atomic.Int64{}, redis: redisClient, sink: &recordingPhaseTwoEventSink{},
		hosts: hosts, vmLabels: vmLabels, hostBasic: hostBasic, disks: answers.disks, bkdb: answers.bkdb,
		zone: answers.zone, killed: map[*phaseTwoWorkerBundle]bool{}}
	full.polled.Store(float64(0))
	full.clock.Store(phaseTwoQueryableSlotBoundary())
	now := func() time.Time { return time.Unix(full.clock.Load(), 0) }
	for key, value := range map[string]any{"alarm-config.strategy_ids": "[" + switchStrategy + "]",
		"alarm-config.strategy_" + switchStrategy: document} {
		if err := redisClient.Set(ctx, key, value, 0).Err(); err != nil {
			t.Fatal(err)
		}
	}
	full.channel(applying)
	uq := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if full.failing.Load() {
			writer.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		writer.Header().Set("Content-Type", "application/json")
		var payload struct {
			EndTime      string `json:"end_time"`
			NotTimeAlign bool   `json:"not_time_align"`
			QueryList    []struct {
				FieldName string `json:"field_name"`
			} `json:"query_list"`
		}
		_ = json.NewDecoder(request.Body).Decode(&payload)
		end, err := strconv.ParseInt(payload.EndTime, 10, 64)
		if err != nil || end <= 0 {
			end = full.clock.Load()
		} else if end > 1_000_000_000_000 {
			end /= 1000
		}
		// The window's point, inside it.
		at := strconv.FormatInt((askedWindowEnd(end, payload.NotTimeAlign)-1)*1000, 10)
		answered := full.polled.Load().(float64)
		if len(payload.QueryList) == 1 && payload.QueryList[0].FieldName == switchSecondMetric {
			answered++
		}
		value := strconv.FormatFloat(answered, 'f', -1, 64)
		hosts := full.currentHosts()
		series := make([]string, 0, len(hosts))
		for index, host := range hosts {
			keys, values := `"host"`, `"`+host+`"`
			if full.disks {
				// A host model's plugin metric, a series a disk: the target identity and the disk.
				keys, values = `"disk_name","model_id","model_inst_id"`, `"`+host+`","cw-Host","8"`
			}
			if full.vmLabels {
				// An unaggregated query's series as the service returns it: every label of the series, those
				// VictoriaMetrics adds among them, and the two the platform leaves out of a REAL_TIME item's dimensions.
				keys = `"__name__","bk_cmdb_level","bk_supplier_id","db","host","result_table_id"`
				values = `"usage_value","[]","0","system","` + host + `","system.cpu"`
				if full.salted.Load() {
					// A salted table's series: the salt label among the others, each host in a bucket of its own.
					keys = `"__name__","bk_cmdb_level","bk_salt","bk_supplier_id","db","host","result_table_id"`
					values = `"usage_value","[]","` + strconv.Itoa(index) + `","0","system","` + host + `","system.cpu"`
				}
				if full.bkdb {
					keys, values = `"__bk_db__",`+keys, `"default",`+values
				}
				if full.zone {
					keys, values = keys+`,"zone"`, values+`,"z1"`
				}
			}
			series = append(series, `{"name":"_result0","columns":["_time","_result"],"types":["int64","float64"],`+
				`"group_keys":[`+keys+`],"group_values":[`+values+`],"values":[[`+at+`,`+value+`]]}`)
		}
		_, _ = writer.Write([]byte(`{"series":[` + strings.Join(series, ",") + `],"status":null,` +
			`"trace_id":"realtime-switch","is_partial":false,"result_table_id":["system.cpu"]}`))
	}))
	t.Cleanup(uq.Close)
	cfg := validGoAccessRuntimeConfig()
	cfg.Redis.Address = address
	withCompatibilityOutput(&cfg, address)
	// The space route on the same Redis, as the chart renders it (016 B15): system.cpu is a table no space shares.
	spaceRoute, spaceRouteKey := cfg.Redis.Connection(), realtimeSwitchSpaceRouteKey
	cfg.PlatformCache.SpaceRoute, cfg.PlatformCache.SpaceRouteKey = &spaceRoute, &spaceRouteKey
	cfg.Redis.StatePrefix = "alarmd-realtime-switch"
	cfg.PhaseTwo.Control.RefreshInterval = config.Duration(time.Millisecond)
	cfg.PhaseTwo.Access.UQEndpoint = uq.URL
	cfg.PhaseTwo.Access.MinReadyDelay = config.Duration(time.Millisecond)
	cfg.PhaseTwo.Access.DownstreamExecutionReserve = config.Duration(time.Millisecond)
	cfg.PhaseTwo.Worker.RegistrationTTL = config.Duration(6 * time.Hour)
	cfg.PhaseTwo.Worker.RegistrationRenewInterval = config.Duration(time.Minute)
	cfg.PhaseTwo.Ownership.ControlLeaderTTL = config.Duration(6 * time.Hour)
	cfg.PhaseTwo.Ownership.ControlLeaderRenewInterval = config.Duration(time.Minute)
	cfg.PhaseTwo.Ownership.LeaseTTL = config.Duration(6 * time.Hour)
	cfg.PhaseTwo.Ownership.LeaseRenewInterval = config.Duration(time.Minute)
	if answers.configure != nil {
		answers.configure(full, &cfg)
	}
	if !answers.everyRole {
		full.control = openSplitControlForFullPipeline(t, cfg, now, observability.NopObserver{}, uq.Client())
		cfg.Roles = roles.Set{roles.Worker}
	}
	cfg.PhaseTwo.RealtimeInput = config.RealtimeInputConfig{Clusters: map[string]*config.KafkaClusterConfig{
		switchCluster: {Brokers: []string{"192.0.2.20:9092"}, SASL: enginekafka.SASLNone}}}
	full.cfg = cfg
	external := phaseTwoProductionExternalDependencies{Now: now, HTTPClient: uq.Client(),
		PrepareEvents: preparedEvents(func(enginekafka.DecisionSinkConfig) (productionPhaseTwoEventSink, error) {
			return full.sink, nil
		}),
		AdditionalObserver: observability.ObserverFunc(func(_ context.Context, observation observability.Observation) {
			if observation.Result == observability.ResultSuccess && observation.Stage != observability.StageSlotCompleted &&
				!strings.HasPrefix(string(observation.Stage), "realtime_") && observation.NoDataEnd == "" && observation.MissedRoundsRead == nil {
				return
			}
			full.linesMu.Lock()
			full.lines = append(full.lines, observation)
			full.linesMu.Unlock()
		}),
		OpenRealtimeReader: func(cluster, topic string, _ func() time.Time, decode realtimeinput.Decoder, handle func(realtimeinput.Message)) (realtimeruntime.TopicReader, error) {
			if cluster != switchCluster || topic != switchTopic {
				t.Errorf("a reader of %s/%s, want %s/%s", cluster, topic, switchCluster, switchTopic)
			}
			reader := &switchReader{handle: handle, hosts: full.currentHosts(), vmLabels: full.vmLabels, hostBasic: full.hostBasic, decode: decode,
				disks: full.disks, metrics: metrics}
			full.reader.Store(reader)
			return reader, nil
		},
		OpenRealtimeCatchUp: func(string, string, time.Time, map[int32]realtimeinput.Position, realtimeinput.Decoder, func(realtimeinput.Message)) (realtimeruntime.CatchUpReader, error) {
			t.Error("a catch-up opened: the reader places no partition for a group taken over")
			return nil, context.Canceled
		}}
	if answers.external != nil {
		answers.external(&external)
	}
	full.openWorker = func(id string) {
		t.Helper()
		cfg, external := cfg, external
		cfg.PhaseTwo.Worker.ID, cfg.HTTP.Listen = id, reserveBundleAddress()
		external.RoleRuntime = openRoleRuntimeForTest(t, cfg)
		full.metrics = metric.NewRecorder(metric.BuildInfo{})
		full.reader.Store(nil)
		worker, err := openProductionPhaseTwoBundleWithDependencies(ctx, cfg, full.metrics,
			observability.Discard(observability.ComponentRuntime), newPhaseTwoApplicationHealth(),
			func(client redis.Cmdable, prefix string) (controlplane.StrategySource, error) {
				return controlplane.NewLegacyRedisStrategySource(client, prefix)
			},
			external)
		if err != nil {
			t.Fatal(err)
		}
		full.worker = worker
		if answers.everyRole {
			full.control = worker
		}
		if answers.opened != nil {
			answers.opened(worker)
		}
		if err := worker.Start(ctx); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := worker.Shutdown(context.Background()); err != nil && !full.killed[worker] {
				t.Error(err)
			}
		})
	}
	full.openWorker(cfg.PhaseTwo.Worker.ID)
	return full
}

// currentHosts is the hosts whose series the query service answers.
func (full *realtimeSwitchFull) currentHosts() []string {
	full.hostsMu.Lock()
	defer full.hostsMu.Unlock()
	return append([]string(nil), full.hosts...)
}

// reportOnly has only hosts report from now on, read in-process and polled alike: the others' series are gone.
func (full *realtimeSwitchFull) reportOnly(hosts ...string) {
	full.hostsMu.Lock()
	full.hosts = append([]string(nil), hosts...)
	full.hostsMu.Unlock()
	if reader := full.reader.Load(); reader != nil {
		reader.mu.Lock()
		reader.hosts = append([]string(nil), hosts...)
		reader.mu.Unlock()
	}
}

// channel writes the table's channel record, applying the item or not.
// realtimeSwitchSpaceRouteKey is the space route's hash, as the metadata writes it.
const realtimeSwitchSpaceRouteKey = "bkmonitorv3:spaces:space_to_result_table"

func (full *realtimeSwitchFull) channel(applying bool) {
	full.t.Helper()
	full.channelAppliedAt(applying, 1700000000)
}

// channelAppliedAt is channel with the record read back as applied at appliedAt (Unix seconds): an item it covers is
// judged for absence only controlplane.RealtimeNoDataGrace past it.
func (full *realtimeSwitchFull) channelAppliedAt(applying bool, appliedAt int64) {
	full.t.Helper()
	items := ""
	if applying {
		items = `{"strategy_id":` + switchStrategy + `,"item_id":11,"query_md5":"g1-full-query-md5"}`
	}
	full.channelOf(items, appliedAt)
}

// channelOf writes the table's channel record, applying the items given since appliedAt.
func (full *realtimeSwitchFull) channelOf(applied string, appliedAt int64) {
	full.t.Helper()
	items := `[` + applied + `]`
	kind := contract.RealtimeSourceCustomReport
	if full.hostBasic {
		kind = contract.RealtimeSourceBasereport
	}
	record := `{"topic":"` + switchTopic + `","kafka_cluster":"` + switchCluster + `","schema_version":1,"source_kind":"` + kind + `",` +
		`"phase":"Ok","applied_items":` + items + `,"applied_at":` + strconv.FormatInt(appliedAt, 10) + `,"refused_items":[]}`
	if err := full.redis.HSet(context.Background(), "alarm-config.realtime_channels", "__schema__", "1", "tenant-a|system.cpu", record).Err(); err != nil {
		full.t.Fatal(err)
	}
	if err := full.redis.HSet(context.Background(), realtimeSwitchSpaceRouteKey, "bkcc__2", `{"system.cpu":{"filters":[]}}`).Err(); err != nil {
		full.t.Fatal(err)
	}
}

// rounds runs the Leader's round and the Worker's at the clock as it is.
func (full *realtimeSwitchFull) rounds() {
	full.t.Helper()
	ctx := context.Background()
	if err := full.control.refreshAndReconcile(ctx, true); err != nil {
		full.t.Fatal(err)
	}
	if err := full.worker.refreshAndReconcile(ctx, true); err != nil {
		full.t.Fatal(err)
	}
}

// slot runs the Worker's due Slots at the clock as it is. The view is given a moment to settle and no more: after a
// switch a draining group never becomes executable, and a Slot of the group under test that the view refuses by name
// is asked again by the loop that calls this.
func (full *realtimeSwitchFull) slot() {
	full.t.Helper()
	ctx := context.Background()
	settleExecutableViewBestEffort(ctx, full.worker, 300*time.Millisecond)
	if err := full.worker.runScheduledOnce(ctx); err != nil {
		full.t.Fatalf("the Slot at %d: %v", full.clock.Load(), err)
	}
}

// eventsAt is the trigger events written for the Slot ending at end.
func (full *realtimeSwitchFull) eventsAt(end int64) []contract.TriggerEventV1 {
	full.sink.mu.Lock()
	defer full.sink.mu.Unlock()
	var events []contract.TriggerEventV1
	for _, event := range full.sink.events {
		if event.EvaluationTime == end && event.PlanRef.StrategyID == switchStrategy {
			events = append(events, event)
		}
	}
	return events
}

// held is how many realtime holdings the Worker has held so far.
func (full *realtimeSwitchFull) held() float64 {
	return counterValue(full.t, full.metrics, "alarmd_realtime_holds_total", map[string]string{"result": "held"})
}

// warmPolled runs the polled Plan's Slots, none crossing, until one is no longer warming up, and returns the next.
func (full *realtimeSwitchFull) warmPolled(polled execution.QueryGroupIdentity) int64 {
	full.t.Helper()
	slot := full.clock.Load()
	for warmed := false; !warmed; slot += 60 {
		if slot > full.clock.Load()+600 {
			full.diagnose()
			full.t.Fatal("the polled Plan did not warm up in ten Slots")
		}
		full.runPolled(polled, slot)
		warmed = full.completion(polled).ReasonCode != "HISTORY_WARMING"
	}
	return slot
}

// toRealtime has the channel apply the item, runs the rounds that compile it in process, and returns its Query
// Group and first Slot. The Worker's executable view is sent by the control stream on its own: on a loaded host the
// rounds can end before the view holds the new group, or before the Worker holds its runner. Either is asked again
// after the view is given a moment to settle and another round, until the test's deadline; any other refusal fails
// at once.
func (full *realtimeSwitchFull) toRealtime() (execution.QueryGroupIdentity, int64) {
	full.t.Helper()
	full.channel(true)
	return full.readInProcess()
}

// readInProcess is toRealtime with the channel's record as it stands.
func (full *realtimeSwitchFull) readInProcess() (execution.QueryGroupIdentity, int64) {
	full.t.Helper()
	for round := 0; round < 3; round++ {
		full.rounds()
	}
	group := full.realtimeGroup()
	var first execution.EvaluationTime
	testwait.Until(full.t, "the realtime Query Group's first Slot in the Worker's view", func() bool {
		var err error
		first, err = full.worker.realtimeNextSlot(context.Background(), group)
		if err == nil {
			return true
		}
		var view *scheduler.ViewNotExecutableError
		if !(errors.As(err, &view) && view.Reason == string(viewGateNotInView)) && !errors.Is(err, errFrozenPlanNotHeld) {
			full.diagnose()
			full.t.Fatalf("the realtime Query Group's first Slot: %v", err)
		}
		settleExecutableViewBestEffort(context.Background(), full.worker, 300*time.Millisecond)
		full.rounds()
		return false
	})
	return group, int64(first)
}

// realtimeSlot runs the in-process Slot at slot over one point of value in its period. The group's first Slot is read
// before any point, which holds the group and opens its reader. A point of the next period past the lateness closes
// the period by its watermark.
func (full *realtimeSwitchFull) realtimeSlot(group execution.QueryGroupIdentity, slot int64, value float64) {
	full.t.Helper()
	lateness := int64(realtimeperiod.Lateness / time.Second)
	if full.reader.Load() == nil {
		full.hold(slot)
	}
	full.reader.Load().point(value, (slot-30)*1000)
	full.reader.Load().point(10, (slot+lateness+1)*1000)
	if full.clock.Load() < slot+lateness+2 {
		full.clock.Store(slot + lateness + 2)
	}
	full.runRealtime(group, slot)
}

// hold has the group's first Slot, at slot, hold the group and open its reader at a clock its period cannot close by
// yet: one second past the period's end, where a caught-up reader's watermark - the clock less the lateness - is short
// of it. A hold at a clock past the lateness would let the period close by the clock before the case hands over its
// points, and each would arrive after its period closed: a case that comes to hold that late fails as it is. The clock
// is not moved back.
func (full *realtimeSwitchFull) hold(slot int64) {
	full.t.Helper()
	if at, lateness := full.clock.Load(), int64(realtimeperiod.Lateness/time.Second); at >= slot+lateness {
		full.t.Fatalf("a hold of the Slot at %d at %d, its lateness past: its period may close by the clock before a point is handed over", slot, at)
	}
	if full.clock.Load() < slot+1 {
		full.clock.Store(slot + 1)
	}
	full.slot()
	full.await("the Worker holds the realtime Query Group", func() bool { return full.held() >= 1 && full.reader.Load() != nil })
}

// closeGate has a ready worker of another build join that does not declare realtime input: the gate closes, and the
// next Catalog reads the item polled again. Its build's digests keep every placement off it. It is this build with the
// realtime input left out of its configuration; a worker of the build before does not know the capability at all,
// which is the same to the gate - neither declares it.
func (full *realtimeSwitchFull) closeGate() {
	full.t.Helper()
	ctx := context.Background()
	store, err := ownership.NewRedisStoreWithClient(full.redis, productionPhaseTwoPrefix(full.cfg.Redis.StatePrefix, "ownership"))
	if err != nil {
		full.t.Fatal(err)
	}
	plain := full.cfg
	plain.PhaseTwo.RealtimeInput = config.RealtimeInputConfig{}
	old, err := phaseTwoWorkerRegistration(plain, ownership.WorkerReady, time.Unix(full.clock.Load(), 0), nil, nil, viewStreamIdentity{})
	if err != nil {
		full.t.Fatal(err)
	}
	old.WorkerID, old.CapabilitiesDigest, old.ExecutionContractDigest = "worker-old", "another-build", "another-build"
	if err := store.RegisterWorker(ctx, old); err != nil {
		full.t.Fatal(err)
	}
	for round := 0; round < 3; round++ {
		full.rounds()
	}
}

// A REAL_TIME item switched from its polled read to its in-process one runs on: its trigger count carries across
// the switch, a crossing before it and one after alerting as two of five, at the first in-process Slot and once
// (016 B7 section 4).
func TestARealtimeItemSwitchedToItsInProcessReadRunsOnItsTriggerCount(t *testing.T) {
	full := openRealtimeSwitchFull(t, false)
	// Polled: the channel has not applied the item. The new Plan warms up without crossing; then one Slot crosses, one
	// of two.
	polled := full.onlyGroup()
	polledEnd := full.warmPolled(polled)
	full.polled.Store(float64(90))
	full.runPolled(polled, polledEnd)
	if events := full.eventsAt(polledEnd); len(events) != 0 {
		t.Fatalf("the polled Slot at %d wrote %d events, want none on one crossing of two", polledEnd, len(events))
	}
	// The channel applies the item: the next Catalog reads it in process.
	group, boundary := full.toRealtime()
	t.Logf("polled Slot %d, realtime Query Group %s from %d", polledEnd, group, boundary)
	if boundary != polledEnd+60 {
		full.diagnose()
		t.Fatalf("the first in-process Slot is %d, the last polled one %d: want the period after it, none left unjudged", boundary, polledEnd)
	}
	full.realtimeSlot(group, boundary, 90)
	// The crossing before the switch and this one are two of five: the alert, once. Written early as its point
	// arrived and again as the period closed, under one event id, which the output is idempotent on (016 B5).
	if ids := full.eventIDsAt(boundary); len(ids) != 1 {
		full.diagnose()
		t.Fatalf("the first in-process Slot at %d wrote events %v, want one event id: the trigger count runs on across the switch", boundary, ids)
	}
}

// A REAL_TIME item read in process and switched back to its polled read - a ready worker that does not declare
// realtime input joins and the gate closes - runs on in the Query Group it was polled in before: the group reopens
// its retired timeline and the Plan, active all along under the realtime group, is not warmed up (016 B7 section
// 4.2). Its trigger count carries across both switches: a crossing at the last in-process Slot and one at the first
// polled Slot after are two of five, alerting there and once; the in-process Slots after the first are not warming
// either.
func TestARealtimeItemSwitchedBackToItsPolledReadRunsOnItsTriggerCount(t *testing.T) {
	full := openRealtimeSwitchFull(t, false)
	polled := full.onlyGroup()
	first := full.warmPolled(polled)
	group, boundary := full.toRealtime()
	if boundary != first {
		full.diagnose()
		t.Fatalf("the first in-process Slot is %d, want %d: the period after the last polled one", boundary, first)
	}
	full.realtimeSlot(group, boundary, 10)
	if reason := full.completion(group).ReasonCode; reason == "HISTORY_WARMING" {
		t.Fatalf("the first in-process Slot warmed up (%s): the Plan ran on from its polled read", reason)
	}
	full.realtimeSlot(group, boundary+60, 90)
	if ids := full.eventIDsAt(boundary + 60); len(ids) != 0 {
		t.Fatalf("the in-process Slot at %d wrote events %v, want none on one crossing of two", boundary+60, ids)
	}
	full.closeGate()
	back := boundary + 120
	full.polled.Store(float64(90))
	full.runPolled(polled, back)
	t.Logf("realtime Slots %d and %d, polled again from %d", boundary, boundary+60, back)
	if ids := full.eventIDsAt(back); len(ids) != 1 {
		full.diagnose()
		t.Fatalf("the first polled Slot after the switch back at %d wrote events %v, want one event id: the trigger count runs on", back, ids)
	}
}

// eventIDsAt is the distinct ids of the trigger events written for the Slot ending at end.
func (full *realtimeSwitchFull) eventIDsAt(end int64) []string {
	var ids []string
	for _, event := range full.eventsAt(end) {
		if !slices.Contains(ids, event.EventID) {
			ids = append(ids, event.EventID)
		}
	}
	return ids
}

// runPolled runs the polled Slot at slot to its completion: at once past it, and else a lease renewal later - after a
// switch the view lets a Slot of the group through once the lease brings the group's new timeline - and so on.
func (full *realtimeSwitchFull) runPolled(group execution.QueryGroupIdentity, slot int64) {
	full.t.Helper()
	renewal := int64(full.cfg.PhaseTwo.Ownership.LeaseRenewInterval.Duration() / time.Second)
	for wait := int64(1); wait <= 1+4*renewal; wait += renewal {
		full.clock.Store(slot + wait)
		full.rounds()
		full.slot()
		deadline := time.Now().Add(500 * time.Millisecond)
		for time.Now().Before(deadline) { // fixed-wait: a Slot dispatched commits on its own goroutine; one not done in this try is due later on the case's clock, which the loop moves
			if full.completed(group, slot) {
				last := full.completion(group)
				full.t.Logf("the polled Slot at %d completed at %d: %s %s", slot, slot+wait, last.Kind, last.ReasonCode)
				return
			}
			time.Sleep(20 * time.Millisecond) // fixed-wait: the poll interval of the try above
		}
	}
	full.diagnose()
	full.t.Fatalf("the polled Slot at %d did not complete within four lease renewals past it", slot)
}

// runRealtime runs the in-process Slot at slot to its completion. The Slot waits for its period to close and is
// asked again on the Worker's clock: the case moves it five seconds at a time, short of the period's clock fallback
// (realtimeperiod.ClockLag past its lateness), so the period closes by its watermark.
func (full *realtimeSwitchFull) runRealtime(group execution.QueryGroupIdentity, slot int64) {
	full.t.Helper()
	fallback := slot + int64((realtimeperiod.Lateness+realtimeperiod.ClockLag)/time.Second)
	for at := full.clock.Load(); at < fallback; at += 15 {
		full.clock.Store(at)
		full.slot()
		deadline := time.Now().Add(time.Second)
		for time.Now().Before(deadline) { // fixed-wait: a Slot dispatched commits on its own goroutine; one not done in this try is asked again on the case's clock, which the loop moves
			if full.completed(group, slot) {
				last := full.completion(group)
				full.t.Logf("the in-process Slot at %d completed at %d: %s %s", slot, at, last.Kind, last.ReasonCode)
				return
			}
			time.Sleep(20 * time.Millisecond) // fixed-wait: the poll interval of the try above
		}
	}
	full.diagnose()
	full.t.Fatalf("the in-process Slot at %d did not complete before its clock fallback", slot)
}

// completion is group's last completed Slot as its Progress records it, nil before any.
func (full *realtimeSwitchFull) completion(group execution.QueryGroupIdentity) *execution.LastCompletionSummary {
	loaded, err := ownershipOf(full.t, full.worker).dependencies.Progress.LoadProgress(context.Background(), execution.ProgressIdentity{QueryGroup: group})
	if err != nil || loaded.Progress == nil {
		return nil
	}
	return loaded.Progress.LastCompletion
}

// completed is whether the Slot at slot is the last group completed.
func (full *realtimeSwitchFull) completed(group execution.QueryGroupIdentity, slot int64) bool {
	last := full.completion(group)
	return last != nil && int64(last.Slot) >= slot
}

// onlyGroup is the one Query Group the Worker holds.
func (full *realtimeSwitchFull) onlyGroup() execution.QueryGroupIdentity {
	full.t.Helper()
	full.worker.mu.RLock()
	defer full.worker.mu.RUnlock()
	if len(full.worker.queryGroups) != 1 {
		full.t.Fatalf("the Worker holds %v, want one Query Group", full.worker.queryGroups)
	}
	return full.worker.queryGroups[0]
}

// await waits for done up to the test's deadline, and says where the switch stands before failing.
func (full *realtimeSwitchFull) await(what string, done func() bool) {
	full.t.Helper()
	deadline := testwait.Deadline(full.t)
	for !done() {
		if time.Now().After(deadline) {
			full.diagnose()
			full.t.Fatalf("%s did not happen before the test's deadline", what)
		}
		time.Sleep(20 * time.Millisecond) // fixed-wait: the poll interval of a wait bounded by the test's deadline
	}
}

// realtimeGroup is the Query Group of the current publication that carries a realtime part.
func (full *realtimeSwitchFull) realtimeGroup() execution.QueryGroupIdentity {
	full.t.Helper()
	ctx := context.Background()
	repository, err := controlplane.NewRedisCatalogRepository(full.redis, productionPhaseTwoPrefix("alarmd-realtime-switch", "catalog"), time.Hour)
	if err != nil {
		full.t.Fatal(err)
	}
	groups, err := currentRealtimeGroups(repository)(ctx)
	if err != nil || len(groups.Realtime) != 1 {
		full.diagnose()
		full.t.Fatalf("the publication's realtime Query Groups %v (%v), want one", groups, err)
	}
	for group := range groups.Realtime {
		return group
	}
	return ""
}

// diagnose says where the switch stands: the strategy's dispositions, the gate, the Worker's Query Groups and its
// holdings.
func (full *realtimeSwitchFull) diagnose() {
	full.t.Helper()
	ctx := context.Background()
	repository, err := controlplane.NewRedisCatalogRepository(full.redis, productionPhaseTwoPrefix("alarmd-realtime-switch", "catalog"), time.Hour)
	if err != nil {
		full.t.Fatal(err)
	}
	if audit, err := repository.LoadLatestAudit(ctx); err == nil {
		for _, disposition := range audit.Dispositions {
			if disposition.SourceID == switchStrategy {
				full.t.Logf("disposition %+v", disposition)
			}
		}
	} else {
		full.t.Logf("audit: %v", err)
	}
	read, readErr := controlplane.ReadRealtimeChannels(ctx, full.redis, "alarm-config")
	full.t.Logf("channels read %+v (%v)", read, readErr)
	if published := ownershipOf(full.t, full.control).LastRebalance(); published != nil {
		full.t.Logf("gate %+v", published.RealtimeInput)
	}
	full.worker.mu.RLock()
	full.t.Logf("worker query groups %v", full.worker.queryGroups)
	full.worker.mu.RUnlock()
	for _, result := range realtimeruntime.HoldResults() {
		full.t.Logf("holds{%s} = %v", result, counterValue(full.t, full.metrics, "alarmd_realtime_holds_total", map[string]string{"result": result}))
	}
	full.t.Logf("slots refused: %v", counterValue(full.t, full.metrics, "alarmd_realtime_slots_refused_total", map[string]string{"detail": "realtime=input_unconfigured"}))
	for _, outcome := range realtimeruntime.PointOutcomes() {
		if value := counterValue(full.t, full.metrics, "alarmd_realtime_points_total", map[string]string{"outcome": outcome}); value > 0 {
			full.t.Logf("points{%s} = %v", outcome, value)
		}
	}
	for _, result := range observability.RealtimeEarlyPointResults() {
		if value := counterValue(full.t, full.metrics, "alarmd_realtime_early_points_total", map[string]string{"result": result}); value > 0 {
			full.t.Logf("early points{%s} = %v", result, value)
		}
	}
	for _, cell := range observability.RealtimeEarlyFailureCells() {
		if value := counterValue(full.t, full.metrics, "alarmd_realtime_early_failures_total", map[string]string{"result": cell[0], "cause": cell[1]}); value > 0 {
			full.t.Logf("early failures{%s,%s} = %v", cell[0], cell[1], value)
		}
	}
	full.worker.mu.RLock()
	groups := append([]execution.QueryGroupIdentity(nil), full.worker.queryGroups...)
	full.worker.mu.RUnlock()
	for _, group := range groups {
		if loaded, err := ownershipOf(full.t, full.worker).dependencies.Progress.LoadProgress(ctx, execution.ProgressIdentity{QueryGroup: group}); err == nil && loaded.Progress != nil {
			full.t.Logf("progress %.8s next %d last full %d completion %s %+v gap %+v", group, loaded.Progress.NextSlot, loaded.Progress.LastFullSlot,
				loaded.Progress.LastCompletionKind, loaded.Progress.LastCompletion, loaded.Progress.CurrentOrRecentGap)
			full.t.Logf("progress %.8s missed %+v asked again %+v", group, loaded.Progress.Missed, loaded.Progress.LastReask)
		}
	}
	for _, group := range groups {
		loaded, err := ownershipOf(full.t, full.worker).dependencies.Progress.LoadProgress(ctx, execution.ProgressIdentity{QueryGroup: group})
		if err != nil || loaded.Progress == nil {
			continue
		}
		if record, err := ownershipOf(full.t, full.control).dependencies.Store.ReadAssignment(ctx, group); err == nil {
			full.t.Logf("assignment %.8s to %s generation %d reason %s", group, record.DesiredWorkerID, record.AssignmentGeneration, record.PlacementReason)
		} else {
			full.t.Logf("assignment %.8s: %v", group, err)
		}
		full.worker.mu.RLock()
		_, running := full.worker.runners[group]
		full.worker.mu.RUnlock()
		full.t.Logf("runner %.8s on the Worker: %t", group, running)
		for _, at := range []execution.EvaluationTime{loaded.Progress.LastFullSlot, loaded.Progress.NextSlot,
			execution.EvaluationTime(full.clock.Load()/60*60 - 60)} {
			schedule, err := ownershipOf(full.t, full.worker).dependencies.Catalog.ReadFrozenSchedule(ctx, group, at)
			if err != nil {
				full.t.Logf("schedule %.8s at %d: %v", group, at, err)
				continue
			}
			full.t.Logf("schedule %.8s at %d: segment [%d, %v) publication %d", group, at, schedule.Segment.Start,
				schedule.Segment.End, schedule.Segment.Publication.PublicationEpoch)
		}
	}
	full.linesMu.Lock()
	for _, line := range full.lines {
		full.t.Logf("line %s/%s %s %s slot %d qg %.8s: %v", line.Component, line.Stage, line.Result, line.ReasonCode,
			line.Trace.EvaluationTime, line.Trace.QueryGroupKey, line.Err)
		if line.MissedRoundsRead != nil {
			full.t.Logf("missed rounds %+v", *line.MissedRoundsRead)
		}
	}
	full.linesMu.Unlock()
	full.sink.mu.Lock()
	for _, event := range full.sink.events {
		full.t.Logf("event at %d %s level %d id %s digest %.12s", event.EvaluationTime, event.EventKind, event.PrimaryLevelID, event.EventID, event.EventSemanticDigest)
	}
	full.sink.mu.Unlock()
}

// unjudged is the in-process Slots from first up to before until that completed without judging their period: the
// last line each wrote on completing, read from the Worker's lines.
func (full *realtimeSwitchFull) unjudged(group execution.QueryGroupIdentity, first, until int64) []int64 {
	full.linesMu.Lock()
	defer full.linesMu.Unlock()
	outcome := map[int64]observability.ReasonCode{}
	for _, line := range full.lines {
		if line.Stage != observability.StageSlotCompleted || line.Trace.QueryGroupKey != string(group) ||
			line.Result == observability.ResultRetrying {
			continue
		}
		outcome[line.Trace.EvaluationTime] = line.ReasonCode
	}
	var unjudged []int64
	for slot := first; slot < until; slot += 60 {
		if reason, completed := outcome[slot]; !completed || reason != observability.ReasonNone {
			unjudged = append(unjudged, slot)
		}
	}
	return unjudged
}

// A switch back to the polled read while an in-process Slot waits for its period to close - the period over, its
// watermark not yet past its lateness - leaves at most one period no read judges (016 B7 section 4.3). The waiting
// Slot was frozen before the switch and completes under its contract; the polled read runs from the first Slot of
// its reopened timeline, the period after the one that was still to come in process.
func TestASwitchBackWhileAnInProcessSlotWaitsLeavesAtMostOnePeriodUnjudged(t *testing.T) {
	full := openRealtimeSwitchFull(t, false)
	polled := full.onlyGroup()
	full.warmPolled(polled)
	group, boundary := full.toRealtime()
	full.realtimeSlot(group, boundary, 10)
	// The next period's point, and no point past its lateness: its Slot waits.
	waiting := boundary + 60
	full.reader.Load().point(10, (waiting-30)*1000)
	full.clock.Store(waiting + 10)
	full.slot()
	full.closeGate()
	full.closeOut(waiting)
	full.runPolled(polled, waiting+60)
	if unjudged := full.unjudged(group, boundary, waiting+60); len(unjudged) > 1 {
		full.diagnose()
		t.Fatalf("in-process Slots %v left their periods unjudged across the switch, want at most one", unjudged)
	}
}

// The same switch while the input lags more than a period behind: two in-process Slots wait, neither period's
// watermark past its lateness. Still at most one period goes unjudged: the Slots are frozen one after another, the one
// waiting completes under its contract, and it waits no longer than its clock fallback, less than two periods, so
// only the Slot after it can be frozen after the switch and find its Plan gone (016 B7 section 4.3).
func TestASwitchBackWhileTheInputLagsLeavesAtMostOnePeriodUnjudged(t *testing.T) {
	full := openRealtimeSwitchFull(t, false)
	polled := full.onlyGroup()
	full.warmPolled(polled)
	group, boundary := full.toRealtime()
	full.hold(boundary)
	full.reader.Load().point(10, (boundary-30)*1000)
	full.reader.Load().point(10, (boundary+30)*1000)
	full.clock.Store(boundary + 70)
	full.slot()
	full.closeGate()
	full.closeOut(boundary + 60)
	full.runPolled(polled, boundary+120)
	if unjudged := full.unjudged(group, boundary, boundary+120); len(unjudged) > 1 {
		full.diagnose()
		t.Fatalf("in-process Slots %v left their periods unjudged across the switch, want at most one", unjudged)
	}
}

// closeOut has the input go on past the period ending at slot - its watermark past the lateness - and runs the
// Worker's Slots on the clock up to it.
func (full *realtimeSwitchFull) closeOut(slot int64) {
	full.t.Helper()
	lateness := int64(realtimeperiod.Lateness / time.Second)
	full.reader.Load().point(10, (slot+lateness+1)*1000)
	if full.clock.Load() < slot+lateness+2 {
		full.clock.Store(slot + lateness + 2)
	}
	full.slot()
	full.slot()
}

// alertsPerHost has the events written for the Slot ending at end be one alert per host, each carrying its series'
// own dimension alone - none of the labels VictoriaMetrics adds or the platform leaves out of a REAL_TIME item's
// dimensions. An event written early and again as its period closes is one alert, under one event id.
func (full *realtimeSwitchFull) alertsPerHost(end int64, hosts []string) {
	full.t.Helper()
	ids := map[string]string{}
	for _, event := range full.eventsAt(end) {
		dimensions := event.RecordRef.Dimensions
		var host string
		if len(dimensions) != 1 || json.Unmarshal(dimensions["host"], &host) != nil {
			full.diagnose()
			full.t.Fatalf("an event of the Slot at %d has dimensions %v, want its series' host alone", end, dimensions)
		}
		if id, seen := ids[host]; seen && id != event.EventID {
			full.diagnose()
			full.t.Fatalf("the Slot at %d wrote events %s and %s for %s, want one alert", end, id, event.EventID, host)
		}
		ids[host] = event.EventID
	}
	for _, host := range hosts {
		if _, alerted := ids[host]; !alerted {
			full.diagnose()
			full.t.Fatalf("the Slot at %d alerted for %v, want each of %v", end, ids, hosts)
		}
	}
	if len(ids) != len(hosts) {
		full.diagnose()
		full.t.Fatalf("the Slot at %d alerted for %v, want %v alone", end, ids, hosts)
	}
}

// A REAL_TIME item of two series read polled is judged per series: each is identified by all its labels, less those
// VictoriaMetrics adds and those the platform leaves out of a REAL_TIME item's dimensions, and alerts on its own.
func TestARealtimeItemOfTwoSeriesReadPolledAlertsPerSeries(t *testing.T) {
	hosts := []string{"192.0.2.11", "192.0.2.12"}
	full := openRealtimeSwitchFullOf(t, false, hosts, true)
	polled := full.onlyGroup()
	end := full.warmPolled(polled)
	full.polled.Store(float64(90))
	full.runPolled(polled, end)
	full.runPolled(polled, end+60)
	full.alertsPerHost(end+60, hosts)
}

// A REAL_TIME item of two series switched from its polled read to its in-process one runs on per series: a series is
// the same series both ways - the polled read's labels, less those VictoriaMetrics adds and the platform leaves out,
// are the in-process read's - so each one's trigger count carries across the switch, a crossing before it and one
// after alerting as two of five.
func TestARealtimeItemOfTwoSeriesSwitchedToItsInProcessReadRunsOnPerSeries(t *testing.T) {
	hosts := []string{"192.0.2.11", "192.0.2.12"}
	full := openRealtimeSwitchFullOf(t, false, hosts, true)
	polled := full.onlyGroup()
	polledEnd := full.warmPolled(polled)
	full.polled.Store(float64(90))
	full.runPolled(polled, polledEnd)
	if events := full.eventsAt(polledEnd); len(events) != 0 {
		t.Fatalf("the polled Slot at %d wrote %d events, want none on one crossing of two", polledEnd, len(events))
	}
	group, boundary := full.toRealtime()
	if boundary != polledEnd+60 {
		full.diagnose()
		t.Fatalf("the first in-process Slot is %d, the last polled one %d: want the period after it", boundary, polledEnd)
	}
	full.realtimeSlot(group, boundary, 90)
	full.alertsPerHost(boundary, hosts)
}

// A REAL_TIME item of one series switched to its in-process read alerts with its series' dimensions, as one of two does:
// an in-process record of a lone series keeps every label but those the item's contract excludes, so its event is not
// one of no dimensions.
func TestARealtimeItemOfOneSeriesSwitchedToItsInProcessReadAlertsWithItsDimensions(t *testing.T) {
	hosts := []string{"192.0.2.11"}
	full := openRealtimeSwitchFullOf(t, false, hosts, true)
	polled := full.onlyGroup()
	polledEnd := full.warmPolled(polled)
	full.polled.Store(float64(90))
	full.runPolled(polled, polledEnd)
	if events := full.eventsAt(polledEnd); len(events) != 0 {
		t.Fatalf("the polled Slot at %d wrote %d events, want none on one crossing of two", polledEnd, len(events))
	}
	group, boundary := full.toRealtime()
	if boundary != polledEnd+60 {
		full.diagnose()
		t.Fatalf("the first in-process Slot is %d, the last polled one %d: want the period after it", boundary, polledEnd)
	}
	full.realtimeSlot(group, boundary, 90)
	full.alertsPerHost(boundary, hosts)
}

// A REAL_TIME item read polled runs on across its table's salting: a series the query service answers with the salt
// label is the series it answered before without it - the label is a system one, no dimension - so a crossing before
// the table was salted and one after alert as two of five, once per host, each under its host alone.
func TestARealtimeItemReadPolledRunsOnAcrossItsTablesSalting(t *testing.T) {
	hosts := []string{"192.0.2.11", "192.0.2.12"}
	full := openRealtimeSwitchFullOf(t, false, hosts, true)
	polled := full.onlyGroup()
	end := full.warmPolled(polled)
	full.polled.Store(float64(90))
	full.runPolled(polled, end)
	if events := full.eventsAt(end); len(events) != 0 {
		t.Fatalf("the polled Slot at %d wrote %d events, want none on one crossing of two", end, len(events))
	}
	full.salted.Store(true)
	full.runPolled(polled, end+60)
	full.alertsPerHost(end+60, hosts)
}
