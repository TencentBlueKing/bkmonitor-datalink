// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package realtimeinput_test

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Shopify/sarama"
	"github.com/xdg-go/scram"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/internal/testwait"
	enginekafka "github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/kafka"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeinput"
)

const innerTopic = "table_demo"

// collector gathers what a reader hands over.
type collector struct {
	mu       sync.Mutex
	messages []realtimeinput.Message
}

func (c *collector) handle(message realtimeinput.Message) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.messages = append(c.messages, message)
}

func (c *collector) waitFor(t *testing.T, n int) []realtimeinput.Message {
	t.Helper()
	var out []realtimeinput.Message
	testwait.Until(t, fmt.Sprintf("%d messages read", n), func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		if len(c.messages) < n {
			return false
		}
		out = append([]realtimeinput.Message(nil), c.messages...)
		return true
	})
	return out
}

// eventTimes are a recorded message's dtEventTimeStamp values, read off its expectation.
func eventTimes(t *testing.T, name string) []int64 {
	t.Helper()
	var out []int64
	for _, row := range loadExpect(t).Messages[name].Rows {
		out = append(out, int64(row["dtEventTimeStamp"].(float64)))
	}
	return out
}

func minMax(values []int64) (int64, int64) {
	low, high := values[0], values[0]
	for _, v := range values {
		if v < low {
			low = v
		}
		if v > high {
			high = v
		}
	}
	return low, high
}

// groupRequests are the requests of a consumer group and of offset commits: a reader that assigns sends none of them.
func groupRequests(broker *sarama.MockBroker) []string {
	var sent []string
	for _, exchange := range broker.History() {
		switch exchange.Request.(type) {
		case *sarama.JoinGroupRequest, *sarama.SyncGroupRequest, *sarama.HeartbeatRequest, *sarama.LeaveGroupRequest,
			*sarama.OffsetCommitRequest, *sarama.OffsetFetchRequest, *sarama.FindCoordinatorRequest, *sarama.ConsumerMetadataRequest:
			sent = append(sent, fmt.Sprintf("%T", exchange.Request))
		}
	}
	return sent
}

func plaintext(broker *sarama.MockBroker) realtimeinput.Cluster {
	return realtimeinput.Cluster{Name: "inner-demo", Brokers: []string{broker.Addr()}}
}

func TestTheReaderAssignsEveryPartitionByTimeWithoutAGroupOrACommit(t *testing.T) {
	broker := sarama.NewMockBroker(t, 1)
	defer broker.Close()
	from := time.UnixMilli(eventTimes(t, "k8s-1.bin")[0]).Add(-30 * time.Second)
	fromMs := from.UnixMilli()
	broker.SetHandlerByMap(map[string]sarama.MockResponse{
		"MetadataRequest": sarama.NewMockMetadataResponse(t).SetBroker(broker.Addr(), broker.BrokerID()).
			SetLeader(innerTopic, 0, broker.BrokerID()).SetLeader(innerTopic, 1, broker.BrokerID()),
		"OffsetRequest": sarama.NewMockOffsetResponse(t).SetVersion(1).
			SetOffset(innerTopic, 0, fromMs, 1).SetOffset(innerTopic, 0, sarama.OffsetNewest, 3).SetOffset(innerTopic, 0, sarama.OffsetOldest, 0).
			SetOffset(innerTopic, 1, fromMs, -1).SetOffset(innerTopic, 1, sarama.OffsetNewest, 4).SetOffset(innerTopic, 1, sarama.OffsetOldest, 0),
		"FetchRequest": sarama.NewMockFetchResponse(t, 1).SetVersion(3).
			SetMessage(innerTopic, 0, 0, sarama.ByteEncoder("an older message the time placing skips")).
			SetMessage(innerTopic, 0, 1, sarama.ByteEncoder(readMessage(t, "k8s-1.bin"))).
			SetMessage(innerTopic, 0, 2, sarama.ByteEncoder(readMessage(t, "k8s-2.bin"))).
			SetHighWaterMark(innerTopic, 0, 3).SetHighWaterMark(innerTopic, 1, 4),
	})
	counts := realtimeinput.NewCounts()
	got := &collector{}
	reader, err := realtimeinput.NewReader(plaintext(broker), "alarmd", innerTopic, func() time.Time { return from }, got.handle, counts)
	if err != nil {
		t.Fatal(err)
	}
	messages := got.waitFor(t, 2)
	if err := reader.Close(); err != nil {
		t.Fatal(err)
	}
	if messages[0].Partition != 0 || messages[0].Offset != 1 || messages[1].Offset != 2 {
		t.Fatalf("read %+v, want offsets 1 and 2 of partition 0", messages)
	}
	for i, name := range []string{"k8s-1.bin", "k8s-2.bin"} {
		if messages[i].Err != nil || len(messages[i].Rows) != len(eventTimes(t, name)) {
			t.Fatalf("message %d: %d rows, %v", i, len(messages[i].Rows), messages[i].Err)
		}
	}
	progress := reader.Progress(time.Now(), time.Minute)
	_, high := minMax(append(eventTimes(t, "k8s-1.bin"), eventTimes(t, "k8s-2.bin")...))
	if !progress[0].CaughtUp || !progress[0].Ready || progress[0].MaxEventTimeMs != high || progress[0].Gap != nil {
		t.Fatalf("partition 0 progress %+v, want caught up at %d", progress[0], high)
	}
	// Placed at its end, partition 1 is caught up before any message: nothing in it is at or after the time.
	if !progress[1].CaughtUp || !progress[1].Ready {
		t.Fatalf("partition 1 progress %+v, want placed at its end and caught up", progress[1])
	}
	snapshot := counts.Snapshot()
	if snapshot.Seeks[realtimeinput.SeekAtTime] != 1 || snapshot.Seeks[realtimeinput.SeekPastEnd] != 1 ||
		snapshot.Decoded[realtimeinput.DecoderInner] != 2 {
		t.Fatalf("counts %+v", snapshot)
	}
	if sent := groupRequests(broker); len(sent) != 0 {
		t.Fatalf("a reader that assigns sent %v", sent)
	}
}

func TestATimeOlderThanTheRetentionReadsFromTheOldestAndNamesTheGap(t *testing.T) {
	broker := sarama.NewMockBroker(t, 1)
	defer broker.Close()
	first, _ := minMax(eventTimes(t, "k8s-3.bin"))
	from := time.UnixMilli(first).Add(-time.Hour)
	fromMs := from.UnixMilli()
	broker.SetHandlerByMap(map[string]sarama.MockResponse{
		"MetadataRequest": sarama.NewMockMetadataResponse(t).SetBroker(broker.Addr(), broker.BrokerID()).
			SetLeader(innerTopic, 0, broker.BrokerID()),
		// The partition dropped its first 5 messages: the first one at or after the time is its oldest.
		"OffsetRequest": sarama.NewMockOffsetResponse(t).SetVersion(1).
			SetOffset(innerTopic, 0, fromMs, 5).SetOffset(innerTopic, 0, sarama.OffsetNewest, 6).SetOffset(innerTopic, 0, sarama.OffsetOldest, 5),
		"FetchRequest": sarama.NewMockFetchResponse(t, 1).SetVersion(3).
			SetMessage(innerTopic, 0, 5, sarama.ByteEncoder(readMessage(t, "k8s-3.bin"))).SetHighWaterMark(innerTopic, 0, 6),
	})
	counts := realtimeinput.NewCounts()
	got := &collector{}
	reader, err := realtimeinput.NewReader(plaintext(broker), "alarmd", innerTopic, func() time.Time { return from }, got.handle, counts)
	if err != nil {
		t.Fatal(err)
	}
	got.waitFor(t, 1)
	// Closed first: the reader's partitions have returned, and the message read is in their progress.
	_ = reader.Close()
	progress := reader.Progress(time.Now(), time.Minute)
	gap := progress[0].Gap
	if gap == nil || !gap.From.Equal(from) || gap.To.UnixMilli() != first {
		t.Fatalf("gap %+v, want from %v to %d", gap, from, first)
	}
	if counts.Snapshot().Seeks[realtimeinput.SeekPastRetention] != 1 {
		t.Fatalf("counts %+v", counts.Snapshot())
	}
}

