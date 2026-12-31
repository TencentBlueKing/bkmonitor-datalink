// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License.

package feed

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/Shopify/sarama"

	enginekafka "github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/kafka"
)

// EventSource is where alarmd writes its events: the event cluster and topic.
type EventSource struct {
	Brokers  []string
	Topic    string
	ClientID string
	Security enginekafka.Security
}

// The bounds of an events read: messages scanned, and how long a partition
// that has not reached its end waits for its next message.
const (
	DefaultEventMessages = 50000
	MaxEventMessages     = 200000
	eventsBudget         = 45 * time.Second
	partitionIdle        = 3 * time.Second
	// UntilGrace is how far past until a partition is read on. The event
	// sink leaves the timestamp to the producer, which stamps the moment it
	// sends by its own Pod's clock: a partition several Pods write is not in
	// timestamp order, and a batch retried lands at a later offset with its
	// first stamp. A message after until may come before an event at or
	// before it, by up to a write's retrying and the Pods' clock difference:
	// 60 s covers the common case of the sink's producer, 4 tries each ending
	// at its 10 s timeout; a write stuck on every try has most likely failed.
	UntilGrace = 60 * time.Second
)

// EventsRequest asks for the events whose dimensions carry the run, written
// from Since to Until.
type EventsRequest struct {
	Run         string
	Since       time.Time
	Until       time.Time
	MaxMessages int64
}

// EventWrite is an event's first write on the topic: where it landed and the
// message's timestamp, the CreateTime its producer set unless the topic keeps
// the broker's append time; Writes is how often the event was written in the
// window.
type EventWrite struct {
	EventID     string `json:"event_id"`
	AlertID     string `json:"alert_id"`
	Partition   int32  `json:"partition"`
	Offset      int64  `json:"offset"`
	TimestampMS int64  `json:"timestamp_ms"`
	OccurredAt  string `json:"occurred_at"`
	Writes      int    `json:"writes"`
}

// PartitionScan is how far one partition was read: from the first offset at
// or after Since, up to the end it had when the read began. Complete says the
// read reached that end or a message past Until and UntilGrace.
type PartitionScan struct {
	Partition int32 `json:"partition"`
	From      int64 `json:"from"`
	End       int64 `json:"end"`
	Next      int64 `json:"next"`
	Complete  bool  `json:"complete"`
}

// EventsReceipt is an events read: the run's events by their first write,
// earliest first, how many messages were read and how many of them were not
// an event, and each partition's extent.
type EventsReceipt struct {
	Topic   string `json:"topic"`
	Run     string `json:"run"`
	SinceMS int64  `json:"since_ms"`
	UntilMS int64  `json:"until_ms"`
	GraceMS int64  `json:"grace_ms"`
	// Settled says the read began after until and the grace: what it found
	// is all there is. Otherwise events still being written may come later,
	// and a read after the grace may find more.
	Settled    bool            `json:"settled"`
	Scanned    int64           `json:"scanned"`
	Unreadable int64           `json:"unreadable"`
	Events     []EventWrite    `json:"events"`
	Partitions []PartitionScan `json:"partitions"`
	Truncated  bool            `json:"truncated"`
	Protocol   string          `json:"protocol"`
}

// event is the part of an event message the read uses.
type event struct {
	EventID    string                     `json:"event_id"`
	AlertID    string                     `json:"alert_id"`
	Dimensions map[string]json.RawMessage `json:"dimensions"`
	OccurredAt string                     `json:"occurred_at"`
}

