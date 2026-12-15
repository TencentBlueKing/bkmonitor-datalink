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

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeinput"
)

// A message is counted under the decoder its reader reads it by (016 section 5.6): a host basic table's reader counts
// what it decodes and what it cannot under basereport, an inner topic's reader under inner, into the counts both share.
// Every reason of every decoder is a count from the start.
func TestAMessageIsCountedUnderTheDecoderItWasReadBy(t *testing.T) {
	const hostBasicTopic = "host_basic_demo"
	broker := sarama.NewMockBroker(t, 1)
	defer broker.Close()
	from := time.UnixMilli(1700000000000)
	hostBasic := writeHostBasic(t, hostBasicFields(`"double"`, `"string"`),
		[]map[string]any{hostBasicRow("1", "192.0.2.1", 90.0, 10.0, "host-1")}, "null")
	broker.SetHandlerByMap(map[string]sarama.MockResponse{
		"MetadataRequest": sarama.NewMockMetadataResponse(t).SetBroker(broker.Addr(), broker.BrokerID()).
			SetLeader(innerTopic, 0, broker.BrokerID()).SetLeader(hostBasicTopic, 0, broker.BrokerID()),
		"OffsetRequest": sarama.NewMockOffsetResponse(t).SetVersion(1).
			SetOffset(innerTopic, 0, from.UnixMilli(), 0).SetOffset(innerTopic, 0, sarama.OffsetNewest, 1).
			SetOffset(innerTopic, 0, sarama.OffsetOldest, 0).
			SetOffset(hostBasicTopic, 0, from.UnixMilli(), 0).SetOffset(hostBasicTopic, 0, sarama.OffsetNewest, 2).
			SetOffset(hostBasicTopic, 0, sarama.OffsetOldest, 0),
		"FetchRequest": sarama.NewMockFetchResponse(t, 1).SetVersion(3).
			SetMessage(innerTopic, 0, 0, sarama.ByteEncoder("hello")).SetHighWaterMark(innerTopic, 0, 1).
			SetMessage(hostBasicTopic, 0, 0, sarama.ByteEncoder(hostBasic)).
			SetMessage(hostBasicTopic, 0, 1, sarama.ByteEncoder("hello")).SetHighWaterMark(hostBasicTopic, 0, 2),
	})
	counts := realtimeinput.NewCounts()
	for _, decoder := range realtimeinput.DecoderNames() {
		for _, reason := range realtimeinput.DecodeFailureReasons() {
			if failed, ok := counts.Snapshot().Failed[decoder][reason]; !ok || failed != 0 {
				t.Fatalf("decoder %s, reason %s: %d (listed %t) before any message, want a zero count", decoder, reason, failed, ok)
			}
		}
	}
	inner, hostBasicRead := &collector{}, &collector{}
	innerReader, err := realtimeinput.NewReader(plaintext(broker), "alarmd", innerTopic, func() time.Time { return from }, inner.handle, counts)
	if err != nil {
		t.Fatal(err)
	}
	decoder := realtimeinput.Decoder{Name: realtimeinput.DecoderBasereport, Decode: func(value []byte) ([]realtimeinput.Row, error) {
		return realtimeinput.DecodeBasereport(value, func(field string) bool { return field == "usage" })
	}}
	hostBasicReader, err := realtimeinput.NewReaderDecoding(plaintext(broker), "alarmd", hostBasicTopic, func() time.Time { return from },
		decoder, hostBasicRead.handle, counts)
	if err != nil {
		t.Fatal(err)
	}
	inner.waitFor(t, 1)
	if read := hostBasicRead.waitFor(t, 2); read[0].Err != nil || len(read[0].Rows) != 1 || read[1].Err == nil {
		t.Fatalf("the host basic topic read %+v, want its row, then a failure", read)
	}
	_, _ = innerReader.Close(), hostBasicReader.Close()
	snapshot := counts.Snapshot()
	want := map[string]map[string]uint64{
		realtimeinput.DecoderInner:      {"decoded": 0, realtimeinput.DecodeNotAvroContainer: 1},
		realtimeinput.DecoderBasereport: {"decoded": 1, realtimeinput.DecodeNotAvroContainer: 1},
	}
	for _, decoder := range realtimeinput.DecoderNames() {
		if got := snapshot.Decoded[decoder]; got != want[decoder]["decoded"] {
			t.Fatalf("decoded under %s: %d, want %d (%+v)", decoder, got, want[decoder]["decoded"], snapshot)
		}
		for _, reason := range realtimeinput.DecodeFailureReasons() {
			if got := snapshot.Failed[decoder][reason]; got != want[decoder][reason] {
				t.Fatalf("failed under %s, %s: %d, want %d (%+v)", decoder, reason, got, want[decoder][reason], snapshot)
			}
		}
	}
}

// The decoders' names are a closed set: inner and basereport, each once.
func TestDecoderNamesAreClosed(t *testing.T) {
	got := realtimeinput.DecoderNames()
	if len(got) != 2 || got[0] != realtimeinput.DecoderInner || got[1] != realtimeinput.DecoderBasereport {
		t.Fatalf("decoder names %v", got)
	}
	if realtimeinput.InnerDecoder.Name != realtimeinput.DecoderInner || realtimeinput.InnerDecoder.Decode == nil {
		t.Fatalf("the inner decoder is %+v", realtimeinput.InnerDecoder)
	}
}
