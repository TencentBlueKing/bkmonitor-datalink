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
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/fleet"
)

// outputUnwrittenCollector reads at scrape time what the replica decided and
// cannot write (fleet.Tracker.OutputUnwritten).
type outputUnwrittenCollector struct {
	mu        sync.Mutex
	unwritten func() []fleet.OutputUnwrittenFacts
	now       func() time.Time

	seconds *prometheus.Desc
}

func newOutputUnwrittenCollector() *outputUnwrittenCollector {
	return &outputUnwrittenCollector{seconds: prometheus.NewDesc(prometheus.BuildFQName("", metricSubsystem, "output_unwritten_seconds"),
		"How long this replica has had alert events it cannot write, by the latest failure's cause; 0 when it has none. ack_unknown: a "+
			"broker was asked and did not say it took them, one down among them, so some may have arrived; broker_refused: it "+
			"answered no, an account without the right to the topic; broker_too_old: no broker protocol for the standard event; "+
			"snapshot_store: the Redis the compatible event needs; sink_not_open: no broker reached yet; unknown: none of these, a "+
			"batch put off because the lease had too little left among them. An event refused for what is in it is counted by "+
			"output_events_rejected_total instead. Alert on this above 180, from another monitoring system: alarmd's own alert about it "+
			"would not be written either. It stays up while an object goes on without events and nobody's are written, since nothing says "+
			"the output is back. What became of the rounds whose events were not written is in missed_rounds_total: judged again once the "+
			"output is back, or not and why. An account refused holds back one topic and not the output, and its rounds are not "+
			"asked for again: given up, they are in replay_expired_total alone. Nor are the events brokers too old for them refuse, "+
			"which are lost with their round completed.",
		[]string{"cause"}, nil)}
}

// SetOutputUnwrittenSource binds the collector to the tracker's account.
func (r *Recorder) SetOutputUnwrittenSource(unwritten func() []fleet.OutputUnwrittenFacts, now func() time.Time) {
	if r == nil || r.phaseTwo.outputUnwritten == nil {
		return
	}
	collector := r.phaseTwo.outputUnwritten
	collector.mu.Lock()
	defer collector.mu.Unlock()
	collector.unwritten, collector.now = unwritten, now
}

func (c *outputUnwrittenCollector) Describe(ch chan<- *prometheus.Desc) { ch <- c.seconds }

func (c *outputUnwrittenCollector) Collect(ch chan<- prometheus.Metric) {
	c.mu.Lock()
	unwritten, now := c.unwritten, c.now
	c.mu.Unlock()
	seconds := map[string]float64{}
	if unwritten != nil && now != nil {
		for _, facts := range unwritten() {
			seconds[facts.Cause] = max(now().Sub(facts.Since).Seconds(), 0)
		}
	}
	for _, cause := range fleet.OutputUnwrittenCauses {
		ch <- prometheus.MustNewConstMetric(c.seconds, prometheus.GaugeValue, seconds[cause], cause)
	}
}