// The messages gone may hold points later than the first one of the message read after them, written no later than it:
// the gap ends at that message's writing, or at its earliest event time where that is later. A message with no row ends
// it at its writing.
func TestAGapEndsNoEarlierThanTheMessageReadAfterItWasWritten(t *testing.T) {
	first, _ := minMax(eventTimes(t, "k8s-3.bin"))
	at := time.UnixMilli(first).UTC()
	from := at.Add(-time.Hour)
	for name, test := range map[string]struct {
		value   []byte
		written time.Time
		want    time.Time
	}{
		"written after its points":  {readMessage(t, "k8s-3.bin"), at.Add(25 * time.Second), at.Add(25 * time.Second)},
		"written before its points": {readMessage(t, "k8s-3.bin"), at.Add(-5 * time.Second), at},
		"with no row":               {[]byte("no row"), at.Add(25 * time.Second), at.Add(25 * time.Second)},
	} {
		t.Run(name, func(t *testing.T) {
			broker := sarama.NewMockBroker(t, 1)
			defer broker.Close()
			handlers := timedHandlers(t, broker, from.UnixMilli(), map[int32][]timedMessage{0: {{5, test.value, test.written}}}, map[int32]int64{0: 6})
			handlers["OffsetRequest"] = sarama.NewMockOffsetResponse(t).SetVersion(1).SetOffset(innerTopic, 0, from.UnixMilli(), 5).
				SetOffset(innerTopic, 0, sarama.OffsetNewest, 6).SetOffset(innerTopic, 0, sarama.OffsetOldest, 5)
			broker.SetHandlerByMap(handlers)
			got := &collector{}
			reader, err := realtimeinput.NewReaderDecoding(plaintext(broker), "alarmd", innerTopic, func() time.Time { return from },
				noRowDecoder, got.handle, realtimeinput.NewCounts())
			if err != nil {
				t.Fatal(err)
			}
			got.waitFor(t, 1)
			// Closed first: the reader's partitions have returned, and the message read is in their progress.
			_ = reader.Close()
			if gap := reader.Progress(time.Now(), time.Minute)[0].Gap; gap == nil || !gap.From.Equal(from) || !gap.To.Equal(test.want) {
				t.Fatalf("gap %+v, want from %v to %v", gap, from, test.want)
			}
		})
	}
}

func TestAPartitionThatAppearsIsPlacedByTheSameTime(t *testing.T) {
	broker := sarama.NewMockBroker(t, 1)
	defer broker.Close()
	from := time.UnixMilli(eventTimes(t, "k8s-1.bin")[0]).Add(-30 * time.Second)
	fromMs := from.UnixMilli()
	offsets := sarama.NewMockOffsetResponse(t).SetVersion(1).
		SetOffset(innerTopic, 0, fromMs, 0).SetOffset(innerTopic, 0, sarama.OffsetNewest, 1).SetOffset(innerTopic, 0, sarama.OffsetOldest, 0).
		SetOffset(innerTopic, 1, fromMs, 2).SetOffset(innerTopic, 1, sarama.OffsetNewest, 3).SetOffset(innerTopic, 1, sarama.OffsetOldest, 0)
	fetch := sarama.NewMockFetchResponse(t, 1).SetVersion(3).
		SetMessage(innerTopic, 0, 0, sarama.ByteEncoder(readMessage(t, "k8s-1.bin"))).
		SetMessage(innerTopic, 1, 0, sarama.ByteEncoder("an older message the time placing skips")).
		SetMessage(innerTopic, 1, 2, sarama.ByteEncoder(readMessage(t, "k8s-2.bin"))).
		SetHighWaterMark(innerTopic, 0, 1).SetHighWaterMark(innerTopic, 1, 3)
	broker.SetHandlerByMap(map[string]sarama.MockResponse{
		"MetadataRequest": sarama.NewMockMetadataResponse(t).SetBroker(broker.Addr(), broker.BrokerID()).
			SetLeader(innerTopic, 0, broker.BrokerID()),
		"OffsetRequest": offsets,
		"FetchRequest":  fetch,
	})
	got := &collector{}
	reader, err := realtimeinput.NewReader(plaintext(broker), "alarmd", innerTopic, func() time.Time { return from }, got.handle, realtimeinput.NewCounts())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reader.Close() }()
	got.waitFor(t, 1)
	// The binding is widened: the metadata now has a second partition.
	broker.SetHandlerByMap(map[string]sarama.MockResponse{
		"MetadataRequest": sarama.NewMockMetadataResponse(t).SetBroker(broker.Addr(), broker.BrokerID()).
			SetLeader(innerTopic, 0, broker.BrokerID()).SetLeader(innerTopic, 1, broker.BrokerID()),
		"OffsetRequest": offsets,
		"FetchRequest":  fetch,
	})
	if err := reader.RefreshPartitions(); err != nil {
		t.Fatal(err)
	}
	messages := got.waitFor(t, 2)
	if messages[1].Partition != 1 || messages[1].Offset != 2 {
		t.Fatalf("the new partition was read from %d:%d, want 1:2", messages[1].Partition, messages[1].Offset)
	}
}

func TestAMessageThatDoesNotDecodeIsHandedOverWithItsReasonAndCounted(t *testing.T) {
	broker := sarama.NewMockBroker(t, 1)
	defer broker.Close()
	from := time.UnixMilli(1700000000000)
	broker.SetHandlerByMap(map[string]sarama.MockResponse{
		"MetadataRequest": sarama.NewMockMetadataResponse(t).SetBroker(broker.Addr(), broker.BrokerID()).
			SetLeader(innerTopic, 0, broker.BrokerID()),
		"OffsetRequest": sarama.NewMockOffsetResponse(t).SetVersion(1).
			SetOffset(innerTopic, 0, from.UnixMilli(), 0).SetOffset(innerTopic, 0, sarama.OffsetNewest, 1).SetOffset(innerTopic, 0, sarama.OffsetOldest, 0),
		"FetchRequest": sarama.NewMockFetchResponse(t, 1).SetVersion(3).
			SetMessage(innerTopic, 0, 0, sarama.ByteEncoder("hello")).SetHighWaterMark(innerTopic, 0, 1),
	})
	counts := realtimeinput.NewCounts()
	got := &collector{}
	reader, err := realtimeinput.NewReader(plaintext(broker), "alarmd", innerTopic, func() time.Time { return from }, got.handle, counts)
	if err != nil {
		t.Fatal(err)
	}
	messages := got.waitFor(t, 1)
	_ = reader.Close()
	var failure *realtimeinput.DecodeFailure
	if !errors.As(messages[0].Err, &failure) || failure.Reason != realtimeinput.DecodeNotAvroContainer || len(messages[0].Rows) != 0 {
		t.Fatalf("message %+v", messages[0])
	}
	if counts.Snapshot().Failed[realtimeinput.DecoderInner][realtimeinput.DecodeNotAvroContainer] != 1 ||
		counts.Snapshot().Decoded[realtimeinput.DecoderInner] != 0 {
		t.Fatalf("counts %+v", counts.Snapshot())
	}
}

