// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License.

package feed

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
	"unsafe"

	"github.com/Shopify/sarama"
	"github.com/go-redis/redis/v8"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/internal/redistest"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeinput"
)

// clock is a send's clock: a sleep moves it on by what was asked, and the stallOn-th sleep by stall more, as a
// write that hung before it would.
type clock struct {
	mu      sync.Mutex
	at      time.Time
	sleeps  int
	stallOn int
	stall   time.Duration
	// endOn is the sleep the call's context ends in, as its budget running out would.
	endOn int
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.at
}

func (c *clock) Sleep(_ context.Context, d time.Duration) error {
	c.mu.Lock()
	c.sleeps++
	if c.sleeps == c.endOn {
		c.mu.Unlock()
		return context.DeadlineExceeded
	}
	if c.sleeps == c.stallOn {
		d += c.stall
	}
	c.mu.Unlock()
	c.advance(d)
	return nil
}

func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.at = c.at.Add(d)
}

var start = time.Date(2030, 1, 2, 3, 4, 5, 123_000_000, time.UTC)

// sendCluster is a one-broker cluster holding topics that answers Produce with produce, or as written when nil.
func sendCluster(t *testing.T, topics []string, produce sarama.MockResponse) *sarama.MockBroker {
	t.Helper()
	broker := sarama.NewMockBroker(t, 1)
	t.Cleanup(broker.Close)
	metadata := sarama.NewMockMetadataResponse(t).SetBroker(broker.Addr(), broker.BrokerID()).SetController(broker.BrokerID())
	for _, topic := range topics {
		metadata.SetLeader(topic, 0, broker.BrokerID())
	}
	if produce == nil {
		produce = sarama.NewMockProduceResponse(t).SetVersion(3)
	}
	broker.SetHandlerByMap(map[string]sarama.MockResponse{
		"MetadataRequest": metadata,
		"ApiVersionsRequest": sarama.NewMockWrapper(&sarama.ApiVersionsResponse{ApiVersions: []*sarama.ApiVersionsResponseBlock{
			{ApiKey: 0, MinVersion: 0, MaxVersion: 7}}}),
		"ProduceRequest": produce,
	})
	return broker
}

func sendProvider(t *testing.T, broker *sarama.MockBroker, store *redis.Client, c *clock) *Provider {
	t.Helper()
	provider, err := New(Options{Cluster: realtimeinput.Cluster{Name: "feed", Brokers: []string{broker.Addr()}}, Store: store,
		KeyPrefix: testPrefix, Now: c.Now, Sleep: c.Sleep})
	if err != nil {
		t.Fatal(err)
	}
	return provider
}

func constant(v float64) Rule { return Rule{Constant: &v} }

func request(topic string, ticks int64) SendRequest {
	return SendRequest{Topic: topic, DataID: 9000001, Format: FormatCustomReport, IntervalMS: 2000, Ticks: ticks,
		Series:  []Series{{Dimensions: map[string]string{"service": "checkout"}}, {Dimensions: map[string]string{"service": "cart"}, Target: "192.0.2.21"}},
		Metrics: map[string]Rule{"rt_req": constant(10), "rt_list": {Values: []float64{1, 2, 3}}, "rt_cross": {Cross: &Cross{Base: 5, Over: 99, Every: 3}}}}
}

// producedRecord is one record the broker received, as it was decoded off the wire.
type producedRecord struct {
	Topic     string
	Timestamp time.Time
	Key       string
	Value     []byte
	Headers   map[string]string
}

// produced is every record the broker received, as the mock broker decoded it off the wire.
func produced(t *testing.T, broker *sarama.MockBroker) []producedRecord {
	t.Helper()
	var out []producedRecord
	for _, request := range requests[*sarama.ProduceRequest](broker) {
		records := produceRecords(t, request)
		for topic, partitions := range records {
			for _, set := range partitions {
				if set.RecordBatch == nil {
					continue
				}
				for _, record := range set.RecordBatch.Records {
					headers := map[string]string{}
					for _, header := range record.Headers {
						headers[string(header.Key)] = string(header.Value)
					}
					out = append(out, producedRecord{Topic: topic, Timestamp: set.RecordBatch.FirstTimestamp.Add(record.TimestampDelta),
						Key: string(record.Key), Value: record.Value, Headers: headers})
				}
			}
		}
	}
	return out
}

