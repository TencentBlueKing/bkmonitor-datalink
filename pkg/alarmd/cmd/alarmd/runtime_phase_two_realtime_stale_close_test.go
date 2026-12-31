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
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/config"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeperiod"
)

const (
	realtimeHostA = "192.0.2.11"
	realtimeHostB = "192.0.2.12"
)

// openRealtimeStaleClose is the realtime full pipeline beside the link's control plane - a deployment on the
// consumer's protocol, whose open alert copy and record of open episodes are kept and whose no-data end index is read
// - with hosts A and B over 90 read in-process, both alerts open and active at the link. It returns the pipeline, its
// realtime Query Group, the next Slot and B's alert's fingerprint.
func openRealtimeStaleClose(t *testing.T) (*realtimeSwitchFull, execution.QueryGroupIdentity, int64, string) {
	t.Helper()
	full, group, slot, fingerprints := openRealtimeAbsence(t, "")
	return full, group, slot, fingerprints[realtimeHostB]
}

// openRealtimeAbsence is openRealtimeStaleClose with every level's recovery written by statusSetter (the document's
// own where empty), returning both alerts' fingerprints by host.
func openRealtimeAbsence(t *testing.T, statusSetter string) (*realtimeSwitchFull, execution.QueryGroupIdentity, int64, map[string]string) {
	t.Helper()
	var document map[string]any
	if err := json.Unmarshal(switchStrategyDocument(t), &document); err != nil {
		t.Fatal(err)
	}
	if statusSetter != "" {
		for _, detect := range document["detects"].([]any) {
			detect.(map[string]any)["recovery_config"].(map[string]any)["status_setter"] = statusSetter
		}
	}
	// Revisioned, as a strategy whose events name their alert is: the consumer's protocol files an event under its
	// strategy's snapshot revision.
	document["strategy_revision"] = 7
	revisioned, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	full := openRealtimeSwitchFullOver(t, false, revisioned, realtimeSwitchSeries{
		hosts: []string{realtimeHostA, realtimeHostB}, vmLabels: true,
		configure: func(full *realtimeSwitchFull, cfg *config.Config) {
			link := httptest.NewServer(lifecycleLink(full.redis))
			t.Cleanup(link.Close)
			cfg.PhaseTwo.Linkd.ControlPlane = config.LinkdControlPlaneConfig{URL: link.URL, JWTSecret: "example-secret"}
			// The consumer's protocol, as a deployment beside the link writes: an event names its alert (its
			// fingerprint), which the index keeps.
			withCompatibilityOutput(cfg, full.redis.Options().Addr)
			cfg.PhaseTwo.Output.Protocol = config.OutputProtocolNative
		}})
	polled := full.onlyGroup()
	full.warmPolled(polled)
	group, slot := full.toRealtime()
	// Two crossings of five open both alerts.
	full.realtimeSlot(group, slot, 90)
	full.realtimeSlot(group, slot+60, 90)
	fingerprints := map[string]string{}
	for _, event := range full.eventsAt(slot + 60) {
		var host string
		if json.Unmarshal(event.RecordRef.Dimensions["host"], &host) == nil && event.EventKind == contract.TriggerEventAbnormal {
			fingerprints[host] = event.DedupeMD5
		}
	}
	if fingerprints[realtimeHostA] == "" || fingerprints[realtimeHostB] == "" {
		full.diagnose()
		t.Fatalf("the realtime Slot at %d opened %v, want A's and B's alerts", slot+60, fingerprints)
	}
	for _, fingerprint := range fingerprints {
		if err := full.redis.SAdd(context.Background(), lifecycleLinkPrefix+":tenant-a:"+switchStrategy, fingerprint).Err(); err != nil {
			t.Fatal(err)
		}
	}
	return full, group, slot + 120, fingerprints
}

// readOpenAlerts runs the loops the Worker's open alert copy and its record of open episodes run every 10 s of wall
// time, at the case's clock.
func (full *realtimeSwitchFull) readOpenAlerts() {
	port, ok := full.worker.workerPorts.OpenAlerts.(*openAlertCopyPort)
	if !ok || port.copy == nil {
		full.t.Fatalf("the open alert port is %T without the link's copy", full.worker.workerPorts.OpenAlerts)
	}
	port.copy.Pass(context.Background())
	port.episodes.Pass(context.Background())
}

