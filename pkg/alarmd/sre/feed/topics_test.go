// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License.

package feed

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/Shopify/sarama"
	"github.com/go-redis/redis/v8"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/internal/redistest"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeinput"
)

const testPrefix = "alarmd:test.sre:{env}:"

// fakeCluster is a one-broker cluster holding topics, whose broker takes Produce up to produceMax (7 when 0) and
// reads the configuration of created back: first unknown times as a topic it does not know, then as each of
// described in turn, TopicConfig when none is given.
type fakeCluster struct {
	topics     []string
	produceMax int16
	created    string
	described  []map[string]string
	unknown    int
	createErr  sarama.KError
}

func (c fakeCluster) start(t *testing.T) *sarama.MockBroker {
	t.Helper()
	broker := sarama.NewMockBroker(t, 1)
	t.Cleanup(broker.Close)
	metadata := sarama.NewMockMetadataResponse(t).SetBroker(broker.Addr(), broker.BrokerID()).SetController(broker.BrokerID())
	for _, topic := range c.topics {
		metadata.SetLeader(topic, 0, broker.BrokerID())
	}
	produceMax := c.produceMax
	if produceMax == 0 {
		produceMax = 7
	}
	var describes []interface{}
	for i := 0; i < c.unknown; i++ {
		describes = append(describes, sarama.NewMockWrapper(&sarama.DescribeConfigsResponse{Resources: []*sarama.ResourceResponse{
			{ErrorCode: int16(sarama.ErrUnknownTopicOrPartition), Type: sarama.TopicResource, Name: c.created}}}))
	}
	described := c.described
	if described == nil {
		described = []map[string]string{TopicConfig()}
	}
	for _, config := range described {
		var entries []*sarama.ConfigEntry
		for _, key := range sortedKeys(config) {
			entries = append(entries, &sarama.ConfigEntry{Name: key, Value: config[key]})
		}
		describes = append(describes, sarama.NewMockWrapper(&sarama.DescribeConfigsResponse{Resources: []*sarama.ResourceResponse{
			{Type: sarama.TopicResource, Name: c.created, Configs: entries}}}))
	}
	broker.SetHandlerByMap(map[string]sarama.MockResponse{
		"MetadataRequest": metadata,
		"ApiVersionsRequest": sarama.NewMockWrapper(&sarama.ApiVersionsResponse{ApiVersions: []*sarama.ApiVersionsResponseBlock{
			{ApiKey: 0, MinVersion: 0, MaxVersion: produceMax}, {ApiKey: 3, MinVersion: 0, MaxVersion: 5},
			{ApiKey: 19, MinVersion: 0, MaxVersion: 2}, {ApiKey: 32, MinVersion: 0, MaxVersion: 1}}}),
		"CreateTopicsRequest":    c.createResponse(t),
		"DescribeConfigsRequest": sarama.NewMockSequence(describes...),
	})
	return broker
}

// createResponse answers CreateTopics as created, or refusing the topic with createErr.
func (c fakeCluster) createResponse(t *testing.T) sarama.MockResponse {
	if c.createErr == sarama.ErrNoError {
		return sarama.NewMockCreateTopicsResponse(t)
	}
	return sarama.NewMockWrapper(&sarama.CreateTopicsResponse{Version: 1, TopicErrors: map[string]*sarama.TopicError{c.created: {Err: c.createErr}}})
}

func newProvider(t *testing.T, broker *sarama.MockBroker, store *redis.Client) *Provider {
	t.Helper()
	provider, err := New(Options{Cluster: realtimeinput.Cluster{Name: "feed", Brokers: []string{broker.Addr()}}, Store: store,
		KeyPrefix: testPrefix, Now: func() time.Time { return time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC) }})
	if err != nil {
		t.Fatal(err)
	}
	return provider
}

func register(t *testing.T, store *redis.Client, names ...string) {
	t.Helper()
	registerAs(t, store, TopicReady, names...)
}

func registerAs(t *testing.T, store *redis.Client, state string, names ...string) {
	t.Helper()
	for _, name := range names {
		encoded, _ := json.Marshal(Topic{Name: name, State: state, CreatedAt: time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC), Config: TopicConfig()})
		if err := store.HSet(context.Background(), testPrefix+"feed.topics", name, encoded).Err(); err != nil {
			t.Fatal(err)
		}
	}
}

func registered(t *testing.T, store *redis.Client) []string {
	t.Helper()
	names, err := store.HKeys(context.Background(), testPrefix+"feed.topics").Result()
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(names)
	return names
}

func requests[R any](broker *sarama.MockBroker) []R {
	var out []R
	for _, exchange := range broker.History() {
		if request, ok := exchange.Request.(R); ok {
			out = append(out, request)
		}
	}
	return out
}

