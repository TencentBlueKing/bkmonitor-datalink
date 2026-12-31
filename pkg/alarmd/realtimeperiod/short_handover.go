// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package realtimeperiod

import (
	"bytes"
	"compress/zlib"
	"encoding/json"
	"io"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// A small, all-or-nothing addition to a graceful handover. Never put a full
// table or a partial list of Plans into the ledger.
const (
	shortBytes = 32 << 10
	// Bound both the wire value and the work of restoring one piece. Even
	// an empty row uses more than 192 bytes of uncompressed JSON. Charge
	// skipped rows too so a large early batch cannot stall a handover.
	shortDecodedBytes = 512 << 10
	shortRows         = shortDecodedBytes / 192
)

type packedShort struct {
	Zlib []byte
}

type shortRow struct {
	Plan   execution.PlanIdentity
	Record PeriodRecord
}

type shortPartial struct {
	Plan   execution.PlanIdentity
	Reason string
}

type shortRead struct {
	Contract execution.FrozenExecutionContractRef
	Start    int64
	Rows     []shortRow
	// A Plan with no rows can still be partial after a change of revision.
	Partial []shortPartial `json:",omitempty"`
}

// CommitShort forgets the deferred answer only after the Slot that used
// its records committed. A Slot that withheld them still owes a supplement.
func (source *Source) CommitShort(group execution.QueryGroupIdentity, start int64) {
	source.mu.Lock()
	defer source.mu.Unlock()
	if g := source.stalls[group]; g != nil && g.period.start == start && g.period.offered {
		g.period.deferred = execution.FrozenExecutionContractRef{}
	}
}

// ExportShort snapshots only the deferred read after the group has drained.
// The evaluation time identifies the skipped read when the ledger cannot carry it.
func (source *Source) ExportShort(group execution.QueryGroupIdentity) (json.RawMessage, execution.EvaluationTime, string) {
	if source == nil {
		return nil, 0, ""
	}
	source.mu.Lock()
	g := source.stalls[group]
	if g == nil || g.period.deferred.Slot.QueryGroup != group {
		source.mu.Unlock()
		return nil, 0, ""
	}
	p := g.period
	source.mu.Unlock()
	read := shortRead{Contract: p.deferred, Start: p.start}
	at := p.deferred.Slot.EvaluationTime
	size, scanned := 0, 0
	for plan, records := range p.input.Records {
		scanned += len(records)
		if scanned > shortRows {
			return nil, at, "row_limit"
		}
		for _, record := range records {
			if record.Early != nil {
				continue
			}
			size += 192 + len(plan.TenantID) + len(plan.BusinessID) + len(plan.StrategyID) + len(record.Point.Metric) + 6*len(record.Crossed)
			for _, label := range record.Point.Labels {
				size += len(label.Name) + len(label.Value) + 23
			}
			if size > shortDecodedBytes {
				return nil, at, "byte_limit"
			}
			read.Rows = append(read.Rows, shortRow{Plan: plan, Record: record})
		}
	}
	if len(read.Rows) == 0 {
		return nil, 0, ""
	}
	if len(p.input.PlanPartial) > shortRows {
		return nil, at, "row_limit"
	}
	for plan, reason := range p.input.PlanPartial {
		size += 64 + len(plan.TenantID) + len(plan.BusinessID) + len(plan.StrategyID) + len(reason)
		if size > shortDecodedBytes {
			return nil, at, "byte_limit"
		}
		read.Partial = append(read.Partial, shortPartial{Plan: plan, Reason: reason})
	}
	raw, err := json.Marshal(read)
	if err != nil || len(raw) > shortDecodedBytes {
		return nil, at, "encode_limit"
	}
	// Keep small reads in the original format. Compress the complete
	// answer only when necessary, including any partial Plan markers.
	if len(raw) > shortBytes {
		var compressed bytes.Buffer
		w := zlib.NewWriter(&compressed)
		_, writeErr := w.Write(raw)
		if w.Close() != nil || writeErr != nil {
			return nil, at, "encode_limit"
		}
		raw, err = json.Marshal(packedShort{Zlib: compressed.Bytes()})
	}
	if err != nil || len(raw) > shortBytes {
		return nil, at, "encode_limit"
	}
	return raw, at, ""
}

// ImportShort seeds a deferred answer. Both a retry and a supplement
// must still match its exact contract before using the records.
func (source *Source) ImportShort(group execution.QueryGroupIdentity, raw json.RawMessage) bool {
	if source == nil || len(raw) > shortBytes {
		return false
	}
	var wire struct {
		shortRead
		packedShort
	}
	if json.Unmarshal(raw, &wire) != nil {
		return false
	}
	read := wire.shortRead
	if wire.Zlib != nil {
		if len(read.Rows) != 0 || len(read.Partial) != 0 {
			return false
		}
		buf := bytes.NewReader(wire.Zlib)
		r, err := zlib.NewReader(buf)
		if err != nil {
			return false
		}
		decoded, err := io.ReadAll(io.LimitReader(r, shortDecodedBytes+1))
		read = shortRead{}
		if r.Close() != nil || err != nil || len(decoded) > shortDecodedBytes || buf.Len() != 0 || json.Unmarshal(decoded, &read) != nil {
			return false
		}
	}
	if read.Contract.Validate() != nil || read.Contract.Slot.QueryGroup != group || len(read.Rows) == 0 || len(read.Rows) > shortRows || len(read.Partial) > shortRows {
		return false
	}
	input := PeriodInput{Start: read.Start, Records: map[execution.PlanIdentity][]PeriodRecord{}}
	if len(read.Partial) > 0 {
		input.PlanPartial = make(map[execution.PlanIdentity]string, len(read.Partial))
		for _, mark := range read.Partial {
			if mark.Plan.Validate() != nil || input.PlanPartial[mark.Plan] != "" || (mark.Reason != PeriodPartialPlanChanged && mark.Reason != PeriodPartialPlanAdded) {
				return false
			}
			input.PlanPartial[mark.Plan] = mark.Reason
		}
	}
	for _, row := range read.Rows {
		if row.Plan.Validate() != nil || row.Record.Early != nil || row.Record.Point.Metric == "" ||
			periodOf(row.Record.Point.EventTimeMs) != read.Start {
			return false
		}
		input.Records[row.Plan] = append(input.Records[row.Plan], row.Record)
	}
	source.mu.Lock()
	defer source.mu.Unlock()
	if source.stalls[group] != nil {
		return false
	}
	// The next owner may either resume this unfinished Slot or supplement
	// it from the next one. Both must check the frozen contract first.
	source.stalls[group] = &stallGroup{period: stallPeriod{start: read.Start, input: input, deferred: read.Contract}}
	return true
}

// resumeShort runs under the source lock for the same period only. Settling
// the previous round can leave this Slot unfinished. Its short answer was
// already read, and another read might no longer include its points.
func (p *stallPeriod) resumeShort(ref execution.FrozenExecutionContractRef) {
	if p.deferred.Slot.QueryGroup == "" {
		return
	}
	if p.deferred != ref {
		*p = stallPeriod{start: p.start}
		return
	}
	if !p.concluded {
		p.concluded = true
		p.outcome = stallOutcome{short: true, askAgain: execution.AskAgainShort}
	}
}

// KeepShort keeps the existing deferred answer for the adjacent supplement
// if a low could not yet be decided against a peer's outstanding highs.
func (source *Source) KeepShort(slot execution.SlotIdentity) {
	if source == nil {
		return
	}
	source.mu.Lock()
	defer source.mu.Unlock()
	if g := source.stalls[slot.QueryGroup]; g != nil && g.period.deferred.Slot == slot {
		g.period.offered = false
	}
}
