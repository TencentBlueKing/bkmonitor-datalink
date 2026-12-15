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
	"encoding/json"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
)

// targetIdentityDocument is the full-flow fixture strategy as a host model's plugin item is saved: REAL_TIME, its
// agg_dimension the target identity, model_id and model_inst_id.
func targetIdentityDocument(t *testing.T) []byte {
	t.Helper()
	var document map[string]any
	if err := json.Unmarshal(switchStrategyDocument(t), &document); err != nil {
		t.Fatal(err)
	}
	query := document["items"].([]any)[0].(map[string]any)["query_configs"].([]any)[0].(map[string]any)
	query["agg_dimension"] = []any{"model_id", "model_inst_id"}
	out, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// A REAL_TIME item whose agg_dimension is the target identity alone, model_id and model_inst_id - a host model's
// plugin item as it is saved - is judged a series a raw series, as one of no agg_dimension is (016 B11): read polled,
// two disks of one target are two series, each alerting on its own under its own event id and alert id (the dedupe
// the link keys an alert by, alertID), each carrying its labels - the disk among them, the target identity beside it. A disk's
// alert id is its own: the same whether or not another disk of the target is there. Before, its polled read keyed a
// series by the target alone and failed on the two disks by name (STREAMED_NAMED_INPUT_DUPLICATE), writing nothing.
func TestATargetIdentityItemReadPolledAlertsPerDisk(t *testing.T) {
	two := openRealtimeSwitchFullOver(t, false, targetIdentityDocument(t), realtimeSwitchSeries{hosts: []string{"/data", "/"}, disks: true})
	group := targetIdentityGroup(two)
	end := two.warmPolled(group)
	two.polled.Store(float64(90))
	// The fixture alerts on two crossings of five.
	two.runPolled(group, end)
	two.runPolled(group, end+60)
	if failures := namedInputFailures(two); len(failures) != 0 {
		t.Fatalf("two disks of a target: query failures %v, want none", failures)
	}
	disks := two.alertsPerDisk(end+60, []string{"/data", "/"})
	if disks["/data"].EventID == disks["/"].EventID || alertID(t, disks["/data"]) == alertID(t, disks["/"]) {
		t.Fatalf("two disks alerted under event ids %s, %s and alert ids %s, %s; want one each", disks["/data"].EventID,
			disks["/"].EventID, alertID(t, disks["/data"]), alertID(t, disks["/"]))
	}

	one := openRealtimeSwitchFullOver(t, false, targetIdentityDocument(t), realtimeSwitchSeries{hosts: []string{"/data"}, disks: true})
	group = targetIdentityGroup(one)
	end = one.warmPolled(group)
	one.polled.Store(float64(90))
	one.runPolled(group, end)
	one.runPolled(group, end+60)
	alone := one.alertsPerDisk(end+60, []string{"/data"})
	if alertID(t, alone["/data"]) != alertID(t, disks["/data"]) {
		t.Fatalf("/data alone alerted as %s, beside / as %s: want its alert id the same either way", alertID(t, alone["/data"]),
			alertID(t, disks["/data"]))
	}
}

// Read polled and switched to its in-process read, such an item runs on per disk: a disk is the same series both ways -
// the polled read's labels are the in-process read's - so each disk's trigger count carries across the switch, a
// crossing before it and one after alerting as two of five, each disk under the alert id its polled read gives it.
func TestATargetIdentityItemSwitchedToItsInProcessReadRunsOnPerDisk(t *testing.T) {
	disks := []string{"/data", "/"}
	polledOnly := openRealtimeSwitchFullOver(t, false, targetIdentityDocument(t), realtimeSwitchSeries{hosts: disks, disks: true})
	group := targetIdentityGroup(polledOnly)
	end := polledOnly.warmPolled(group)
	polledOnly.polled.Store(float64(90))
	polledOnly.runPolled(group, end)
	polledOnly.runPolled(group, end+60)
	polledAlerts := polledOnly.alertsPerDisk(end+60, disks)

	full := openRealtimeSwitchFullOver(t, false, targetIdentityDocument(t), realtimeSwitchSeries{hosts: disks, disks: true})
	polled := targetIdentityGroup(full)
	polledEnd := full.warmPolled(polled)
	full.polled.Store(float64(90))
	full.runPolled(polled, polledEnd)
	if events := full.eventsAt(polledEnd); len(events) != 0 {
		t.Fatalf("the polled Slot at %d wrote %d events, want none on one crossing of two", polledEnd, len(events))
	}
	realtime, boundary := full.toRealtime()
	if boundary != polledEnd+60 {
		full.diagnose()
		t.Fatalf("the first in-process Slot is %d, the last polled one %d: want the period after it", boundary, polledEnd)
	}
	full.realtimeSlot(realtime, boundary, 90)
	inProcess := full.alertsPerDisk(boundary, disks)
	for _, disk := range disks {
		if alertID(t, inProcess[disk]) != alertID(t, polledAlerts[disk]) {
			t.Fatalf("%s alerted in process as %s, polled as %s: want one alert id both ways", disk, alertID(t, inProcess[disk]),
				alertID(t, polledAlerts[disk]))
		}
	}
}

// alertID is the alert id the link keys an event's alert by - its dedupe, the platform's over the strategy, the business
// and the event's dimensions, every one of them for an item grouped by every dimension (contract.MonitorDedupeMD5) -
// as the output writes it where it writes the dedupe itself; the full-flow sink here is handed events before that.
func alertID(t *testing.T, event contract.TriggerEventV1) string {
	t.Helper()
	id, err := contract.MonitorDedupeMD5(event.PlanRef.StrategyID, event.BusinessID, event.RecordRef.Dimensions,
		contract.MonitorOutputIdentity{DynamicDimensions: true})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// targetIdentityGroup is the one Query Group of such an item, after the rounds that compile it.
func targetIdentityGroup(full *realtimeSwitchFull) execution.QueryGroupIdentity {
	full.t.Helper()
	full.rounds()
	return full.onlyGroup()
}

// namedInputFailures is each failed query line of the Worker as category/code, in order.
func namedInputFailures(full *realtimeSwitchFull) []string {
	full.linesMu.Lock()
	defer full.linesMu.Unlock()
	var failures []string
	for _, line := range full.lines {
		if line.Stage == observability.StageQueryCompleted && line.Result == observability.ResultFailed && line.QueryFailure != nil {
			failures = append(failures, line.QueryFailure.Category+"/"+line.QueryFailure.Code)
		}
	}
	return failures
}

// alertsPerDisk has the events written for the Slot ending at end be one alert per disk of the target, each carrying its
// disk and the target identity as its dimensions, and returns each disk's event. An event written early and again as
// its period closes is one alert, under one event id.
func (full *realtimeSwitchFull) alertsPerDisk(end int64, disks []string) map[string]contract.TriggerEventV1 {
	full.t.Helper()
	alerts := map[string]contract.TriggerEventV1{}
	for _, event := range full.eventsAt(end) {
		dimensions := event.RecordRef.Dimensions
		var disk, model, instance string
		if len(dimensions) != 3 || json.Unmarshal(dimensions["disk_name"], &disk) != nil ||
			json.Unmarshal(dimensions["model_id"], &model) != nil || json.Unmarshal(dimensions["model_inst_id"], &instance) != nil ||
			model != "cw-Host" || instance != "8" {
			full.diagnose()
			full.t.Fatalf("an event of the Slot at %d has dimensions %v, want its disk and its target's identity", end, dimensions)
		}
		if seen, ok := alerts[disk]; ok && seen.EventID != event.EventID {
			full.diagnose()
			full.t.Fatalf("the Slot at %d wrote events %s and %s for %s, want one alert", end, seen.EventID, event.EventID, disk)
		}
		alerts[disk] = event
	}
	if len(alerts) != len(disks) {
		full.diagnose()
		full.t.Fatalf("the Slot at %d alerted for %v, want each of %v", end, alerts, disks)
	}
	for _, disk := range disks {
		if _, ok := alerts[disk]; !ok {
			full.diagnose()
			full.t.Fatalf("the Slot at %d alerted for %v, want each of %v", end, alerts, disks)
		}
	}
	return alerts
}
