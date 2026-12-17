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
	"bytes"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"sync"
	"time"

	"github.com/go-kit/log"
	"github.com/pkg/errors"
	"github.com/prometheus-community/elasticsearch_exporter/collector"
	"github.com/prometheus/client_golang/prometheus"
	io_prometheus_client "github.com/prometheus/client_model/go"

	cfg "github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/config"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/internal/clustermetrics"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/internal/metadata/models"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/internal/metadata/models/storage"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/internal/tenant"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/store/elasticsearch"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/store/mysql"
	t "github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/task"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/utils/cipher"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/utils/jsonx"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/worker"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/utils/logger"
)

// GetMetricValue 根据指标类型获取值
func GetMetricValue(metricType io_prometheus_client.MetricType, metric *io_prometheus_client.Metric) float64 {
	switch metricType {
	case io_prometheus_client.MetricType_GAUGE:
		return metric.GetGauge().GetValue()
	case io_prometheus_client.MetricType_COUNTER:
		return metric.GetCounter().GetValue()
	case io_prometheus_client.MetricType_UNTYPED:
		return metric.GetUntyped().GetValue()
	}
	return 0
}

// CollectAndReportMetrics 采集&上报ES集群指标
func CollectAndReportMetrics(c storage.ClusterInfo) error {
	if cfg.ESClusterMetricReportUrl == "" {
		return nil
	}
	logger.Infof("CollectAndReportMetrics:start to collect es cluster metrics, es cluster name [%s].", c.ClusterName)
	// 从custom option中获取集群业务id
	var bkBizID float64
	var customOption map[string]any
	err := jsonx.Unmarshal([]byte(c.CustomOption), &customOption)
	if err != nil {
		return errors.WithMessage(err, "CollectAndReportMetrics:failed to unmarshal custom option")
	}
	if bkBizIDVal, ok := customOption["bk_biz_id"].(float64); ok {
		bkBizID = bkBizIDVal
	}

	// 解析ES集群URL、用户名、密码信息
	var schema string
	if c.Schema != nil {
		schema = *c.Schema
	} else {
		schema = "http"
	}
	esURLs := elasticsearch.ComposeESHosts(schema, c.DomainName, c.Port)
	esUsername := c.Username
	esPassword, err := cipher.GetDBAESCipher().AESDecrypt(c.Password)
	if err != nil {
		return errors.WithMessage(err, "CollectAndReportMetrics:failed to decrypt es cluster password")
	}
	esURL, err := url.Parse(esURLs[0])
	if err != nil {
		return errors.WithMessage(err, "CollectAndReportMetrics:failed to parse es cluster url")
	}
	esURL.User = url.UserPassword(esUsername, esPassword)
	esURI := fmt.Sprintf("%s:%v", c.DomainName, c.Port)

	conn, err := net.DialTimeout("tcp", esURI, 5*time.Second)
	if err != nil {
		return errors.WithMessage(err, "CollectAndReportMetrics:esURL unreachable")
	}

	_ = conn.Close()

	// 注册es指标收集器
	collectorLogger := log.NewNopLogger()
	exporterCollector, err := collector.NewElasticsearchCollector(
		collectorLogger,
		[]string{},
		collector.WithElasticsearchURL(esURL),
		collector.WithHTTPClient(httpClient),
	)
	if err != nil {
		return errors.WithMessage(err, "CollectAndReportMetrics:failed to create elasticsearch collector")
	}
	indicesCollector := collector.NewIndices(collectorLogger, httpClient, esURL, true, true)
	shardsCollector := collector.NewShards(collectorLogger, httpClient, esURL)
	clusterHeathCollector := collector.NewClusterHealth(collectorLogger, httpClient, esURL)
	nodesCollector := collector.NewNodes(collectorLogger, httpClient, esURL, true, "_local")

	esCollectors := map[string]prometheus.Collector{
		"exporter":       exporterCollector,
		"indices":        indicesCollector,
		"shards":         shardsCollector,
		"cluster_health": clusterHeathCollector,
		"nodes":          nodesCollector,
	}
	defer func() {
		close(*indicesCollector.ClusterLabelUpdates())
		close(*shardsCollector.ClusterLabelUpdates())
	}()

	// 所有采集器和批次共用同一组集群维度和采集时间。
	timestamp := time.Now().UnixMilli()
	tenantID := c.BkTenantID
	if tenantID == "" {
		tenantID = tenant.DefaultTenantId
	}
	dimensions := map[string]any{
		"bk_biz_id":    bkBizID,
		"cluster_id":   strconv.Itoa(int(c.ClusterID)),
		"cluster_name": c.ClusterName,
		"display_name": c.DisplayName,
		"bk_tenant_id": tenantID,
	}

	var reportErr error
	for metricType, esCollector := range esCollectors {
		start := time.Now()
		count, err := reportCollector(esCollector, dimensions, timestamp)
		if err != nil {
			reportErr = errors.WithMessagef(err, "CollectAndReportMetrics:report es %s metrics failed [%s]", metricType, c.ClusterName)
			logger.Errorf("%v", reportErr)
			continue
		}
		if count > 0 {
			logger.Infof("CollectAndReportMetrics:report es %s metrics success [%s], all metric count: %d, task execution time: %s",
				metricType, c.ClusterName, count, time.Since(start))
		}
	}
	return reportErr
}

