// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License.

package feed

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"github.com/Shopify/sarama"
)

const eventTopic = "alarmd_event"

// eventRecord is one message on the event topic.
type eventRecord struct {
	offset int64
	at     time.Time
	value  string
}

func eventValue(t *testing.T, id, alert, run string) string {
	t.Helper()
	dimensions := map[string]any{"service": "checkout"}
	if run != "" {
		dimensions[RunDimension] = run
	}
	encoded, err := json.Marshal(map[string]any{"event_id": id, "alert_id": alert, "dimensions": dimensions, "occurred_at": "2033-01-02T03:04:05Z"})
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

// eventCluster is a one-broker event cluster: each partition holds records and ends at end; the offset of sinceMS
// is from (-1: no message at or after it).
func eventCluster(t *testing.T, sinceMS int64, partitions map[int32][]eventRecord, from, end map[int32]int64) *sarama.MockBroker {
	t.Helper()
	broker := sarama.NewMockBroker(t, 1)
	t.Cleanup(broker.Close)
	metadata := sarama.NewMockMetadataResponse(t).SetBroker(broker.Addr(), broker.BrokerID()).SetController(broker.BrokerID())
	offsets := sarama.NewMockOffsetResponse(t).SetVersion(1)
	fetch := &sarama.FetchResponse{Version: 4}
	for partition, records := range partitions {
		metadata.SetLeader(eventTopic, partition, broker.BrokerID())
		offsets.SetOffset(eventTopic, partition, sarama.OffsetNewest, end[partition]).SetOffset(eventTopic, partition, sarama.OffsetOldest, 0).
			SetOffset(eventTopic, partition, sinceMS, from[partition])
		for _, record := range records {
			fetch.AddRecordWithTimestamp(eventTopic, partition, nil, sarama.StringEncoder(record.value), record.offset, record.at)
		}
		block := fetch.Blocks[eventTopic][partition]
		if block == nil {
			fetch.AddError(eventTopic, partition, sarama.ErrNoError)
			block = fetch.Blocks[eventTopic][partition]
		}
		block.HighWaterMarkOffset = end[partition]
	}
	broker.SetHandlerByMap(map[string]sarama.MockResponse{
		"MetadataRequest": metadata,
		"ApiVersionsRequest": sarama.NewMockWrapper(&sarama.ApiVersionsResponse{ApiVersions: []*sarama.ApiVersionsResponseBlock{
			{ApiKey: 0, MinVersion: 0, MaxVersion: 7}}}),
		"OffsetRequest": offsets,
		"FetchRequest":  sarama.NewMockWrapper(fetch),
	})
	return broker
}

// The run's events are read from the offset of since to each partition's end, or to the first message past until:
// each event by its first write (where it landed, its timestamp) and how often it was written; another run's events
// and a message that is not an event are not the run's, the latter counted. Nothing is read through a consumer group
// and nothing committed.
func TestTheRunsEventsAreReadByTheirFirstWrite(t *testing.T) {
	base := time.Date(2030, 1, 2, 3, 4, 0, 0, time.UTC)
	at := func(ms int64) time.Time { return base.Add(time.Duration(ms) * time.Millisecond) }
	run := "0190a2b3-c4d5-7e6f-8a9b-0c1d2e3f4a5b"
	partitions := map[int32][]eventRecord{
		0: {{10, at(1000), eventValue(t, "ev-a", "al-a", run)}, {11, at(1100), eventValue(t, "ev-b", "al-b", "another-run")},
			{12, at(1200), eventValue(t, "ev-a", "al-a", run)}, {13, at(1250), "not an event"}, {14, at(1300), eventValue(t, "ev-c", "al-c", run)}},
		1: {{0, at(900), eventValue(t, "ev-d", "al-d", run)}, {1, at(5000), eventValue(t, "ev-e", "al-e", run)}, {2, at(5100), eventValue(t, "ev-f", "al-f", run)}},
		2: {},
	}
	broker := eventCluster(t, base.UnixMilli(), partitions, map[int32]int64{0: 10, 1: 0, 2: -1}, map[int32]int64{0: 15, 1: 3, 2: 4})
	receipt, err := ReadEvents(context.Background(), EventSource{Brokers: []string{broker.Addr()}, Topic: eventTopic, ClientID: "test"},
		EventsRequest{Run: run, Since: base, Until: at(4000)})
	if err != nil {
		t.Fatal(err)
	}
	want := []EventWrite{
		{EventID: "ev-d", AlertID: "al-d", Partition: 1, Offset: 0, TimestampMS: at(900).UnixMilli(), OccurredAt: "2033-01-02T03:04:05Z", Writes: 1},
		{EventID: "ev-a", AlertID: "al-a", Partition: 0, Offset: 10, TimestampMS: at(1000).UnixMilli(), OccurredAt: "2033-01-02T03:04:05Z", Writes: 2},
		{EventID: "ev-c", AlertID: "al-c", Partition: 0, Offset: 14, TimestampMS: at(1300).UnixMilli(), OccurredAt: "2033-01-02T03:04:05Z", Writes: 1},
	}
	if !reflect.DeepEqual(receipt.Events, want) {
		t.Fatalf("events %+v\nwant %+v", receipt.Events, want)
	}
	// Partition 1 is read past until, within the grace, to its end: ev-e and ev-f are after until and not counted.
	if receipt.Scanned != 8 || receipt.Unreadable != 1 || receipt.Truncated || len(receipt.Partitions) != 3 || receipt.GraceMS != UntilGrace.Milliseconds() {
		t.Fatalf("scanned %d unreadable %d truncated %v partitions %+v", receipt.Scanned, receipt.Unreadable, receipt.Truncated, receipt.Partitions)
	}
	for _, scan := range receipt.Partitions {
		if !scan.Complete {
			t.Fatalf("partition %+v not read to its end or past until", scan)
		}
	}
	for _, exchange := range broker.History() {
		switch exchange.Request.(type) {
		case *sarama.FindCoordinatorRequest, *sarama.JoinGroupRequest, *sarama.OffsetCommitRequest, *sarama.OffsetFetchRequest:
			t.Fatalf("the read sent %T: it reads without a group and commits nothing", exchange.Request)
		}
	}
}

// A read stops at its scan limit and says which partitions it did not read to their end, and how far it got.
func TestAnEventsReadStopsAtItsScanLimit(t *testing.T) {
	base := time.Date(2030, 1, 2, 3, 4, 0, 0, time.UTC)
	run := "0190a2b3-c4d5-7e6f-8a9b-0c1d2e3f4a5b"
	var records []eventRecord
	for i := int64(0); i < 6; i++ {
		records = append(records, eventRecord{i, base.Add(time.Duration(i) * time.Second), eventValue(t, "ev-"+string(rune('a'+i)), "al", run)})
	}
	broker := eventCluster(t, base.UnixMilli(), map[int32][]eventRecord{0: records}, map[int32]int64{0: 0}, map[int32]int64{0: 6})
	receipt, err := ReadEvents(context.Background(), EventSource{Brokers: []string{broker.Addr()}, Topic: eventTopic},
		EventsRequest{Run: run, Since: base, Until: base.Add(time.Hour), MaxMessages: 3})
	if err != nil {
		t.Fatal(err)
	}
	if !receipt.Truncated || receipt.Scanned != 3 || len(receipt.Events) != 3 || len(receipt.Partitions) != 1 ||
		receipt.Partitions[0].Complete || receipt.Partitions[0].Next != 3 || receipt.Partitions[0].End != 6 {
		t.Fatalf("receipt %+v", receipt)
	}
}

// A read names its run and since, and scans no more than its bound.
func TestAnEventsReadOutsideItsBoundsIsRefused(t *testing.T) {
	source := EventSource{Brokers: []string{"192.0.2.1:9092"}, Topic: eventTopic}
	_, err := ReadEvents(context.Background(), source, EventsRequest{Since: time.Now()})
	refusedAs(t, err, CodeInvalidRequest)
	_, err = ReadEvents(context.Background(), source, EventsRequest{Run: "r"})
	refusedAs(t, err, CodeInvalidRequest)
	_, err = ReadEvents(context.Background(), source, EventsRequest{Run: "r", Since: time.Now(), MaxMessages: MaxEventMessages + 1})
	refusedAs(t, err, CodeLimitExceeded+":event_messages")
}

// A partition's timestamps are not in order: several Pods write it by their own clocks and a retried batch keeps its
// first stamp. An event at or before until that comes after a later stamped message is still read, up to the first
// message past until and the grace; past that the read stops.
func TestAnEventAfterALaterStampedMessageIsStillRead(t *testing.T) {
	base := time.Date(2030, 1, 2, 3, 4, 0, 0, time.UTC)
	at := func(ms int64) time.Time { return base.Add(time.Duration(ms) * time.Millisecond) }
	run := "0190a2b3-c4d5-7e6f-8a9b-0c1d2e3f4a5b"
	until := at(4000)
	records := []eventRecord{
		{0, at(1000), eventValue(t, "ev-a", "al-a", run)},
		{1, until.Add(5 * time.Second), eventValue(t, "ev-late", "al-x", run)},
		{2, at(3500), eventValue(t, "ev-b", "al-b", run)},
		{3, until.Add(UntilGrace + time.Second), eventValue(t, "ev-past", "al-y", run)},
		{4, at(2000), eventValue(t, "ev-c", "al-c", run)},
	}
	broker := eventCluster(t, base.UnixMilli(), map[int32][]eventRecord{0: records}, map[int32]int64{0: 0}, map[int32]int64{0: 5})
	receipt, err := ReadEvents(context.Background(), EventSource{Brokers: []string{broker.Addr()}, Topic: eventTopic},
		EventsRequest{Run: run, Since: base, Until: until})
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, event := range receipt.Events {
		ids = append(ids, event.EventID)
	}
	if !reflect.DeepEqual(ids, []string{"ev-a", "ev-b"}) || receipt.Scanned != 4 || !receipt.Partitions[0].Complete || receipt.Partitions[0].Next != 4 {
		t.Fatalf("events %v, scanned %d, partition %+v", ids, receipt.Scanned, receipt.Partitions[0])
	}
}

// A read says whether it is settled: begun after until and the grace, so nothing written for the window is still on
// its way. A read up to now, or to an until whose grace has not passed, is not.
func TestAnEventsReadSaysWhetherItIsSettled(t *testing.T) {
	for _, test := range []struct {
		name    string
		until   time.Time
		settled bool
	}{
		{"until now", time.Time{}, false},
		{"grace not passed", time.Now().Add(-UntilGrace / 2), false},
		{"grace passed", time.Now().Add(-2 * UntilGrace), true},
	} {
		since := time.Now().Add(-time.Hour)
		broker := eventCluster(t, since.UnixMilli(), map[int32][]eventRecord{0: {}}, map[int32]int64{0: -1}, map[int32]int64{0: 0})
		receipt, err := ReadEvents(context.Background(), EventSource{Brokers: []string{broker.Addr()}, Topic: eventTopic},
			EventsRequest{Run: "r", Since: since, Until: test.until})
		if err != nil || receipt.Settled != test.settled {
			t.Fatalf("%s: settled %v (%v), want %v", test.name, receipt.Settled, err, test.settled)
		}
	}
}
