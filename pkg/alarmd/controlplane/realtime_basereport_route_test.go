// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package controlplane_test

import (
	"strings"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/controlplane"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// A host basic table's channel record (source_kind basereport) is read as any other.
func TestAHostBasicTablesChannelRecordIsRead(t *testing.T) {
	record := `{"topic":"basereport_kafka_system","kafka_cluster":"kafka-inner","schema_version":1,"source_kind":"basereport",` +
		`"phase":"Ok","applied_items":[],"applied_at":1700000000,"refused_items":[]}`
	read := controlplane.DecodeRealtimeChannels(map[string]string{"__schema__": "1", "system|system.cpu_summary": record})
	channel, ok := read.Channels[controlplane.RealtimeChannelKey{Tenant: "system", ResultTable: "system.cpu_summary"}]
	if !ok || channel.SourceKind != contract.RealtimeSourceBasereport || len(read.Refused) != 0 {
		t.Fatalf("read %+v, want the host basic table's record accepted", read)
	}
}

// A host basic table's REAL_TIME item its channel has applied is read in process only while every ready worker
// declares the host basic source beside the realtime input: a worker reading realtime input without it would refuse
// the table's rows, and the item would read nothing. Held, it is polled as REALTIME_INPUT_HELD, naming the workers
// that do not declare it.
func TestAHostBasicItemIsReadInProcessOnlyWhereEveryWorkerReadsTheSource(t *testing.T) {
	strategy := defaultRealtimeStrategy(1001)
	channels := appliedChannel(strategy.ref())
	for key, channel := range channels {
		channel.SourceKind = contract.RealtimeSourceBasereport
		channels[key] = channel
	}
	held := controlplane.RealtimeInputAdmission{Admitted: true, Known: true, BasereportUnaware: []string{"worker-2"}}
	catalog := buildRealtimeCatalog(t, routed(controlplane.RealtimeInput{Admission: held, Channels: channels}), realtimeNow, strategy)
	if notes := realtimeNotes(catalog); len(notes) != 1 || notes[controlplane.ReasonRealtimeInputHeld] != 1 {
		t.Fatalf("held: notes %v, want one %s", notes, controlplane.ReasonRealtimeInputHeld)
	}
	for _, disposition := range catalog.Dispositions {
		if disposition.Reason == controlplane.ReasonRealtimeInputHeld &&
			disposition.Detail != "workers not declaring realtime-basereport.v1: worker-2" {
			t.Fatalf("held note's detail %q, want the worker not declaring the host basic source", disposition.Detail)
		}
	}
	admitted := controlplane.RealtimeInputAdmission{Admitted: true, Known: true, BasereportAdmitted: true}
	catalog = buildRealtimeCatalog(t, routed(controlplane.RealtimeInput{Admission: admitted, Channels: channels}), realtimeNow, strategy)
	if len(catalog.QueryGroups) != 1 || catalog.QueryGroups[0].QueryPlan.Provider != execution.ProviderRealtime ||
		catalog.QueryGroups[0].QueryPlan.Realtime.SourceKind != contract.RealtimeSourceBasereport {
		t.Fatalf("admitted: groups %+v, dispositions %+v; want the item read in process from the host basic source",
			catalog.QueryGroups, catalog.Dispositions)
	}
}

// A host basic table's REAL_TIME item whose metric is not a field every ready worker reporting the topic reads as a
// metric is polled as REALTIME_FIELD_UNSUPPORTED, the detail naming the field and the workers (016 section 5.6): read
// in process, every message of the topic would be refused for it. A topic no worker reports - none has read a message
// of it, it has too many fields, or the workers are of a build that does not report - holds nothing; one a worker
// reports with no field holds it; the workers' reports are each judged, so one whose schemas lack the field holds it
// though another's has it. The strategy's metric is the field's name as the worker reads it. Another round is keyed.
func TestAHostBasicItemWhoseMetricIsNoFieldOfItsTopicIsPolled(t *testing.T) {
	strategy := defaultRealtimeStrategy(1001)
	channels := appliedChannel(strategy.ref())
	for key, channel := range channels {
		channel.SourceKind = contract.RealtimeSourceBasereport
		channels[key] = channel
	}
	topic := controlplane.RealtimeTopicKey{Cluster: "kafka-inner", Topic: "inner_system_cpu"}
	admission := func(reports ...controlplane.RealtimeMetricFieldsReport) controlplane.RealtimeInputAdmission {
		admitted := controlplane.RealtimeInputAdmission{Admitted: true, Known: true, BasereportAdmitted: true}
		if reports != nil {
			admitted.MetricFields = map[controlplane.RealtimeTopicKey][]controlplane.RealtimeMetricFieldsReport{topic: reports}
		}
		return admitted
	}
	usage := controlplane.RealtimeMetricFieldsReport{Worker: "worker-a", Fields: []string{"idle", "usage"}}
	for name, test := range map[string]struct {
		admission controlplane.RealtimeInputAdmission
		polled    string
	}{
		"no worker reports the topic":              {admission: admission()},
		"a worker reads usage as a metric":         {admission: admission(usage)},
		"another worker's schemas lack it":         {admission: admission(usage, controlplane.RealtimeMetricFieldsReport{Worker: "worker-b", Fields: []string{"idle"}}), polled: "worker-b"},
		"a worker reports the topic with no field": {admission: admission(controlplane.RealtimeMetricFieldsReport{Worker: "worker-c", Fields: []string{}}), polled: "worker-c"},
	} {
		catalog := buildRealtimeCatalog(t, routed(controlplane.RealtimeInput{Admission: test.admission, Channels: channels}), realtimeNow, strategy)
		notes := realtimeNotes(catalog)
		if test.polled == "" {
			if len(notes) != 0 || len(catalog.QueryGroups) != 1 || catalog.QueryGroups[0].QueryPlan.Provider != execution.ProviderRealtime {
				t.Errorf("%s: notes %v, want the item read in process", name, notes)
			}
			continue
		}
		if len(notes) != 1 || notes[controlplane.ReasonRealtimeFieldUnsupported] != 1 {
			t.Errorf("%s: notes %v, want the item polled as %s", name, notes, controlplane.ReasonRealtimeFieldUnsupported)
			continue
		}
		for _, disposition := range catalog.Dispositions {
			if disposition.Reason == controlplane.ReasonRealtimeFieldUnsupported &&
				(!strings.Contains(disposition.Detail, "usage") || !strings.Contains(disposition.Detail, test.polled)) {
				t.Errorf("%s: detail %q, want the field and %s named", name, disposition.Detail, test.polled)
			}
		}
	}
	plain := routed(controlplane.RealtimeInput{Admission: admission(), Channels: channels})
	lacking := routed(controlplane.RealtimeInput{Admission: admission(controlplane.RealtimeMetricFieldsReport{Worker: "worker-b", Fields: []string{"idle"}}),
		Channels: channels})
	if plain.KeyForTest() == lacking.KeyForTest() {
		t.Fatal("a topic's metric fields reported keyed the same round as none")
	}
}