const metricBatchSize = 4096

// batchCollector 保留原采集器的 Describe，每次 Gather 只取同一次采集的一批指标。
type batchCollector struct {
	prometheus.Collector
	metrics <-chan prometheus.Metric
}

func (b batchCollector) Collect(out chan<- prometheus.Metric) {
	for range metricBatchSize {
		metric, ok := <-b.metrics
		if !ok {
			return
		}
		out <- metric
	}
}

func reportCollector(c prometheus.Collector, dimensions map[string]any, timestamp int64) (int, error) {
	metrics := make(chan prometheus.Metric, 128)
	registry := prometheus.NewRegistry()
	registry.MustRegister(batchCollector{Collector: c, metrics: metrics})
	go func() {
		defer close(metrics)
		c.Collect(metrics)
	}()
	// Collector 无取消接口，提前返回时仍需消费余下的指标，避免采集协程阻塞。
	defer func() {
		for range metrics {
		}
	}()

	report := clustermetrics.CustomReportData{
		DataId:      cfg.ESClusterMetricReportDataId,
		AccessToken: cfg.ESClusterMetricReportAccessToken,
	}
	count := 0
	for {
		families, err := registry.Gather()
		if err != nil || len(families) == 0 {
			return count, err
		}

		// 同步上报完成后复用上一批的行和 map。
		n := 0
		for _, mf := range families {
			for _, metric := range mf.GetMetric() {
				if n == len(report.Data) {
					report.Data = append(report.Data, &clustermetrics.MetricData{
						Metrics:   make(map[string]float64, 1),
						Dimension: make(map[string]any, len(metric.GetLabel())+len(dimensions)),
						Target:    cfg.ESClusterMetricTarget,
						Timestamp: timestamp,
					})
				}
				row := report.Data[n]
				clear(row.Metrics)
				row.Metrics[mf.GetName()] = GetMetricValue(mf.GetType(), metric)
				fillDimensions(row.Dimension, metric, dimensions)
				n++
			}
		}
		report.Data = report.Data[:n]
		if err := sendMetricBatch(&report); err != nil {
			return count, err
		}
		count += n
	}
}

func fillDimensions(dst map[string]any, metric *io_prometheus_client.Metric, dimensions map[string]any) {
	clear(dst)
	for _, label := range metric.GetLabel() {
		dst[label.GetName()] = label.GetValue()
	}
	maps.Copy(dst, dimensions)
	index, ok := dst["index"].(string)
	if !ok {
		return
	}
	if match := targetBizRe.FindStringSubmatch(index); match != nil {
		dst["target_biz_id"] = match[2]
		if match[1] == "_space" {
			dst["target_biz_id"] = "-" + match[2]
		}
	}
	if match := rtRe.FindStringSubmatch(index); match != nil {
		dst["table_id"] = match[1]
	}
}