func refusedAs(t *testing.T, err error, code string) {
	t.Helper()
	var named *Error
	if !errors.As(err, &named) || named.Code != code {
		t.Fatalf("error = %v, want refused as %s", err, code)
	}
}

// A name that does not start with the prefix, or is only the prefix, or is no topic name, is refused before the
// cluster is asked anything: no request reaches the broker.
func TestANameWithoutThePrefixIsRefusedBeforeTheClusterIsAsked(t *testing.T) {
	broker := fakeCluster{}.start(t)
	provider := newProvider(t, broker, redistest.Start(t).Client())
	for _, name := range []string{"orders", "bkm_test_feed_x", TopicPrefix, TopicPrefix + "a b", "0bkmonitor_90000010"} {
		_, err := provider.CreateTopic(context.Background(), name)
		refusedAs(t, err, CodeTopicNameRefused)
	}
	if history := broker.History(); len(history) != 0 {
		t.Fatalf("the broker was asked %d requests for names refused by the prefix", len(history))
	}
}

// A topic the cluster has is refused whoever made it: nothing is created and nothing registered.
func TestATopicTheClusterHasIsRefusedWhoeverMadeIt(t *testing.T) {
	name := TopicPrefix + "taken"
	broker := fakeCluster{topics: []string{name}}.start(t)
	store := redistest.Start(t).Client()
	_, err := newProvider(t, broker, store).CreateTopic(context.Background(), name)
	refusedAs(t, err, CodeTopicExists)
	if created := requests[*sarama.CreateTopicsRequest](broker); len(created) != 0 {
		t.Fatalf("%d CreateTopics requests for a name the cluster has", len(created))
	}
	if names := registered(t, store); len(names) != 0 {
		t.Fatalf("registered %v", names)
	}
}

// A created topic is asked for with one partition, one replica and every item of the configuration, read back,
// and registered with what was read; the entry lives as long as the topic (the registry has no expiry). No Metadata
// request the feed sends names a topic: a broker creating topics on demand would create it.
func TestACreatedTopicCarriesItsConfigurationAndIsRegisteredWithoutExpiry(t *testing.T) {
	name := TopicPrefix + "e2e"
	broker := fakeCluster{topics: []string{"0bkmonitor_90000010"}, created: name}.start(t)
	store := redistest.Start(t).Client()
	receipt, err := newProvider(t, broker, store).CreateTopic(context.Background(), name)
	if err != nil {
		t.Fatal(err)
	}
	created := requests[*sarama.CreateTopicsRequest](broker)
	if len(created) != 1 || len(created[0].TopicDetails) != 1 || created[0].TopicDetails[name] == nil {
		t.Fatalf("CreateTopics requests %+v, want one for %s", created, name)
	}
	detail := created[0].TopicDetails[name]
	asked := map[string]string{}
	for key, value := range detail.ConfigEntries {
		if value != nil {
			asked[key] = *value
		}
	}
	if detail.NumPartitions != 1 || detail.ReplicationFactor != 1 || !reflect.DeepEqual(asked, TopicConfig()) {
		t.Fatalf("asked for %d partitions, %d replicas, config %v; want 1, 1, %v", detail.NumPartitions, detail.ReplicationFactor, asked, TopicConfig())
	}
	if want := TopicConfig(); asked["retention.ms"] != "3600000" || asked["retention.bytes"] != "536870912" || asked["segment.ms"] != "600000" ||
		asked["segment.bytes"] != "16777216" || asked["message.timestamp.type"] != "CreateTime" || len(want) != 5 {
		t.Fatalf("the configuration asked for is %v", asked)
	}
	if receipt.Topic.Name != name || receipt.Registered != 1 || receipt.Limit != MaxTopics || receipt.Partitions != 1 || receipt.Replicas != 1 ||
		!reflect.DeepEqual(receipt.Topic.Config, TopicConfig()) || receipt.Protocol != "0.11.0.0" {
		t.Fatalf("receipt %+v", receipt)
	}
	raw, err := store.HGet(context.Background(), testPrefix+"feed.topics", name).Result()
	var entry Topic
	if err != nil || json.Unmarshal([]byte(raw), &entry) != nil || entry.Name != name || entry.State != TopicReady || !reflect.DeepEqual(entry.Config, TopicConfig()) ||
		!entry.CreatedAt.Equal(time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)) {
		t.Fatalf("registry entry %q (%v)", raw, err)
	}
	if ttl, err := store.TTL(context.Background(), testPrefix+"feed.topics").Result(); err != nil || ttl != -1 {
		t.Fatalf("registry TTL %v (%v), want none", ttl, err)
	}
	for _, request := range requests[*sarama.MetadataRequest](broker) {
		if len(request.Topics) != 0 || request.AllowAutoTopicCreation {
			t.Fatalf("a Metadata request named %v (auto creation %v)", request.Topics, request.AllowAutoTopicCreation)
		}
	}
}

