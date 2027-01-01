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
	"slices"
	"testing"
	"time"

	"github.com/Shopify/sarama"
	"github.com/linkedin/goavro/v2"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/internal/testwait"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeinput"
)

// An inner row's bk_salt, the salt the ingestion wrote it (016 section 4), is read as an int or a long, and kept on the
// points it projects to beside their labels, never among them; a row without one, or with one of another type, has
// none.
func TestAnInnerRowsSaltIsReadOntoItsPointsAndIsNoLabel(t *testing.T) {
	fields := `{"name":"bk_salt","type":"int"},{"name":"metric","type":"string"},{"name":"value","type":"double"},` +
		`{"name":"dtEventTimeStamp","type":"long"},{"name":"dimensions","type":"string"}`
	rows, err := realtimeinput.DecodeInner(writeContainer(t, fields, []map[string]any{
		{"bk_salt": int32(17), "metric": "cpu", "value": 0.5, "dtEventTimeStamp": int64(1_700_000_000_000), "dimensions": `{"host":"h1"}`},
		{"bk_salt": int32(0), "metric": "cpu", "value": 0.5, "dtEventTimeStamp": int64(1_700_000_000_000), "dimensions": `{"host":"h2"}`},
	}))
	if err != nil {
		t.Fatal(err)
	}
	for index, want := range []int64{17, 0} {
		if rows[index].Salt == nil || *rows[index].Salt != want {
			t.Fatalf("row %d's salt %v, want %d", index, rows[index].Salt, want)
		}
		points, err := realtimeinput.Project(realtimeinput.SourceK8s, rows[index])
		if err != nil || len(points) != 1 || !points[0].Salted || points[0].Salt != want {
			t.Fatalf("row %d projects to %+v (%v), want one point salted %d", index, points, err, want)
		}
		for _, label := range points[0].Labels {
			if label.Name == "bk_salt" {
				t.Fatalf("row %d's point labelled %v: the salt is no label of the series", index, points[0].Labels)
			}
		}
	}

	long := `{"name":"bk_salt","type":["null","long"]},{"name":"metric","type":"string"},{"name":"value","type":"double"},` +
		`{"name":"dtEventTimeStamp","type":"long"}`
	rows, err = realtimeinput.DecodeInner(writeContainer(t, long, []map[string]any{
		{"bk_salt": goavro.Union("long", int64(127)), "metric": "cpu", "value": 0.5, "dtEventTimeStamp": int64(1_700_000_000_000)},
		{"bk_salt": nil, "metric": "cpu", "value": 0.5, "dtEventTimeStamp": int64(1_700_000_000_000)},
	}))
	if err != nil {
		t.Fatal(err)
	}
	if rows[0].Salt == nil || *rows[0].Salt != 127 || rows[1].Salt != nil {
		t.Fatalf("salts %v and %v, want 127 as a long and none as null", rows[0].Salt, rows[1].Salt)
	}
	text := `{"name":"bk_salt","type":"string"},{"name":"metric","type":"string"},{"name":"value","type":"double"},` +
		`{"name":"dtEventTimeStamp","type":"long"}`
	rows, err = realtimeinput.DecodeInner(writeContainer(t, text, []map[string]any{
		{"bk_salt": "17", "metric": "cpu", "value": 0.5, "dtEventTimeStamp": int64(1_700_000_000_000)}}))
	if err != nil {
		t.Fatal(err)
	}
	points, err := realtimeinput.Project(realtimeinput.SourceK8s, rows[0])
	if err != nil || rows[0].Salt != nil || points[0].Salted {
		t.Fatalf("a salt written as text read as %v onto %+v (%v), want none", rows[0].Salt, points, err)
	}
	unsalted := `{"name":"metric","type":"string"},{"name":"value","type":"double"},{"name":"dtEventTimeStamp","type":"long"}`
	rows, err = realtimeinput.DecodeInner(writeContainer(t, unsalted, []map[string]any{
		{"metric": "cpu", "value": 0.5, "dtEventTimeStamp": int64(1_700_000_000_000)}}))
	if err != nil {
		t.Fatal(err)
	}
	if points, err := realtimeinput.Project(realtimeinput.SourceK8s, rows[0]); err != nil || rows[0].Salt != nil || points[0].Salted {
		t.Fatalf("an unsalted row read as salt %v onto %+v (%v), want none", rows[0].Salt, points, err)
	}
}

