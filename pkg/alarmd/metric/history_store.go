// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2025 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package metric

import (
	"sync"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/historystore"
)

// HistoryStoreReading is what this process's history store has done (017).
type HistoryStoreReading struct {
	Settled, Points    map[string]uint64
	Rechecked, Doubted map[string]uint64
	Queries            int
}

// historyStoreCollector reads the history store at scrape time. Every series
// is written, zero before the store is bound.
type historyStoreCollector struct {
	mu        sync.Mutex
	source    func() HistoryStoreReading
	settled   *prometheus.Desc
	points    *prometheus.Desc
	rechecked *prometheus.Desc
	doubted   *prometheus.Desc
	queries   *prometheus.Desc
}

func newHistoryStoreCollector() *historyStoreCollector {
	name := func(suffix string) string { return prometheus.BuildFQName("", metricSubsystem, suffix) }
	return &historyStoreCollector{
		settled: prometheus.NewDesc(name("history_store_settled_total"),
			"Windows of queries whose storage refuses to read their history back, by what became of them ten minutes "+
				"after they ended (017): ok, read again and their points kept; backfilled, the same for a window from "+
				"before this process had the query; held, such a window whose points were kept already; refused, the "+
				"storage refused this read too; failed, no answer in the ten minutes more it was tried again each minute; "+
				"partial, a part of one; unreadable, one with a point outside the window's times or a value that is no "+
				"number; late, not read, the group's data last arriving later than that; arrival_unmeasured, not read, "+
				"nobody having measured when it arrives; missed, no query permit free before the storage would refuse "+
				"it; over_budget, read and not kept, the runtime Redis having no room for a query none of whose points "+
				"was; over_budget_stopped, the same of one whose points were kept before: those until there is room, "+
				"asked for every hour, are a hole; not_stored, read and the write failed, each time in those ten minutes more.", []string{"outcome"}, nil),
		points: prometheus.NewDesc(name("history_store_points_total"),
			"Points the comparisons of a refused history read were for, by what the store held (017): served, held "+
				"and, where every one of the read's was, judged with; "+
				"warming, from before the query was first settled; missing, later than that and not held; corrupt, "+
				"held and not whole; store_failed, the store not read; no_room, the Slot having no memory for "+
				"them beside its own reads; unused, held for a round that was given up or out of time; "+
				"sliced, asked for by a slice of its query group, which the store does not answer; recent, of a read "+
				"that reaches up to the ten minutes not settled yet, which it does not answer either; coarse, of a query "+
				"whose points are over seven minutes apart or its Slots over ten, whose windows are not settled: data "+
				"held up could be let go between two of them, seen by neither. A read is answered only with every one of "+
				"its points served.",
			[]string{"outcome"}, nil),
		rechecked: prometheus.NewDesc(name("history_store_rechecked_total"),
			"Settled windows by what a second read, eighteen minutes after they ended, found (017): same, the points "+
				"already kept; corrected, others, kept instead; released, the same and windows before it found held up "+
				"with it, taken back (history_store_doubted_total); refused, failed, partial, unreadable, missed and "+
				"not_stored, no second read or not kept, as in history_store_settled_total, the first standing; "+
				"over_budget, others the runtime Redis has no room for, the first taken out.", []string{"outcome"}, nil),
		doubted: prometheus.NewDesc(name("history_store_doubted_total"),
			"What was taken back of the points before a window whose data came between its two reads, theirs having "+
				"come while it was held up (017): points, whole ones, each then missing; values, those of the series held "+
				"up when they are fewer than half, each then a null no comparison is made with - never of an item with "+
				"logs or events, which would take the null for zero.", []string{"what"}, nil),
		queries: prometheus.NewDesc(name("history_store_queries"),
			"Queries whose history this process has seen refused within two hours, and whose windows it settles (017).", nil, nil),
	}
}

// SetHistoryStoreSource binds the collector to the process's history store.
func (r *Recorder) SetHistoryStoreSource(source func() HistoryStoreReading) {
	if r == nil || r.phaseTwo.historyStore == nil {
		return
	}
	r.phaseTwo.historyStore.mu.Lock()
	r.phaseTwo.historyStore.source = source
	r.phaseTwo.historyStore.mu.Unlock()
}

func (c *historyStoreCollector) Describe(ch chan<- *prometheus.Desc) {
	for _, desc := range []*prometheus.Desc{c.settled, c.points, c.rechecked, c.doubted, c.queries} {
		ch <- desc
	}
}

func (c *historyStoreCollector) Collect(ch chan<- prometheus.Metric) {
	c.mu.Lock()
	source := c.source
	c.mu.Unlock()
	reading := HistoryStoreReading{}
	if source != nil {
		reading = source()
	}
	for _, outcome := range historystore.SettleOutcomes {
		ch <- prometheus.MustNewConstMetric(c.settled, prometheus.CounterValue, float64(reading.Settled[outcome]), outcome)
	}
	for _, outcome := range historystore.PointOutcomes {
		ch <- prometheus.MustNewConstMetric(c.points, prometheus.CounterValue, float64(reading.Points[outcome]), outcome)
	}
	for _, outcome := range historystore.RecheckOutcomes {
		ch <- prometheus.MustNewConstMetric(c.rechecked, prometheus.CounterValue, float64(reading.Rechecked[outcome]), outcome)
	}
	for _, what := range historystore.Doubts {
		ch <- prometheus.MustNewConstMetric(c.doubted, prometheus.CounterValue, float64(reading.Doubted[what]), what)
	}
	ch <- prometheus.MustNewConstMetric(c.queries, prometheus.GaugeValue, float64(reading.Queries))
}
