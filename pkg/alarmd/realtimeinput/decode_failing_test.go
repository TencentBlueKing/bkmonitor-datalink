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

// A shared reader's topic is failing to decode once DecodeFailingMessages messages in a row have failed, none decoded
// since the first, which was read at least DecodeFailingAfter before: before then it is not, nor after a message
// decodes. A catch-up reading the same messages never says so.
func TestASharedReadersTopicIsFailingToDecodeOnceThreeMessagesInARowFailedForAPeriod(t *testing.T) {
	const failingTopic, recoveredTopic = "failing_demo", "recovered_demo"
	broker := sarama.NewMockBroker(t, 1)
	defer broker.Close()
	from := time.UnixMilli(eventTimes(t, "k8s-1.bin")[0]).Add(-30 * time.Second)
	offsets := sarama.NewMockOffsetResponse(t).SetVersion(1)
	fetch := sarama.NewMockFetchResponse(t, 1).SetVersion(3)
	metadata := sarama.NewMockMetadataResponse(t).SetBroker(broker.Addr(), broker.BrokerID())
	for topic, messages := range map[string][]sarama.Encoder{
		failingTopic: {sarama.ByteEncoder("one"), sarama.ByteEncoder("two"), sarama.ByteEncoder("three")},
		recoveredTopic: {sarama.ByteEncoder("one"), sarama.ByteEncoder("two"), sarama.ByteEncoder(readMessage(t, "k8s-1.bin")),
			sarama.ByteEncoder("four")},
	} {
		metadata.SetLeader(topic, 0, broker.BrokerID())
		offsets.SetOffset(topic, 0, from.UnixMilli(), 0).SetOffset(topic, 0, sarama.OffsetNewest, int64(len(messages))).
			SetOffset(topic, 0, sarama.OffsetOldest, 0)
		for offset, message := range messages {
			fetch.SetMessage(topic, 0, int64(offset), message)
		}
		fetch.SetHighWaterMark(topic, 0, int64(len(messages)))
	}
	broker.SetHandlerByMap(map[string]sarama.MockResponse{"MetadataRequest": metadata, "OffsetRequest": offsets, "FetchRequest": fetch})
	open := func(topic string, collected *collector) *realtimeinput.Reader {
		reader, err := realtimeinput.NewReader(plaintext(broker), "alarmd", topic, func() time.Time { return from }, collected.handle,
			realtimeinput.NewCounts())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = reader.Close() })
		return reader
	}
	failing, recovered := &collector{}, &collector{}
	failingReader, recoveredReader := open(failingTopic, failing), open(recoveredTopic, recovered)
	failing.waitFor(t, 3)
	recovered.waitFor(t, 4)
	testwait.Until(t, "the messages counted", func() bool {
		got, _ := failingReader.DecodeFailing(time.Now())
		return got.Failures == 3
	})
	if got, past := failingReader.DecodeFailing(time.Now()); past || got.Reason != realtimeinput.DecodeNotAvroContainer {
		t.Fatalf("three failed within a period: %+v (past %t), want not yet failing, by not_avro_container", got, past)
	}
	later := time.Now().Add(realtimeinput.DecodeFailingAfter)
	if got, past := failingReader.DecodeFailing(later); !past || got.Failures != 3 || got.Since.After(time.Now()) {
		t.Fatalf("three failed a period on: %+v (past %t), want failing", got, past)
	}
	testwait.Until(t, "the recovered topic's messages counted", func() bool {
		got, _ := recoveredReader.DecodeFailing(time.Now())
		return got.Failures == 1
	})
	if got, past := recoveredReader.DecodeFailing(later); past {
		t.Fatalf("one failed since a message decoded: %+v, want not failing", got)
	}
	caught := &collector{}
	catchUp, err := realtimeinput.NewCatchUp(plaintext(broker), "alarmd", failingTopic, from,
		map[int32]realtimeinput.Position{0: {Next: 3}}, caught.handle, realtimeinput.NewCounts())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = catchUp.Close() }()
	caught.waitFor(t, 3)
	if got, past := catchUp.DecodeFailing(later); past || got.Failures != 0 {
		t.Fatalf("a catch-up over the same messages: %+v (past %t), want nothing counted", got, past)
	}
}
