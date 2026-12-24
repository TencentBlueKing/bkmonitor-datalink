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
	"bytes"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/linkedin/goavro/v2"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeinput"
)

// hostBasicFields are cpu_summary's row fields as BasereportToAvro writes them strictly and salted (bkbase
// common/types/src/basereport.rs STRICT_SCHEMA): bk_salt first, the metrics as doubles, the dimensions as strings, the
// platform's times.
func hostBasicFields(usage, hostname string) string {
	return `{"name":"bk_salt","type":"int"},{"name":"device_name","type":"string"},{"name":"guest","type":"double"},` +
		`{"name":"idle","type":"double"},{"name":"iowait","type":"double"},{"name":"interrupt","type":"double"},` +
		`{"name":"nice","type":"double"},{"name":"softirq","type":"double"},{"name":"system","type":"double"},` +
		`{"name":"user","type":"double"},{"name":"usage","type":` + usage + `},{"name":"bk_biz_id","type":"string"},` +
		`{"name":"bk_cloud_id","type":"string"},{"name":"bk_host_id","type":"string"},{"name":"bk_supplier_id","type":"string"},` +
		`{"name":"bk_target_cloud_id","type":"string"},{"name":"bk_target_ip","type":"string"},{"name":"hostname","type":` + hostname + `},` +
		`{"name":"ip","type":"string"},{"name":"timestamp","type":"long"},{"name":"dtEventTimeStamp","type":"long"},` +
		`{"name":"dtEventTime","type":"string"},{"name":"localTime","type":"string"},{"name":"bk_agent_id","type":"string"},` +
		`{"name":"bk_target_host_id","type":"string"}`
}

// hostBasicRow is one host's cpu_summary row, ip left empty where it is given empty.
func hostBasicRow(host, ip string, idle, usage any, hostname any) map[string]any {
	return map[string]any{"bk_salt": int32(17), "device_name": "cpu-total", "guest": 0.0, "idle": idle, "iowait": 0.5,
		"interrupt": 0.0, "nice": 0.0, "softirq": 0.1, "system": 3.2, "user": 7.1, "usage": usage, "bk_biz_id": "2",
		"bk_cloud_id": "0", "bk_host_id": host, "bk_supplier_id": "0", "bk_target_cloud_id": "0", "bk_target_ip": "192.0.2." + host,
		"hostname": hostname, "ip": ip, "timestamp": int64(1_700_000_040), "dtEventTimeStamp": int64(1_700_000_040_000),
		"dtEventTime": "2023-11-15 06:14:00", "localTime": "2023-11-15 06:14:02", "bk_agent_id": "0:agent-" + host,
		"bk_target_host_id": host}
}

// hostBasicLabels are a host's labels as VictoriaMetrics keeps cpu_summary's series (016 section 5.6, read off VM): the
// row's non-empty dimensions, by name - no salt, no times.
func hostBasicLabels(host string, withIP bool) []realtimeinput.Label {
	labels := []realtimeinput.Label{{Name: "bk_agent_id", Value: "0:agent-" + host}, {Name: "bk_biz_id", Value: "2"},
		{Name: "bk_cloud_id", Value: "0"}, {Name: "bk_host_id", Value: host}, {Name: "bk_supplier_id", Value: "0"},
		{Name: "bk_target_cloud_id", Value: "0"}, {Name: "bk_target_host_id", Value: host},
		{Name: "bk_target_ip", Value: "192.0.2." + host}, {Name: "device_name", Value: "cpu-total"}, {Name: "hostname", Value: "host-" + host}}
	if withIP {
		labels = append(labels, realtimeinput.Label{Name: "ip", Value: "192.0.2." + host})
	}
	return labels
}

func referencing(fields ...string) func(string) bool {
	return func(field string) bool {
		for _, referenced := range fields {
			if field == referenced {
				return true
			}
		}
		return false
	}
}

// writeHostBasic writes rows as writeContainer does, under the compression given.
func writeHostBasic(t *testing.T, rowFields string, rows []map[string]any, compression string) []byte {
	t.Helper()
	schema := `{"type":"record","name":"kafkamsg","fields":[{"name":"_tagTime_","type":"long","default":0},` +
		`{"name":"_metricTag_","type":"string"},{"name":"_value_","type":{"type":"array","items":{"type":"record","name":"msg",` +
		`"fields":[` + rowFields + `]}}}]}`
	codec, err := goavro.NewCodec(schema)
	if err != nil {
		t.Fatal(err)
	}
	var written bytes.Buffer
	writer, err := goavro.NewOCFWriter(goavro.OCFConfig{W: &written, Codec: codec, CompressionName: compression})
	if err != nil {
		t.Fatal(err)
	}
	items := make([]any, 0, len(rows))
	for _, row := range rows {
		items = append(items, row)
	}
	if err := writer.Append([]any{map[string]any{"_tagTime_": int64(0), "_metricTag_": "", "_value_": items}}); err != nil {
		t.Fatal(err)
	}
	return asText(written.Bytes())
}

