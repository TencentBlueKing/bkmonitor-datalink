// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package main

import (
	"slices"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/config"
	enginekafka "github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/kafka"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/ownership"
)

// A worker that reads realtime input reads a host basic table's channel too, and says so: it declares
// realtime-basereport.v1 beside realtime-input.v1. A worker that reads no realtime input declares neither.
func TestAWorkerReadingRealtimeInputDeclaresTheHostBasicSource(t *testing.T) {
	cfg := validGoAccessRuntimeConfig()
	if capabilities := phaseTwoWorkerCapabilities(cfg); slices.Contains(capabilities, ownership.CapabilityRealtimeBasereport) ||
		slices.Contains(capabilities, ownership.CapabilityRealtimeInput) {
		t.Fatalf("a worker reading no realtime input declares %v", capabilities)
	}
	cfg.PhaseTwo.RealtimeInput = config.RealtimeInputConfig{Clusters: map[string]*config.KafkaClusterConfig{
		"kafka-inner": {Brokers: []string{"192.0.2.20:9092"}, SASL: enginekafka.SASLNone}}}
	if capabilities := phaseTwoWorkerCapabilities(cfg); !slices.Contains(capabilities, ownership.CapabilityRealtimeBasereport) ||
		!slices.Contains(capabilities, ownership.CapabilityRealtimeInput) {
		t.Fatalf("a worker reading realtime input declares %v, want realtime-input.v1 and realtime-basereport.v1", capabilities)
	}
}
