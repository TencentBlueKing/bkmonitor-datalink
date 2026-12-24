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

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimecrosscheck"
)

// realtimeCrosscheckCollector reads the realtime crosscheck's counts at
// scrape time (realtimecrosscheck.Crosscheck.Counts); silent where no
// worker reads realtime input.
type realtimeCrosscheckCollector struct {
	mu          sync.Mutex
	source      func() realtimecrosscheck.Counts
	crosschecks *prometheus.Desc
	reasks      *prometheus.Desc
	phaseReads  *prometheus.Desc
}

func newRealtimeCrosscheckCollector() *realtimeCrosscheckCollector {
	descriptor := func(name, help string, labels ...string) *prometheus.Desc {
		return prometheus.NewDesc(prometheus.BuildFQName("", metricSubsystem, name), help, labels, nil)
	}
	return &realtimeCrosscheckCollector{
		crosschecks: descriptor("realtime_crosschecks_total",
			"Questions the realtime period source asked the aggregation link, by what made the channel not healthy and what "+
				"came back: trigger phase_not_ok (the table's channel record says a phase other than Ok) or topic_silent (every "+
				"partition of the topic, read up to date, quiet past the clock's lag), phase_not_ok when both hold; result "+
				"vm_present (the group's metrics had points in the period's own minute: the period is read PARTIAL), vm_absent "+
				"(none: judged as usual, no data among it), failed (no answer: read PARTIAL) or deferred (none on the first "+
				"question, before the period's closing by the clock: asked again then, as the link may not have written the "+
				"minute yet). Each question is counted once, the second one too. A healthy channel asks nothing, so every cell "+
				"stays at zero while the channels are healthy. Every cell exists from the start on a worker reading realtime "+
				"input.", "trigger", "result"),
		reasks: descriptor("realtime_crosscheck_reasks_total",
			"Questions asked again at a period's closing by the clock, after the first found no point in the period's own "+
				"minute, by what came back: vm_present (the link had written the minute late: the period is read PARTIAL), "+
				"vm_absent (still none: judged as usual, the period closing 60 s later), failed, or healthy (the channel "+
				"healthy by then: judged as usual, the link not asked). Every period deferred is counted here once it is "+
				"asked again. Every cell exists from the start on a worker reading realtime input.", "result"),
		phaseReads: descriptor("realtime_channel_phase_reads_total",
			"Reads of a realtime table's channel phase as a period closes, by how they went: read, absent (no record for "+
				"the table) or failed (the record could not be read). A phase not read is not taken for one other than Ok: the "+
				"channel is then judged by its topic alone. Every cell exists from the start on a worker reading realtime "+
				"input.", "result"),
	}
}

// SetRealtimeCrosscheckSource binds the realtime crosscheck families to the
// crosscheck's counts. Safe before or after registration; a nil recorder is
// a no-op.
func (r *Recorder) SetRealtimeCrosscheckSource(source func() realtimecrosscheck.Counts) {
	if r == nil || r.phaseTwo.realtimeCrosscheck == nil {
		return
	}
	r.phaseTwo.realtimeCrosscheck.mu.Lock()
	r.phaseTwo.realtimeCrosscheck.source = source
	r.phaseTwo.realtimeCrosscheck.mu.Unlock()
}

func (c *realtimeCrosscheckCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.crosschecks
	ch <- c.reasks
	ch <- c.phaseReads
}

func (c *realtimeCrosscheckCollector) Collect(ch chan<- prometheus.Metric) {
	c.mu.Lock()
	source := c.source
	c.mu.Unlock()
	if source == nil {
		return
	}
	counts := source()
	for _, trigger := range realtimecrosscheck.Triggers() {
		for _, result := range realtimecrosscheck.Results() {
			count := counts.Crosschecks[realtimecrosscheck.Count{Trigger: trigger, Result: result}]
			ch <- prometheus.MustNewConstMetric(c.crosschecks, prometheus.CounterValue, float64(count), trigger, result)
		}
	}
	for _, result := range realtimecrosscheck.ReaskResults() {
		ch <- prometheus.MustNewConstMetric(c.reasks, prometheus.CounterValue, float64(counts.Reasks[result]), result)
	}
	for _, read := range realtimecrosscheck.PhaseReads() {
		ch <- prometheus.MustNewConstMetric(c.phaseReads, prometheus.CounterValue, float64(counts.PhaseReads[read]), read)
	}
}