func TestSCRAMIsTheClusterSASLAndAuthenticatesAgainstAServer(t *testing.T) {
	for _, tc := range []struct {
		mechanism string
		server    scram.HashGeneratorFcn
	}{{enginekafka.SASLSCRAMSHA256, scram.SHA256}, {enginekafka.SASLSCRAMSHA512, scram.SHA512}} {
		t.Run(tc.mechanism, func(t *testing.T) {
			config, err := realtimeinput.ClientConfig(realtimeinput.Cluster{Name: "inner-demo", Brokers: []string{"192.0.2.1:9092"},
				Security: enginekafka.Security{SASL: tc.mechanism, Username: "demo-user", Password: "demo-password"}}, "alarmd")
			if err != nil {
				t.Fatal(err)
			}
			if !config.Net.SASL.Enable || !strings.EqualFold(string(config.Net.SASL.Mechanism), tc.mechanism) || config.Net.SASL.Version != sarama.SASLHandshakeV1 {
				t.Fatalf("SASL %+v", config.Net.SASL)
			}
			// The client the configuration makes completes an exchange with a SCRAM server that knows the user.
			client, err := tc.server.NewClient("demo-user", "demo-password", "")
			if err != nil {
				t.Fatal(err)
			}
			stored := client.GetStoredCredentials(scram.KeyFactors{Salt: "demo-salt", Iters: 4096})
			server, err := tc.server.NewServer(func(user string) (scram.StoredCredentials, error) {
				if user != "demo-user" {
					return scram.StoredCredentials{}, errors.New("unknown user")
				}
				return stored, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			conversation := server.NewConversation()
			sasl := config.Net.SASL.SCRAMClientGeneratorFunc()
			if err := sasl.Begin(config.Net.SASL.User, config.Net.SASL.Password, config.Net.SASL.SCRAMAuthzID); err != nil {
				t.Fatal(err)
			}
			challenge := ""
			for !sasl.Done() {
				reply, err := sasl.Step(challenge)
				if err != nil {
					t.Fatal(err)
				}
				if sasl.Done() {
					break
				}
				if challenge, err = conversation.Step(reply); err != nil {
					t.Fatal(err)
				}
			}
			if !conversation.Valid() {
				t.Fatal("the server did not accept the client")
			}
		})
	}
}

func TestSCRAMIsWhatTheClientAsksTheBrokerForAndPlaintextAsksNothing(t *testing.T) {
	broker := sarama.NewMockBroker(t, 1)
	defer broker.Close()
	broker.SetHandlerByMap(map[string]sarama.MockResponse{
		"SaslHandshakeRequest":    sarama.NewMockSaslHandshakeResponse(t).SetEnabledMechanisms([]string{sarama.SASLTypeSCRAMSHA512}),
		"SaslAuthenticateRequest": sarama.NewMockSaslAuthenticateResponse(t).SetError(sarama.ErrSASLAuthenticationFailed),
		"MetadataRequest":         sarama.NewMockMetadataResponse(t).SetBroker(broker.Addr(), broker.BrokerID()),
	})
	cluster := realtimeinput.Cluster{Name: "inner-demo", Brokers: []string{broker.Addr()},
		Security: enginekafka.Security{SASL: enginekafka.SASLSCRAMSHA512, Username: "demo-user", Password: "demo-password"}}
	if reader, err := realtimeinput.NewReader(cluster, "alarmd", innerTopic, time.Now, func(realtimeinput.Message) {}, realtimeinput.NewCounts()); err == nil {
		_ = reader.Close()
		t.Fatal("a refused authentication opened a reader")
	}
	var handshake *sarama.SaslHandshakeRequest
	var first *sarama.SaslAuthenticateRequest
	for _, exchange := range broker.History() {
		switch request := exchange.Request.(type) {
		case *sarama.SaslHandshakeRequest:
			handshake = request
		case *sarama.SaslAuthenticateRequest:
			if first == nil {
				first = request
			}
		}
	}
	if handshake == nil || handshake.Mechanism != sarama.SASLTypeSCRAMSHA512 {
		t.Fatalf("handshake %+v", handshake)
	}
	if first == nil || !strings.HasPrefix(string(first.SaslAuthBytes), "n,,n=demo-user,r=") {
		t.Fatalf("first authentication %+v", first)
	}

	plain := sarama.NewMockBroker(t, 2)
	defer plain.Close()
	plain.SetHandlerByMap(map[string]sarama.MockResponse{
		"MetadataRequest": sarama.NewMockMetadataResponse(t).SetBroker(plain.Addr(), plain.BrokerID()).SetLeader(innerTopic, 0, plain.BrokerID()),
		"OffsetRequest": sarama.NewMockOffsetResponse(t).SetVersion(1).
			SetOffset(innerTopic, 0, 1700000000000, -1).SetOffset(innerTopic, 0, sarama.OffsetNewest, 0).
			SetOffset(innerTopic, 0, sarama.OffsetOldest, 0),
		"FetchRequest": sarama.NewMockFetchResponse(t, 1).SetVersion(3).SetHighWaterMark(innerTopic, 0, 0),
	})
	reader, err := realtimeinput.NewReader(plaintext(plain), "alarmd", innerTopic, func() time.Time { return time.UnixMilli(1700000000000) },
		func(realtimeinput.Message) {}, realtimeinput.NewCounts())
	if err != nil {
		t.Fatal(err)
	}
	_ = reader.Close()
	for _, exchange := range plain.History() {
		switch exchange.Request.(type) {
		case *sarama.SaslHandshakeRequest, *sarama.SaslAuthenticateRequest:
			t.Fatal("a PLAINTEXT cluster was asked for SASL")
		}
	}
}

func TestAClusterNamesASupportedSASLWithItsCredentials(t *testing.T) {
	for _, cluster := range []realtimeinput.Cluster{
		{Name: "unknown-mechanism", Brokers: []string{"192.0.2.1:9092"}, Security: enginekafka.Security{SASL: "gssapi", Username: "u", Password: "p"}},
		{Name: "no-password", Brokers: []string{"192.0.2.1:9092"}, Security: enginekafka.Security{SASL: enginekafka.SASLSCRAMSHA512, Username: "u"}},
		{Name: "no-user", Brokers: []string{"192.0.2.1:9092"}, Security: enginekafka.Security{SASL: enginekafka.SASLSCRAMSHA256, Password: "p"}},
	} {
		if _, err := realtimeinput.ClientConfig(cluster, "alarmd"); err == nil {
			t.Fatalf("cluster %s was accepted", cluster.Name)
		}
	}
}

// A partition is caught up only while its end was confirmed lately: a partition that stopped answering is not taken as
// idle, which would let the wall clock carry its watermark on. A refresh confirms each read partition's end again.
func TestACaughtUpPartitionIsOneWhoseEndWasConfirmedLately(t *testing.T) {
	broker := sarama.NewMockBroker(t, 1)
	defer broker.Close()
	from := time.UnixMilli(eventTimes(t, "k8s-1.bin")[0]).Add(-30 * time.Second)
	fromMs := from.UnixMilli()
	broker.SetHandlerByMap(map[string]sarama.MockResponse{
		"MetadataRequest": sarama.NewMockMetadataResponse(t).SetBroker(broker.Addr(), broker.BrokerID()).
			SetLeader(innerTopic, 0, broker.BrokerID()),
		"OffsetRequest": sarama.NewMockOffsetResponse(t).SetVersion(1).
			SetOffset(innerTopic, 0, fromMs, -1).SetOffset(innerTopic, 0, sarama.OffsetNewest, 4).SetOffset(innerTopic, 0, sarama.OffsetOldest, 0),
		"FetchRequest": sarama.NewMockFetchResponse(t, 1).SetVersion(3).SetHighWaterMark(innerTopic, 0, 4),
	})
	reader, err := realtimeinput.NewReader(plaintext(broker), "alarmd", innerTopic, func() time.Time { return from }, func(realtimeinput.Message) {},
		realtimeinput.NewCounts())
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	freshness := time.Minute
	if progress := reader.Progress(time.Now(), freshness); !progress[0].CaughtUp {
		t.Fatalf("progress %+v, want caught up at its end", progress[0])
	}
	if progress := reader.Progress(time.Now().Add(2*freshness), freshness); progress[0].CaughtUp {
		t.Fatalf("progress %+v two freshness windows on, want not caught up: nothing confirmed its end since", progress[0])
	}
	if err := reader.RefreshPartitions(); err != nil {
		t.Fatal(err)
	}
	if progress := reader.Progress(time.Now(), freshness); !progress[0].CaughtUp {
		t.Fatalf("progress %+v after a refresh, want its end confirmed again", progress[0])
	}
}

// A partition whose offsets could not be listed is listed, not ready, so that a watermark taken over every partition waits
// for it; its placing is counted once.
func TestAPartitionWhosePlacingFailedIsListedNotReady(t *testing.T) {
	broker := sarama.NewMockBroker(t, 1)
	defer broker.Close()
	offsets := &sarama.OffsetResponse{Version: 1}
	offsets.AddTopicPartition(innerTopic, 0, 0)
	offsets.AddTopicPartition(innerTopic, 1, 0)
	offsets.Blocks[innerTopic][1].Err = sarama.ErrNotLeaderForPartition
	broker.SetHandlerByMap(map[string]sarama.MockResponse{
		"MetadataRequest": sarama.NewMockMetadataResponse(t).SetBroker(broker.Addr(), broker.BrokerID()).
			SetLeader(innerTopic, 0, broker.BrokerID()).SetLeader(innerTopic, 1, broker.BrokerID()),
		"OffsetRequest": sarama.NewMockWrapper(offsets),
		"FetchRequest":  sarama.NewMockFetchResponse(t, 1).SetVersion(3),
	})
	counts := realtimeinput.NewCounts()
	reader, err := realtimeinput.NewReader(plaintext(broker), "alarmd", innerTopic, func() time.Time { return time.UnixMilli(1700000000000) },
		func(realtimeinput.Message) {}, counts)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	progress := reader.Progress(time.Now(), time.Minute)
	if state, listed := progress[1]; !listed || state.Ready || state.CaughtUp {
		t.Fatalf("partition 1 progress %+v (listed %v), want listed and not ready", state, listed)
	}
	if failed := counts.Snapshot().Seeks[realtimeinput.SeekFailed]; failed != 1 {
		t.Fatalf("%d failed placings counted, want 1", failed)
	}
}

// A partition the client stops reading because its offset is gone is no longer read, counted by its reason, and placed
// by time again on the next refresh, where it reads on.
func TestAPartitionTheClientClosesIsPlacedAgainByTime(t *testing.T) {
	broker := sarama.NewMockBroker(t, 1)
	defer broker.Close()
	from := time.UnixMilli(eventTimes(t, "k8s-1.bin")[0]).Add(-30 * time.Second)
	fromMs := from.UnixMilli()
	gone := &sarama.FetchResponse{Version: 3}
	gone.AddError(innerTopic, 0, sarama.ErrOffsetOutOfRange)
	handlers := map[string]sarama.MockResponse{
		"MetadataRequest": sarama.NewMockMetadataResponse(t).SetBroker(broker.Addr(), broker.BrokerID()).
			SetLeader(innerTopic, 0, broker.BrokerID()),
		"OffsetRequest": sarama.NewMockOffsetResponse(t).SetVersion(1).
			SetOffset(innerTopic, 0, fromMs, 1).SetOffset(innerTopic, 0, sarama.OffsetNewest, 2).SetOffset(innerTopic, 0, sarama.OffsetOldest, 0),
		"FetchRequest": sarama.NewMockWrapper(gone),
	}
	broker.SetHandlerByMap(handlers)
	counts := realtimeinput.NewCounts()
	got := &collector{}
	reader, err := realtimeinput.NewReader(plaintext(broker), "alarmd", innerTopic, func() time.Time { return from }, got.handle, counts)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	testwait.Until(t, "the closed partition counted", func() bool {
		return counts.Snapshot().Closed[realtimeinput.PartitionClosedOutOfRange] == 1
	})
	if progress := reader.Progress(time.Now(), time.Minute); progress[0].Ready || progress[0].CaughtUp {
		t.Fatalf("progress %+v, want the closed partition not ready", progress[0])
	}
	broker.SetHandlerByMap(withFetch(handlers, sarama.NewMockFetchResponse(t, 1).SetVersion(3).
		SetMessage(innerTopic, 0, 1, sarama.ByteEncoder(readMessage(t, "k8s-1.bin"))).SetHighWaterMark(innerTopic, 0, 2)))
	if err := reader.RefreshPartitions(); err != nil {
		t.Fatal(err)
	}
	got.waitFor(t, 1)
	if seeks := counts.Snapshot().Seeks[realtimeinput.SeekAtTime]; seeks != 2 {
		t.Fatalf("%d placings at the time, want the first and the one after the close", seeks)
	}
}

func TestSeekResultsAreClosed(t *testing.T) {
	want := "at_time,failed,past_end,past_retention"
	got := append([]string(nil), realtimeinput.SeekResults()...)
	sort.Strings(got)
	if strings.Join(got, ",") != want {
		t.Fatalf("results %v", got)
	}
}

// atItsEnd is a broker whose only partition is placed at its end: the time asked for is past every offset.
func atItsEnd(t *testing.T, fetch sarama.MockResponse) (*sarama.MockBroker, time.Time) {
	t.Helper()
	broker := sarama.NewMockBroker(t, 1)
	from := time.UnixMilli(eventTimes(t, "k8s-1.bin")[0]).Add(-30 * time.Second)
	broker.SetHandlerByMap(map[string]sarama.MockResponse{
		"MetadataRequest": sarama.NewMockMetadataResponse(t).SetBroker(broker.Addr(), broker.BrokerID()).
			SetLeader(innerTopic, 0, broker.BrokerID()),
		"OffsetRequest": sarama.NewMockOffsetResponse(t).SetVersion(1).
			SetOffset(innerTopic, 0, from.UnixMilli(), -1).SetOffset(innerTopic, 0, sarama.OffsetNewest, 4).SetOffset(innerTopic, 0, sarama.OffsetOldest, 0),
		"FetchRequest": fetch,
	})
	return broker, from
}

// An idle partition stays caught up from one refresh to the next: each refresh confirms its end again, so it is not
// taken for behind once the confirmation its placing made has aged past the freshness.
func TestARefreshConfirmsTheEndOfAnIdlePartition(t *testing.T) {
	broker, from := atItsEnd(t, sarama.NewMockFetchResponse(t, 1).SetVersion(3).SetHighWaterMark(innerTopic, 0, 4))
	defer broker.Close()
	reader, err := realtimeinput.NewReader(plaintext(broker), "alarmd", innerTopic, func() time.Time { return from }, func(realtimeinput.Message) {},
		realtimeinput.NewCounts())
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	freshness := 500 * time.Millisecond
	testwait.Until(t, "the placing's confirmation aged past the freshness", func() bool {
		return !reader.Progress(time.Now(), freshness)[0].CaughtUp
	})
	if err := reader.RefreshPartitions(); err != nil {
		t.Fatal(err)
	}
	if progress := reader.Progress(time.Now(), freshness); !progress[0].CaughtUp {
		t.Fatalf("progress %+v after a refresh, want its end confirmed again", progress[0])
	}
}

// A partition placed behind its end is not caught up before it reads there: its end is the newest offset when it was
// placed, not where it was placed.
func TestAPartitionPlacedBehindItsEndIsNotCaughtUp(t *testing.T) {
	broker := sarama.NewMockBroker(t, 1)
	defer broker.Close()
	from := time.UnixMilli(eventTimes(t, "k8s-1.bin")[0]).Add(-30 * time.Second)
	broker.SetHandlerByMap(map[string]sarama.MockResponse{
		"MetadataRequest": sarama.NewMockMetadataResponse(t).SetBroker(broker.Addr(), broker.BrokerID()).
			SetLeader(innerTopic, 0, broker.BrokerID()),
		"OffsetRequest": sarama.NewMockOffsetResponse(t).SetVersion(1).
			SetOffset(innerTopic, 0, from.UnixMilli(), 1).SetOffset(innerTopic, 0, sarama.OffsetNewest, 2).SetOffset(innerTopic, 0, sarama.OffsetOldest, 0),
		"FetchRequest": sarama.NewMockFetchResponse(t, 1).SetVersion(3).SetHighWaterMark(innerTopic, 0, 2),
	})
	reader, err := realtimeinput.NewReader(plaintext(broker), "alarmd", innerTopic, func() time.Time { return from }, func(realtimeinput.Message) {},
		realtimeinput.NewCounts())
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	if progress := reader.Progress(time.Now(), time.Minute); !progress[0].Ready || progress[0].CaughtUp {
		t.Fatalf("progress %+v, want placed and not caught up: one offset is still to read", progress[0])
	}
}

// A partition the client closed is not caught up, though it stood at its end with its end confirmed when it closed:
// nothing reads it until it is placed again.
func TestAClosedPartitionIsNotCaughtUpWhereverItStood(t *testing.T) {
	gone := &sarama.FetchResponse{Version: 3}
	gone.AddError(innerTopic, 0, sarama.ErrOffsetOutOfRange)
	broker, from := atItsEnd(t, sarama.NewMockWrapper(gone))
	defer broker.Close()
	counts := realtimeinput.NewCounts()
	reader, err := realtimeinput.NewReader(plaintext(broker), "alarmd", innerTopic, func() time.Time { return from }, func(realtimeinput.Message) {}, counts)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	testwait.Until(t, "the closed partition counted", func() bool {
		return counts.Snapshot().Closed[realtimeinput.PartitionClosedOutOfRange] == 1
	})
	if progress := reader.Progress(time.Now(), time.Minute); progress[0].Ready || progress[0].CaughtUp {
		t.Fatalf("progress %+v, want the closed partition neither ready nor caught up", progress[0])
	}
}

// Closing the reader is not the client closing a partition: none of the reader's own closes is counted.
func TestTheReadersOwnCloseIsNotCounted(t *testing.T) {
	broker, from := atItsEnd(t, sarama.NewMockFetchResponse(t, 1).SetVersion(3).SetHighWaterMark(innerTopic, 0, 4))
	defer broker.Close()
	counts := realtimeinput.NewCounts()
	reader, err := realtimeinput.NewReader(plaintext(broker), "alarmd", innerTopic, func() time.Time { return from }, func(realtimeinput.Message) {}, counts)
	if err != nil {
		t.Fatal(err)
	}
	if err := reader.Close(); err != nil {
		t.Fatal(err)
	}
	for reason, closed := range counts.Snapshot().Closed {
		if closed != 0 {
			t.Errorf("%d closes counted as %s, want none: the reader closed its own partitions", closed, reason)
		}
	}
}

// A partition placed again after the client closed it keeps the latest event time it had read: a watermark taken over
// it does not go back before what was already read.
func TestAPartitionPlacedAgainKeepsTheLatestEventTimeItRead(t *testing.T) {
	broker := sarama.NewMockBroker(t, 1)
	defer broker.Close()
	from := time.UnixMilli(eventTimes(t, "k8s-1.bin")[0]).Add(-30 * time.Second)
	_, latest := minMax(eventTimes(t, "k8s-1.bin"))
	gone := &sarama.FetchResponse{Version: 3}
	gone.AddError(innerTopic, 0, sarama.ErrOffsetOutOfRange)
	handlers := map[string]sarama.MockResponse{
		"MetadataRequest": sarama.NewMockMetadataResponse(t).SetBroker(broker.Addr(), broker.BrokerID()).
			SetLeader(innerTopic, 0, broker.BrokerID()),
		"OffsetRequest": sarama.NewMockOffsetResponse(t).SetVersion(1).
			SetOffset(innerTopic, 0, from.UnixMilli(), 1).SetOffset(innerTopic, 0, sarama.OffsetNewest, 2).SetOffset(innerTopic, 0, sarama.OffsetOldest, 0),
		"FetchRequest": sarama.NewMockFetchResponse(t, 1).SetVersion(3).
			SetMessage(innerTopic, 0, 1, sarama.ByteEncoder(readMessage(t, "k8s-1.bin"))).SetHighWaterMark(innerTopic, 0, 2),
	}
	broker.SetHandlerByMap(handlers)
	counts := realtimeinput.NewCounts()
	got := &collector{}
	reader, err := realtimeinput.NewReader(plaintext(broker), "alarmd", innerTopic, func() time.Time { return from }, got.handle, counts)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	got.waitFor(t, 1)
	testwait.Until(t, "the message read in the progress", func() bool {
		return reader.Progress(time.Now(), time.Minute)[0].MaxEventTimeMs == latest
	})
	broker.SetHandlerByMap(withFetch(handlers, sarama.NewMockWrapper(gone)))
	testwait.Until(t, "the closed partition counted", func() bool {
		return counts.Snapshot().Closed[realtimeinput.PartitionClosedOutOfRange] == 1
	})
	broker.SetHandlerByMap(withFetch(handlers, sarama.NewMockFetchResponse(t, 1).SetVersion(3).SetHighWaterMark(innerTopic, 0, 2)))
	if err := reader.RefreshPartitions(); err != nil {
		t.Fatal(err)
	}
	progress := reader.Progress(time.Now(), time.Minute)[0]
	if !progress.Ready || progress.MaxEventTimeMs != latest {
		t.Fatalf("progress %+v placed again, want ready with the latest event time %d it had read", progress, latest)
	}
}

// A message's rows count in its partition's progress only once the handler has taken them. A watermark taken while
// they are on their way to their buckets passes none of them, nor follows the wall clock past them as caught up: else
// the period of a message's earlier rows could close by a later row of the same message, and the earlier ones land
// late after it closed (016 B6). Handed over, they count.
func TestAMessageCountsInItsPartitionsProgressOnlyOnceHandedOver(t *testing.T) {
	broker := sarama.NewMockBroker(t, 1)
	defer broker.Close()
	from := time.UnixMilli(eventTimes(t, "k8s-1.bin")[0]).Add(-30 * time.Second)
	_, latest := minMax(eventTimes(t, "k8s-1.bin"))
	broker.SetHandlerByMap(map[string]sarama.MockResponse{
		"MetadataRequest": sarama.NewMockMetadataResponse(t).SetBroker(broker.Addr(), broker.BrokerID()).
			SetLeader(innerTopic, 0, broker.BrokerID()),
		"OffsetRequest": sarama.NewMockOffsetResponse(t).SetVersion(1).
			SetOffset(innerTopic, 0, from.UnixMilli(), 1).SetOffset(innerTopic, 0, sarama.OffsetNewest, 2).SetOffset(innerTopic, 0, sarama.OffsetOldest, 0),
		"FetchRequest": sarama.NewMockFetchResponse(t, 1).SetVersion(3).
			SetMessage(innerTopic, 0, 1, sarama.ByteEncoder(readMessage(t, "k8s-1.bin"))).SetHighWaterMark(innerTopic, 0, 2),
	})
	var handing atomic.Bool
	release := make(chan struct{})
	var released sync.Once
	letGo := func() { released.Do(func() { close(release) }) }
	reader, err := realtimeinput.NewReader(plaintext(broker), "alarmd", innerTopic, func() time.Time { return from },
		func(realtimeinput.Message) { handing.Store(true); <-release }, realtimeinput.NewCounts())
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	defer letGo()
	testwait.Until(t, "the message handed over", handing.Load)
	if progress := reader.Progress(time.Now(), time.Minute)[0]; progress.MaxEventTimeMs != 0 || progress.CaughtUp {
		t.Errorf("progress %+v while the message is handed over, want none of its rows and not caught up", progress)
	}
	letGo()
	testwait.Until(t, "the message in the progress once handed over", func() bool {
		progress := reader.Progress(time.Now(), time.Minute)[0]
		return progress.MaxEventTimeMs == latest && progress.CaughtUp
	})
}

// partitionsOf is the fixture's broker answers for a topic of the given partitions, each with its messages by offset, its
// newest offset and the offset its time placing answers.
func partitionsOf(t *testing.T, broker *sarama.MockBroker, fromMs int64, partitions map[int32]fixturePartition) map[string]sarama.MockResponse {
	t.Helper()
	metadata := sarama.NewMockMetadataResponse(t).SetBroker(broker.Addr(), broker.BrokerID())
	offsets := sarama.NewMockOffsetResponse(t).SetVersion(1)
	fetch := sarama.NewMockFetchResponse(t, 1).SetVersion(3)
	for partition, fixture := range partitions {
		metadata = metadata.SetLeader(innerTopic, partition, broker.BrokerID())
		offsets = offsets.SetOffset(innerTopic, partition, fromMs, fixture.atTime).SetOffset(innerTopic, partition, sarama.OffsetNewest, fixture.newest).
			SetOffset(innerTopic, partition, sarama.OffsetOldest, 0)
		for offset, name := range fixture.messages {
			fetch = fetch.SetMessage(innerTopic, partition, offset, sarama.ByteEncoder(readMessage(t, name)))
		}
		fetch = fetch.SetHighWaterMark(innerTopic, partition, fixture.newest)
	}
	return map[string]sarama.MockResponse{"MetadataRequest": metadata, "OffsetRequest": offsets, "FetchRequest": fetch}
}

// fixturePartition is one partition of partitionsOf.
type fixturePartition struct {
	messages       map[int64]string
	atTime, newest int64
}

// handedOver records what a reader hands over, by partition and offset.
type handedOver struct {
	mu   sync.Mutex
	seen map[int32][]int64
}

func (h *handedOver) handle(message realtimeinput.Message) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.seen == nil {
		h.seen = map[int32][]int64{}
	}
	h.seen[message.Partition] = append(h.seen[message.Partition], message.Offset)
}

func (h *handedOver) offsets() map[int32][]int64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := map[int32][]int64{}
	for partition, offsets := range h.seen {
		out[partition] = append([]int64(nil), offsets...)
	}
	return out
}

