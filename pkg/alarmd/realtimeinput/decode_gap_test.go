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
	"testing"
	"time"

	"github.com/Shopify/sarama"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/internal/testwait"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeinput"
)

// timedMessage is a message of a partition at offset, written to Kafka at at.
type timedMessage struct {
	offset int64
	value  []byte
	at     time.Time
}

// timedFetch answers every fetch with each partition's messages, each carrying its Kafka timestamp (message format v1),
// and the partitions' high watermarks: a consumer takes those at or past the offset it asked for.
func timedFetch(partitions map[int32][]timedMessage, high map[int32]int64) sarama.MockResponse {
	response := &sarama.FetchResponse{Version: 3}
	for partition, messages := range partitions {
		for _, message := range messages {
			response.AddMessageWithTimestamp(innerTopic, partition, nil, sarama.ByteEncoder(message.value), message.offset, message.at, 1)
		}
	}
	for partition, offset := range high {
		if response.GetBlock(innerTopic, partition) == nil {
			response.AddError(innerTopic, partition, sarama.ErrNoError)
		}
		response.GetBlock(innerTopic, partition).HighWaterMarkOffset = offset
	}
	return sarama.NewMockWrapper(response)
}

// timedHandlers places each partition by fromMs at offset 0, its newest offset its high watermark, and answers fetches
// with timedFetch.
func timedHandlers(t *testing.T, broker *sarama.MockBroker, fromMs int64, partitions map[int32][]timedMessage,
	high map[int32]int64) map[string]sarama.MockResponse {
	metadata := sarama.NewMockMetadataResponse(t).SetBroker(broker.Addr(), broker.BrokerID())
	offsets := sarama.NewMockOffsetResponse(t).SetVersion(1)
	for partition, newest := range high {
		metadata = metadata.SetLeader(innerTopic, partition, broker.BrokerID())
		offsets = offsets.SetOffset(innerTopic, partition, fromMs, 0).SetOffset(innerTopic, partition, sarama.OffsetNewest, newest).
			SetOffset(innerTopic, partition, sarama.OffsetOldest, 0)
	}
	return map[string]sarama.MockResponse{"MetadataRequest": metadata, "OffsetRequest": offsets, "FetchRequest": timedFetch(partitions, high)}
}

// noRowDecoder is the inner decoder, but for a message "no row", which decodes into none.
var noRowDecoder = realtimeinput.Decoder{Name: realtimeinput.DecoderInner, Decode: func(value []byte) ([]realtimeinput.Row, error) {
	if string(value) == "no row" {
		return nil, nil
	}
	return realtimeinput.DecodeInner(value)
}}