// ReadEvents reads the event topic for the run's events: every partition,
// from the offset of Since to the end it had when the read began, or to the
// first message past Until and UntilGrace, without a consumer group and
// committing nothing; only messages at or before Until are counted. A message is the run's when its
// dimensions carry RunDimension with the run as a string.
func ReadEvents(ctx context.Context, source EventSource, request EventsRequest) (EventsReceipt, error) {
	if request.Run == "" || request.Since.IsZero() {
		return EventsReceipt{}, &Error{Code: CodeInvalidRequest, Message: "an events read names a run and since"}
	}
	began := time.Now()
	until := request.Until
	if until.IsZero() {
		until = began
	}
	most := request.MaxMessages
	if most <= 0 {
		most = DefaultEventMessages
	}
	if most > MaxEventMessages {
		return EventsReceipt{}, limit("event_messages", fmt.Sprintf("an events read scans at most %d messages", MaxEventMessages))
	}
	ctx, cancel := context.WithTimeout(ctx, eventsBudget)
	defer cancel()
	config := sarama.NewConfig()
	config.ClientID = source.ClientID
	if config.ClientID == "" {
		config.ClientID = "alarmd-feed-events"
	}
	config.Net.DialTimeout, config.Net.ReadTimeout, config.Net.WriteTimeout = dialTimeout, readTimeout, writeTimeout
	config.Metadata.Full = false
	config.Consumer.Return.Errors = true
	config.Consumer.Offsets.AutoCommit.Enable = false
	floor, err := sarama.ParseKafkaVersion(enginekafka.MinimumBrokerVersion)
	if err != nil {
		return EventsReceipt{}, err
	}
	config.Version = floor
	if err := enginekafka.Secure(config, source.Security); err != nil {
		return EventsReceipt{}, &Error{Code: CodeKafkaFailed, Message: "the event cluster: " + err.Error()}
	}
	negotiation, err := enginekafka.NegotiateProtocol(source.Brokers, source.Topic, config)
	if err != nil {
		return EventsReceipt{}, &Error{Code: CodeKafkaFailed, Message: "the event cluster did not answer: " + err.Error()}
	}
	config.Version = negotiation.Version()
	client, err := enginekafka.NewClient(source.Brokers, config)
	if err != nil {
		return EventsReceipt{}, &Error{Code: CodeKafkaFailed, Message: "the event cluster did not answer: " + err.Error()}
	}
	defer func() { _ = client.Close() }()
	consumer, err := sarama.NewConsumerFromClient(client)
	if err != nil {
		return EventsReceipt{}, &Error{Code: CodeKafkaFailed, Message: err.Error()}
	}
	defer func() { _ = consumer.Close() }()
	partitions, err := client.Partitions(source.Topic)
	if err != nil {
		return EventsReceipt{}, &Error{Code: CodeKafkaFailed, Message: "the event topic's partitions could not be read: " + err.Error()}
	}
	receipt := EventsReceipt{Topic: source.Topic, Run: request.Run, SinceMS: request.Since.UnixMilli(), UntilMS: until.UnixMilli(), GraceMS: UntilGrace.Milliseconds(), Settled: began.After(until.Add(UntilGrace)),
		Events: []EventWrite{}, Partitions: []PartitionScan{}, Protocol: config.Version.String()}
	first := map[string]*EventWrite{}
	for _, partition := range partitions {
		scan, err := readPartition(ctx, client, consumer, source.Topic, partition, receipt.SinceMS, receipt.UntilMS, most, &receipt, func(message *sarama.ConsumerMessage) {
			var decoded event
			if json.Unmarshal(message.Value, &decoded) != nil || decoded.EventID == "" {
				receipt.Unreadable++
				return
			}
			var value string
			if raw, ok := decoded.Dimensions[RunDimension]; !ok || json.Unmarshal(raw, &value) != nil || value != request.Run {
				return
			}
			stamp := message.Timestamp.UnixMilli()
			if seen := first[decoded.EventID]; seen != nil {
				seen.Writes++
				if stamp < seen.TimestampMS {
					seen.Partition, seen.Offset, seen.TimestampMS = message.Partition, message.Offset, stamp
				}
				return
			}
			first[decoded.EventID] = &EventWrite{EventID: decoded.EventID, AlertID: decoded.AlertID, Partition: message.Partition,
				Offset: message.Offset, TimestampMS: stamp, OccurredAt: decoded.OccurredAt, Writes: 1}
		})
		receipt.Partitions = append(receipt.Partitions, scan)
		if err != nil {
			return receipt, err
		}
		if !scan.Complete {
			receipt.Truncated = true
		}
	}
	for _, write := range first {
		receipt.Events = append(receipt.Events, *write)
	}
	sort.Slice(receipt.Events, func(i, j int) bool {
		if receipt.Events[i].TimestampMS != receipt.Events[j].TimestampMS {
			return receipt.Events[i].TimestampMS < receipt.Events[j].TimestampMS
		}
		return receipt.Events[i].EventID < receipt.Events[j].EventID
	})
	return receipt, nil
}

// readPartition reads one partition from the offset of sinceMS to the end it
// has now, handing each message at or before untilMS to handle, until a
// message past untilMS and UntilGrace, the scan limit, the budget, or a wait
// with nothing to read.
func readPartition(ctx context.Context, client sarama.Client, consumer sarama.Consumer, topic string, partition int32, sinceMS, untilMS, most int64,
	receipt *EventsReceipt, handle func(*sarama.ConsumerMessage)) (PartitionScan, error) {
	scan := PartitionScan{Partition: partition, From: -1, End: -1, Next: -1}
	end, err := client.GetOffset(topic, partition, sarama.OffsetNewest)
	if err != nil {
		return scan, &Error{Code: CodeKafkaFailed, Message: fmt.Sprintf("partition %d's end could not be read: %v", partition, err)}
	}
	from, err := client.GetOffset(topic, partition, sinceMS)
	if err != nil {
		return scan, &Error{Code: CodeKafkaFailed, Message: fmt.Sprintf("partition %d's offset at since could not be read: %v", partition, err)}
	}
	scan.End = end
	if from < 0 || from >= end {
		scan.From, scan.Next, scan.Complete = end, end, true
		return scan, nil
	}
	scan.From, scan.Next = from, from
	reader, err := consumer.ConsumePartition(topic, partition, from)
	if err != nil {
		return scan, &Error{Code: CodeKafkaFailed, Message: fmt.Sprintf("partition %d could not be read: %v", partition, err)}
	}
	defer func() { _ = reader.Close() }()
	idle := time.NewTimer(partitionIdle)
	defer idle.Stop()
	for scan.Next < end {
		if receipt.Scanned >= most {
			return scan, nil
		}
		select {
		case message := <-reader.Messages():
			if message == nil {
				return scan, nil
			}
			if !idle.Stop() {
				<-idle.C
			}
			idle.Reset(partitionIdle)
			receipt.Scanned++
			scan.Next = message.Offset + 1
			stamp := message.Timestamp.UnixMilli()
			if stamp > untilMS+UntilGrace.Milliseconds() {
				scan.Complete = true
				return scan, nil
			}
			if stamp <= untilMS {
				handle(message)
			}
		case consumeErr := <-reader.Errors():
			if consumeErr != nil {
				return scan, &Error{Code: CodeKafkaFailed, Message: fmt.Sprintf("partition %d: %v", partition, consumeErr.Err)}
			}
		case <-idle.C:
			return scan, nil
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return scan, nil
			}
			return scan, ctx.Err()
		}
	}
	scan.Complete = true
	return scan, nil
}
