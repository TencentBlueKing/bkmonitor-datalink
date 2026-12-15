// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package realtimeruntime_test

import (
	"bytes"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/linkedin/goavro/v2"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/internal/testwait"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/ownership"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeinput"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeruntime"
)

// labelsOf is labels by name.
func labelsOf(labels []realtimeinput.Label) map[string]string {
	named := make(map[string]string, len(labels))
	for _, label := range labels {
		named[label.Name] = label.Value
	}
	return named
}

// hostBasicMessage is a host basic message as BasereportToAvro writes one, carried as latin-1 text: one wide row of host
// h1 at the second at, its usage and idle, its display time beside.
func hostBasicMessage(t *testing.T, at int64) []byte {
	t.Helper()
	return hostBasicMessageOf(t, at, `"double"`, 91.0, "")
}

// hostBasicMessageOf is hostBasicMessage with usage of the type given, its value usage, and the row fields more beside.
func hostBasicMessageOf(t *testing.T, at int64, usageType string, usage any, more string) []byte {
	t.Helper()
	schema := `{"type":"record","name":"kafkamsg","fields":[{"name":"_tagTime_","type":"long","default":0},` +
		`{"name":"_metricTag_","type":"string"},{"name":"_value_","type":{"type":"array","items":{"type":"record","name":"msg",` +
		`"fields":[{"name":"bk_salt","type":"int"},{"name":"usage","type":` + usageType + `},{"name":"idle","type":"double"},` +
		more + `{"name":"host","type":"string"},{"name":"dtEventTimeStamp","type":"long"},{"name":"dtEventTime","type":"string"}]}}}]}`
	codec, err := goavro.NewCodec(schema)
	if err != nil {
		t.Fatal(err)
	}
	var written bytes.Buffer
	writer, err := goavro.NewOCFWriter(goavro.OCFConfig{W: &written, Codec: codec, CompressionName: goavro.CompressionSnappyLabel})
	if err != nil {
		t.Fatal(err)
	}
	row := map[string]any{"bk_salt": int32(3), "usage": usage, "idle": 9.0, "host": "h1", "dtEventTimeStamp": at * 1000,
		"dtEventTime": "2023-11-15 06:14:00"}
	for index := 0; strings.Contains(more, fmt.Sprintf(`"m%d"`, index)); index++ {
		row[fmt.Sprintf("m%d", index)] = 1.0
	}
	if err := writer.Append([]any{map[string]any{"_tagTime_": int64(0), "_metricTag_": "", "_value_": []any{row}}}); err != nil {
		t.Fatal(err)
	}
	var text bytes.Buffer
	for _, b := range written.Bytes() {
		text.WriteRune(rune(b))
	}
	return text.Bytes()
}

// A host basic table's topic is read by its schema for the fields its groups read: the decoder its reader is opened
// with reads a wide row into a row of each field a group on the topic reads, the wide row's labels on it, and leaves
// the others; the rows are projected and filed as any other point. An inner table's topic is read as inner messages.
func TestAHostBasicTopicIsReadByItsSchemaForTheFieldsItsGroupsRead(t *testing.T) {
	r := newRig(t, 0)
	r.cmdb.learn("h1", host{})
	r.set("g40", next, delay, facts(t, inputOf("t40", contract.RealtimeSourceBasereport), nil), item{strategyID: "1001", metric: "usage"})
	r.runtime.Held("g40", 1)
	r.heldOnce("g40")
	read := r.mustReader("t40")
	if read.decode.Name != realtimeinput.DecoderBasereport {
		t.Fatalf("the host basic topic's decoder is named %q, want its decode counts under %q", read.decode.Name,
			realtimeinput.DecoderBasereport)
	}
	rows, err := read.decode.Decode(hostBasicMessage(t, start+5))
	if err != nil || len(rows) != 1 || *rows[0].Metric != "usage" || *rows[0].Value != 91 ||
		!reflect.DeepEqual(labelsOf(rows[0].Labels), map[string]string{"host": "h1"}) {
		t.Fatalf("the host basic topic's decoder read %+v (%v), want usage alone, host h1", rows, err)
	}
	read.deliver(rows...)
	if got := r.snapshot(&r.points); !reflect.DeepEqual(got, []string{"accepted"}) {
		t.Fatalf("points = %v, want the row filed", got)
	}

	r.set("g41", next, delay, facts(t, input("t41"), nil), cpu)
	r.runtime.Held("g41", 1)
	r.heldOnce("g41")
	innerRead := r.mustReader("t41")
	if rows, _ := innerRead.decode.Decode(hostBasicMessage(t, start+5)); len(rows) == 1 && rows[0].Labels != nil {
		t.Fatalf("an inner topic's decoder read a host basic message as one: %+v", rows)
	}
	if innerRead.decode.Name != realtimeinput.DecoderInner {
		t.Fatalf("an inner topic's decoder is named %q, want %q", innerRead.decode.Name, realtimeinput.DecoderInner)
	}
}