// A created topic whose configuration reads back other than asked stays registered as config_mismatch, with what
// was read, and the refusal says which item differs and what a person does about it. It holds its place in the
// registry's bound.
func TestATopicWhoseConfigurationReadsBackOtherwiseStaysRegisteredAsSuch(t *testing.T) {
	name := TopicPrefix + "e2e"
	other := TopicConfig()
	other["retention.ms"] = "604800000"
	broker := fakeCluster{described: []map[string]string{other}, created: name}.start(t)
	store := redistest.Start(t).Client()
	_, err := newProvider(t, broker, store).CreateTopic(context.Background(), name)
	refusedAs(t, err, CodeTopicConfigMismatch)
	var named *Error
	if errors.As(err, &named) && (!strings.Contains(named.Message, "retention.ms") || !strings.Contains(named.Message, "604800000") ||
		!strings.Contains(named.Message, StuckGuidance)) {
		t.Fatalf("message %q does not name the item that differs and what to do", named.Message)
	}
	raw, err := store.HGet(context.Background(), testPrefix+"feed.topics", name).Result()
	var entry Topic
	if err != nil || json.Unmarshal([]byte(raw), &entry) != nil || entry.State != TopicConfigMismatch || entry.Config["retention.ms"] != "604800000" {
		t.Fatalf("registry entry %q (%v), want config_mismatch with what was read", raw, err)
	}
	var four []string
	for _, suffix := range []string{"a", "b", "c", "d"} {
		four = append(four, TopicPrefix+suffix)
	}
	register(t, store, four...)
	broker = fakeCluster{topics: append(append([]string{}, four...), name), created: TopicPrefix + "f"}.start(t)
	_, err = newProvider(t, broker, store).CreateTopic(context.Background(), TopicPrefix+"f")
	refusedAs(t, err, CodeRegistryFull)
}

// The entry is written creating before the topic is asked for: a creation that fails leaves it so, counted and
// read, and once the cluster does not have the topic the next creation clears it, whatever its state. A topic
// another made between the read and the creation is not the feed's: no entry is left.
func TestATopicIsRegisteredBeforeItIsCreated(t *testing.T) {
	name := TopicPrefix + "e2e"
	store := redistest.Start(t).Client()
	broker := fakeCluster{created: name, createErr: sarama.ErrInvalidReplicationFactor}.start(t)
	_, err := newProvider(t, broker, store).CreateTopic(context.Background(), name)
	refusedAs(t, err, CodeKafkaFailed)
	raw, err := store.HGet(context.Background(), testPrefix+"feed.topics", name).Result()
	var entry Topic
	if err != nil || json.Unmarshal([]byte(raw), &entry) != nil || entry.State != TopicCreating {
		t.Fatalf("registry entry %q (%v), want creating", raw, err)
	}
	registry, err := newProvider(t, fakeCluster{topics: []string{name}}.start(t), store).Registry(context.Background())
	if err != nil || registry.Registered != 1 || registry.Topics[0].State != TopicCreating || registry.Guidance != StuckGuidance {
		t.Fatalf("registry %+v (%v), want the creating entry and the guidance", registry, err)
	}

	other := TopicPrefix + "other"
	broker = fakeCluster{created: other}.start(t)
	receipt, err := newProvider(t, broker, store).CreateTopic(context.Background(), other)
	if err != nil || !reflect.DeepEqual(receipt.Pruned, []string{name}) {
		t.Fatalf("receipt %+v (%v), want the creating entry the cluster does not have cleared", receipt, err)
	}

	raced := TopicPrefix + "raced"
	broker = fakeCluster{topics: []string{other}, created: raced, createErr: sarama.ErrTopicAlreadyExists}.start(t)
	_, err = newProvider(t, broker, store).CreateTopic(context.Background(), raced)
	refusedAs(t, err, CodeTopicExists)
	if names := registered(t, store); !reflect.DeepEqual(names, []string{other}) {
		t.Fatalf("registered %v, want only %s", names, other)
	}
}

// A creation runs under the lock a send holds: with it held, the creation is refused as busy before anything is
// cleared or created.
func TestACreationWaitsForNoSend(t *testing.T) {
	gone := TopicPrefix + "gone"
	store := redistest.Start(t).Client()
	register(t, store, gone)
	if err := store.Set(context.Background(), testPrefix+"feed.lock", "a-send", time.Minute).Err(); err != nil {
		t.Fatal(err)
	}
	broker := fakeCluster{created: TopicPrefix + "e2e"}.start(t)
	_, err := newProvider(t, broker, store).CreateTopic(context.Background(), TopicPrefix+"e2e")
	refusedAs(t, err, CodeBusy)
	if len(broker.History()) != 0 || !reflect.DeepEqual(registered(t, store), []string{gone}) {
		t.Fatalf("a creation refused as busy asked %d requests and left %v registered", len(broker.History()), registered(t, store))
	}
}

