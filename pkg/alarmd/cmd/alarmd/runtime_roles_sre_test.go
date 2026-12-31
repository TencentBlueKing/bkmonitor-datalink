// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License.

package main

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/go-redis/redis/v8"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/config"
	enginekafka "github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/kafka"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/metric"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/obchannel"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/roles"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/sre/rollout"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/sre/uq"
)

func TestSREProvidersAreRegisteredOnlyByTheChannelRole(t *testing.T) {
	address, _ := startPhaseTwoRedis(t)
	for _, selected := range []roles.Set{nil, {roles.Control, roles.Worker, roles.Channel}, {roles.Control, roles.Channel}, {roles.Channel}, {roles.Control}, {roles.Worker}} {
		t.Run(selected.String(), func(t *testing.T) {
			cfg := roleChannelAuthConfig(address)
			cfg.Roles = selected
			runtime, err := openProductionRoleChannel(cfg, ChannelBinding{})
			if err != nil {
				t.Fatal(err)
			}
			defer runtime.Close()
			for _, operation := range []string{"node.exec", "node.execution.get", "node.execution.cancel", "pod.targets", "pod.get", "pod.logs", "pod.exec", "pod.delete", "workload.restart", "workload.scale", "secret.get", "configmap.get", "uq.egresses", "uq.query", "uq.trace", "log.count", "log.search"} {
				present := runtime.Executor.OperationContractRevision(operation) != ""
				if present != cfg.HasRole(roles.Channel) {
					t.Fatalf("%s registered in roles %v: %v", operation, selected, present)
				}
			}
		})
	}
}