// rawMessage is the part of a written raw message the checks read.
type rawMessage struct {
	DataID   int64 `json:"dataid"`
	GSEIndex int64 `json:"gseindex"`
	Time     int64 `json:"time"`
	Data     []struct {
		Metrics   map[string]float64 `json:"metrics"`
		Dimension map[string]string  `json:"dimension"`
		Timestamp int64              `json:"timestamp"`
		Target    string             `json:"target"`
	} `json:"data"`
}

func decodeRaw(t *testing.T, value []byte) rawMessage {
	t.Helper()
	var message rawMessage
	if err := json.Unmarshal(value, &message); err != nil {
		t.Fatalf("a written message is not JSON: %v\n%s", err, value)
	}
	return message
}

func unnamedMetadataOnly(t *testing.T, broker *sarama.MockBroker) {
	t.Helper()
	for _, request := range requests[*sarama.MetadataRequest](broker) {
		if len(request.Topics) != 0 || request.AllowAutoTopicCreation {
			t.Fatalf("a Metadata request named %v (auto creation %v)", request.Topics, request.AllowAutoTopicCreation)
		}
	}
}

// A send writes only a registered topic the cluster has: a name without the prefix is refused before the cluster is
// asked; a prefixed topic the feed did not create, even one the cluster has, is not its own; a registered topic the
// cluster no longer has is not written, which on a broker creating topics on demand would create it.
func TestASendWritesOnlyARegisteredTopicTheClusterHas(t *testing.T) {
	ours, stranger := TopicPrefix+"ours", TopicPrefix+"stranger"
	store := redistest.Start(t).Client()
	register(t, store, ours)
	c := &clock{at: start}

	broker := sendCluster(t, []string{ours, stranger}, nil)
	_, err := sendProvider(t, broker, store, c).Send(context.Background(), request("orders", 1))
	refusedAs(t, err, CodeTopicNameRefused)
	if history := broker.History(); len(history) != 0 {
		t.Fatalf("the broker was asked %d requests for a name without the prefix", len(history))
	}
	_, err = sendProvider(t, broker, store, c).Send(context.Background(), request(stranger, 1))
	refusedAs(t, err, CodeTopicNotOurs)
	for _, state := range []string{TopicCreating, TopicConfigMismatch} {
		pending := TopicPrefix + state
		registerAs(t, store, state, pending)
		_, err = sendProvider(t, sendCluster(t, []string{pending}, nil), store, c).Send(context.Background(), request(pending, 1))
		refusedAs(t, err, CodeTopicNotReady)
	}

	broker = sendCluster(t, []string{stranger}, nil)
	_, err = sendProvider(t, broker, store, c).Send(context.Background(), request(ours, 1))
	refusedAs(t, err, CodeTopicAbsent)
	if records := produced(t, broker); len(records) != 0 || len(requests[*sarama.ProduceRequest](broker)) != 0 {
		t.Fatalf("%d records written to a topic the cluster does not have", len(records))
	}
	unnamedMetadataOnly(t, broker)
}