func doneOf(reader *realtimeinput.Reader) func() bool {
	return func() bool {
		select {
		case <-reader.Done():
			return true
		default:
			return false
		}
	}
}

// A group registered on a shared reader while a message is being handed over gets every message on one side of where
// it registered (016 B6): the message being handed over finishes before the registration, and the partition's position
// is past it; every message before the position was handed over without the group, every one from it on with it - so
// none reaches both the group's catch-up and the shared reader, and none neither.
func TestAGroupRegisteredWhileAMessageIsHandedOverGetsEachMessageOnOneSide(t *testing.T) {
	broker := sarama.NewMockBroker(t, 1)
	defer broker.Close()
	from := time.UnixMilli(eventTimes(t, "k8s-1.bin")[0]).Add(-30 * time.Second)
	_, latest := minMax(eventTimes(t, "k8s-1.bin"))
	broker.SetHandlerByMap(partitionsOf(t, broker, from.UnixMilli(), map[int32]fixturePartition{
		0: {messages: map[int64]string{1: "k8s-1.bin", 2: "k8s-2.bin"}, atTime: 1, newest: 3}}))
	var registered, holding atomic.Bool
	release := make(chan struct{})
	var released sync.Once
	letGo := func() { released.Do(func() { close(release) }) }
	type dispatched struct {
		offset     int64
		registered bool
	}
	var mu sync.Mutex
	var seen []dispatched
	reader, err := realtimeinput.NewReader(plaintext(broker), "alarmd", innerTopic, func() time.Time { return from },
		func(message realtimeinput.Message) {
			mu.Lock()
			seen = append(seen, dispatched{message.Offset, registered.Load()})
			mu.Unlock()
			if message.Offset == 1 {
				holding.Store(true)
				<-release
			}
		}, realtimeinput.NewCounts())
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	defer letGo()
	testwait.Until(t, "the first message handed over", holding.Load)
	returned := make(chan map[int32]realtimeinput.Position, 1)
	go func() { returned <- reader.Register(func() { registered.Store(true) }) }()
	var positions map[int32]realtimeinput.Position
	select {
	case positions = <-returned:
		t.Errorf("registered at %+v while a message was being handed over", positions)
	case <-time.After(200 * time.Millisecond): // fixed-wait: the time a registration that does not wait for the message being handed over is given to return; one that waits cannot before the release below
	}
	letGo()
	if positions == nil {
		positions = <-returned
	}
	testwait.Until(t, "both messages handed over", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(seen) == 2
	})
	if position := positions[0]; position.Next != 2 || position.MaxEventTimeMs != latest {
		t.Errorf("partition 0 at %+v as the group registered, want next 2 and the first message's latest event time %d", position, latest)
	}
	mu.Lock()
	defer mu.Unlock()
	for _, message := range seen {
		if (message.offset < positions[0].Next) == message.registered {
			t.Errorf("message %d handed over with the group registered %v, the partition's position %d", message.offset,
				message.registered, positions[0].Next)
		}
	}
}

