// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT

package metrics

import "github.com/prometheus/client_golang/prometheus"

// 指标元信息消费、写入与过期监控指标，统一使用 bmw_metadata 命名空间和 metric_meta_ 前缀（对齐 PLAN.md）。
var (
	// result: applied 写库、cached 缓存命中未写库、dropped 丢弃
	MetricMetaRecordsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{Namespace: metadataTaskNamespace, Name: "metric_meta_records_total", Help: "Metadata records by outcome (applied, cached, dropped)."}, []string{"data_id", "result"})
	// reason: unknown_dataid、disabled、decode_failed、invalid、scope_limit、value_limit、value_id_overflow、source_mismatch、stale_timestamp
	MetricMetaDroppedTotal = prometheus.NewCounterVec(prometheus.CounterOpts{Namespace: metadataTaskNamespace, Name: "metric_meta_dropped_total", Help: "Dropped metadata records by reason."}, []string{"data_id", "reason"})
	// table: report_value、report_scope; op: insert、update、delete
	MetricMetaRowsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{Namespace: metadataTaskNamespace, Name: "metric_meta_rows_total", Help: "Metadata table rows written or deleted."}, []string{"table", "op"})
	// reason: version_conflict、value_missing、duplicate_key、lock_timeout、deadlock
	MetricMetaRetriesTotal = prometheus.NewCounterVec(prometheus.CounterOpts{Namespace: metadataTaskNamespace, Name: "metric_meta_retries_total", Help: "Metadata MySQL transaction retries by reason."}, []string{"reason"})
	// op: apply、expire、routes、purge; code: MySQL 错误码或错误分类
	MetricMetaDBErrorsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{Namespace: metadataTaskNamespace, Name: "metric_meta_db_errors_total", Help: "Metadata database errors by operation and MySQL error code."}, []string{"op", "code"})
	// 单个数据源一次 Apply() 的耗时
	MetricMetaApplySeconds = prometheus.NewHistogram(prometheus.HistogramOpts{Namespace: metadataTaskNamespace, Name: "metric_meta_apply_seconds", Help: "Duration of one group Apply() call in seconds.", Buckets: prometheus.DefBuckets})
)

func init() {
	Registry.MustRegister(
		MetricMetaRecordsTotal,
		MetricMetaDroppedTotal,
		MetricMetaRowsTotal,
		MetricMetaRetriesTotal,
		MetricMetaDBErrorsTotal,
		MetricMetaApplySeconds,
	)
}
