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
	"sort"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/controlplane"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/metric"
)

// removedByWriter is whether a source round's publication took a strategy out on the writer's word - its statement or
// its departure mark (controlplane.StrategyRemoval.ByWriter): the absent close's cue to run its fast path now
// (absentCloseWake), which reads the strategy's mark itself. A removal by the end of the grace does not wake it: that
// happens only under a writer that makes no statement, whose rounds the absent close refuses whole.
func removedByWriter(removals []controlplane.StrategyRemoval) bool {
	for _, removal := range removals {
		if removal.ByWriter() {
			return true
		}
	}
	return false
}

// observeSourceDepartures counts what a source round that returned did about strategies absent from the list: each
// strategy its publication took out, by what took it out, and its lookups of the writer's departure marks, by what
// each came to. The strategies themselves are named on the round's source_withheld lines, with their reason.
func observeSourceDepartures(recorder *metric.Recorder, result controlplane.SourceRefreshResult) {
	for _, removal := range result.Removals {
		recorder.ObserveSourceStrategyRemoved(removal.Cause)
	}
	results := make([]string, 0, len(result.DepartedMarkLookups))
	for lookup := range result.DepartedMarkLookups {
		results = append(results, lookup)
	}
	sort.Strings(results)
	for _, lookup := range results {
		recorder.ObserveSourceDepartedMarkLookups(lookup, result.DepartedMarkLookups[lookup])
	}
}
