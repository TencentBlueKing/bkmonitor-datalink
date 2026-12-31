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
	"strconv"
	"sync"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/fleet"
)

// slotDivertingCollector reads at scrape time how many Query Groups keep being diverted
// (fleet.Tracker.SlotsDiverting).
type slotDivertingCollector struct {
	mu     sync.Mutex
	source func() int
	groups *prometheus.Desc
}

func newSlotDivertingCollector() *slotDivertingCollector {
	return &slotDivertingCollector{
		groups: prometheus.NewDesc(prometheus.BuildFQName("", metricSubsystem, "slot_diverting_query_groups"),
			"Query Groups this replica holds that had "+strconv.Itoa(fleet.SlotDivertingRounds)+" rounds or more sent to replay "+
				"for their lateness (slot_diversions_total, readiness_late) since the last round read in its own time. A round "+
				"past its deadline replayed as backlog, or given up, is neither: the slowest Query Groups have them between "+
				"their diversions and stay counted. Each replica counts only its own: the deployment's is the sum. "+
				"slot_diversions_total adds up Slots and cannot tell a few Query Groups diverted every round from many "+
				"diverted once; this can: its rate high and this near zero is rounds late here and there, this high is queries "+
				"that stay too slow for their rounds. Which they are is on the slot_diverted line, one a Query Group an hour.", nil, nil),
	}
}

// SetSlotDivertingSource binds the gauge to the tracker's count.
func (r *Recorder) SetSlotDivertingSource(source func() int) {
	if r == nil || r.phaseTwo.slotDiverting == nil {
		return
	}
	r.phaseTwo.slotDiverting.mu.Lock()
	r.phaseTwo.slotDiverting.source = source
	r.phaseTwo.slotDiverting.mu.Unlock()
}

func (c *slotDivertingCollector) Describe(ch chan<- *prometheus.Desc) { ch <- c.groups }

func (c *slotDivertingCollector) Collect(ch chan<- prometheus.Metric) {
	c.mu.Lock()
	source := c.source
	c.mu.Unlock()
	groups := 0
	if source != nil {
		groups = source()
	}
	ch <- prometheus.MustNewConstMetric(c.groups, prometheus.GaugeValue, float64(groups))
}