// A broker that does not know the topic yet right after it was created is asked again.
func TestAJustCreatedTopicNotYetKnownIsReadAgain(t *testing.T) {
	broker := fakeCluster{unknown: 1, created: TopicPrefix + "e2e"}.start(t)
	store := redistest.Start(t).Client()
	if _, err := newProvider(t, broker, store).CreateTopic(context.Background(), TopicPrefix+"e2e"); err != nil {
		t.Fatal(err)
	}
	if described := requests[*sarama.DescribeConfigsRequest](broker); len(described) != 2 {
		t.Fatalf("%d DescribeConfigs requests, want the unknown answer asked again once", len(described))
	}
	if names := registered(t, store); len(names) != 1 {
		t.Fatalf("registered %v", names)
	}
}

// With MaxTopics registered topics the cluster still has, a creation is refused and nothing created; the registered
// topics the cluster no longer has are cleared first, and then there is room.
func TestAFullRegistryRefusesAndAGoneTopicIsClearedFirst(t *testing.T) {
	var five []string
	for _, suffix := range []string{"a", "b", "c", "d", "e"} {
		five = append(five, TopicPrefix+suffix)
	}
	broker := fakeCluster{topics: five}.start(t)
	store := redistest.Start(t).Client()
	register(t, store, five...)
	_, err := newProvider(t, broker, store).CreateTopic(context.Background(), TopicPrefix+"f")
	refusedAs(t, err, CodeRegistryFull)
	if created := requests[*sarama.CreateTopicsRequest](broker); len(created) != 0 {
		t.Fatalf("%d CreateTopics requests with the registry full", len(created))
	}
	var named *Error
	if errors.As(err, &named) && !strings.Contains(named.Message, StuckGuidance) {
		t.Fatalf("the refusal %q does not say what a person does", named.Message)
	}
	if registry, err := newProvider(t, broker, store).Registry(context.Background()); err != nil || registry.Guidance != StuckGuidance {
		t.Fatalf("a full registry read %+v (%v), want the guidance", registry, err)
	}

	broker = fakeCluster{topics: five[:3], created: TopicPrefix + "f"}.start(t)
	receipt, err := newProvider(t, broker, store).CreateTopic(context.Background(), TopicPrefix+"f")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(receipt.Pruned, five[3:]) || receipt.Registered != 4 {
		t.Fatalf("pruned %v registered %d; want %v, 4", receipt.Pruned, receipt.Registered, five[3:])
	}
	if names := registered(t, store); !reflect.DeepEqual(names, append(append([]string{}, five[:3]...), TopicPrefix+"f")) {
		t.Fatalf("registered %v", names)
	}
}

// Reading the registry says which registered topics the cluster no longer has and clears none of them.
func TestReadingTheRegistryReportsAGoneTopicAndClearsNothing(t *testing.T) {
	kept, gone := TopicPrefix+"kept", TopicPrefix+"gone"
	broker := fakeCluster{topics: []string{kept}}.start(t)
	store := redistest.Start(t).Client()
	register(t, store, kept, gone)
	registry, err := newProvider(t, broker, store).Registry(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	states := map[string]bool{}
	for _, topic := range registry.Topics {
		states[topic.Name] = topic.OnCluster
	}
	if registry.Registered != 2 || registry.Missing != 1 || registry.Limit != MaxTopics || !states[kept] || states[gone] || len(states) != 2 || registry.Guidance != "" {
		t.Fatalf("registry %+v", registry)
	}
	if names := registered(t, store); len(names) != 2 {
		t.Fatalf("a read left %v registered, want both", names)
	}
	if created := requests[*sarama.CreateTopicsRequest](broker); len(created) != 0 {
		t.Fatal("a read created a topic")
	}
}

// A cluster with a broker that takes no record batches is refused by name before anything is created.
func TestABrokerTakingNoRecordBatchesIsRefusedByName(t *testing.T) {
	broker := fakeCluster{produceMax: 2}.start(t)
	store := redistest.Start(t).Client()
	_, err := newProvider(t, broker, store).CreateTopic(context.Background(), TopicPrefix+"e2e")
	refusedAs(t, err, CodeBrokerTooOld)
	if created := requests[*sarama.CreateTopicsRequest](broker); len(created) != 0 {
		t.Fatal("a topic was created on a cluster the feed cannot use")
	}
}