func rowsText(rows []realtimeinput.Row) string {
	var out strings.Builder
	for _, row := range rows {
		out.WriteString(*row.Metric)
		out.WriteString("=")
		out.WriteString(strconv.FormatFloat(*row.Value, 'f', -1, 64))
		out.WriteString("@")
		out.WriteString(strconv.FormatInt(*row.EventTimeMs, 10))
		for _, label := range row.Labels {
			out.WriteString(" " + label.Name + ":" + label.Value)
		}
		out.WriteString("\n")
	}
	return out.String()
}

// A host basic message is read by its own schema into a row for each field referenced of each of its wide rows - the
// field's name as the metric, its value, the row's dtEventTimeStamp - carrying the wide row's labels: its non-empty text
// fields by name, the salt and the platform's two display times not among them. Fields referenced are read in the
// schema's order; a wide row gives none where nothing is referenced.
func TestAHostBasicRowIsReadIntoARowForEachFieldReferenced(t *testing.T) {
	message := writeHostBasic(t, hostBasicFields(`"double"`, `"string"`), []map[string]any{
		hostBasicRow("11", "192.0.2.11", 88.5, 11.5, "host-11"), hostBasicRow("12", "", 70.0, 30.0, "host-12"),
	}, goavro.CompressionSnappyLabel)
	rows, err := realtimeinput.DecodeBasereport(message, referencing("usage", "idle"))
	if err != nil {
		t.Fatal(err)
	}
	want := []realtimeinput.Row{}
	for _, host := range []struct {
		id          string
		ip          bool
		idle, usage float64
	}{{"11", true, 88.5, 11.5}, {"12", false, 70.0, 30.0}} {
		labels := hostBasicLabels(host.id, host.ip)
		for _, field := range []struct {
			name  string
			value float64
		}{{"idle", host.idle}, {"usage", host.usage}} {
			metric, value, at := field.name, field.value, int64(1_700_000_040_000)
			want = append(want, realtimeinput.Row{Metric: &metric, Value: &value, EventTimeMs: &at, Labels: labels})
		}
	}
	if got, expected := rowsText(rows), rowsText(want); got != expected {
		t.Fatalf("rows\n%s\nwant\n%s", got, expected)
	}
	for _, row := range rows {
		if row.Dimensions != nil || row.Target != nil || row.Named != nil {
			t.Fatalf("row %+v carries an inner row's fields", row)
		}
	}
	if rows, err := realtimeinput.DecodeBasereport(message, referencing("load1")); err != nil || len(rows) != 0 {
		t.Fatalf("nothing of the table referenced: %d rows (%v), want none", len(rows), err)
	}
}

