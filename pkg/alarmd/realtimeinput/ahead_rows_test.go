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
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/Shopify/sarama"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/access/uq"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/internal/testwait"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimecrosscheck"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeinput"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeperiod"
)

// writtenMessage is a message written to Kafka at at, of one row for each event time.
func writtenMessage(t *testing.T, offset int64, at time.Time, events ...time.Time) timedMessage {
	t.Helper()
	rows := make([]map[string]any, 0, len(events))
	for _, event := range events {
		rows = append(rows, map[string]any{"metric": "up", "value": 1.0, "dimensions": `{"host":"h1"}`, "dtEventTimeStamp": event.UnixMilli()})
	}
	return timedMessage{offset, writeContainer(t, `{"name":"metric","type":"string"},{"name":"value","type":"double"},`+
		`{"name":"dimensions","type":"string"},{"name":"dtEventTimeStamp","type":"long"}`, rows), at}
}

// readToEnd reads each partition's messages to its end and says how far each was read, and how many rows of it were
// handed over.
func readToEnd(t *testing.T, from time.Time, partitions map[int32][]timedMessage) (map[int32]realtimeinput.PartitionProgress, map[int32]int) {
	t.Helper()
	broker := sarama.NewMockBroker(t, 1)
	t.Cleanup(broker.Close)
	high, messages := map[int32]int64{}, 0
	for partition, of := range partitions {
		high[partition] = int64(len(of))
		messages += len(of)
	}
	broker.SetHandlerByMap(timedHandlers(t, broker, from.UnixMilli(), partitions, high))
	got := &collector{}
	reader, err := realtimeinput.NewReader(plaintext(broker), "alarmd", innerTopic, func() time.Time { return from }, got.handle,
		realtimeinput.NewCounts())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reader.Close() })
	handed := map[int32]int{}
	for _, message := range got.waitFor(t, messages) {
		handed[message.Partition] += len(message.Rows)
	}
	var progress map[int32]realtimeinput.PartitionProgress
	testwait.Until(t, "every partition read to its end", func() bool {
		progress = reader.Progress(time.Now(), time.Minute)
		for partition := range high {
			if !progress[partition].CaughtUp {
				return false
			}
		}
		return true
	})
	return progress, handed
}

// A row's event time says how far its partition has been read no further than its message's writing (016 section 3.3): a
// row past it - a reporter's clock ahead, by a millisecond or an hour - puts the latest event time there, no further, and
// is handed over as any other. A message whose writing is not known bounds none.
func TestARowAheadOfItsMessageSaysItsPartitionIsReadNoFurtherThanTheMessage(t *testing.T) {
	written := time.Now().Truncate(time.Millisecond).UTC()
	at := func(offset time.Duration) time.Time { return written.Add(offset) }
	progress, handed := readToEnd(t, at(-time.Minute), map[int32][]timedMessage{
		0: {writtenMessage(t, 0, written, at(-10*time.Second), written)},
		1: {writtenMessage(t, 0, written, at(-10*time.Second), at(time.Millisecond))},
		2: {writtenMessage(t, 0, written, at(-10*time.Second)), writtenMessage(t, 1, at(-20*time.Second), at(time.Hour))},
		3: {writtenMessage(t, 0, written, at(time.Hour), at(2*time.Hour)), writtenMessage(t, 1, at(2*time.Second), at(time.Second))},
		4: {writtenMessage(t, 0, time.Time{}, at(time.Hour))},
	})
	if want := fmt.Sprint(map[int32]int{0: 2, 1: 2, 2: 2, 3: 3, 4: 1}); fmt.Sprint(handed) != want {
		t.Fatalf("rows handed over %v, want every one, %s", handed, want)
	}
	for partition, want := range map[int32]time.Time{
		0: written, 1: written, 2: at(-10 * time.Second), 3: at(time.Second), 4: at(time.Hour),
	} {
		if latest := progress[partition].MaxEventTimeMs; latest != want.UnixMilli() {
			t.Errorf("partition %d read up to %v from the writing, want %v", partition, time.UnixMilli(latest).Sub(written), want.Sub(written))
		}
	}
}

// present answers every question of a table's points with some: a topic taken as silent would have its period read PARTIAL.
type present struct{}

func (present) ProbePresence(context.Context, uq.PresenceProbe) uq.PresenceAnswer {
	return uq.PresenceAnswer{Present: true}
}

// A topic whose one reporter's clock is ten seconds ahead, every row of it past its message, is read as any other: each
// of three periods in a row closes by the watermark at its end and L, read whole, and the topic, a message of it read
// every twenty seconds, is not taken as silent.
func TestATopicOfRowsAheadAloneClosesItsPeriodsWholeAndIsNotSilent(t *testing.T) {
	start := time.Now().Truncate(time.Minute).UTC()
	// Partition n is the topic as read when the period n minutes on closes.
	partitions, moments := map[int32][]timedMessage{}, map[int32]time.Time{}
	for n := int32(0); n < 3; n++ {
		moments[n] = start.Add(time.Duration(n+1)*time.Minute + realtimeperiod.Lateness)
		for at := start; at.Before(moments[n]); at = at.Add(20 * time.Second) {
			partitions[n] = append(partitions[n], writtenMessage(t, int64(len(partitions[n])), at, at.Add(10*time.Second)))
		}
	}
	progress, _ := readToEnd(t, start, partitions)
	crosscheck := realtimecrosscheck.New(nil, present{})
	for n, now := range moments {
		topic, period := map[int32]realtimeinput.PartitionProgress{0: progress[n]}, start.Unix()+int64(n)*60
		if closing := realtimeperiod.PeriodClosing(topic, true, period, now); !closing.Closed || closing.Partial != "" {
			t.Errorf("period %d at its end and L: %+v, want closed by the watermark, read whole", n, closing)
		}
		if reasons, again := crosscheck.PeriodPartial(context.Background(), realtimeperiod.RealtimeGroupRef{}, []string{"up"}, period,
			topic, true, now); len(reasons) != 0 || !again.IsZero() {
			t.Errorf("period %d: %v, asked again at %v, want the topic not taken as silent", n, reasons, again)
		}
	}
}
