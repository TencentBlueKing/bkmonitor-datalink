// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package metric

import (
	"sync"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/activecopy"
)

// activeCopyCollector reads alarmd's own copy of the link's active alerts
// (activecopy) at scrape time: every cell is a count or a size the copy
// keeps, pre-created so a zero reads as "never happened".
type activeCopyCollector struct {
	mu          sync.Mutex
	source      func() activecopy.Stats
	lookups     *prometheus.Desc
	passes      *prometheus.Desc
	entries     *prometheus.Desc
	unsupported *prometheus.Desc
	forgotten   *prometheus.Desc
	held        *prometheus.Desc
	heldOldest  *prometheus.Desc
	// gate is what the recovery gate answers from (SetRecoveryGate), and
	// gateDesc its gauge: read whether or not there is a copy.
	gate     string
	gateDesc *prometheus.Desc
	// own is the record the gate answers from without a copy, nil beside one.
	own       func() activecopy.OwnStats
	ownTotal  *prometheus.Desc
	ownAlerts *prometheus.Desc
}

func newActiveCopyCollector() *activeCopyCollector {
	descriptor := func(name, help string, labels ...string) *prometheus.Desc {
		return prometheus.NewDesc(prometheus.BuildFQName("", metricSubsystem, name), help, labels, nil)
	}
	return &activeCopyCollector{
		lookups: descriptor("active_copy_lookup_total",
			"The recovery gate's and the no-data end's lookups by how the copy answered: own_sent (this process's "+
				"acknowledged ABNORMAL, within 24 hours or 4 of the strategy's periods), search_hit (an active alert the link's search found, within 96 hours; "+
				"past 5 minutes the question it answers has the link asked again), recorded (open by alarmd's own record when "+
				"this process first evaluated its strategy, until the link answers), search_miss (two misses at least 2 "+
				"minutes apart, within an hour or 4 of the strategy's periods), young_miss (one run of misses "+
				"shorter than that: held, not judged), unknown (no current word: queued for the next pass, held "+
				"meanwhile), full (unknown and not queued, the copy at its bound), link_unsupported (unknown while the "+
				"link answers it cannot search: queued for the retry, held meanwhile).", "answer"),
		passes: descriptor("active_copy_pass_total",
			"The refresh passes' requests and results: request (a search of at most 500 fingerprints, tenant + "+
				"event source + status active, across strategies), link_busy (429: the pass stopped, the "+
				"fingerprints stay queued and held), link_unsupported (501/404/405: the pass stopped, asked again after 1 "+
				"minute doubling to 10 while it lasts; warned once an episode), fingerprint_refused (a queued "+
				"fingerprint that is not native, taken out of its batch unasked; per fingerprint), link_refused (401/403: the credential was refused; the pass "+
				"stopped, the fingerprints stay queued and held; warned once an episode), read_failed (any other failure: held), hit and miss (fingerprints answered), foreign_item "+
				"(an item that is not an active alert of a queued fingerprint, this source and its strategy), "+
				"dropped (forgotten when a strategy came back after 10 minutes untracked, or four of its periods when that is longer).", "outcome"),
		entries: descriptor("active_copy_entries",
			"What the copy holds: known (fingerprints with a word) and queued (waiting for a pass).", "kind"),
		unsupported: descriptor("active_copy_link_unsupported",
			"1 while the link answers that it cannot search (501, 404 or 405), until a search is answered again."),
		forgotten: descriptor("active_copy_misses_forgotten_total",
			"Misses the copy let go of, judged or young, for the strategies of a Query Group this process let go of "+
				"(moved away or declined): given back after another owner held it, an alert that owner opened is asked "+
				"of the link again rather than read as missed for up to an hour."),
		held: descriptor("active_copy_recoveries_held",
			"RECOVERYs the gate holds now for want of the link's answer, by how far they are: first_round (held once, "+
				"as the gate means to), unanswered (held two rounds or more, the link not having answered) and "+
				"link_active (held two rounds or more although the link's search found the alert active: an alert that "+
				"should have recovered). Which strategies, since when: the replica's active_copy.recoveries_held facts "+
				"and the recoveries_held log line.", "state"),
		heldOldest: descriptor("active_copy_recovery_held_oldest_seconds",
			"How long the longest of the RECOVERYs held two rounds or more has been held; 0 when there is none."),
		gateDesc: descriptor("recovery_gate_source",
			"1 for what this process's recovery gate and no-data end answer from, 0 for the other, from startup: own (the "+
				"record of the alerts alarmd opened, kept in the runtime Redis, where phase_two.linkd is not configured: "+
				"open_alert_record_total) or copy (alarmd's copy of the link's active alerts). "+
				"The gate acts on the Plans that publish the standard protocol only: a Plan on the compatibility protocol "+
				"builds no RECOVERY envelope and never asks it, counted as trigger_open_alert_gate_total{outcome=\"protocol_not_gated\"}.",
			"source"),
		ownTotal: descriptor("open_alert_record_total",
			"The record of the alerts alarmd opened, which the recovery gate answers from where phase_two.linkd is not "+
				"configured (recovery_gate_source{source=\"own\"}), by what became of it. Per alert: written (its entry "+
				"written or removed in the runtime Redis), write_failed (it did not land: written again at the strategy's "+
				"next Slot, the events sent all the same), given_up (still unwritten when its Query Group left this process: "+
				"the next owner does not know the alert, or knows one too many), passed_unknown (a RECOVERY sent once for its "+
				"series in the first day of a strategy's record, which cannot say whether an alert was open before it: an "+
				"orphan at the consumer unless one was), expired (removed after 30 days without an ABNORMAL), evicted (let go "+
				"of in this process at its bound of 1,048,576 alerts). Per read of a strategy's record, before its first Slot "+
				"here and once a day: loaded; absent (there was none: its first day begins); read_failed (the RECOVERYs of "+
				"alerts this process does not know are held until it reads, tried again at the next Slot). Every result "+
				"has a series at startup where the gate answers from own, and none where it does not.", "result"),
		ownAlerts: descriptor("open_alert_record_alerts",
			"The alerts of that record in this process: known (open), and unwritten (changed here and not yet in the "+
				"runtime Redis: lost if the process is killed now).", "kind"),
	}
}