// A message that could not be decoded opens a decode gap of its partition: from the earlier of the latest event time
// read before it and its Kafka timestamp, less L, to the earliest event time of the next message decoded - its
// timestamp where it has no row - or the failed message's timestamp, where later. A partition nothing decodes on keeps
// its gap open, from the first failed message's timestamp less L. A gap that ended is let go of once it ended at or
// before the time given, never before; an open one is kept. Messages of two shapes alternating make one gap, each
// failure starting within the gap before: the gap reopens.
func TestAMessageThatDoesNotDecodeOpensADecodeGapUntilOneDecodes(t *testing.T) {
	broker := sarama.NewMockBroker(t, 1)
	defer broker.Close()
	first, second, third := eventTimes(t, "k8s-1.bin"), eventTimes(t, "k8s-2.bin"), eventTimes(t, "k8s-3.bin")
	L := realtimeinput.Lateness
	_, readBefore := minMax(first)
	readAfter, latestOfSecond := minMax(second)
	readLast, _ := minMax(third)
	// The fixture's three messages follow one another, each one's event times within L.
	if readAfter <= readBefore+1 || latestOfSecond-L.Milliseconds() > readAfter || readLast <= latestOfSecond {
		t.Fatalf("fixture: event times %d, %d..%d, %d out of the order the case reads them in", readBefore, readAfter, latestOfSecond, readLast)
	}
	at := func(ms int64) time.Time { return time.UnixMilli(ms).UTC() }
	now := time.Now().Truncate(time.Millisecond).UTC()
	failedAfterRead := at(readBefore + 1)
	// Written after the next message's events: the gap ends at it.
	failedLate := at(readLast).Add(time.Minute)
	// Written ten minutes before the events read before it: a host's clock ahead.
	failedEarly := at(readAfter).Add(-10 * time.Minute)
	from := at(first[0]).Add(-30 * time.Second)
	broker.SetHandlerByMap(timedHandlers(t, broker, from.UnixMilli(), map[int32][]timedMessage{
		0: {{0, readMessage(t, "k8s-1.bin"), at(readBefore)}, {1, []byte("a message of another shape"), failedAfterRead},
			{2, readMessage(t, "k8s-2.bin"), at(readAfter)}},
		1: {{0, []byte("a message of another shape"), now}, {1, []byte("another of it"), now.Add(time.Millisecond)}},
		2: {{0, readMessage(t, "k8s-1.bin"), at(readBefore)}, {1, []byte("a message of another shape"), failedAfterRead},
			{2, readMessage(t, "k8s-2.bin"), at(readAfter)}, {3, []byte("another of it"), failedLate},
			{4, readMessage(t, "k8s-3.bin"), at(readLast)}},
		3: {{0, readMessage(t, "k8s-2.bin"), at(readAfter)}, {1, []byte("a message of another shape"), failedEarly},
			{2, readMessage(t, "k8s-3.bin"), at(readLast)}},
		4: {{0, []byte("a message of another shape"), now}, {1, []byte("no row"), now.Add(5 * time.Second)}},
	}, map[int32]int64{0: 3, 1: 2, 2: 5, 3: 3, 4: 2}))
	got := &collector{}
	reader, err := realtimeinput.NewReaderDecoding(plaintext(broker), "alarmd", innerTopic, func() time.Time { return from },
		noRowDecoder, got.handle, realtimeinput.NewCounts())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reader.Close() }()
	for _, message := range got.waitFor(t, 15) {
		if message.Partition == 1 && message.Offset == 0 && !message.CreateTime.Equal(now) {
			t.Fatalf("message 1/0 handed over written at %v, want %v: the broker's timestamps are what the case reads", message.CreateTime, now)
		}
	}
	var progress map[int32]realtimeinput.PartitionProgress
	testwait.Until(t, "a decode gap on each partition", func() bool {
		progress = reader.Progress(time.Now(), time.Minute)
		for partition := int32(0); partition < 5; partition++ {
			gaps := progress[partition].DecodeGaps
			if len(gaps) == 0 || partition != 1 && gaps[len(gaps)-1].To.IsZero() {
				return false
			}
		}
		return true
	})
	for _, want := range []struct {
		partition int32
		from, to  time.Time
		says      string
	}{
		{0, at(readBefore).Add(-L), at(readAfter), "from the latest event read less L to the next message's earliest event"},
		{1, now.Add(-L), time.Time{}, "open from the first failed message's timestamp less L, nothing decoded since"},
		{2, at(readBefore).Add(-L), failedLate, "one gap, reopened by the second failure, ended at the failure written last"},
		{3, failedEarly.Add(-L), at(readLast), "from the failed message's timestamp less L, earlier than the events read before it"},
		{4, now.Add(-L), now.Add(5 * time.Second), "ended at the timestamp of a message decoded into no row"},
	} {
		if gaps := progress[want.partition].DecodeGaps; len(gaps) != 1 || gaps[0].Partition != want.partition ||
			!gaps[0].From.Equal(want.from) || !gaps[0].To.Equal(want.to) {
			t.Errorf("partition %d's decode gaps %+v, want one from %v to %v: %s", want.partition, gaps, want.from, want.to, want.says)
		}
	}
	reader.ForgetDecodeGaps(at(readAfter).Add(-time.Millisecond))
	if kept := reader.Progress(time.Now(), time.Minute); len(kept[0].DecodeGaps) != 1 || len(kept[1].DecodeGaps) != 1 {
		t.Fatalf("let go of before its end: %+v", kept)
	}
	reader.ForgetDecodeGaps(at(readAfter))
	if kept := reader.Progress(time.Now(), time.Minute); len(kept[0].DecodeGaps) != 0 || len(kept[1].DecodeGaps) != 1 {
		t.Fatalf("let go of at its end: %+v, want the ended gap gone, the open one kept", kept)
	}
	reader.ForgetDecodeGaps(time.Now().Add(time.Hour))
	if kept := reader.Progress(time.Now(), time.Minute); len(kept[1].DecodeGaps) != 1 {
		t.Fatalf("an open gap let go of: %+v", kept)
	}
}

