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

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeinput"
)

// realtimeInputCollector reads the realtime input readers' counts at scrape time (realtimeinput.Counts.Snapshot);
// silent where the worker reads no realtime input.
type realtimeInputCollector struct {
	mu             sync.Mutex
	source         func() realtimeinput.CountsSnapshot
	messages       *prometheus.Desc
	decodeFailures *prometheus.Desc
	badPoints      *prometheus.Desc
	seeks          *prometheus.Desc
	closed         *prometheus.Desc
	lagMessages    *prometheus.Desc
	lagSeconds     *prometheus.Desc
}

// The results a realtime message comes to (alarmd_realtime_messages_total).
const (
	realtimeMessageDecoded      = "decoded"
	realtimeMessageDecodeFailed = "decode_failed"
)

func newRealtimeInputCollector() *realtimeInputCollector {
	descriptor := func(name, help string, labels ...string) *prometheus.Desc {
		return prometheus.NewDesc(prometheus.BuildFQName("", metricSubsystem, name), help, labels, nil)
	}
	return &realtimeInputCollector{
		messages: descriptor("realtime_messages_total",
			"Messages the realtime input readers read from their topics, by the decoder each was read by (016 section 5.6): "+
				"inner, an inner topic's, of either plugin source, or basereport, a host basic table's; and by what each came "+
				"to (016 section 8): decoded, or decode_failed - why is alarmd_realtime_decode_failures_total. Every cell "+
				"exists from the start on a worker reading realtime input.", "decoder", "result"),
		decodeFailures: descriptor("realtime_decode_failures_total",
			"Realtime messages that could not be decoded, by the decoder each was read by (inner or basereport, as in "+
				"alarmd_realtime_messages_total) and why (016 section 8): not_latin1_text, not_avro_container, "+
				"codec_unsupported, block_corrupt or schema_unsupported. No row of such a message is read; its partition reads "+
				"on.", "decoder", "reason"),
		badPoints: descriptor("realtime_bad_points_total",
			"Rows of realtime messages that project to no point, by why (016 section 8, realtimeinput.BadPointReasons): the "+
				"row read lacks what a point needs, or carries it malformed; a flat plugin row without group_info, which the "+
				"aggregation link does not write either, is group_info_empty.", "reason"),
		seeks: descriptor("realtime_seeks_total",
			"Partitions of realtime topics placed by time, by how each was (016 section 8): at_time, past_retention (the "+
				"topic no longer holds the time: what it does not hold is a coverage gap of the groups reading it), past_end or "+
				"failed (placed again at the next refresh).", "result"),
		closed: descriptor("realtime_partitions_closed_total",
			"Partitions of realtime topics the Kafka client stopped reading by itself, by why "+
				"(realtimeinput.PartitionClosedReasons): each is placed again at the next refresh, from the latest event time "+
				"it read.", "reason"),
		lagMessages: descriptor("realtime_consumer_lag_messages",
			"The most messages any partition this worker's realtime readers read is behind its high watermark, as the "+
				"scrape reads it (016 section 8): 0 when every one is caught up. Which partitions are furthest behind is "+
				"in fleet.get."),
		lagSeconds: descriptor("realtime_consumer_lag_seconds",
			"How old what this worker's realtime readers read is, at most over their partitions behind, as the scrape "+
				"reads it (016 section 8): now less the Kafka timestamp of the last message a partition behind read - "+
				"until one is, the time it was placed by - and 0 for one caught up, however quiet its topic. Past "+
				"ClockLag (60 s), every period closes by the clock and is read PARTIAL; what the upstream takes before "+
				"Kafka is not in it, and reads in period_closes_total{by=\"clock\"}."),
	}
}

// SetRealtimeInputSource binds the realtime input families to the readers' counts. Safe before or after
// registration; a nil recorder is a no-op.
func (r *Recorder) SetRealtimeInputSource(source func() realtimeinput.CountsSnapshot) {
	if r == nil || r.phaseTwo.realtimeInput == nil {
		return
	}
	r.phaseTwo.realtimeInput.mu.Lock()
	r.phaseTwo.realtimeInput.source = source
	r.phaseTwo.realtimeInput.mu.Unlock()
}

func (c *realtimeInputCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.messages
	ch <- c.decodeFailures
	ch <- c.badPoints
	ch <- c.seeks
	ch <- c.closed
	ch <- c.lagMessages
	ch <- c.lagSeconds
}

func (c *realtimeInputCollector) Collect(ch chan<- prometheus.Metric) {
	c.mu.Lock()
	source := c.source
	c.mu.Unlock()
	if source == nil {
		return
	}
	counts := source()
	for _, decoder := range realtimeinput.DecoderNames() {
		var failed uint64
		for _, reason := range realtimeinput.DecodeFailureReasons() {
			failed += counts.Failed[decoder][reason]
			ch <- prometheus.MustNewConstMetric(c.decodeFailures, prometheus.CounterValue, float64(counts.Failed[decoder][reason]),
				decoder, reason)
		}
		ch <- prometheus.MustNewConstMetric(c.messages, prometheus.CounterValue, float64(counts.Decoded[decoder]), decoder,
			realtimeMessageDecoded)
		ch <- prometheus.MustNewConstMetric(c.messages, prometheus.CounterValue, float64(failed), decoder, realtimeMessageDecodeFailed)
	}
	for _, reason := range realtimeinput.BadPointReasons() {
		ch <- prometheus.MustNewConstMetric(c.badPoints, prometheus.CounterValue, float64(counts.BadPoints[reason]), reason)
	}
	for _, result := range realtimeinput.SeekResults() {
		ch <- prometheus.MustNewConstMetric(c.seeks, prometheus.CounterValue, float64(counts.Seeks[result]), result)
	}
	for _, reason := range realtimeinput.PartitionClosedReasons() {
		ch <- prometheus.MustNewConstMetric(c.closed, prometheus.CounterValue, float64(counts.Closed[reason]), reason)
	}
	ch <- prometheus.MustNewConstMetric(c.lagMessages, prometheus.GaugeValue, float64(counts.LagMessages))
	ch <- prometheus.MustNewConstMetric(c.lagSeconds, prometheus.GaugeValue, counts.LagSeconds)
}