// A group registered while a partition of the shared reader is being placed waits for the placing: the partition is
// then in the group's positions, its catch-up reading what the placing's From left out. Registered in between, a
// placing that read From before the group was added would read past what the group needs, and the partition would be
// in neither its positions nor its From (016 B6).
func TestAGroupRegisteredWhileAPartitionIsPlacedFindsItInItsPositions(t *testing.T) {
	broker := sarama.NewMockBroker(t, 1)
	defer broker.Close()
	from := time.UnixMilli(eventTimes(t, "k8s-1.bin")[0]).Add(-30 * time.Second)
	broker.SetHandlerByMap(partitionsOf(t, broker, from.UnixMilli(), map[int32]fixturePartition{
		0: {messages: map[int64]string{1: "k8s-1.bin"}, atTime: 1, newest: 2}}))
	var armed, placing atomic.Bool
	release := make(chan struct{})
	var released sync.Once
	letGo := func() { released.Do(func() { close(release) }) }
	reader, err := realtimeinput.NewReader(plaintext(broker), "alarmd", innerTopic, func() time.Time {
		if armed.Load() {
			placing.Store(true)
			<-release
		}
		return from
	}, func(realtimeinput.Message) {}, realtimeinput.NewCounts())
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	defer letGo()
	// The topic grows a partition: the next refresh places it, its From held while the group registers.
	broker.SetHandlerByMap(partitionsOf(t, broker, from.UnixMilli(), map[int32]fixturePartition{
		0: {messages: map[int64]string{1: "k8s-1.bin"}, atTime: 1, newest: 2},
		1: {messages: map[int64]string{1: "k8s-2.bin"}, atTime: 1, newest: 2}}))
	armed.Store(true)
	refreshed := make(chan error, 1)
	go func() { refreshed <- reader.RefreshPartitions() }()
	testwait.Until(t, "the new partition being placed", placing.Load)
	returned := make(chan map[int32]realtimeinput.Position, 1)
	go func() { returned <- reader.Register(func() {}) }()
	var positions map[int32]realtimeinput.Position
	select {
	case positions = <-returned:
		t.Errorf("registered at %+v while a partition was being placed", positions)
	case <-time.After(200 * time.Millisecond): // fixed-wait: the time a registration that does not wait for a placing is given to return; one that waits cannot before the release below
	}
	letGo()
	if positions == nil {
		positions = <-returned
	}
	if err := <-refreshed; err != nil {
		t.Fatal(err)
	}
	if position, in := positions[1]; !in || position.Next != 1 {
		t.Errorf("partition 1 at %+v (in %v) as the group registered, want in its positions at the offset it was placed at", position, in)
	}
}