// A group taken over on a host basic table's topic is caught up by its schema too: the catch-up's reader is opened with
// the basereport decoder, for the fields the group reads, as the shared reader is (016 section 5.6).
func TestAHostBasicTopicsCatchUpIsReadByItsSchema(t *testing.T) {
	r := newRig(t, 0)
	r.cmdb.learn("h1", host{})
	r.set("g42a", next, delay, facts(t, inputOf("t42", contract.RealtimeSourceBasereport), nil), item{strategyID: "1001", metric: "usage"})
	r.set("g42b", next, delay, facts(t, inputOf("t42", contract.RealtimeSourceBasereport), nil), item{strategyID: "1002", metric: "idle"})
	r.runtime.Held("g42a", 1)
	r.heldOnce("g42a")
	r.mustReader("t42").reads(map[int32]realtimeinput.PartitionProgress{0: ahead},
		map[int32]realtimeinput.Position{0: {Next: 10, MaxEventTimeMs: (start + 50) * 1000}})
	r.runtime.Held("g42b", 1)
	r.heldOnce("g42b")
	testwait.Until(t, "the catch-up of the group taken over opened", func() bool { return len(r.catchUpsOf("t42")) == 1 })
	caught := r.catchUpsOf("t42")[0]
	if caught.decode.Name != realtimeinput.DecoderBasereport {
		t.Fatalf("the catch-up's decoder is named %q, want %q", caught.decode.Name, realtimeinput.DecoderBasereport)
	}
	rows, err := caught.decode.Decode(hostBasicMessage(t, start+5))
	if err != nil || len(rows) != 1 || *rows[0].Metric != "idle" || *rows[0].Value != 9 ||
		!reflect.DeepEqual(labelsOf(rows[0].Labels), map[string]string{"host": "h1"}) {
		t.Fatalf("the catch-up's decoder read %+v (%v), want idle alone, the field the group taken over reads, host h1", rows, err)
	}
}

// metricFieldsOf is the metric fields the runtime reports of topic, and whether it reports the topic.
func metricFieldsOf(r *rig, topic string) (realtimeruntime.TopicMetricFields, bool) {
	for _, fields := range r.runtime.MetricFields() {
		if fields.Topic == topic {
			return fields, true
		}
	}
	return realtimeruntime.TopicMetricFields{}, false
}

// A host basic topic reports the fields its schemas read as a metric (016 section 5.6), for the Leader to poll a
// strategy whose metric is none of them: none before a message is read; a field every schema of this window and the
// one before reads - a schema in which usage may be null, beside one in which it may not, leaves it out, a message of
// the one put right a window later does not bring it back, a whole window of it does; a quiet window keeps what was
// read. An inner topic reports none; a schema of more fields than MetricFieldsMax reports why, not the fields.
func TestAHostBasicTopicReportsTheFieldsEverySchemaOfAWindowReadsAsAMetric(t *testing.T) {
	r := newRig(t, 0)
	r.cmdb.learn("h1", host{})
	r.set("g40", next, delay, facts(t, inputOf("t40", contract.RealtimeSourceBasereport), nil), item{strategyID: "1001", metric: "usage"})
	r.runtime.Held("g40", 1)
	r.heldOnce("g40")
	read := r.mustReader("t40")
	if got, reported := metricFieldsOf(r, "t40"); reported {
		t.Fatalf("before a message is read: %+v, want the topic not reported", got)
	}
	strict, nullable := hostBasicMessage(t, start+5), hostBasicMessageOf(t, start+5, `["null","double"]`, map[string]any{"double": 1.0}, "")
	step := func(name string, messages [][]byte, want []string) {
		t.Helper()
		for _, message := range messages {
			_, _ = read.decode.Decode(message)
		}
		got, reported := metricFieldsOf(r, "t40")
		if !reported || got.Omitted != "" || !reflect.DeepEqual(got.Fields, want) {
			t.Fatalf("%s: %+v (reported %t), want the fields %v", name, got, reported, want)
		}
	}
	step("the strict schema", [][]byte{strict}, []string{"idle", "usage"})
	step("a schema in which usage may be null beside it", [][]byte{nullable, strict}, []string{"idle"})
	r.advance(realtimeruntime.MetricFieldsWindow + time.Second)
	step("the strict schema the window after", [][]byte{strict}, []string{"idle"})
	r.advance(realtimeruntime.MetricFieldsWindow + time.Second)
	step("a whole window of the strict schema", [][]byte{strict}, []string{"idle", "usage"})
	r.advance(3 * realtimeruntime.MetricFieldsWindow)
	step("a quiet window", nil, []string{"idle", "usage"})

	var many strings.Builder
	for index := 0; index < realtimeruntime.MetricFieldsMax; index++ {
		fmt.Fprintf(&many, `{"name":"m%d","type":"double"},`, index)
	}
	r.set("g42", next, delay, facts(t, inputOf("t42", contract.RealtimeSourceBasereport), nil), item{strategyID: "1002", metric: "usage"})
	r.runtime.Held("g42", 1)
	r.heldOnce("g42")
	_, _ = r.mustReader("t42").decode.Decode(hostBasicMessageOf(t, start+5, `"double"`, 91.0, many.String()))
	if got, reported := metricFieldsOf(r, "t42"); !reported || got.Omitted != ownership.RealtimeMetricFieldsTooMany || got.Fields != nil {
		t.Fatalf("a schema of %d metric fields: %+v (reported %t), want them left out as too many", realtimeruntime.MetricFieldsMax+2,
			got, reported)
	}

	r.set("g41", next, delay, facts(t, input("t41"), nil), cpu)
	r.runtime.Held("g41", 1)
	r.heldOnce("g41")
	_, _ = r.mustReader("t41").decode.Decode(hostBasicMessage(t, start+5))
	if got, reported := metricFieldsOf(r, "t41"); reported {
		t.Fatalf("an inner topic reported %+v", got)
	}
}
