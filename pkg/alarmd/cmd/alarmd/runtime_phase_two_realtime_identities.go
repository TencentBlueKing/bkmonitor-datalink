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
	"sort"
	"strings"
	"sync"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/fleet"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeperiod"
)

// realtimeIdentities is where a worker's realtime stream and the aggregation link name a table's series differently
// (016 B14 section 4), as far as the reads the worker makes for B13 tell: every comparison counted, and a table
// confirmed by a structural mismatch where the aggregation link holds more, on any read that answered whole. That is
// the only evidence those reads give: any other mismatch counts only on the hourly spot check, and a structural one
// where the stream holds more only on two of them. A table confirmed is a line, and listed on each fleet publish while
// a group of it this worker holds confirmed it; a comparison alike clears it, with a line. Nothing is routed by it:
// detection and visibility only.
type realtimeIdentities struct {
	lines   realtimeLines
	observe func(result string)

	mu sync.Mutex
	// tables is the tables confirmed, by tenant and table.
	tables map[tableKey]confirmedTable
}

type tableKey struct{ tenant, table string }

// confirmedTable is a table confirmed and the groups of it that confirmed it.
type confirmedTable struct {
	mismatch fleet.RealtimeIdentityMismatch
	groups   map[execution.QueryGroupIdentity]bool
}

func newRealtimeIdentities(lines realtimeLines, observe func(result string)) *realtimeIdentities {
	return &realtimeIdentities{lines: lines, observe: observe, tables: map[tableKey]confirmedTable{}}
}

// observeCheck hears a comparison, and writes the line of a table confirmed or cleared by it. A table confirmed again
// by the same labels is no new line; by other labels it is.
func (identities *realtimeIdentities) observeCheck(facts realtimeperiod.IdentityFacts) {
	if identities.observe != nil {
		identities.observe(facts.Check.Result)
	}
	key := tableKey{tenant: facts.TenantID, table: facts.ResultTableID}
	identities.mu.Lock()
	var confirmed, cleared *fleet.RealtimeIdentityMismatch
	switch {
	case facts.Check.Result == realtimeperiod.IdentityConsistent:
		if table, held := identities.tables[key]; held {
			delete(identities.tables, key)
			cleared = &table.mismatch
		}
	case facts.Check.Result == realtimeperiod.IdentityMismatchStructural && facts.Check.Direction == realtimeperiod.IdentityVMExtra:
		table, held := identities.tables[key]
		if !held || !slices.Equal(table.mismatch.Names, facts.Check.Names) {
			table = confirmedTable{mismatch: fleet.RealtimeIdentityMismatch{TenantID: key.tenant, ResultTableID: key.table,
				Side: facts.Check.Direction, Names: slices.Clone(facts.Check.Names), SinceUnix: facts.PeriodStart},
				groups: map[execution.QueryGroupIdentity]bool{}}
			confirmed = &table.mismatch
		}
		table.groups[facts.QueryGroup] = true
		identities.tables[key] = table
	}
	identities.mu.Unlock()
	if confirmed != nil {
		identities.lines.write(facts.QueryGroup, observability.StageRealtimeIdentityMismatchConfirmed, observability.ResultDegraded,
			observability.ReasonRealtimeIdentityMismatch, nil, observability.RealtimeHoldingFacts{ResultTableID: confirmed.ResultTableID,
				Detail: confirmed.Side, Names: confirmed.Names, PeriodStartUnixMilli: facts.PeriodStart * 1000})
	}
	if cleared != nil {
		identities.lines.write(facts.QueryGroup, observability.StageRealtimeIdentityMismatchCleared, observability.ResultSuccess, "", nil,
			observability.RealtimeHoldingFacts{ResultTableID: cleared.ResultTableID, Detail: cleared.Side, Names: cleared.Names,
				PeriodStartUnixMilli: facts.PeriodStart * 1000})
	}
	// A comparison that could not be made is its own line: its count alone says neither the group nor the period. A
	// seed read after a take-over says nothing of the stream - the stream of a group just taken over may not have
	// reached the period - and writes none, as it writes no concluded-read line.
	if strings.HasPrefix(facts.Check.Result, "incomparable_") && facts.Trigger != realtimeperiod.VMReadTriggerTakeOver {
		identities.lines.write(facts.QueryGroup, observability.StageRealtimeIdentityIncomparable, observability.ResultSuccess, "", nil,
			observability.RealtimeHoldingFacts{ResultTableID: facts.ResultTableID, PeriodStartUnixMilli: facts.PeriodStart * 1000,
				Detail: facts.Trigger + "/" + facts.Check.Result})
	}
}

// forget lets go of a group: a table no group this worker holds confirmed any more is no longer listed, without a
// line - the worker that takes the group over reads its first period to seed and compares it again.
func (identities *realtimeIdentities) forget(queryGroup execution.QueryGroupIdentity) {
	if identities == nil {
		return
	}
	identities.mu.Lock()
	defer identities.mu.Unlock()
	for key, table := range identities.tables {
		delete(table.groups, queryGroup)
		if len(table.groups) == 0 {
			delete(identities.tables, key)
		}
	}
}

// facts is the tables confirmed for a fleet publish, the earliest confirmed first, then by tenant and table, at most
// fleet.RealtimeIdentityMismatchesListed, and how many there are.
func (identities *realtimeIdentities) facts() ([]fleet.RealtimeIdentityMismatch, int) {
	if identities == nil {
		return nil, 0
	}
	identities.mu.Lock()
	defer identities.mu.Unlock()
	out := make([]fleet.RealtimeIdentityMismatch, 0, len(identities.tables))
	for _, table := range identities.tables {
		mismatch := table.mismatch
		mismatch.Names = slices.Clone(mismatch.Names)
		out = append(out, mismatch)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].SinceUnix != out[j].SinceUnix {
			return out[i].SinceUnix < out[j].SinceUnix
		}
		if out[i].TenantID != out[j].TenantID {
			return out[i].TenantID < out[j].TenantID
		}
		return out[i].ResultTableID < out[j].ResultTableID
	})
	return out[:min(len(out), fleet.RealtimeIdentityMismatchesListed)], len(out)
}