// A host basic row read by a salted schema carries its wide row's bk_salt onto every row it is read into, a point of
// each; an unsalted schema's rows carry none (016 sections 4 and 5.6).
func TestAHostBasicRowsSaltIsReadOntoEveryPointOfIt(t *testing.T) {
	read := func(field string) bool { return field == "idle" || field == "user" }
	for _, salted := range []bool{true, false} {
		schema := `{"name":"idle","type":"double"},{"name":"user","type":"double"},{"name":"ip","type":"string"},` +
			`{"name":"dtEventTimeStamp","type":"long"}`
		row := map[string]any{"idle": 90.0, "user": 5.0, "ip": "192.0.2.11", "dtEventTimeStamp": int64(1_700_000_040_000)}
		if salted {
			schema = `{"name":"bk_salt","type":"int"},` + schema
			row["bk_salt"] = int32(93)
		}
		rows, err := realtimeinput.DecodeBasereport(writeHostBasic(t, schema, []map[string]any{row}, "snappy"), read)
		if err != nil || len(rows) != 2 {
			t.Fatalf("salted %t: %d rows, %v; want idle and user", salted, len(rows), err)
		}
		for _, got := range rows {
			points, err := realtimeinput.Project("basereport", got)
			if err != nil || len(points) != 1 {
				t.Fatalf("salted %t: %s projects to %+v (%v)", salted, *got.Metric, points, err)
			}
			if point := points[0]; point.Salted != salted || salted && point.Salt != 93 {
				t.Fatalf("salted %t: %s's point salted %t at %d, want salted %t at 93", salted, *got.Metric, point.Salted, point.Salt, salted)
			}
			for _, label := range points[0].Labels {
				if label.Name == "bk_salt" {
					t.Fatalf("salted %t: %s's point labelled %v: the salt is no label of the series", salted, *got.Metric, points[0].Labels)
				}
			}
		}
	}
}

// A shared reader told to read some of its topic's partitions (SetPartitions) lets go of the others at its next
// refresh, their progress with them, and does not count them as partitions the client closed; told every one again, it
// places the ones it let go of by its time as it places any (016 section 4).
func TestASharedReaderReadsThePartitionsItIsToldTo(t *testing.T) {
	broker := sarama.NewMockBroker(t, 1)
	defer broker.Close()
	at := time.Now().Truncate(time.Millisecond).UTC()
	from := at.Add(-time.Minute)
	messages := map[int32][]timedMessage{}
	high := map[int32]int64{}
	for partition := int32(0); partition < 4; partition++ {
		messages[partition] = []timedMessage{{0, readMessage(t, "k8s-1.bin"), at}}
		high[partition] = 1
	}
	broker.SetHandlerByMap(timedHandlers(t, broker, from.UnixMilli(), messages, high))
	counts := realtimeinput.NewCounts()
	got := &collector{}
	reader, err := realtimeinput.NewReader(plaintext(broker), "alarmd", innerTopic, func() time.Time { return from }, got.handle, counts)
	if err != nil {
		t.Fatal(err)
	}
	got.waitFor(t, 4)
	partitionsOf := func() []int32 {
		var out []int32
		for partition := range reader.Progress(time.Now(), time.Minute) {
			out = append(out, partition)
		}
		slices.Sort(out)
		return out
	}
	reader.SetPartitions(map[int32]bool{1: true, 3: true})
	if err := reader.RefreshPartitions(); err != nil {
		t.Fatal(err)
	}
	if read := partitionsOf(); !slices.Equal(read, []int32{1, 3}) {
		t.Fatalf("told to read 1 and 3, the reader's progress lists %v", read)
	}
	reader.SetPartitions(nil)
	testwait.Until(t, "every partition placed again", func() bool {
		// The client refuses a partition whose consumer, let go of above, has not ended yet: the next refresh places it.
		if err := reader.RefreshPartitions(); err != nil {
			t.Fatal(err)
		}
		progress := reader.Progress(time.Now(), time.Minute)
		for partition := int32(0); partition < 4; partition++ {
			if !progress[partition].Ready {
				return false
			}
		}
		return true
	})
	if err := reader.Close(); err != nil {
		t.Fatal(err)
	}
	if closed := counts.Snapshot().Closed; len(closed) != 0 && (closed[realtimeinput.PartitionClosedOther] != 0 ||
		closed[realtimeinput.PartitionClosedOutOfRange] != 0) {
		t.Fatalf("closed partitions counted %v, want none: the reader let go of them itself", closed)
	}
}