func TestSREQueryReusesCurrentUQEndpointAndSource(t *testing.T) {
	var calls int
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.URL.Path != "/prefix/query/ts/" || r.Header.Get("Bk-Query-Source") != config.DefaultQuerySource || r.Header.Get("X-Bk-Tenant-Id") != "tenant-fixture" || r.Header.Get("X-Bk-Scope-Space-Uid") != "scope-fixture" || r.Header.Get("X-Bkapi-Jwt") != "" {
			t.Errorf("SRE query diverged from the current native UQ connection: %s", r.URL.Path)
		}
		_, _ = io.WriteString(w, `{"series":[]}`)
	}))
	defer backend.Close()
	cfg := config.Default()
	cfg.PhaseTwo.Access.UQEndpoint = backend.URL + "/prefix"
	cfg.PhaseTwo.Access.QuerySource = ""
	cfg.SRE.UQ.Egresses = []uq.Egress{{Name: "current", Tenants: []string{"tenant-fixture"}, Spaces: []string{"scope-fixture"}, Endpoints: []uq.Endpoint{{Path: "/query/ts/", StartField: "start_time", EndField: "end_time", TimeUnit: "s"}}}}
	operations, closeProvider, err := channelSREOperations(cfg, ChannelBinding{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer closeProvider()
	for _, operation := range operations {
		if operation.ID != "uq.query" {
			continue
		}
		out := operation.Run(context.Background(), obchannel.Params{"egress": "current", "endpoint": "/query/ts/", "tenant": "tenant-fixture", "space": "scope-fixture", "body": map[string]any{"start_time": "1700000000", "end_time": "1700000060", "query_list": []any{map[string]any{"table_id": "fixture.metric", "field_name": "value"}}}})
		if out.Error != nil || !out.Complete || calls != 1 {
			t.Fatalf("current runtime UQ was not used: %+v; calls=%d", out, calls)
		}
		return
	}
	t.Fatal("UQ query operation is missing")
}

// The audit sink writes one sre_action line per call, Info when it was done
// and Warn otherwise, with who, what and where -- an execution's command
// line too -- and counts it under its operation and result; every cell of the count exists once it is wired.
func TestTheSREAuditSinkWritesALineAndCountsTheCall(t *testing.T) {
	var out bytes.Buffer
	recorder := metric.NewRecorder(metric.BuildInfo{})
	sink := sreAuditSink(observability.New("channel", &out), recorder)
	sink(obchannel.SREAction{Op: "pod.delete", Namespace: "fixture", Kind: "Pod", Name: "web-0", UID: "pod-uid", Result: obchannel.SREResultTargetChanged, Code: "target_changed", SessionID: "session-1", RequestID: "request-1", DurationMS: 5})
	line := out.String()
	for _, part := range []string{`"stage":"sre_action"`, `"level":"WARN"`, `"op":"pod.delete"`, `"namespace":"fixture"`, `"session_id":"session-1"`, `"request_id":"request-1"`, `"result":"target_changed"`} {
		if !strings.Contains(line, part) {
			t.Fatalf("line lacks %s: %s", part, line)
		}
	}
	if strings.Contains(line, `"argv"`) {
		t.Fatalf("a call without a command line writes argv: %s", line)
	}
	out.Reset()
	sink(obchannel.SREAction{Op: "pod.exec", Namespace: "fixture", Kind: "Pod", Name: "web-0/web", Result: obchannel.SREResultDone, Argv: "/bin/sh -s"})
	if line := out.String(); !strings.Contains(line, `"argv":"/bin/sh -s"`) {
		t.Fatalf("an execution's line lacks its command line: %s", line)
	}
	families, err := recorder.Gatherer().Gather()
	if err != nil {
		t.Fatal(err)
	}
	cells, counted := 0, 0.0
	for _, family := range families {
		if family.GetName() != "alarmd_sre_actions_total" {
			continue
		}
		for _, series := range family.Metric {
			cells++
			labels := map[string]string{}
			for _, pair := range series.Label {
				labels[pair.GetName()] = pair.GetValue()
			}
			if labels["op"] == "pod.delete" && labels["result"] == "target_changed" {
				counted = series.GetCounter().GetValue()
			}
		}
	}
	if cells != len(obchannel.SREActionOps)*len(obchannel.SREActionResults) || counted != 1 {
		t.Fatalf("cells %d counted %v, want every cell and the call once", cells, counted)
	}
}

// An image change that ended writes one sre_rollout line - Warn unless it
// completed - with the receipt and both images, and counts under its final
// state; every final state has its cell once it is wired.
func TestTheRolloutSinkWritesALineAndCountsTheEnd(t *testing.T) {
	var out bytes.Buffer
	recorder := metric.NewRecorder(metric.BuildInfo{})
	sink := sreRolloutSink(observability.New("channel", &out), recorder)
	sink(rollout.Record{ID: "receipt-1", Namespace: "fixture", Name: "web", Container: "web", Previous: "web:v1", Image: "web:v2",
		State: rollout.StateReverted, SessionID: "session-1", StartedAt: 1000, EndedAt: 61000})
	line := out.String()
	for _, part := range []string{`"stage":"sre_rollout"`, `"level":"WARN"`, `"receipt_id":"receipt-1"`, `"previous_image":"web:v1"`, `"image":"web:v2"`, `"result":"reverted"`} {
		if !strings.Contains(line, part) {
			t.Fatalf("line lacks %s: %s", part, line)
		}
	}
	families, err := recorder.Gatherer().Gather()
	if err != nil {
		t.Fatal(err)
	}
	cells, counted := 0, 0.0
	for _, family := range families {
		if family.GetName() != "alarmd_sre_rollouts_total" {
			continue
		}
		for _, series := range family.Metric {
			cells++
			if series.Label[0].GetValue() == rollout.StateReverted {
				counted = series.GetCounter().GetValue()
			}
		}
	}
	if cells != len(rollout.FinalStates) || counted != 1 {
		t.Fatalf("cells %d counted %v, want every final state and the end once", cells, counted)
	}
}

// The credentials this process holds are the redaction's literal secrets:
// the CLI administrator key, the link control plane JWT secret, and every Redis
// connection's password and Sentinel password - the runtime store, each
// platform cache on a Redis of its own (strategy, CMDB, dynamic config,
// target groups) and the compatibility service Redis -, every Kafka's
// password and the span export's token. A username is none.
func TestTheRedactionKnowsEveryCredentialTheDeploymentHolds(t *testing.T) {
	cfg := config.Default()
	cfg.CLI.AdminKey = "fixture-admin-key"
	cfg.PhaseTwo.Linkd.ControlPlane.JWTSecret = "fixture-linkd-secret"
	cfg.Redis.Password = "fixture-redis-password"
	cfg.Redis.SentinelPassword = "fixture-sentinel-password"
	// Every platform cache on a Redis of its own, and the compatibility
	// service and pod cache Redis, each with its own credentials.
	own := func(name string) *config.RedisConnectionConfig {
		return &config.RedisConnectionConfig{Address: name + ".example.test:6379", Password: "fixture-" + name + "-password", SentinelPassword: "fixture-" + name + "-sentinel"}
	}
	cfg.PlatformCache.Strategy, cfg.PlatformCache.CMDB = own("strategy"), own("cmdb")
	cfg.PlatformCache.DynamicConfig, cfg.PlatformCache.TargetGroup = own("dynamic"), own("group")
	prefix := "fixture-groups"
	cfg.PlatformCache.DynamicGroupKeyPrefix = &prefix
	cfg.Kafka.LegacyAdapter.ServiceRedis = *own("service")
	cfg.Kafka.LegacyAdapter.PodCache = &config.LegacyPodCacheConfig{Connection: *own("pods")}
	cfg.SRE.Feed.Kafka = &config.KafkaClusterConfig{Brokers: []string{"192.0.2.20:9092"}, SASL: enginekafka.SASLSCRAMSHA512, Username: "feeder", Password: "fixture-feed-password"}
	cfg.Kafka.SASL, cfg.Kafka.Username, cfg.Kafka.Password = enginekafka.SASLPlain, "writer", "fixture-events-password"
	cfg.PhaseTwo.RealtimeInput.Clusters = map[string]*config.KafkaClusterConfig{
		"default": {Brokers: []string{"192.0.2.21:9092"}, SASL: enginekafka.SASLPlain, Username: "reader", Password: "fixture-realtime-password"}}
	cfg.PhaseTwo.Tracing.Token = "fixture-span-token"
	known := map[string]bool{}
	for _, value := range cfg.Secrets() {
		known[value] = true
	}
	want := []string{"fixture-admin-key", "fixture-linkd-secret", "fixture-redis-password", "fixture-sentinel-password", "fixture-feed-password",
		"fixture-events-password", "fixture-realtime-password", "fixture-span-token"}
	for _, name := range []string{"strategy", "cmdb", "dynamic", "group", "service", "pods"} {
		want = append(want, "fixture-"+name+"-password", "fixture-"+name+"-sentinel")
	}
	for _, want := range want {
		if !known[want] {
			t.Fatalf("the redaction does not know %q: %v", want, known)
		}
	}
	for _, username := range []string{"feeder", "writer", "reader"} {
		if known[username] {
			t.Fatalf("%q is a username, not a credential to leave out", username)
		}
	}
}

// The feed is built only where the deployment states its cluster, its registry in the runtime store: with no cluster
// the operations say feed_unconfigured (no reason of the channel's own), and with no store they say why.
func TestTheFeedIsBuiltOnlyWhereItsClusterIsStated(t *testing.T) {
	cfg := config.Default()
	binding := ChannelBinding{EnvironmentID: "env"}
	if provider, reason := channelFeed(cfg, binding, nil); provider != nil || reason != "" {
		t.Fatalf("with no feed cluster: provider %v, reason %q", provider, reason)
	}
	cfg.SRE.Feed.Kafka = &config.KafkaClusterConfig{Brokers: []string{"192.0.2.20:9092"}, SASL: enginekafka.SASLNone}
	if provider, reason := channelFeed(cfg, binding, nil); provider != nil || !strings.HasPrefix(reason, "feed_unavailable") {
		t.Fatalf("with no runtime store: provider %v, reason %q", provider, reason)
	}
	client := redis.NewClient(&redis.Options{Addr: "192.0.2.1:6379"})
	defer func() { _ = client.Close() }()
	if provider, reason := channelFeed(cfg, binding, client); provider == nil || reason != "" {
		t.Fatalf("with a cluster and a store: provider %v, reason %q", provider, reason)
	}
}

// feed.events reads the brokers and the topic alarmd writes its trigger events to, authenticated as the output is, and
// only where the feed is.
func TestTheFeedReadsEventsWhereAlarmdWritesThem(t *testing.T) {
	cfg := config.Default()
	cfg.Kafka.Brokers = []string{"192.0.2.30:9092", "192.0.2.31:9092"}
	cfg.Kafka.TriggerEvent.Topic = "alarmd_event_test"
	cfg.Kafka.SASL, cfg.Kafka.Username, cfg.Kafka.Password = enginekafka.SASLSCRAMSHA512, "demo-user", "demo-password"
	if source := channelFeedEvents(cfg, nil); source != nil {
		t.Fatalf("without the feed: %+v", source)
	}
	cfg.SRE.Feed.Kafka = &config.KafkaClusterConfig{Brokers: []string{"192.0.2.20:9092"}, SASL: enginekafka.SASLNone}
	client := redis.NewClient(&redis.Options{Addr: "192.0.2.1:6379"})
	defer func() { _ = client.Close() }()
	feeds, _ := channelFeed(cfg, ChannelBinding{EnvironmentID: "env"}, client)
	source := channelFeedEvents(cfg, feeds)
	if source == nil || !reflect.DeepEqual(source.Brokers, cfg.Kafka.Brokers) || source.Topic != "alarmd_event_test" {
		t.Fatalf("source %+v, want the event brokers and topic", source)
	}
	if want := (enginekafka.Security{SASL: "scram-sha-512", Username: "demo-user", Password: "demo-password"}); source.Security != want {
		t.Fatal("the events are not read with the output's own security")
	}
	operations, closeProvider, err := channelSREOperations(cfg, ChannelBinding{EnvironmentID: "env"}, client)
	if err != nil {
		t.Fatal(err)
	}
	defer closeProvider()
	offered := false
	for _, operation := range operations {
		if operation.ID == obchannel.OpFeedEvents {
			offered = operation.Availability().Available
		}
	}
	if !offered {
		t.Fatal("the channel does not offer feed.events with the feed and the event brokers stated")
	}
	cfg.Kafka.Brokers = nil
	if source := channelFeedEvents(cfg, feeds); source != nil {
		t.Fatalf("with no event brokers: %+v", source)
	}
}