// A partition that appears after a group registered is placed by From as it is answered then, with the group in it:
// the reader reads From at each placing, never once for all, so a partition the group's registration has no position
// for is read from where the group needs it (016 B6).
func TestAPartitionAppearingAfterAGroupRegisteredIsPlacedByFromWithTheGroup(t *testing.T) {
	broker := sarama.NewMockBroker(t, 1)
	defer broker.Close()
	late := time.UnixMilli(eventTimes(t, "k8s-1.bin")[0]).Add(-30 * time.Second)
	early := late.Add(-time.Hour)
	var registered atomic.Bool
	from := func() time.Time {
		if registered.Load() {
			return early
		}
		return late
	}
	broker.SetHandlerByMap(partitionsOf(t, broker, late.UnixMilli(), map[int32]fixturePartition{
		0: {messages: map[int64]string{1: "k8s-1.bin"}, atTime: 1, newest: 2}}))
	got := &handedOver{}
	reader, err := realtimeinput.NewReader(plaintext(broker), "alarmd", innerTopic, from, got.handle, realtimeinput.NewCounts())
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	if positions := reader.Register(func() { registered.Store(true) }); len(positions) != 1 {
		t.Fatalf("positions %+v, want partition 0's alone", positions)
	}
	// Partition 1 appears: at the registered group's time it holds offset 1 on; at the time before it, offset 3 on.
	handlers := partitionsOf(t, broker, early.UnixMilli(), map[int32]fixturePartition{
		0: {messages: map[int64]string{1: "k8s-1.bin"}, atTime: 1, newest: 2},
		1: {messages: map[int64]string{1: "k8s-2.bin", 3: "k8s-3.bin"}, atTime: 1, newest: 4}})
	handlers["OffsetRequest"].(*sarama.MockOffsetResponse).SetOffset(innerTopic, 1, late.UnixMilli(), 3)
	broker.SetHandlerByMap(handlers)
	if err := reader.RefreshPartitions(); err != nil {
		t.Fatal(err)
	}
	testwait.Until(t, "partition 1 read to its last message", func() bool { return slices.Contains(got.offsets()[1], 3) })
	if offsets := got.offsets()[1]; !reflect.DeepEqual(offsets, []int64{1, 3}) {
		t.Errorf("partition 1 handed over %v, want from offset 1: placed by the time From answered after the registration", offsets)
	}
}