// A caught-up partition that read nothing since a message failed closes its open decode gap a minute past the failed
// message's timestamp plus L, at that timestamp plus L: no message is on its way to close it, and a partition quiet
// after one failure would else read every period after it partial. Before that, the gap stays open.
func TestAQuietPartitionsDecodeGapIsClosedAtTheFailurePlusL(t *testing.T) {
	broker := sarama.NewMockBroker(t, 1)
	defer broker.Close()
	failed := time.Now().Truncate(time.Millisecond).UTC()
	from := failed.Add(-time.Minute)
	broker.SetHandlerByMap(timedHandlers(t, broker, from.UnixMilli(), map[int32][]timedMessage{
		0: {{0, []byte("a message of another shape"), failed}}}, map[int32]int64{0: 1}))
	got := &collector{}
	reader, err := realtimeinput.NewReader(plaintext(broker), "alarmd", innerTopic, func() time.Time { return from }, got.handle,
		realtimeinput.NewCounts())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reader.Close() }()
	got.waitFor(t, 1)
	L := realtimeinput.Lateness
	testwait.Until(t, "the failed message in the progress", func() bool {
		progress := reader.Progress(time.Now(), time.Minute)[0]
		return progress.CaughtUp && len(progress.DecodeGaps) == 1
	})
	early := reader.Progress(failed.Add(L+time.Minute-time.Second), time.Hour)[0]
	if gaps := early.DecodeGaps; !early.CaughtUp || len(gaps) != 1 || !gaps[0].From.Equal(failed.Add(-L)) || !gaps[0].To.IsZero() {
		t.Fatalf("a second short of a minute past the failure plus L: %+v, want caught up and the gap open from %v", early, failed.Add(-L))
	}
	quiet := reader.Progress(failed.Add(L+time.Minute), time.Hour)[0]
	if gaps := quiet.DecodeGaps; len(gaps) != 1 || !gaps[0].From.Equal(failed.Add(-L)) || !gaps[0].To.Equal(failed.Add(L)) {
		t.Fatalf("a minute past the failure plus L: %+v, want the gap closed at %v", quiet, failed.Add(L))
	}
}

// A catch-up whose last message before its position failed closes the gap it opened as it lets the partition go, at
// the failed message's timestamp plus L, the latest event time its rows could have: nothing closes it after, and
// carried into its group open, it would read every period after it partial. It stands alone: the shared reader, placed
// at the position, never read the failed message and has no gap of it, though it reads on from there.
func TestACatchUpsDecodeGapIsClosedAsItLetsItsPartitionGo(t *testing.T) {
	broker := sarama.NewMockBroker(t, 1)
	defer broker.Close()
	_, readBefore := minMax(eventTimes(t, "k8s-1.bin"))
	failed := time.Now().Truncate(time.Millisecond).UTC()
	from := time.UnixMilli(readBefore).Add(-time.Minute)
	broker.SetHandlerByMap(timedHandlers(t, broker, from.UnixMilli(), map[int32][]timedMessage{
		0: {{0, readMessage(t, "k8s-1.bin"), time.UnixMilli(readBefore)}, {1, []byte("a message of another shape"), failed},
			{2, readMessage(t, "k8s-2.bin"), failed.Add(time.Second)}}}, map[int32]int64{0: 3}))
	got := &handedOver{}
	catchUp, err := realtimeinput.NewCatchUp(plaintext(broker), "alarmd", innerTopic, from,
		map[int32]realtimeinput.Position{0: {Next: 2}}, got.handle, realtimeinput.NewCounts())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = catchUp.Close() }()
	testwait.Until(t, "the catch-up done", doneOf(catchUp))
	L := realtimeinput.Lateness
	wantFrom, wantTo := time.UnixMilli(readBefore).UTC().Add(-L), failed.Add(L)
	if gaps := catchUp.Progress(time.Now(), time.Minute)[0].DecodeGaps; len(gaps) != 1 || !gaps[0].From.Equal(wantFrom) ||
		!gaps[0].To.Equal(wantTo) {
		t.Fatalf("the catch-up's decode gaps %+v, want one from %v closed at %v", gaps, wantFrom, wantTo)
	}
	// The shared reader, placed at the position by its own time, reads the message there and none before it.
	sharedFrom := failed.Add(time.Millisecond)
	handlers := timedHandlers(t, broker, from.UnixMilli(), nil, map[int32]int64{0: 3})
	handlers["OffsetRequest"] = sarama.NewMockOffsetResponse(t).SetVersion(1).SetOffset(innerTopic, 0, sharedFrom.UnixMilli(), 2).
		SetOffset(innerTopic, 0, sarama.OffsetNewest, 3).SetOffset(innerTopic, 0, sarama.OffsetOldest, 0)
	handlers["FetchRequest"] = timedFetch(map[int32][]timedMessage{0: {{2, readMessage(t, "k8s-2.bin"), failed.Add(time.Second)}}},
		map[int32]int64{0: 3})
	broker.SetHandlerByMap(handlers)
	read := &collector{}
	shared, err := realtimeinput.NewReader(plaintext(broker), "alarmd", innerTopic, func() time.Time { return sharedFrom }, read.handle,
		realtimeinput.NewCounts())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = shared.Close() }()
	if messages := read.waitFor(t, 1); messages[0].Offset != 2 || messages[0].Err != nil {
		t.Fatalf("the shared reader read %+v, want the message at the position, decoded", messages[0])
	}
	if progress := shared.Progress(time.Now(), time.Minute)[0]; len(progress.DecodeGaps) != 0 {
		t.Fatalf("the shared reader's decode gaps %+v, want none: it never read the failed message, whose rows only the "+
			"catch-up's closed gap covers", progress.DecodeGaps)
	}
}