// SetOwnOpenAlertsSource binds the collector to the record the gate answers
// from without a copy. A nil recorder is a no-op.
func (r *Recorder) SetOwnOpenAlertsSource(source func() activecopy.OwnStats) {
	if r == nil || r.phaseTwo.activeCopy == nil {
		return
	}
	r.phaseTwo.activeCopy.mu.Lock()
	r.phaseTwo.activeCopy.own = source
	r.phaseTwo.activeCopy.mu.Unlock()
}

// SetRecoveryGate says what the recovery gate answers from (activecopy.Gates).
// A nil recorder is a no-op.
func (r *Recorder) SetRecoveryGate(gate string) {
	if r == nil || r.phaseTwo.activeCopy == nil {
		return
	}
	r.phaseTwo.activeCopy.mu.Lock()
	r.phaseTwo.activeCopy.gate = gate
	r.phaseTwo.activeCopy.mu.Unlock()
}

// SetActiveCopySource binds the collector to the copy. Safe before or
// after registration; a nil recorder is a no-op.
func (r *Recorder) SetActiveCopySource(source func() activecopy.Stats) {
	if r == nil || r.phaseTwo.activeCopy == nil {
		return
	}
	r.phaseTwo.activeCopy.mu.Lock()
	r.phaseTwo.activeCopy.source = source
	r.phaseTwo.activeCopy.mu.Unlock()
}

func (c *activeCopyCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.lookups
	ch <- c.passes
	ch <- c.entries
	ch <- c.unsupported
	ch <- c.forgotten
	ch <- c.held
	ch <- c.heldOldest
	ch <- c.gateDesc
	ch <- c.ownTotal
	ch <- c.ownAlerts
}

func (c *activeCopyCollector) Collect(ch chan<- prometheus.Metric) {
	c.mu.Lock()
	source, gate, own := c.source, c.gate, c.own
	c.mu.Unlock()
	if own != nil {
		stats := own()
		for _, outcome := range activecopy.OwnOutcomes {
			ch <- prometheus.MustNewConstMetric(c.ownTotal, prometheus.CounterValue, float64(stats.Outcomes[outcome]), outcome)
		}
		ch <- prometheus.MustNewConstMetric(c.ownAlerts, prometheus.GaugeValue, float64(stats.Known), "known")
		ch <- prometheus.MustNewConstMetric(c.ownAlerts, prometheus.GaugeValue, float64(stats.Unwritten), "unwritten")
	}
	if gate != "" {
		for _, each := range activecopy.Gates {
			value := 0.0
			if each == gate {
				value = 1
			}
			ch <- prometheus.MustNewConstMetric(c.gateDesc, prometheus.GaugeValue, value, each)
		}
	}
	if source == nil {
		return
	}
	stats := source()
	for _, answer := range activecopy.Answers {
		ch <- prometheus.MustNewConstMetric(c.lookups, prometheus.CounterValue, float64(stats.Answers[answer]), string(answer))
	}
	for _, outcome := range activecopy.Outcomes {
		ch <- prometheus.MustNewConstMetric(c.passes, prometheus.CounterValue, float64(stats.Outcomes[outcome]), outcome)
	}
	ch <- prometheus.MustNewConstMetric(c.entries, prometheus.GaugeValue, float64(stats.Known), "known")
	ch <- prometheus.MustNewConstMetric(c.entries, prometheus.GaugeValue, float64(stats.Queued), "queued")
	unsupported := 0.0
	if stats.Unsupported {
		unsupported = 1
	}
	ch <- prometheus.MustNewConstMetric(c.unsupported, prometheus.GaugeValue, unsupported)
	ch <- prometheus.MustNewConstMetric(c.forgotten, prometheus.CounterValue, float64(stats.MissesForgotten))
	for state, held := range map[string]int{"first_round": stats.Held.Held - stats.Held.Again,
		"unanswered": stats.Held.Again - stats.Held.AgainOpen, "link_active": stats.Held.AgainOpen} {
		ch <- prometheus.MustNewConstMetric(c.held, prometheus.GaugeValue, float64(held), state)
	}
	ch <- prometheus.MustNewConstMetric(c.heldOldest, prometheus.GaugeValue, stats.Held.AgainOldest.Seconds())
}
