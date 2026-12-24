// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package es

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"

	cfg "github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/config"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/internal/clustermetrics"
)

type testCollector func(chan<- prometheus.Metric)

func (c testCollector) Describe(chan<- *prometheus.Desc) {}

func (c testCollector) Collect(ch chan<- prometheus.Metric) { c(ch) }

func setReportServer(t *testing.T, handler http.HandlerFunc) {
	t.Helper()
	server := httptest.NewServer(handler)
	oldURL := cfg.ESClusterMetricReportUrl
	cfg.ESClusterMetricReportUrl = server.URL
	t.Cleanup(func() {
		server.Close()
		cfg.ESClusterMetricReportUrl = oldURL
	})
}

func TestReportCollectorBatches(t *testing.T) {
	var mu sync.Mutex
	var reports []clustermetrics.CustomReportData
	setReportServer(t, func(w http.ResponseWriter, req *http.Request) {
		var report clustermetrics.CustomReportData
		if err := json.NewDecoder(req.Body).Decode(&report); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mu.Lock()
		reports = append(reports, report)
		mu.Unlock()
	})

	index := prometheus.NewDesc("index_size", "Index size", []string{"index"}, nil)
	node := prometheus.NewDesc("node_requests", "Node requests", []string{"node"}, nil)
	var collects atomic.Int32
	collector := testCollector(func(ch chan<- prometheus.Metric) {
		collects.Add(1)
		for i := range metricBatchSize {
			name := "v2_space_7_logs_" + strconv.Itoa(i) + "_0"
			ch <- prometheus.MustNewConstMetric(index, prometheus.GaugeValue, float64(i), name)
		}
		ch <- prometheus.MustNewConstMetric(node, prometheus.CounterValue, 42, "node-a")
	})

	dimensions := map[string]any{"bk_tenant_id": "test", "cluster_id": "1"}
	count, err := reportCollector(collector, dimensions, 123)
	require.NoError(t, err)
	require.Equal(t, metricBatchSize+1, count)
	require.Equal(t, int32(1), collects.Load())

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, reports, 2)
	require.Len(t, reports[0].Data, metricBatchSize)
	seen := make(map[string]float64)
	for _, row := range reports[0].Data {
		require.Equal(t, int64(123), row.Timestamp)
		require.Equal(t, "test", row.Dimension["bk_tenant_id"])
		require.Equal(t, "-7", row.Dimension["target_biz_id"])
		require.Equal(t, "space_7_logs", row.Dimension["table_id"])
		require.Len(t, row.Metrics, 1)
		require.Contains(t, row.Metrics, "index_size")
		seen[row.Dimension["index"].(string)] = row.Metrics["index_size"]
	}
	require.Len(t, seen, metricBatchSize)
	for i := range metricBatchSize {
		v, ok := seen["v2_space_7_logs_"+strconv.Itoa(i)+"_0"]
		require.True(t, ok)
		require.Equal(t, float64(i), v)
	}

	// 第二批复用第一行，不能带上前一批的指标名和索引维度。
	require.Len(t, reports[1].Data, 1)
	row := reports[1].Data[0]
	require.Equal(t, int64(123), row.Timestamp)
	require.Equal(t, map[string]float64{"node_requests": 42}, row.Metrics)
	require.Equal(t, map[string]any{"bk_tenant_id": "test", "cluster_id": "1", "node": "node-a"}, row.Dimension)
}

func TestReportCollectorNoEmptyBatch(t *testing.T) {
	var calls atomic.Int32
	setReportServer(t, func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusNoContent)
	})

	desc := prometheus.NewDesc("index_size", "Index size", []string{"index"}, nil)
	for _, size := range []int{0, metricBatchSize} {
		collector := testCollector(func(ch chan<- prometheus.Metric) {
			for i := range size {
				ch <- prometheus.MustNewConstMetric(desc, prometheus.GaugeValue, 1, strconv.Itoa(i))
			}
		})
		count, err := reportCollector(collector, nil, 123)
		require.NoError(t, err)
		require.Equal(t, size, count)
		require.Equal(t, int32(size/metricBatchSize), calls.Load())
	}
}

func TestReportCollectorDrainsOnError(t *testing.T) {
	var calls atomic.Int32
	setReportServer(t, func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	})

	done := make(chan struct{})
	desc := prometheus.NewDesc("index_size", "Index size", []string{"index"}, nil)
	collector := testCollector(func(ch chan<- prometheus.Metric) {
		defer close(done)
		for i := range 2 * metricBatchSize {
			ch <- prometheus.MustNewConstMetric(desc, prometheus.GaugeValue, 1, strconv.Itoa(i))
		}
	})

	count, err := reportCollector(collector, nil, 123)
	require.ErrorContains(t, err, "503")
	require.Zero(t, count)
	require.Equal(t, int32(1), calls.Load())
	select {
	case <-done:
	default:
		t.Fatal("collector still running after failed report")
	}
}
