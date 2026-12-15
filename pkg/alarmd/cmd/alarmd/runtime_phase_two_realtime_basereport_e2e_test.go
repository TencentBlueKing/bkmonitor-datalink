// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package main

import (
	"bytes"
	"testing"

	"github.com/linkedin/goavro/v2"
)

// hostBasicSwitchMessage is a host basic message as the ingestion writes one strictly and salted, carried as latin-1
// text: a wide row a host at eventMs, its usage the value given, idle beside, and the dimensions such a row has - its
// host and the supplier, which a REAL_TIME item leaves out - besides its display time.
func hostBasicSwitchMessage(hosts []string, usage float64, eventMs int64) []byte {
	schema := `{"type":"record","name":"kafkamsg","fields":[{"name":"_tagTime_","type":"long","default":0},` +
		`{"name":"_metricTag_","type":"string"},{"name":"_value_","type":{"type":"array","items":{"type":"record","name":"msg",` +
		`"fields":[{"name":"bk_salt","type":"int"},{"name":"usage","type":"double"},{"name":"idle","type":"double"},` +
		`{"name":"bk_supplier_id","type":"string"},{"name":"host","type":"string"},{"name":"timestamp","type":"long"},` +
		`{"name":"dtEventTimeStamp","type":"long"},{"name":"dtEventTime","type":"string"},{"name":"localTime","type":"string"}]}}}]}`
	codec, err := goavro.NewCodec(schema)
	if err != nil {
		panic("host basic switch message: " + err.Error())
	}
	rows := make([]any, 0, len(hosts))
	for index, host := range hosts {
		rows = append(rows, map[string]any{"bk_salt": int32(index), "usage": usage, "idle": 100 - usage, "bk_supplier_id": "0",
			"host": host, "timestamp": eventMs / 1000, "dtEventTimeStamp": eventMs, "dtEventTime": "2023-11-15 06:14:00",
			"localTime": "2023-11-15 06:14:02"})
	}
	var written bytes.Buffer
	writer, err := goavro.NewOCFWriter(goavro.OCFConfig{W: &written, Codec: codec, CompressionName: goavro.CompressionSnappyLabel})
	if err != nil {
		panic("host basic switch message: " + err.Error())
	}
	if err := writer.Append([]any{map[string]any{"_tagTime_": int64(0), "_metricTag_": "", "_value_": rows}}); err != nil {
		panic("host basic switch message: " + err.Error())
	}
	var text bytes.Buffer
	for _, b := range written.Bytes() {
		text.WriteRune(rune(b))
	}
	return text.Bytes()
}

// A host basic table's REAL_TIME item switched from its polled read to its in-process one runs on per series (016
// section 5.6): its topic's messages are wide rows read by the table's schema, each host's usage a point labelled with
// the row's dimensions, whose identity - less those a REAL_TIME item leaves out - is the polled series' own. A
// crossing before the switch and one after alert as two of five, once per host, each under its host alone.
func TestAHostBasicItemSwitchedToItsInProcessReadRunsOnPerSeries(t *testing.T) {
	hosts := []string{"192.0.2.11", "192.0.2.12"}
	full := openRealtimeSwitchFullWith(t, false, hosts, true, true)
	polled := full.onlyGroup()
	polledEnd := full.warmPolled(polled)
	full.polled.Store(float64(90))
	full.runPolled(polled, polledEnd)
	if events := full.eventsAt(polledEnd); len(events) != 0 {
		t.Fatalf("the polled Slot at %d wrote %d events, want none on one crossing of two", polledEnd, len(events))
	}
	group, boundary := full.toRealtime()
	if boundary != polledEnd+60 {
		full.diagnose()
		t.Fatalf("the first in-process Slot is %d, the last polled one %d: want the period after it", boundary, polledEnd)
	}
	full.hold(boundary)
	if reader := full.reader.Load(); reader == nil || reader.decode.Name != "basereport" {
		full.diagnose()
		t.Fatalf("the host basic topic's reader was opened with %+v, want the basereport decoder", reader)
	}
	full.realtimeSlot(group, boundary, 90)
	full.alertsPerHost(boundary, hosts)
}