// A catch-up reads each partition it is given from its time up to its position and lets it go there: the message at the
// position is the shared reader's, and a partition whose last message before it was handed over is read then, idle or
// not. A partition placed at its position is read at once, and one it is not given is not read. Once every partition is
// read, it is done, each partition read with the latest event time it handed over.
func TestACatchUpReadsEachPartitionUpToItsPositionAndIsDone(t *testing.T) {
	broker := sarama.NewMockBroker(t, 1)
	defer broker.Close()
	from := time.UnixMilli(eventTimes(t, "k8s-1.bin")[0]).Add(-30 * time.Second)
	_, latest := minMax(append(eventTimes(t, "k8s-1.bin"), eventTimes(t, "k8s-2.bin")...))
	_, latestOfFirst := minMax(eventTimes(t, "k8s-1.bin"))
	broker.SetHandlerByMap(partitionsOf(t, broker, from.UnixMilli(), map[int32]fixturePartition{
		// Idle once its last message before the position is handed over.
		0: {messages: map[int64]string{1: "k8s-1.bin", 2: "k8s-2.bin"}, atTime: 1, newest: 3},
		// Placed at its position, idle.
		1: {atTime: 2, newest: 2},
		// Not given.
		2: {messages: map[int64]string{1: "k8s-1.bin"}, atTime: 1, newest: 2},
		// Its offset before the position compacted away: the message at the position comes next, and is not handed over.
		3: {messages: map[int64]string{1: "k8s-1.bin", 3: "k8s-3.bin"}, atTime: 1, newest: 4}}))
	got := &handedOver{}
	counts := realtimeinput.NewCounts()
	catchUp, err := realtimeinput.NewCatchUp(plaintext(broker), "alarmd", innerTopic, from,
		map[int32]realtimeinput.Position{0: {Next: 3}, 1: {Next: 2}, 3: {Next: 3}}, got.handle, counts)
	if err != nil {
		t.Fatal(err)
	}
	testwait.Until(t, "the catch-up done", doneOf(catchUp))
	if offsets := got.offsets(); !reflect.DeepEqual(offsets, map[int32][]int64{0: {1, 2}, 3: {1}}) {
		t.Errorf("handed over %v, want offsets 1 and 2 of partition 0 and 1 of partition 3", offsets)
	}
	want := map[int32]realtimeinput.CatchUpResult{0: {Read: true, ReachedMs: latest}, 1: {Read: true}, 3: {Read: true, ReachedMs: latestOfFirst}}
	if results := catchUp.CatchUp(); !reflect.DeepEqual(results, want) {
		t.Errorf("caught up %+v, want %+v", results, want)
	}
	// Let go of by the catch-up itself: no partition the client closed. Closed first, so every partition's reading has
	// returned and counted what it would.
	if err := catchUp.Close(); err != nil {
		t.Fatal(err)
	}
	if closed := counts.Snapshot().Closed; closed[realtimeinput.PartitionClosedOther] != 0 || closed[realtimeinput.PartitionClosedOutOfRange] != 0 {
		t.Errorf("closed partitions counted %v, want none: the catch-up let them go", closed)
	}
}

// A catch-up partition whose placing fails is failed, with nothing reached, and not placed again once it could be; one
// the topic does not list is failed too. The catch-up is done once every partition is read or failed.
func TestACatchUpPartitionWhosePlacingFailsIsFailed(t *testing.T) {
	broker := sarama.NewMockBroker(t, 1)
	defer broker.Close()
	offsets := &sarama.OffsetResponse{Version: 1}
	offsets.AddTopicPartition(innerTopic, 0, 0)
	offsets.Blocks[innerTopic][0].Err = sarama.ErrNotLeaderForPartition
	from := time.UnixMilli(1700000000000)
	failing := map[string]sarama.MockResponse{
		"MetadataRequest": sarama.NewMockMetadataResponse(t).SetBroker(broker.Addr(), broker.BrokerID()).
			SetLeader(innerTopic, 0, broker.BrokerID()),
		"OffsetRequest": sarama.NewMockWrapper(offsets),
		"FetchRequest":  sarama.NewMockFetchResponse(t, 1).SetVersion(3),
	}
	broker.SetHandlerByMap(failing)
	catchUp, err := realtimeinput.NewCatchUp(plaintext(broker), "alarmd", innerTopic, from,
		map[int32]realtimeinput.Position{0: {Next: 5}, 9: {Next: 1}}, func(realtimeinput.Message) {}, realtimeinput.NewCounts())
	if err != nil {
		t.Fatal(err)
	}
	defer catchUp.Close()
	testwait.Until(t, "the catch-up done", doneOf(catchUp))
	if results := catchUp.CatchUp(); !reflect.DeepEqual(results, map[int32]realtimeinput.CatchUpResult{0: {}, 9: {}}) {
		t.Errorf("caught up %+v, want partition 0 failed with nothing reached and the unlisted 9 failed", results)
	}
	// Its offsets can be listed now: a failed catch-up partition is still not placed again.
	placeable := sarama.NewMockOffsetResponse(t).SetVersion(1).SetOffset(innerTopic, 0, from.UnixMilli(), 1).
		SetOffset(innerTopic, 0, sarama.OffsetNewest, 5).SetOffset(innerTopic, 0, sarama.OffsetOldest, 0)
	broker.SetHandlerByMap(map[string]sarama.MockResponse{"MetadataRequest": failing["MetadataRequest"], "OffsetRequest": placeable,
		"FetchRequest": failing["FetchRequest"]})
	if err := catchUp.RefreshPartitions(); err != nil {
		t.Fatal(err)
	}
	if progress := catchUp.Progress(time.Now(), time.Minute)[0]; progress.Ready {
		t.Errorf("partition 0 %+v after a refresh, want a failed catch-up partition not placed again", progress)
	}
}