// A partition the client closed and placed again keeps its decode gaps: placed past the message that failed, it reads
// it no more, and nothing else says the periods it covers were partial.
func TestAPartitionPlacedAgainKeepsItsDecodeGaps(t *testing.T) {
	broker := sarama.NewMockBroker(t, 1)
	defer broker.Close()
	failed := time.Now().Truncate(time.Millisecond).UTC()
	from := failed.Add(-time.Minute)
	handlers := timedHandlers(t, broker, from.UnixMilli(), map[int32][]timedMessage{
		0: {{0, []byte("a message of another shape"), failed}}}, map[int32]int64{0: 1})
	broker.SetHandlerByMap(handlers)
	counts := realtimeinput.NewCounts()
	got := &collector{}
	reader, err := realtimeinput.NewReader(plaintext(broker), "alarmd", innerTopic, func() time.Time { return from }, got.handle, counts)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reader.Close() }()
	got.waitFor(t, 1)
	L := realtimeinput.Lateness
	open := func(progress realtimeinput.PartitionProgress) bool {
		return len(progress.DecodeGaps) == 1 && progress.DecodeGaps[0].From.Equal(failed.Add(-L)) && progress.DecodeGaps[0].To.IsZero()
	}
	testwait.Until(t, "the decode gap open", func() bool { return open(reader.Progress(time.Now(), time.Minute)[0]) })
	gone := &sarama.FetchResponse{Version: 3}
	gone.AddError(innerTopic, 0, sarama.ErrOffsetOutOfRange)
	broker.SetHandlerByMap(withFetch(handlers, sarama.NewMockWrapper(gone)))
	testwait.Until(t, "the closed partition counted", func() bool {
		return counts.Snapshot().Closed[realtimeinput.PartitionClosedOutOfRange] == 1
	})
	// Placed again past the failed message: by the time, at offset 1, the partition's end.
	broker.SetHandlerByMap(map[string]sarama.MockResponse{"MetadataRequest": handlers["MetadataRequest"],
		"OffsetRequest": sarama.NewMockOffsetResponse(t).SetVersion(1).SetOffset(innerTopic, 0, from.UnixMilli(), 1).
			SetOffset(innerTopic, 0, sarama.OffsetNewest, 1).SetOffset(innerTopic, 0, sarama.OffsetOldest, 0),
		"FetchRequest": timedFetch(nil, map[int32]int64{0: 1})})
	if err := reader.RefreshPartitions(); err != nil {
		t.Fatal(err)
	}
	if progress := reader.Progress(time.Now(), time.Minute)[0]; !progress.Ready || !open(progress) {
		t.Fatalf("placed again: %+v, want ready with its decode gap open from %v", progress, failed.Add(-L))
	}
}
