// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License.

package feed

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/Shopify/sarama"
	"github.com/go-redis/redis/v8"

	enginekafka "github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/kafka"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeinput"
)

// TopicPrefix starts every topic the feed creates or writes. It is long on
// purpose: a raw topic BKBase names after a DataId begins with bkm_ and the
// DataId's name, and a short test prefix is a name a DataId can have.
const TopicPrefix = "bkm_test_alarmd_feed_"

// MaxTopics is how many topics the registry holds. An entry lives as long as
// its topic does, so the bound is what keeps them from piling up.
const MaxTopics = 5

// A feed topic has one partition and one replica, the shape of the raw
// topic a test link reads.
const (
	TopicPartitions int32 = 1
	TopicReplicas   int16 = 1
)

// TopicConfig is the configuration every feed topic is created with, each
// item set explicitly rather than left to the broker's defaults, and read
// back once the topic exists. Retention bounds what the topic keeps (an hour,
// 512 MiB: a run's worst case); the segment bounds make retention take
// effect, as only a rolled segment is deleted; CreateTime keeps the time the
// feed writes on each message, the start of an end-to-end delay.
func TopicConfig() map[string]string {
	return map[string]string{
		"retention.ms":           "3600000",
		"retention.bytes":        "536870912",
		"segment.ms":             "600000",
		"segment.bytes":          "16777216",
		"message.timestamp.type": "CreateTime",
	}
}

// The refusals and failures of the topic operations.
const (
	// CodeTopicNameRefused: the name does not start with TopicPrefix, or is
	// no topic name.
	CodeTopicNameRefused = "topic_name_refused"
	// CodeTopicExists: the cluster has a topic of that name already,
	// whoever made it.
	CodeTopicExists = "topic_exists"
	// CodeRegistryFull: the registry holds MaxTopics topics the cluster
	// still has.
	CodeRegistryFull = "registry_full"
	// CodeTopicConfigMismatch: the created topic's configuration read back
	// differs from TopicConfig; the topic is not registered.
	CodeTopicConfigMismatch = "topic_config_mismatch"
	// CodeBrokerTooOld: a broker takes no record batches (Produce v3, Kafka
	// 0.11): the feed can neither read a topic's configuration back nor
	// mark its messages with a header.
	CodeBrokerTooOld = "feed_broker_too_old"
	// CodeKafkaFailed and CodeStoreFailed: the cluster or the registry's
	// store did not answer.
	CodeKafkaFailed = "feed_kafka_failed"
	CodeStoreFailed = "feed_store_failed"
	// CodeUnconfigured: the deployment states no feed cluster, and the
	// feed operations are unavailable.
	CodeUnconfigured = "feed_unconfigured"
	// CodeTopicNotReady: the topic is registered and not ready to be
	// written: being created, or created with another configuration.
	CodeTopicNotReady = "topic_not_ready"
)

// topicName is a Kafka topic name.
var topicName = regexp.MustCompile(`^[A-Za-z0-9._-]{1,249}$`)

// protocolFloor is the protocol the feed speaks at least: DescribeConfigs
// and record headers both need it.
var protocolFloor = sarama.V0_11_0_0

// produceVersionWithRecordBatches is the Produce version that carries
// record batches, which a broker of protocolFloor or later accepts.
const produceVersionWithRecordBatches = 3

// readBackAttempts and readBackPause bound how long a just-created topic's
// configuration is waited for: a broker answers for a topic once its
// metadata has reached it, which may be after the controller has created it.
const (
	readBackAttempts = 10
	readBackPause    = 500 * time.Millisecond
)

// Options is what a Provider is built from. Store keeps the registry, the
// runs and the send lock under KeyPrefix. Now and Sleep are the clock a send
// keeps its ticks by.
type Options struct {
	Cluster   realtimeinput.Cluster
	Store     redis.UniversalClient
	KeyPrefix string
	Now       func() time.Time
	Sleep     func(context.Context, time.Duration) error
}

// Provider runs the feed operations on one cluster.
type Provider struct {
	cluster realtimeinput.Cluster
	store   redis.UniversalClient
	prefix  string
	now     func() time.Time
	sleep   func(context.Context, time.Duration) error
}

// New is a Provider; it opens nothing until an operation runs.
func New(options Options) (*Provider, error) {
	if options.Store == nil {
		return nil, errors.New("feed: the registry needs the runtime store")
	}
	if len(options.Cluster.Brokers) == 0 {
		return nil, errors.New("feed: the cluster states no broker")
	}
	now := options.Now
	if now == nil {
		now = time.Now
	}
	sleep := options.Sleep
	if sleep == nil {
		sleep = sleepFor
	}
	return &Provider{cluster: options.Cluster, store: options.Store, prefix: options.KeyPrefix, now: now, sleep: sleep}, nil
}