// staleClosedAt is the source time of B's close for its series' absence, zero before it.
func (full *realtimeSwitchFull) staleClosedAt(fingerprint string) int64 {
	return full.absentEndAt(fingerprint, contract.RecoveryEndedBySeriesAbsent)
}

// absentEndAt is the source time of the first RECOVERY under fingerprint a level of which was ended by endedBy, zero
// before it.
func (full *realtimeSwitchFull) absentEndAt(fingerprint string, endedBy string) int64 {
	for _, event := range full.recoveriesOf(fingerprint) {
		for _, level := range event.LevelResults {
			if string(level.DecisionWindow.Recovery.EndedBy) == endedBy {
				return event.RecordRef.SourceTime
			}
		}
	}
	return 0
}

// recoveriesOf is the RECOVERY events sent under fingerprint.
func (full *realtimeSwitchFull) recoveriesOf(fingerprint string) []contract.TriggerEventV1 {
	full.sink.mu.Lock()
	defer full.sink.mu.Unlock()
	var found []contract.TriggerEventV1
	for _, event := range full.sink.events {
		if event.DedupeMD5 == fingerprint && event.EventKind == contract.TriggerEventRecovery {
			found = append(found, event)
		}
	}
	return found
}

// On a realtime Query Group read in-process (016 B16 section 8), B's series gone with its channel in effect: B's
// alert is closed past the platform's tolerance - check_window 5 at one minute, span 1800 s, stride 300 s - never
// before it and within a round past span and stride, as a polled read's is; A, still crossing, stays open. Each period
// is judged whole: the point of the next period past the lateness closes it by its watermark.
func TestARealtimeSeriesGoneIsClosedPastTheTolerance(t *testing.T) {
	full, group, slot, fingerprintB := openRealtimeStaleClose(t)
	// B's last record is of the period the Slot before the next one judged, as a realtime record's source time is its
	// period's start.
	lastPoint := slot - 120
	full.reportOnly(realtimeHostA)
	closedAt := int64(0)
	for ; slot <= lastPoint+2400 && closedAt == 0; slot += 60 {
		full.readOpenAlerts()
		full.realtimeSlotPastTheClock(group, slot, 90)
		closedAt = full.staleClosedAt(fingerprintB)
	}
	if closedAt == 0 {
		full.diagnose()
		full.diagnoseAbsence()
		t.Fatalf("B's alert was not closed by %d, %d s past its last point", slot, slot-lastPoint)
	}
	if gone := closedAt - lastPoint; gone < 1800 || gone > 2100+120 {
		t.Fatalf("B closed %d s past its last point, want within [1800, 2220]", gone)
	}
}

// Its channel not in effect - read back as applied again and again, inside its grace each period - a realtime period
// does not judge absence (016 B16 section 8): B gone through the span and well past it is not closed, the channel's
// first periods are not every series gone.
func TestARealtimeSeriesGoneWhileItsChannelIsPendingIsNotClosed(t *testing.T) {
	full, group, slot, fingerprintB := openRealtimeStaleClose(t)
	lastPoint := slot - 120
	full.reportOnly(realtimeHostA)
	for ; slot <= lastPoint+2400; slot += 60 {
		full.channelAppliedAt(true, full.clock.Load())
		full.readOpenAlerts()
		full.realtimeSlotPastTheClock(group, slot, 90)
	}
	if closedAt := full.staleClosedAt(fingerprintB); closedAt != 0 {
		t.Fatalf("B closed %d s past its last point while its channel was pending", closedAt-lastPoint)
	}
}

