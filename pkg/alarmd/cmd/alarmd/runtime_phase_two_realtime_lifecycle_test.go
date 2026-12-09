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
	"context"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeruntime"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/scheduler"
)

// lifecycleRunner is a Runner keeping the realtime lifecycle the ctx it runs its Slot under carries.
type lifecycleRunner struct {
	occupancyRunner
	seen *realtimeruntime.Lifecycle
	ok   *bool
}

func (runner lifecycleRunner) RunOneAdmitted(ctx context.Context, _ scheduler.ExecutionAdmission) (
	execution.SlotExecutionResult, bool, bool, error) {
	*runner.seen, *runner.ok = realtimeruntime.LifecycleOf(ctx)
	return execution.SlotExecutionResult{}, false, false, nil
}

// A Slot the dispatcher runs carries its Runner's lifecycle on its ctx, down to the query port: a realtime Slot holds
// its group under it, and is compared with that lifecycle's holding only (016 B6 section 7b).
func TestASlotRunsUnderItsRunnersRealtimeLifecycle(t *testing.T) {
	var seen realtimeruntime.Lifecycle
	var ok bool
	dispatcher, scheduled := occupancyDispatcher(observability.ObserverFunc(func(context.Context, observability.Observation) {}))
	scheduled.lifecycle.runner = lifecycleRunner{seen: &seen, ok: &ok}
	scheduled.lifecycle.realtime = 7
	dispatcher.executeScheduled(context.Background(), scheduled)
	if !ok || seen != 7 {
		t.Fatalf("the Slot ran under lifecycle %d (carried %v), want its Runner's, 7", seen, ok)
	}
}
