// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2025 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package main

import (
	"context"
	"sync"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
)

// leaseShortLineEvery is how often one Query Group's lease, short for one
// cause, is written; every write held back is counted.
const leaseShortLineEvery = time.Minute

type leaseShortCell struct {
	queryGroup execution.QueryGroupIdentity
	cause      string
}

// leaseShortLines counts each write held back because its Query Group's lease
// was short, and writes the first of a Query Group and cause in a minute.
type leaseShortLines struct {
	record   func(cause string)
	observer observability.Observer
	workerID string
	now      func() time.Time

	mu      sync.Mutex
	written map[leaseShortCell]time.Time
}

func newLeaseShortLines(record func(string), observer observability.Observer, workerID string, now func() time.Time) *leaseShortLines {
	return &leaseShortLines{record: record, observer: observer, workerID: workerID, now: now, written: map[leaseShortCell]time.Time{}}
}

func (lines *leaseShortLines) observe(queryGroup execution.QueryGroupIdentity, short *execution.LeaseShortError) {
	if lines == nil || short == nil {
		return
	}
	lines.record(short.Cause)
	cell, now := leaseShortCell{queryGroup, short.Cause}, lines.now()
	lines.mu.Lock()
	if last, seen := lines.written[cell]; seen && now.Sub(last) < leaseShortLineEvery {
		lines.mu.Unlock()
		return
	}
	lines.written[cell] = now
	lines.mu.Unlock()
	observeRuntime(context.Background(), lines.observer, observability.Observation{
		Component: observability.ComponentOwnership, Stage: observability.StageLeaseShort,
		Result: observability.ResultDegraded, ReasonCode: observability.ReasonCode(contract.ReasonOutputLeaseExpiring), Err: short,
		Trace: observability.TraceFields{QueryGroupKey: string(queryGroup), OwnerID: lines.workerID},
	})
}

// forget drops what is kept of a Query Group let go.
func (lines *leaseShortLines) forget(queryGroup execution.QueryGroupIdentity) {
	if lines == nil {
		return
	}
	lines.mu.Lock()
	defer lines.mu.Unlock()
	for _, cause := range execution.LeaseShortCauses() {
		delete(lines.written, leaseShortCell{queryGroup, cause})
	}
}