// A catch-up partition the client closes before its position is failed, with the latest event time it had handed over:
// where the coverage gap of what it did not read begins.
func TestACatchUpPartitionTheClientClosesIsFailedWhereItGot(t *testing.T) {
	broker := sarama.NewMockBroker(t, 1)
	defer broker.Close()
	from := time.UnixMilli(eventTimes(t, "k8s-1.bin")[0]).Add(-30 * time.Second)
	_, latest := minMax(eventTimes(t, "k8s-1.bin"))
	handlers := partitionsOf(t, broker, from.UnixMilli(), map[int32]fixturePartition{
		0: {messages: map[int64]string{1: "k8s-1.bin"}, atTime: 1, newest: 2}})
	broker.SetHandlerByMap(handlers)
	got := &handedOver{}
	catchUp, err := realtimeinput.NewCatchUp(plaintext(broker), "alarmd", innerTopic, from,
		map[int32]realtimeinput.Position{0: {Next: 5}}, got.handle, realtimeinput.NewCounts())
	if err != nil {
		t.Fatal(err)
	}
	defer catchUp.Close()
	testwait.Until(t, "the first message handed over", func() bool { return len(got.offsets()[0]) == 1 })
	gone := &sarama.FetchResponse{Version: 3}
	gone.AddError(innerTopic, 0, sarama.ErrOffsetOutOfRange)
	broker.SetHandlerByMap(withFetch(handlers, sarama.NewMockWrapper(gone)))
	testwait.Until(t, "the catch-up done", doneOf(catchUp))
	if results := catchUp.CatchUp(); !reflect.DeepEqual(results, map[int32]realtimeinput.CatchUpResult{0: {ReachedMs: latest}}) {
		t.Errorf("caught up %+v, want partition 0 failed at %d", results, latest)
	}
}

// withFetch is handlers with its fetch answer replaced, as a new map: the broker reads the map it was given while it
// serves, so a test that changed it in place would race it.
func withFetch(handlers map[string]sarama.MockResponse, fetch sarama.MockResponse) map[string]sarama.MockResponse {
	out := make(map[string]sarama.MockResponse, len(handlers))
	for name, response := range handlers {
		out[name] = response
	}
	out["FetchRequest"] = fetch
	return out
}

// A shared reader's lag is read as the counts' snapshot is taken (016 B8 section 3): the most messages a partition is
// behind its high watermark, and how old what a partition behind reads is - now less the Kafka timestamp of the last
// message it read, or until one is, the time it was placed by - with the partitions furthest behind listed, the
// furthest first. Partition 0 read up to a message written 40 s ago, 5 behind; partition 2 placed by a time 20 s ago,
// 3 behind and none read; partition 1 caught up, written to just now, is not behind. Its end confirmed where it read
// to, partition 0 is not behind either; a reader closed is not counted at all.
func TestASharedReadersLagIsHowFarItsPartitionsAreBehind(t *testing.T) {
	broker := sarama.NewMockBroker(t, 1)
	defer broker.Close()
	now := time.Now()
	from := now.Add(-20 * time.Second)
	created := now.Add(-40 * time.Second).Truncate(time.Millisecond)
	fetch := &sarama.FetchResponse{Version: 3}
	fetch.AddMessageWithTimestamp(innerTopic, 0, nil, sarama.ByteEncoder(readMessage(t, "k8s-1.bin")), 0, created.Add(-time.Second), 1)
	fetch.AddMessageWithTimestamp(innerTopic, 0, nil, sarama.ByteEncoder(readMessage(t, "k8s-2.bin")), 1, created, 1)
	fetch.AddMessageWithTimestamp(innerTopic, 1, nil, sarama.ByteEncoder(readMessage(t, "k8s-1.bin")), 0, now, 1)
	fetch.AddError(innerTopic, 2, sarama.ErrNoError)
	fetch.GetBlock(innerTopic, 0).HighWaterMarkOffset = 7
	fetch.GetBlock(innerTopic, 1).HighWaterMarkOffset = 1
	fetch.GetBlock(innerTopic, 2).HighWaterMarkOffset = 3
	handlers := func(newest0 int64) map[string]sarama.MockResponse {
		return map[string]sarama.MockResponse{
			"MetadataRequest": sarama.NewMockMetadataResponse(t).SetBroker(broker.Addr(), broker.BrokerID()).
				SetLeader(innerTopic, 0, broker.BrokerID()).SetLeader(innerTopic, 1, broker.BrokerID()).SetLeader(innerTopic, 2, broker.BrokerID()),
			"OffsetRequest": sarama.NewMockOffsetResponse(t).SetVersion(1).
				SetOffset(innerTopic, 0, from.UnixMilli(), 0).SetOffset(innerTopic, 0, sarama.OffsetNewest, newest0).SetOffset(innerTopic, 0, sarama.OffsetOldest, 0).
				SetOffset(innerTopic, 1, from.UnixMilli(), 0).SetOffset(innerTopic, 1, sarama.OffsetNewest, 1).SetOffset(innerTopic, 1, sarama.OffsetOldest, 0).
				SetOffset(innerTopic, 2, from.UnixMilli(), 0).SetOffset(innerTopic, 2, sarama.OffsetNewest, 3).SetOffset(innerTopic, 2, sarama.OffsetOldest, 0),
			"FetchRequest": sarama.NewMockWrapper(fetch),
		}
	}
	broker.SetHandlerByMap(handlers(7))
	counts := realtimeinput.NewCounts()
	got := &collector{}
	reader, err := realtimeinput.NewReader(plaintext(broker), "alarmd", innerTopic, func() time.Time { return from }, got.handle, counts)
	if err != nil {
		t.Fatal(err)
	}
	closed := false
	t.Cleanup(func() {
		if !closed {
			_ = reader.Close()
		}
	})
	got.waitFor(t, 3)
	snapshot := counts.Snapshot()
	taken := time.Since(now).Seconds()
	if snapshot.LagMessages != 5 || snapshot.LagSeconds < 40 || snapshot.LagSeconds > 41+taken {
		t.Fatalf("lag %d messages, %.1f s; want 5 messages and the 40 s since partition 0's last message", snapshot.LagMessages, snapshot.LagSeconds)
	}
	if len(snapshot.Lagging) != 2 || snapshot.Lagging[0].Partition != 0 || snapshot.Lagging[0].Messages != 5 ||
		snapshot.Lagging[1].Partition != 2 || snapshot.Lagging[1].Messages != 3 || snapshot.Lagging[1].Seconds < 20 ||
		snapshot.Lagging[1].Seconds > 21+taken || snapshot.Lagging[0].Topic != innerTopic {
		t.Fatalf("lagging %+v, want partition 0 then partition 2, the 20 s since it was placed; partition 1 caught up not listed", snapshot.Lagging)
	}
	broker.SetHandlerByMap(handlers(2))
	if err := reader.RefreshPartitions(); err != nil {
		t.Fatal(err)
	}
	if snapshot := counts.Snapshot(); len(snapshot.Lagging) != 1 || snapshot.Lagging[0].Partition != 2 || snapshot.LagMessages != 3 {
		t.Fatalf("after partition 0's end was confirmed where it read to: lagging %+v, %d messages; want partition 2 alone",
			snapshot.Lagging, snapshot.LagMessages)
	}
	closed = true
	if err := reader.Close(); err != nil {
		t.Fatal(err)
	}
	if snapshot := counts.Snapshot(); snapshot.LagMessages != 0 || snapshot.LagSeconds != 0 || len(snapshot.Lagging) != 0 {
		t.Fatalf("a closed reader: lag %d messages, %.1f s, lagging %+v; want none", snapshot.LagMessages, snapshot.LagSeconds, snapshot.Lagging)
	}
}