// Every bound is refused by its name before anything is written: series, a call's messages and span, a message's
// bytes, a run's span and messages.
func TestEveryBoundOfASendIsRefusedByName(t *testing.T) {
	topic := TopicPrefix + "e2e"
	store := redistest.Start(t).Client()
	register(t, store, topic)
	c := &clock{at: start}
	broker := sendCluster(t, []string{topic}, nil)
	provider := sendProvider(t, broker, store, c)

	many := request(topic, 1)
	for len(many.Series) <= MaxSeries {
		many.Series = append(many.Series, Series{Dimensions: map[string]string{"i": strings.Repeat("x", len(many.Series))}})
	}
	big := request(topic, 1)
	big.Series = nil
	for i := 0; i < MaxSeries; i++ {
		big.Series = append(big.Series, Series{Dimensions: map[string]string{"pad": strings.Repeat("p", 6000), "i": string(rune('a' + i%26))}})
	}
	// 51 ticks of 2 s span 102 s.
	cases := map[string]SendRequest{"series": many, "call_messages": request(topic, MaxCallMessages+1), "call_duration": request(topic, 51), "message_bytes": big}
	for bound, r := range cases {
		_, err := provider.Send(context.Background(), r)
		refusedAs(t, err, CodeLimitExceeded+":"+bound)
	}
	if records := produced(t, broker); len(records) != 0 {
		t.Fatalf("%d records written past a bound", len(records))
	}

	// A run 29 min 30 s past its anchor has 30 ticks of 1 s left; one with 35999 messages has one.
	one := request(topic, 1)
	one.IntervalMS = 1000
	first, err := provider.Send(context.Background(), one)
	if err != nil {
		t.Fatal(err)
	}
	c.advance(29*time.Minute + 30*time.Second)
	more := request(topic, 31)
	more.Run, more.IntervalMS = first.Run, 1000
	_, err = provider.Send(context.Background(), more)
	refusedAs(t, err, CodeLimitExceeded+":run_duration")
	record, err := provider.readRun(context.Background(), first.Run)
	if err != nil {
		t.Fatal(err)
	}
	record.Messages = MaxRunMessages - 1
	if err := provider.saveRun(context.Background(), record); err != nil {
		t.Fatal(err)
	}
	more.Ticks = 2
	_, err = provider.Send(context.Background(), more)
	refusedAs(t, err, CodeLimitExceeded+":run_messages")
	if records := produced(t, broker); len(records) != 1 {
		t.Fatalf("%d records written, want the first call's one", len(records))
	}
}

// One send runs at a time: with the lock held another is refused as busy and writes nothing; a send that ends lets
// the next one run.
func TestOneSendRunsAtATime(t *testing.T) {
	topic := TopicPrefix + "e2e"
	store := redistest.Start(t).Client()
	register(t, store, topic)
	c := &clock{at: start}
	broker := sendCluster(t, []string{topic}, nil)
	provider := sendProvider(t, broker, store, c)
	if err := store.Set(context.Background(), testPrefix+"feed.lock", "another", time.Minute).Err(); err != nil {
		t.Fatal(err)
	}
	_, err := provider.Send(context.Background(), request(topic, 1))
	refusedAs(t, err, CodeBusy)
	if records := produced(t, broker); len(records) != 0 {
		t.Fatal("a send ran while another held the lock")
	}
	if held, _ := store.Get(context.Background(), testPrefix+"feed.lock").Result(); held != "another" {
		t.Fatalf("the refused send changed the holder's lock to %q", held)
	}
	store.Del(context.Background(), testPrefix+"feed.lock")
	if _, err := provider.Send(context.Background(), request(topic, 1)); err != nil {
		t.Fatal(err)
	}
	if _, err := provider.Send(context.Background(), request(topic, 1)); err != nil {
		t.Fatalf("a send after one that ended: %v", err)
	}
	if n, _ := store.Exists(context.Background(), testPrefix+"feed.lock").Result(); n != 0 {
		t.Fatal("the lock is held after the sends ended")
	}
}