// A realtime Query Group's series written to end on no data (status_setter recovery-nodata), check_window 5 and a
// recovery window of 1 at one minute: B gone with its channel in effect ends (R + T + 1) = 7 periods past its last
// record, within a round of it, ended by no data. Its source is the table's topic, which no query probes
// (sourceliveness ReasonRealtime): the end is not held as a source unknown for want of a query. A, still crossing, is
// not ended.
func TestARealtimeSeriesWrittenToEndOnNoDataEndsOnceGone(t *testing.T) {
	full, group, slot, fingerprints := openRealtimeAbsence(t, "recovery-nodata")
	lastPoint := slot - 120
	full.reportOnly(realtimeHostA)
	endedAt := int64(0)
	for ; slot <= lastPoint+900 && endedAt == 0; slot += 60 {
		full.readOpenAlerts()
		full.realtimeSlotPastTheClock(group, slot, 90)
		endedAt = full.absentEndAt(fingerprints[realtimeHostB], string(contract.RecoveryEndedByNoData))
	}
	if endedAt == 0 {
		full.diagnose()
		full.diagnoseAbsence()
		t.Fatalf("B's alert was not ended by %d, %d s past its last point", slot, slot-lastPoint)
	}
	if gone := endedAt - lastPoint; gone < 420 || gone > 480 {
		t.Fatalf("B ended %d s past its last point, want within [420, 480]", gone)
	}
	if got := full.recoveriesOf(fingerprints[realtimeHostA]); len(got) != 0 {
		t.Fatalf("A, reporting over the threshold, was ended: %+v", got)
	}
}

// realtimeSlotPastTheClock is realtimeSlot for a group a series of which stopped reporting: the period source reads
// the drop as part of the stream stalled and defers the period to the clock (016 B13), so the Slot completes at the
// clock lag past the period, a minute later than one whose every series reports; it is tried from a step before then,
// as every try before it waits its second out for a period that cannot complete, to a minute past where realtimeSlot
// gives up.
func (full *realtimeSwitchFull) realtimeSlotPastTheClock(group execution.QueryGroupIdentity, slot int64, value float64) {
	full.t.Helper()
	lateness := int64(realtimeperiod.Lateness / time.Second)
	full.reader.Load().point(value, (slot-30)*1000)
	full.reader.Load().point(10, (slot+lateness+1)*1000)
	if due := slot + lateness + int64(realtimeperiod.ClockLag/time.Second) - 15; full.clock.Load() < due {
		full.clock.Store(due)
	}
	limit := slot + int64((realtimeperiod.Lateness+2*realtimeperiod.ClockLag)/time.Second)
	for at := full.clock.Load(); at < limit; at += 15 {
		full.clock.Store(at)
		full.slot()
		deadline := time.Now().Add(time.Second)
		for time.Now().Before(deadline) { // fixed-wait: a Slot dispatched commits on its own goroutine; one not done in this try is asked again on the case's clock, which the loop moves
			if full.completed(group, slot) {
				return
			}
			time.Sleep(20 * time.Millisecond) // fixed-wait: the poll interval of the try above
		}
	}
	full.diagnose()
	full.t.Fatalf("the in-process Slot at %d did not complete a clock lag past its fallback", slot)
}

// diagnoseAbsence logs what the rounds decided on the no-data end index, the index's keys and the record of open
// episodes' gate, for a close that did not come.
func (full *realtimeSwitchFull) diagnoseAbsence() {
	full.t.Helper()
	outcomes := map[string]int64{}
	full.linesMu.Lock()
	for _, line := range full.lines {
		if line.NoDataEnd != "" {
			outcomes[line.NoDataEnd] += line.Counts.Keys
		}
	}
	full.linesMu.Unlock()
	keys, err := full.redis.Keys(context.Background(), "*nodata-end*").Result()
	full.t.Logf("no-data end outcomes %v; index keys %v (%v)", outcomes, keys, err)
	for _, key := range keys {
		fields, err := full.redis.HGetAll(context.Background(), key).Result()
		full.t.Logf("index %s: %d fields (%v)", key, len(fields), err)
		for field, value := range fields {
			full.t.Logf("  %s = %.200s", field, value)
		}
	}
	families, err := full.metrics.Gatherer().Gather()
	for _, family := range families {
		if !strings.HasPrefix(family.GetName(), "alarmd_source_liveness_checks_total") {
			continue
		}
		for _, sample := range family.GetMetric() {
			labels := map[string]string{}
			for _, pair := range sample.GetLabel() {
				labels[pair.GetName()] = pair.GetValue()
			}
			full.t.Logf("source liveness checks %v = %v", labels, sample.GetCounter().GetValue())
		}
	}
	if err != nil {
		full.t.Logf("gather: %v", err)
	}
	if port, ok := full.worker.workerPorts.OpenAlerts.(*openAlertCopyPort); ok {
		full.t.Logf("open episodes gate %v", port.episodes.Stats())
	}
	episodes, err := full.redis.Keys(context.Background(), "*open-episode*").Result()
	full.t.Logf("open episode keys %v (%v)", episodes, err)
}