func sendMetricBatch(report *clustermetrics.CustomReportData) error {
	data, err := jsonx.Marshal(report)
	if err != nil {
		return errors.WithMessage(err, "marshal es metrics")
	}
	req, err := http.NewRequest(http.MethodPost, cfg.ESClusterMetricReportUrl, bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode/100 != 2 {
		return errors.Errorf("es metric report returned %s", resp.Status)
	}
	return nil
}

// 构建全局http client
var httpClient = &http.Client{
	Timeout: 300 * time.Second,
	Transport: &http.Transport{
		TLSClientConfig: &tls.Config{},
		Proxy:           http.ProxyFromEnvironment,
	},
}

type CollectESTaskParams struct {
	ClusterInfo storage.ClusterInfo `json:"cluster_info"`
}

var targetBizRe = regexp.MustCompile(`v2(_space)?_(\d+)_`)

var rtRe = regexp.MustCompile(`^v2_(.*)_.*?_.*$`)

func ReportESClusterMetrics(ctx context.Context, currentTask *t.Task) error {
	if cfg.ESClusterMetricReportUrl == "" {
		return nil
	}
	logger.Infof("start report es cluster metrics task.")
	// 1. 从metadata db中获取所有ES类型集群信息
	dbSession := mysql.GetDBSession()
	var esClusterInfoList []storage.ClusterInfo
	if err := storage.NewClusterInfoQuerySet(dbSession.DB).ClusterTypeEq(models.StorageTypeES).All(&esClusterInfoList); err != nil {
		logger.Errorf("query all cluster info record error, %v", err)
		return err
	}
	if len(esClusterInfoList) == 0 {
		logger.Infof("no es cluster need to report metrics.")
		return nil
	}

	blacklist := cfg.ESClusterMetricReportBlackList
	blacklistMap := make(map[uint]bool)
	for _, cluster := range blacklist {
		clusterID := uint(cluster)
		blacklistMap[clusterID] = true
	}

	// 创建一个新的列表，用于存储不在黑名单中的集群
	var filteredClusterInfoList []storage.ClusterInfo
	for _, cluster := range esClusterInfoList {
		// 检查集群是否在黑名单中
		if _, found := blacklistMap[cluster.ClusterID]; !found {
			filteredClusterInfoList = append(filteredClusterInfoList, cluster)
		}
	}
	esClusterInfoList = filteredClusterInfoList

	// 2. 遍历存储获取集群信息
	wg := &sync.WaitGroup{}
	ch := make(chan struct{}, clustermetrics.GetGoroutineLimit("report_es"))
	wg.Add(len(esClusterInfoList))

	client, err := worker.GetClient()
	if err != nil {
		logger.Errorf("get client error, %v", err)
	}

	for _, clusterInfo := range esClusterInfoList {
		ch <- struct{}{}
		go func(c storage.ClusterInfo, wg *sync.WaitGroup, ch chan struct{}) {
			defer func() {
				<-ch
				wg.Done()
			}()
			// 3. 采集并上报集群指标
			payload, err := jsonx.Marshal(CollectESTaskParams{ClusterInfo: c})
			if _, err = client.Enqueue(&t.Task{
				Kind:    "async:collect_es_task",
				Payload: payload,
				Options: []t.Option{t.Queue("log-search")},
			}); err != nil {
				logger.Errorf("es_cluster_info: [%v] name [%s] try to enqueue collect task failed, %v", c.ClusterID, c.ClusterName, err)
			}
		}(clusterInfo, wg, ch)
	}
	wg.Wait()

	logger.Infof("report es cluster metrics task is done.")
	return nil
}
