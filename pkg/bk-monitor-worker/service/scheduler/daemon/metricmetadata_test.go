// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT

package daemon

import (
	"context"
	"testing"

	"github.com/alicebob/miniredis/v2"
	redis "github.com/go-redis/redis/v8"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/common"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/config"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/task"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/utils/jsonx"
)

func TestMetricMetadataDaemonTaskRegistration(t *testing.T) {
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	queue := selectMetricMetadataQueue([]string{common.DefaultQueueName, MetricMetadataQueueName})
	for range 2 {
		if err := enqueueMetricMetadataTask(context.Background(), client, queue); err != nil {
			t.Fatal(err)
		}
	}
	items, err := client.SMembers(context.Background(), common.DaemonTaskKey()).Result()
	if err != nil || len(items) != 1 {
		t.Fatalf("daemon tasks = %d, error = %v; want one task", len(items), err)
	}
	var stored task.SerializerTask
	if err := jsonx.Unmarshal([]byte(items[0]), &stored); err != nil {
		t.Fatal(err)
	}
	if stored.Kind != MetricMetadataTaskKind || stored.Options.Queue != MetricMetadataQueueName || string(stored.Payload) != "{}" {
		t.Fatalf("unexpected daemon task: %+v", stored)
	}
	operator, err := taskDefine[stored.Kind].initialFunc(context.Background())
	if err != nil || operator == nil {
		t.Fatalf("initialize task operator: %v", err)
	}
	if dimension := operator.GetTaskDimension(stored.Payload); dimension != "metricmetadata/kafka" {
		t.Fatalf("task dimension = %q", dimension)
	}
}

func TestEnsureMetricMetadataTaskDisabledSkipsRegistration(t *testing.T) {
	prev := config.MetadataMetricMetaEnabled
	config.MetadataMetricMetaEnabled = false
	t.Cleanup(func() { config.MetadataMetricMetaEnabled = prev })

	if err := EnsureMetricMetadataTask(context.Background(), []string{MetricMetadataQueueName}); err != nil {
		t.Fatalf("EnsureMetricMetadataTask() error = %v, want nil when disabled", err)
	}
}

func TestSelectMetricMetadataQueue(t *testing.T) {
	tests := []struct {
		name   string
		queues []string
		want   string
	}{
		{name: "dedicated queue enabled", queues: []string{common.DefaultQueueName, MetricMetadataQueueName}, want: MetricMetadataQueueName},
		{name: "skip default-only worker", queues: []string{common.DefaultQueueName}, want: ""},
		{name: "skip unrelated queue", queues: []string{"other"}, want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := selectMetricMetadataQueue(tt.queues); got != tt.want {
				t.Fatalf("selectMetricMetadataQueue(%v) = %q, want %q", tt.queues, got, tt.want)
			}
		})
	}
}
