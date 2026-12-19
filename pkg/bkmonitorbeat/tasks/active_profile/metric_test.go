// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License");

package active_profile

import (
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/define"
)

func TestReportExecutionMetric(t *testing.T) {
	event := &FinishedEvent{FinishedAt: time.Unix(1789032616, 0), Status: "success"}

	// 轻量 CLI 没有指标链路，不论 dataid 是否配置都直接跳过。
	reportExecutionMetric(nil, 0, event)
	reportExecutionMetric(nil, 1100001, event)

	sink := make(chan define.Event, 2)
	reportExecutionMetric(sink, 0, event)
	if len(sink) != 0 {
		t.Fatalf("got %d metrics without a gather up dataid, want none", len(sink))
	}
	reportExecutionMetric(sink, 1100001, event)
	if len(sink) != 1 {
		t.Fatalf("got %d metrics, want 1", len(sink))
	}
	metric, ok := (<-sink).(*ExecutionMetricEvent)
	if !ok || metric.DataID != 1100001 || metric.Dimensions["status"] != "success" {
		t.Fatalf("metric = %+v", metric)
	}
}