// Every point written carries the run as a dimension, every message the run as its key and header; the values
// follow each metric's rule by tick, and a series without a target carries the default one. A series naming the
// run's dimension itself is refused.
func TestEveryPointCarriesItsRun(t *testing.T) {
	topic := TopicPrefix + "e2e"
	store := redistest.Start(t).Client()
	register(t, store, topic)
	c := &clock{at: start}
	broker := sendCluster(t, []string{topic}, nil)
	provider := sendProvider(t, broker, store, c)
	receipt, err := provider.Send(context.Background(), request(topic, 3))
	if err != nil {
		t.Fatal(err)
	}
	records := produced(t, broker)
	if len(records) != 3 || receipt.Sent != 3 || receipt.Run == "" {
		t.Fatalf("%d records, receipt %+v", len(records), receipt)
	}
	for tick, record := range records {
		if record.Topic != topic || record.Key != receipt.Run || record.Headers[RunHeader] != receipt.Run {
			t.Fatalf("record %d: topic %s key %q headers %v, want the run %s", tick, record.Topic, record.Key, record.Headers, receipt.Run)
		}
		message := decodeRaw(t, record.Value)
		if message.DataID != 9000001 || message.GSEIndex != int64(tick) || len(message.Data) != 2 {
			t.Fatalf("record %d: %s", tick, record.Value)
		}
		wantList := []float64{1, 2, 3}[tick]
		wantCross := 5.0
		if tick == 2 {
			wantCross = 99
		}
		for i, entry := range message.Data {
			if entry.Dimension[RunDimension] != receipt.Run || entry.Metrics["rt_req"] != 10 || entry.Metrics["rt_list"] != wantList || entry.Metrics["rt_cross"] != wantCross {
				t.Fatalf("record %d entry %d: %+v", tick, i, entry)
			}
		}
		if message.Data[0].Target != DefaultTarget || message.Data[1].Target != "192.0.2.21" {
			t.Fatalf("record %d targets %q, %q", tick, message.Data[0].Target, message.Data[1].Target)
		}
	}
	named := request(topic, 1)
	named.Series[0].Dimensions[RunDimension] = "mine"
	_, err = provider.Send(context.Background(), named)
	refusedAs(t, err, CodeInvalidRequest)
}

// A write the broker refuses ends the call and is not retried: a retry would ask for the topic's metadata by name.
func TestAFailedWriteEndsTheCallWithoutAskingForTheTopicByName(t *testing.T) {
	topic := TopicPrefix + "e2e"
	store := redistest.Start(t).Client()
	register(t, store, topic)
	c := &clock{at: start}
	refusing := sarama.NewMockProduceResponse(t).SetVersion(3).SetError(topic, 0, sarama.ErrNotLeaderForPartition)
	broker := sendCluster(t, []string{topic}, refusing)
	receipt, err := sendProvider(t, broker, store, c).Send(context.Background(), request(topic, 2))
	refusedAs(t, err, CodeKafkaFailed)
	if receipt.Sent != 0 || len(requests[*sarama.ProduceRequest](broker)) != 1 {
		t.Fatalf("sent %d with %d Produce requests, want the one refused and no retry", receipt.Sent, len(requests[*sarama.ProduceRequest](broker)))
	}
	unnamedMetadataOnly(t, broker)
}