// A field that may be null is read where it is a label - null is no label - and skipped where nothing reads it; a
// referenced metric that may be null, a schema without dtEventTimeStamp, a compression other than snappy or none, a
// damaged block, text that is not latin-1 and bytes that are no container are each refused by name.
func TestAHostBasicMessageIsReadOrRefusedByName(t *testing.T) {
	nullable := hostBasicFields(`["null","double"]`, `["null","string"]`)
	message := writeHostBasic(t, nullable, []map[string]any{
		hostBasicRow("11", "192.0.2.11", 88.5, map[string]any{"double": 11.5}, map[string]any{"string": "host-11"}),
		hostBasicRow("12", "192.0.2.12", 70.0, nil, nil),
	}, goavro.CompressionSnappyLabel)
	rows, err := realtimeinput.DecodeBasereport(message, referencing("idle"))
	var nullHostname []realtimeinput.Label
	for _, label := range hostBasicLabels("12", true) {
		if label.Name != "hostname" {
			nullHostname = append(nullHostname, label)
		}
	}
	if err != nil || len(rows) != 2 || !reflect.DeepEqual(rows[0].Labels, hostBasicLabels("11", true)) ||
		!reflect.DeepEqual(rows[1].Labels, nullHostname) {
		t.Fatalf("nullable fields beside the one read: %d rows (%v) %+v; want a hostname label only where it is not null",
			len(rows), err, rows)
	}
	for name, test := range map[string]struct {
		message []byte
		reason  string
	}{
		"a referenced metric that may be null": {message, realtimeinput.DecodeSchemaUnsupported},
		"no dtEventTimeStamp": {writeHostBasic(t, strings.Replace(hostBasicFields(`"double"`, `"string"`),
			`{"name":"dtEventTimeStamp","type":"long"},`, "", 1), []map[string]any{
			func() map[string]any {
				row := hostBasicRow("11", "", 1.0, 1.0, "h")
				delete(row, "dtEventTimeStamp")
				return row
			}(),
		}, goavro.CompressionSnappyLabel), realtimeinput.DecodeSchemaUnsupported},
		"deflate": {writeHostBasic(t, hostBasicFields(`"double"`, `"string"`), []map[string]any{hostBasicRow("11", "", 1.0, 1.0, "h")},
			goavro.CompressionDeflateLabel), realtimeinput.DecodeCodecUnsupported},
		"a damaged block": {func() []byte {
			body := avroBody(t, writeHostBasic(t, hostBasicFields(`"double"`, `"string"`), []map[string]any{hostBasicRow("11", "", 1.0, 1.0, "h")},
				goavro.CompressionSnappyLabel))
			body[len(body)-17] ^= 0xff
			return asText(body)
		}(), realtimeinput.DecodeBlockCorrupt},
		"not latin-1":  {[]byte{0xff, 0xfe}, realtimeinput.DecodeNotLatin1Text},
		"no container": {asText([]byte("not a container")), realtimeinput.DecodeNotAvroContainer},
	} {
		referenced := referencing("idle")
		if name == "a referenced metric that may be null" {
			referenced = referencing("usage")
		}
		if _, err := realtimeinput.DecodeBasereport(test.message, referenced); err == nil || failureReason(t, err) != test.reason {
			t.Errorf("%s: %v, want %s", name, err, test.reason)
		}
	}
}

// A host basic table's message tells what its schema says of its rows, the fields a strategy's metric may be read from
// (016 section 5.6): the numbers every row has, sorted - not the salt, the times or the texts, nor a number that may be
// null - whether or not the message is read: a referenced field that may be null refuses the message, its schema still
// told, so the Leader can poll the strategy rather than every one of the topic. The schema of one text is told as one,
// the same each time; a message whose schema is not read tells none.
func TestAHostBasicMessageTellsTheFieldsItsSchemaReadsAsAMetric(t *testing.T) {
	strictFields := []string{"guest", "idle", "interrupt", "iowait", "nice", "softirq", "system", "usage", "user"}
	var told []*realtimeinput.BasereportSchema
	seen := func(schema *realtimeinput.BasereportSchema) { told = append(told, schema) }
	strict := writeHostBasic(t, hostBasicFields(`"double"`, `"string"`), []map[string]any{hostBasicRow("11", "", 1.0, 1.0, "h")},
		goavro.CompressionSnappyLabel)
	if _, err := realtimeinput.DecodeBasereportSeen(strict, referencing("idle"), seen); err != nil {
		t.Fatal(err)
	}
	if len(told) != 1 || !reflect.DeepEqual(told[0].MetricFields, strictFields) {
		t.Fatalf("the strict schema told %+v, want the metric fields %v", told, strictFields)
	}
	if _, err := realtimeinput.DecodeBasereportSeen(strict, referencing("idle"), seen); err != nil || len(told) != 2 || told[1] != told[0] {
		t.Fatalf("the same schema again told %+v (%v), want the same one", told, err)
	}
	nullable := writeHostBasic(t, hostBasicFields(`["null","double"]`, `"string"`),
		[]map[string]any{hostBasicRow("11", "", 1.0, map[string]any{"double": 1.0}, "h")}, goavro.CompressionSnappyLabel)
	if _, err := realtimeinput.DecodeBasereportSeen(nullable, referencing("usage"), seen); err == nil {
		t.Fatal("a referenced metric that may be null was read")
	}
	withoutUsage := []string{"guest", "idle", "interrupt", "iowait", "nice", "softirq", "system", "user"}
	if len(told) != 3 || !reflect.DeepEqual(told[2].MetricFields, withoutUsage) {
		t.Fatalf("the schema of a message refused told %+v, want the metric fields without usage", told[len(told)-1])
	}
	if _, err := realtimeinput.DecodeBasereportSeen(asText([]byte("not a container")), referencing("idle"), seen); err == nil || len(told) != 3 {
		t.Fatalf("a message with no schema read: %v, told %d, want refused and none told", err, len(told))
	}
}