// sleepFor waits d or until ctx ends.
func sleepFor(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Topic is a registry entry: a topic the feed created, the configuration it
// was read back with, and when a send last wrote it.
type Topic struct {
	Name       string            `json:"name"`
	State      string            `json:"state"`
	CreatedAt  time.Time         `json:"created_at"`
	Config     map[string]string `json:"config"`
	LastSentAt *time.Time        `json:"last_sent_at,omitempty"`
}

// CreateReceipt is what feed.topic_create did: the topic it created and
// registered, the registered topics the cluster no longer had and that were
// cleared before the bound was checked, and the registry's size after.
type CreateReceipt struct {
	Topic      Topic    `json:"topic"`
	Partitions int32    `json:"partitions"`
	Replicas   int16    `json:"replicas"`
	Pruned     []string `json:"pruned"`
	Registered int      `json:"registered"`
	Limit      int      `json:"limit"`
	Protocol   string   `json:"protocol"`
}

// TopicState is a registry entry and whether the cluster still has its topic.
type TopicState struct {
	Topic
	OnCluster bool `json:"on_cluster"`
}

// Registry is the registry as read: its entries, how many the cluster no
// longer has (the next feed.topic_create clears them; a read does not), the
// bound, and StuckGuidance when the registry is full or an entry is not
// ready.
type Registry struct {
	Topics     []TopicState `json:"topics"`
	Registered int          `json:"registered"`
	Missing    int          `json:"missing"`
	Limit      int          `json:"limit"`
	Guidance   string       `json:"guidance,omitempty"`
}

func (p *Provider) registryKey() string { return p.prefix + "feed.topics" }

// The states of a registry entry. An entry is written creating before its
// topic is created, so a topic the feed made is never missing from the
// registry: it becomes ready when its configuration reads back as asked, and
// config_mismatch, with what was read, when it does not. Only a ready topic
// is written to. An entry in any state whose topic the cluster no longer has
// is cleared by the next creation.
const (
	TopicCreating       = "creating"
	TopicReady          = "ready"
	TopicConfigMismatch = "config_mismatch"
)

// StuckGuidance is what a reader of a full registry, or of an entry not
// ready, is told: the feed deletes no topic, so a person deletes it.
const StuckGuidance = "the feed deletes no topic: delete a config_mismatch or stuck creating topic by name on the test cluster, and the next feed.topic_create clears its entry"

// CreateTopic creates name on the cluster with TopicConfig, under the lock
// one send or creation holds at a time. The registered topics the cluster no
// longer has are cleared first, whatever their state; nothing is created
// under a name without TopicPrefix, a name the cluster has, or with the
// registry full. The entry is written creating before the topic is created,
// then ready or config_mismatch once its configuration is read back.
func (p *Provider) CreateTopic(ctx context.Context, name string) (CreateReceipt, error) {
	if !strings.HasPrefix(name, TopicPrefix) || len(name) == len(TopicPrefix) || !topicName.MatchString(name) {
		return CreateReceipt{}, &Error{Code: CodeTopicNameRefused, Message: fmt.Sprintf("a feed topic is named %s<suffix> of letters, digits, '.', '_' and '-', at most 249 characters", TopicPrefix)}
	}
	deadline := time.Now().Add(callBudget)
	release, err := p.acquire(ctx)
	if err != nil {
		return CreateReceipt{}, err
	}
	defer release()
	entries, err := p.entries(ctx)
	if err != nil {
		return CreateReceipt{}, err
	}
	session, err := p.open()
	if err != nil {
		return CreateReceipt{}, err
	}
	defer session.close()
	onCluster, err := session.topics()
	if err != nil {
		return CreateReceipt{}, err
	}
	// Cleared under the lock: no other call is between writing an entry
	// creating and creating its topic.
	pruned := []string{}
	for _, entry := range entries {
		if !onCluster[entry.Name] {
			pruned = append(pruned, entry.Name)
		}
	}
	if len(pruned) > 0 {
		if err := p.store.HDel(ctx, p.registryKey(), pruned...).Err(); err != nil {
			return CreateReceipt{}, &Error{Code: CodeStoreFailed, Message: "the registry could not be cleared of the topics the cluster no longer has: " + err.Error()}
		}
	}
	if onCluster[name] {
		return CreateReceipt{}, &Error{Code: CodeTopicExists, Message: "the cluster has a topic named " + name}
	}
	if kept := len(entries) - len(pruned); kept >= MaxTopics {
		return CreateReceipt{}, &Error{Code: CodeRegistryFull, Message: fmt.Sprintf("the registry holds %d topics the cluster has, the most it holds; %s", kept, StuckGuidance)}
	}
	topic := Topic{Name: name, State: TopicCreating, CreatedAt: p.now().UTC()}
	if err := p.register(ctx, topic); err != nil {
		return CreateReceipt{}, &Error{Code: CodeStoreFailed, Message: "nothing was created; the entry could not be written: " + err.Error()}
	}
	want := TopicConfig()
	entriesOf := make(map[string]*string, len(want))
	for key := range want {
		value := want[key]
		entriesOf[key] = &value
	}
	err = session.admin.CreateTopic(name, &sarama.TopicDetail{NumPartitions: TopicPartitions, ReplicationFactor: TopicReplicas, ConfigEntries: entriesOf}, false)
	if err != nil {
		var topicErr *sarama.TopicError
		if errors.As(err, &topicErr) && topicErr.Err == sarama.ErrTopicAlreadyExists {
			// Another made it since the cluster was read: not the feed's.
			_ = p.store.HDel(ctx, p.registryKey(), name).Err()
			return CreateReceipt{}, &Error{Code: CodeTopicExists, Message: "the cluster has a topic named " + name}
		}
		return CreateReceipt{}, &Error{Code: CodeKafkaFailed, Message: "the topic may not have been created, its entry is left creating: " + err.Error()}
	}
	got, err := readBack(session.admin, name, want, deadline)
	if err != nil {
		return CreateReceipt{}, err
	}
	topic.Config = got
	var differ []string
	for _, key := range sortedKeys(want) {
		if got[key] != want[key] {
			differ = append(differ, fmt.Sprintf("%s=%q (want %q)", key, got[key], want[key]))
		}
	}
	if len(differ) > 0 {
		topic.State = TopicConfigMismatch
		if err := p.register(ctx, topic); err != nil {
			return CreateReceipt{}, &Error{Code: CodeStoreFailed, Message: "the topic was created, its configuration does not read back as asked, and its entry is left creating: " + err.Error()}
		}
		return CreateReceipt{}, &Error{Code: CodeTopicConfigMismatch, Message: "the topic was created and is registered config_mismatch, not written to; its configuration reads " + strings.Join(differ, ", ") + "; " + StuckGuidance}
	}
	topic.State = TopicReady
	if err := p.register(ctx, topic); err != nil {
		return CreateReceipt{}, &Error{Code: CodeStoreFailed, Message: "the topic was created and its entry is left creating: " + err.Error()}
	}
	return CreateReceipt{Topic: topic, Partitions: TopicPartitions, Replicas: TopicReplicas, Pruned: pruned,
		Registered: len(entries) - len(pruned) + 1, Limit: MaxTopics, Protocol: session.protocol}, nil
}

// register writes topic's entry.
func (p *Provider) register(ctx context.Context, topic Topic) error {
	encoded, err := json.Marshal(topic)
	if err != nil {
		return err
	}
	return p.store.HSet(ctx, p.registryKey(), topic.Name, encoded).Err()
}

// Registry reads the registry and whether the cluster still has each topic.
// It writes nothing: an entry whose topic is gone is counted, not cleared.
func (p *Provider) Registry(ctx context.Context) (Registry, error) {
	entries, err := p.entries(ctx)
	if err != nil {
		return Registry{}, err
	}
	session, err := p.open()
	if err != nil {
		return Registry{}, err
	}
	defer session.close()
	onCluster, err := session.topics()
	if err != nil {
		return Registry{}, err
	}
	out := Registry{Topics: []TopicState{}, Registered: len(entries), Limit: MaxTopics}
	for _, entry := range entries {
		state := TopicState{Topic: entry, OnCluster: onCluster[entry.Name]}
		if !state.OnCluster {
			out.Missing++
		}
		out.Topics = append(out.Topics, state)
		if entry.State != TopicReady {
			out.Guidance = StuckGuidance
		}
	}
	if len(entries)-out.Missing >= MaxTopics {
		out.Guidance = StuckGuidance
	}
	return out, nil
}

// entries is the registry, by name.
func (p *Provider) entries(ctx context.Context) ([]Topic, error) {
	raw, err := p.store.HGetAll(ctx, p.registryKey()).Result()
	if err != nil {
		return nil, &Error{Code: CodeStoreFailed, Message: "the registry could not be read: " + err.Error()}
	}
	out := make([]Topic, 0, len(raw))
	for _, name := range sortedKeys(raw) {
		var topic Topic
		if err := json.Unmarshal([]byte(raw[name]), &topic); err != nil || topic.Name != name {
			return nil, &Error{Code: CodeStoreFailed, Message: "the registry entry " + name + " is not one the feed wrote"}
		}
		out = append(out, topic)
	}
	return out, nil
}

// session is a client on the cluster, its admin, and the protocol it speaks.
type session struct {
	client   sarama.Client
	admin    sarama.ClusterAdmin
	protocol string
}

// close closes the admin and with it the client.
func (s session) close() { _ = s.admin.Close() }

// open is a session on the cluster, speaking protocolFloor or what SCRAM
// needs. Every broker the cluster's metadata names must take record
// batches. The client only ever asks for the metadata of every topic: a
// Metadata request naming a topic lets a broker that creates topics on
// demand create it.
func (p *Provider) open() (session, error) {
	config, err := realtimeinput.ClientConfig(p.cluster, "alarmd-feed")
	if err != nil {
		return session{}, &Error{Code: CodeKafkaFailed, Message: err.Error()}
	}
	if !config.Version.IsAtLeast(protocolFloor) {
		config.Version = protocolFloor
	}
	config.Metadata.Full = true
	// A producer that retries refreshes the metadata of the topic it writes
	// by name first; it does not retry, and a failed write ends the call.
	config.Producer.Retry.Max = 0
	config.Producer.Return.Successes = true
	config.Producer.RequiredAcks = sarama.WaitForLocal
	config.Net.DialTimeout, config.Net.ReadTimeout, config.Net.WriteTimeout = dialTimeout, readTimeout, writeTimeout
	config.Admin.Timeout, config.Producer.Timeout = brokerWaitBound, brokerWaitBound
	client, err := enginekafka.NewClient(p.cluster.Brokers, config)
	if err != nil {
		return session{}, &Error{Code: CodeKafkaFailed, Message: "the cluster did not answer: " + err.Error()}
	}
	if err := takesRecordBatches(client); err != nil {
		_ = client.Close()
		return session{}, err
	}
	admin, err := sarama.NewClusterAdminFromClient(client)
	if err != nil {
		_ = client.Close()
		return session{}, &Error{Code: CodeKafkaFailed, Message: "the cluster names no controller: " + err.Error()}
	}
	return session{client: client, admin: admin, protocol: config.Version.String()}, nil
}

// takesRecordBatches refuses a cluster with a broker that takes no Produce
// v3, naming it.
func takesRecordBatches(client sarama.Client) error {
	for _, broker := range client.Brokers() {
		_ = broker.Open(client.Config())
		response, err := broker.ApiVersions(&sarama.ApiVersionsRequest{})
		if err == nil && response.Err != sarama.ErrNoError {
			err = response.Err
		}
		if err != nil {
			return &Error{Code: CodeKafkaFailed, Message: fmt.Sprintf("broker %d did not answer ApiVersions: %v", broker.ID(), err)}
		}
		produce := int16(-1)
		for _, api := range response.ApiVersions {
			if api != nil && api.ApiKey == 0 {
				produce = api.MaxVersion
			}
		}
		if produce < produceVersionWithRecordBatches {
			return &Error{Code: CodeBrokerTooOld, Message: fmt.Sprintf("broker %d takes Produce up to v%d; the feed needs v%d (Kafka 0.11)", broker.ID(), produce, produceVersionWithRecordBatches)}
		}
	}
	return nil
}

// topics is the topics the cluster has now, read by a Metadata request for
// every topic. The admin's own listing is not used: it reads every topic's
// configuration besides.
func (s session) topics() (map[string]bool, error) {
	if err := s.client.RefreshMetadata(); err != nil {
		return nil, &Error{Code: CodeKafkaFailed, Message: "the cluster's topics could not be read: " + err.Error()}
	}
	listed, err := s.client.Topics()
	if err != nil {
		return nil, &Error{Code: CodeKafkaFailed, Message: "the cluster's topics could not be read: " + err.Error()}
	}
	out := make(map[string]bool, len(listed))
	for _, name := range listed {
		out[name] = true
	}
	return out, nil
}

// readBack is the created topic's configuration, for the keys of want; a
// broker that does not know the topic yet is asked again, while another
// request could end before deadline.
func readBack(admin sarama.ClusterAdmin, name string, want map[string]string, deadline time.Time) (map[string]string, error) {
	var last error
	for attempt := 0; attempt < readBackAttempts; attempt++ {
		if attempt > 0 {
			if time.Now().Add(readBackPause + requestBound).After(deadline) {
				break
			}
			time.Sleep(readBackPause)
		}
		entries, err := admin.DescribeConfig(sarama.ConfigResource{Type: sarama.TopicResource, Name: name, ConfigNames: sortedKeys(want)})
		if errors.Is(err, sarama.ErrUnknownTopicOrPartition) {
			last = err
			continue
		}
		if err != nil {
			return nil, &Error{Code: CodeKafkaFailed, Message: "the topic was created and not registered; its configuration could not be read: " + err.Error()}
		}
		got := make(map[string]string, len(entries))
		for _, entry := range entries {
			got[entry.Name] = entry.Value
		}
		return got, nil
	}
	return nil, &Error{Code: CodeKafkaFailed, Message: fmt.Sprintf("the topic was created and its entry is left creating; no broker knew it within the call's budget (at most %d reads): %v", readBackAttempts, last)}
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for key := range m {
		out = append(out, key)
	}
	sort.Strings(out)
	return out
}