// A run's ticks keep the anchor of its first call: a call right after the last goes on with the next tick, nothing
// skipped; after a pause longer than an interval, the ticks it missed are recorded as skipped and not written late,
// and the next tick written is the one due, its event time still on the anchor. A run continues only on the topic,
// DataId and interval it started with.
func TestARunKeepsItsAnchorAcrossCalls(t *testing.T) {
	topic := TopicPrefix + "e2e"
	store := redistest.Start(t).Client()
	register(t, store, topic)
	c := &clock{at: start}
	broker := sendCluster(t, []string{topic}, nil)
	provider := sendProvider(t, broker, store, c)
	anchor := start.UnixMilli()

	first, err := provider.Send(context.Background(), request(topic, 3))
	if err != nil {
		t.Fatal(err)
	}
	c.advance(300 * time.Millisecond)
	again := request(topic, 2)
	again.Run = first.Run
	second, err := provider.Send(context.Background(), again)
	if err != nil {
		t.Fatal(err)
	}
	if second.Skipped != nil || second.Messages[0].Tick != 3 || second.Messages[0].EventTimeMS != anchor+3*2000 {
		t.Fatalf("a call right after the last: %+v", second)
	}
	c.advance(7 * time.Second)
	late := request(topic, 1)
	late.Run, late.EventTimeOffsetMS = first.Run, -500
	third, err := provider.Send(context.Background(), late)
	if err != nil {
		t.Fatal(err)
	}
	// The second call ended at tick 4 (anchor + 8 s) plus 0.3 s; 7 s later tick 7 is due, ticks 5 and 6 are missed.
	if third.Skipped == nil || *third.Skipped != (TickRange{From: 5, To: 6}) || len(third.Messages) != 1 || third.Messages[0].Tick != 7 ||
		third.Messages[0].EventTimeMS != anchor+7*2000-500 || third.NextTick != 8 {
		t.Fatalf("a call after a pause: %+v (skipped %+v)", third, third.Skipped)
	}
	var ticks []int64
	for _, record := range produced(t, broker) {
		ticks = append(ticks, decodeRaw(t, record.Value).GSEIndex)
	}
	if !reflect.DeepEqual(ticks, []int64{0, 1, 2, 3, 4, 7}) {
		t.Fatalf("ticks written %v", ticks)
	}

	page, err := provider.Run(context.Background(), first.Run, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if page.Total != 6 || page.Record.AnchorMS != anchor || !reflect.DeepEqual(page.Record.Skipped, []TickRange{{From: 5, To: 6}}) ||
		len(page.Record.Segments) != 3 || page.Record.NextTick != 8 || page.Record.Messages != 6 {
		t.Fatalf("run record %+v total %d", page.Record, page.Total)
	}
	last := page.Messages[5]
	if last.Tick != 7 || len(last.Points) != 2 || last.Points[0].Metrics["rt_list"] != 2 || last.Points[0].Dimensions[RunDimension] != first.Run {
		t.Fatalf("the last message as read: %+v", last)
	}
	registry, err := provider.Registry(context.Background())
	if err != nil || len(registry.Topics) != 1 || registry.Topics[0].LastSentAt == nil || !registry.Topics[0].LastSentAt.Equal(time.UnixMilli(last.TimestampMS)) {
		t.Fatalf("registry %+v (%v), want the last write's time", registry, err)
	}

	unknown := request(topic, 1)
	unknown.Run = "0190a2b3-c4d5-7e6f-8a9b-0c1d2e3f4a5b"
	_, err = provider.Send(context.Background(), unknown)
	refusedAs(t, err, CodeRunUnknown)
	other := request(topic, 1)
	other.Run, other.IntervalMS = first.Run, 1000
	_, err = provider.Send(context.Background(), other)
	refusedAs(t, err, CodeRunMismatch)
}

// The timestamp written on each message is the one the receipt and the run's record give: the moment it was
// written, to the millisecond. Each tick is written at its planned time.
func TestTheTimestampOnEachMessageIsTheOneRecorded(t *testing.T) {
	topic := TopicPrefix + "e2e"
	store := redistest.Start(t).Client()
	register(t, store, topic)
	c := &clock{at: start}
	broker := sendCluster(t, []string{topic}, nil)
	provider := sendProvider(t, broker, store, c)
	receipt, err := provider.Send(context.Background(), request(topic, 3))
	if err != nil {
		t.Fatal(err)
	}
	page, err := provider.Run(context.Background(), receipt.Run, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	records := produced(t, broker)
	if len(records) != 3 || len(page.Messages) != 3 {
		t.Fatalf("%d records, %d recorded", len(records), len(page.Messages))
	}
	for i, record := range records {
		planned := start.UnixMilli() + int64(i)*2000
		if record.Timestamp.UnixMilli() != receipt.Messages[i].TimestampMS || receipt.Messages[i].TimestampMS != page.Messages[i].TimestampMS ||
			receipt.Messages[i].TimestampMS != planned || receipt.Messages[i].EventTimeMS != planned {
			t.Fatalf("message %d: written %d, receipt %+v, recorded %+v, planned %d", i, record.Timestamp.UnixMilli(), receipt.Messages[i], page.Messages[i].SentMessage, planned)
		}
	}
	// The run and its messages are kept a day after the last write, then go.
	for _, key := range []string{testPrefix + "feed.run:" + receipt.Run, testPrefix + "feed.run:" + receipt.Run + ":messages"} {
		if ttl, err := store.TTL(context.Background(), key).Result(); err != nil || ttl <= RunRetention-time.Minute || ttl > RunRetention {
			t.Fatalf("%s TTL %v (%v), want %v", key, ttl, err, RunRetention)
		}
	}
}

// produceRecords is a ProduceRequest's records. sarama keeps them in an unexported field, records
// map[string]map[int32]Records, as of v1.27; the field's name and type are checked before it is read through its
// address, so a sarama whose layout differs fails here by name rather than reading another field's memory.
func produceRecords(t *testing.T, request *sarama.ProduceRequest) map[string]map[int32]sarama.Records {
	t.Helper()
	field := reflect.ValueOf(request).Elem().FieldByName("records")
	want := reflect.TypeOf(map[string]map[int32]sarama.Records{})
	if !field.IsValid() || field.Type() != want {
		t.Fatalf("sarama.ProduceRequest has no field records of type %v (the v1.27 layout this reads); update produceRecords", want)
	}
	return reflect.NewAt(field.Type(), unsafe.Pointer(field.UnsafeAddr())).Elem().Interface().(map[string]map[int32]sarama.Records)
}

// A call ends before its lock does: every request to a broker is bounded by the client's timeouts, and a call's
// budget holds its span and one more request, within the channel's 2 min bound on an exec call and with room under
// the lock to close and release. The session's client is built with those timeouts.
func TestACallEndsBeforeItsLockDoes(t *testing.T) {
	if callBudget+5*time.Second > lockTTL || MaxCallDuration+requestBound >= callBudget || callBudget >= 2*time.Minute ||
		brokerWaitBound >= readTimeout {
		t.Fatalf("budget %s, lock %s, span %s, request %s, broker wait %s, read %s", callBudget, lockTTL, MaxCallDuration, requestBound, brokerWaitBound, readTimeout)
	}
	topic := TopicPrefix + "e2e"
	store := redistest.Start(t).Client()
	register(t, store, topic)
	session, err := sendProvider(t, sendCluster(t, []string{topic}, nil), store, &clock{at: start}).open()
	if err != nil {
		t.Fatal(err)
	}
	defer session.close()
	config := session.client.Config()
	if config.Net.DialTimeout != dialTimeout || config.Net.WriteTimeout != writeTimeout || config.Net.ReadTimeout != readTimeout ||
		config.Admin.Timeout != brokerWaitBound || config.Producer.Timeout != brokerWaitBound || config.Producer.Retry.Max != 0 {
		t.Fatalf("client net %+v admin %v producer %v retries %d", config.Net, config.Admin.Timeout, config.Producer.Timeout, config.Producer.Retry.Max)
	}
}

// A send whose writes ran late stops before a tick it could not finish within its budget, with what it wrote
// recorded and said, and releases the lock it held to the end.
func TestASendStopsBeforeATickItCouldNotFinishInTime(t *testing.T) {
	topic := TopicPrefix + "e2e"
	store := redistest.Start(t).Client()
	register(t, store, topic)
	// 50 ticks of 2 s span 98 s; the sleep before tick 45 runs 20 s long, as if the write before it hung.
	c := &clock{at: start, stallOn: 45, stall: 20 * time.Second}
	broker := sendCluster(t, []string{topic}, nil)
	provider := sendProvider(t, broker, store, c)
	receipt, err := provider.Send(context.Background(), request(topic, 50))
	refusedAs(t, err, CodeCallDeadline)
	if receipt.Sent != 45 || receipt.NextTick != 45 || len(produced(t, broker)) != 45 {
		t.Fatalf("sent %d, next %d, %d written; want the 45 ticks before the stop", receipt.Sent, receipt.NextTick, len(produced(t, broker)))
	}
	if ended := c.Now(); ended.After(start.Add(callBudget)) {
		t.Fatalf("the call ran to %s, past its budget %s", ended.Sub(start), callBudget)
	}
	page, err := provider.Run(context.Background(), receipt.Run, 0, MaxMessagesPerPage)
	if err != nil || page.Total != 45 || page.Record.NextTick != 45 {
		t.Fatalf("recorded %+v (%v)", page.Record, err)
	}
	if n, _ := store.Exists(context.Background(), testPrefix+"feed.lock").Result(); n != 0 {
		t.Fatal("the lock is held after the call stopped")
	}

	// A wait the call's context ends is the same stop: ticks were written before it.
	ended := &clock{at: start, endOn: 3}
	broker = sendCluster(t, []string{topic}, nil)
	receipt, err = sendProvider(t, broker, store, ended).Send(context.Background(), request(topic, 5))
	refusedAs(t, err, CodeCallDeadline)
	if receipt.Sent != 3 || len(produced(t, broker)) != 3 {
		t.Fatalf("sent %d with %d written, want the 3 ticks before the wait that ended", receipt.Sent, len(produced(t, broker)))
	}
}
