// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package storage

import (
	"context"
	"math"
	"sort"
	"sync"
	"time"

	"github.com/prometheus/prometheus/prompb"
	"go.uber.org/zap"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/internal/apm/pre_calculate/core"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/metrics"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/utils/remote"
	monitorLogger "github.com/TencentBlueKing/bkmonitor-datalink/pkg/utils/logger"
)

const (
	PromRelationMetric = iota
	PromFlowMetric
)

type PrometheusStorageData struct {
	AppKey core.AppKey
	Kind   int
	// Kind -> Relation Value -> []string
	// Kind -> Flow Value -> map[string]FlowMetricRecordStats
	Value any
}

type MetricConfigOption func(options *MetricConfigOptions)

type MetricConfigOptions struct {
	relationMetricMemDuration time.Duration
	relationMetricInterval    time.Duration
	flowMetricMemDuration     time.Duration
	flowMetricBuckets         []float64
}

// MetricRelationMemDuration how long a relation is kept after it was last observed.
func MetricRelationMemDuration(m time.Duration) MetricConfigOption {
	return func(options *MetricConfigOptions) {
		options.relationMetricMemDuration = m
	}
}

// MetricRelationInterval how often the alive relations are written.
func MetricRelationInterval(m time.Duration) MetricConfigOption {
	return func(options *MetricConfigOptions) {
		options.relationMetricInterval = m
	}
}

func MetricFlowMemDuration(m time.Duration) MetricConfigOption {
	return func(options *MetricConfigOptions) {
		options.flowMetricMemDuration = m
	}
}

func MetricFlowBuckets(b []float64) MetricConfigOption {
	return func(options *MetricConfigOptions) {
		sort.Float64s(b)
		res := make([]float64, 0, len(b)+1)
		for i := 0; i < len(b); i++ {
			res = append(res, b[i]*1e6)
		}
		res = append(res, math.MaxFloat64)
		options.flowMetricBuckets = res
	}
}

// metricsWriter writes collected metrics to the remote storage.
type metricsWriter interface {
	WriteBatch(ctx context.Context, token string, writeReq prompb.WriteRequest) error
}

type MetricDimensionsHandler struct {
	dataId string

	ctx       context.Context
	closeOnce sync.Once

	relationMetricDimensions *relationMetricsCollector
	flowMetricCollector      *flowMetricsCollector

	promClient metricsWriter
	logger     monitorLogger.Logger
}

// Add hands the data to its collector. Collectors guard their own state,
// so Add never waits for a remote write.
func (m *MetricDimensionsHandler) Add(data PrometheusStorageData) {
	switch data.Kind {
	case PromRelationMetric:
		m.relationMetricDimensions.Observe(data.Value)
	case PromFlowMetric:
		m.flowMetricCollector.Observe(data.Value)
	default:
		m.logger.Warnf("[MetricDimensionHandler] receive not support kind: %d", data.Kind)
	}
}

// cleanUpAndReport collects c and writes the result. The remote write holds no lock that Add needs.
func (m *MetricDimensionsHandler) cleanUpAndReport(c MetricCollector) {
	writeReq := c.Collect()
	metrics.RecordApmPreCalcOperateStorageCount(m.dataId, metrics.StoragePrometheus, metrics.OperateSave)
	metrics.RecordApmPreCalcSaveStorageTotal(m.dataId, metrics.StoragePrometheus, len(writeReq.Timeseries))
	if err := m.promClient.WriteBatch(context.Background(), "", writeReq); err != nil {
		metrics.RecordApmPreCalcOperateStorageFailedTotal(m.dataId, metrics.SavePrometheusFailed)
		m.logger.Errorf("[TraceMetricsReport] DataId: %s report to prometheus failed, error: %s", m.dataId, err)
	}
}

func (m *MetricDimensionsHandler) LoopCollect(c MetricCollector) {
	ticker := time.NewTicker(c.Interval())
	m.logger.Infof("[MetricReport] start loop, listen for metrics, interval: %s, ttl: %s", c.Interval(), c.Ttl())

	for {
		select {
		case <-ticker.C:
			m.cleanUpAndReport(c)
		case <-m.ctx.Done():
			ticker.Stop()
			m.logger.Infof("[MetricReport] stop report metrics")
			return
		}
	}
}

// Close writes every alive relation and the pending flow metrics once.
// It may be called by several storage workers; only the first call writes.
func (m *MetricDimensionsHandler) Close() {
	m.closeOnce.Do(func() {
		m.cleanUpAndReport(m.relationMetricDimensions)
		m.cleanUpAndReport(m.flowMetricCollector)
		m.relationMetricDimensions.reset()
	})
}

func NewMetricDimensionHandler(
	ctx context.Context,
	dataId string,
	baseInfo core.BaseInfo,
	config remote.PrometheusWriterOptions,
	metricsConfig MetricConfigOptions,
) *MetricDimensionsHandler {
	h := newMetricDimensionHandler(
		ctx, dataId, remote.NewPrometheusWriterClient(baseInfo.Token, config.Url, config.Headers), metricsConfig,
	)
	monitorLogger.Infof(
		"[MetricDimension] \ncreate metric handler\n====\n"+
			"dataId(%s) appKey(%+v) \n"+
			"flowMetricDuration: %s \nflowMetricBucket: %v \nrelationMetricDuration: %s \nrelationMetricInterval: %s \n====\n",
		dataId, baseInfo.AppKey(),
		metricsConfig.flowMetricMemDuration, metricsConfig.flowMetricBuckets,
		h.relationMetricDimensions.Ttl(), h.relationMetricDimensions.Interval(),
	)

	go h.LoopCollect(h.relationMetricDimensions)
	go h.LoopCollect(h.flowMetricCollector)
	return h
}

func newMetricDimensionHandler(
	ctx context.Context,
	dataId string,
	writer metricsWriter,
	metricsConfig MetricConfigOptions,
) *MetricDimensionsHandler {
	return &MetricDimensionsHandler{
		dataId:     dataId,
		promClient: writer,
		relationMetricDimensions: newRelationMetricCollector(
			dataId, metricsConfig.relationMetricMemDuration, metricsConfig.relationMetricInterval,
		),
		flowMetricCollector: newFlowMetricCollector(metricsConfig.flowMetricBuckets, metricsConfig.flowMetricMemDuration),
		ctx:                 ctx,
		logger:              monitorLogger.With(zap.String("name", "metricHandler"), zap.String("dataId", dataId)),
	}
}
