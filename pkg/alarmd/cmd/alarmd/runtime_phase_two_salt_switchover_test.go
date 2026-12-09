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
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/metric"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/saltswitch"
)

// The production bundle reads the strategy cache's record of the tables' salt switchovers and skips a polled round
// whose read crosses one of its table's (016 section 5.7): the round completes with its input unavailable,
// SALT_SWITCHOVER, no query sent for it, and the Query Group moves on. Once the switchover is behind every read the
// next round makes, VM's lookback included, that round reads.
func TestAPolledRoundReadingAcrossASaltSwitchoverIsSkippedAndTheNextReads(t *testing.T) {
	var lines lockedLogBuffer
	fixture := startCutoverFixtureWith(t, nil, observability.New(observability.ComponentRuntime, &lines), nil)
	ctx := context.Background()
	key := fixture.cfg.PhaseTwo.Control.StrategyCachePrefix + saltswitch.Suffix
	write := func(record string) {
		t.Helper()
		if err := fixture.redisClient.HSet(ctx, key, "__schema__", "1", "tenant-a|system.cpu", record).Err(); err != nil {
			t.Fatal(err)
		}
	}
	round := func(slot int64) (execution.SlotExecutionResult, []observability.Observation, int64) {
		t.Helper()
		fixture.clock.Store(firstRoundAtMillis(fixture.cfg, fixture.queryGroup, slot, 60))
		before, queries := len(fixture.observed()), fixture.uqCalls.Load()
		result, attempted, err := fixture.runner.RunOne(ctx)
		if err != nil || !attempted || !result.Completed {
			t.Fatalf("Slot %d RunOne = (%+v, %t, %v), want a completed Slot", slot, result, attempted, err)
		}
		return result, fixture.observed()[before:], fixture.uqCalls.Load() - queries
	}

	// A rekey of the Plan's table, begun an hour before the Slot and still under way.
	write(fmt.Sprintf(`[{"kind":"rekey","from":%d,"to":null,"applied":false}]`, fixture.base-3600))
	skipped := fixture.base + 60
	result, observed, queries := round(skipped)
	cause, reason := committedCause(observed)
	if queries != 0 || result.Result != observability.ResultDegraded || string(result.ReasonCode) != contract.ReasonSaltSwitchover ||
		cause != string(execution.CausePrimaryInputUnavailable) || reason != contract.ReasonSaltSwitchover {
		t.Fatalf("Slot %d: %d queries, %s/%s committed %s/%s; want no query and the input unavailable under %s",
			skipped, queries, result.Result, result.ReasonCode, cause, reason, contract.ReasonSaltSwitchover)
	}
	if next := fixture.progress(ctx).NextSlot; next != execution.EvaluationTime(skipped+60) {
		t.Fatalf("Progress after the skipped Slot: next %d, want %d", next, skipped+60)
	}
	// The round's line names the table, its switchover and the round.
	if said := skipLines(t, lines.String()); len(said) != 1 || said[0]["table"] != "tenant-a|system.cpu" ||
		said[0]["kind"] != saltswitch.KindRekey || said[0]["from"] != float64(fixture.base-3600) ||
		said[0]["evaluation_time"] != float64(skipped) {
		t.Fatalf("skip lines %v, want one naming tenant-a|system.cpu's rekey from %d at %d", said, fixture.base-3600, skipped)
	}

	// Ended ten minutes before the Slot: past the five minutes the next read reaches back.
	write(fmt.Sprintf(`[{"kind":"rekey","from":%d,"to":%d,"applied":true}]`, fixture.base-3600, fixture.base-600))
	if _, _, queries := round(skipped + 60); queries == 0 {
		t.Fatalf("Slot %d sent no query, want it read once the switchover is behind its read", skipped+60)
	}
}

// A table whose record is refused read after read is named on a warning line once a warning interval, each read still
// counted; another table refused meanwhile is named at once.
func TestARefusedSaltSwitchoverRecordIsNamedOnceAWarningInterval(t *testing.T) {
	var lines bytes.Buffer
	clock := time.Unix(1_700_000_000, 0)
	observe := saltSwitchoverReadObserver(metric.NewRecorder(metric.BuildInfo{}),
		observability.New(observability.ComponentRuntime, &lines), func() time.Time { return clock })
	named := func() []string {
		var tables []string
		for _, text := range strings.Split(strings.TrimSpace(lines.String()), "\n") {
			var line map[string]any
			if text == "" || json.Unmarshal([]byte(text), &line) != nil || line["stage"] != saltSwitchoverLogStage {
				continue
			}
			if line["level"] != "WARN" || line["result"] != saltswitch.RecordMalformed {
				t.Fatalf("line %v, want a WARN record_malformed", line)
			}
			tables = append(tables, line["table"].(string))
		}
		return tables
	}
	observe(saltswitch.RecordMalformed, "tenant|system.cpu")
	observe(saltswitch.ReadOK, "")
	clock = clock.Add(saltSwitchoverWarnInterval - time.Second)
	observe(saltswitch.RecordMalformed, "tenant|system.cpu")
	observe(saltswitch.RecordMalformed, "tenant|system.mem")
	clock = clock.Add(time.Second)
	observe(saltswitch.RecordMalformed, "tenant|system.cpu")
	if got, want := strings.Join(named(), ","), "tenant|system.cpu,tenant|system.mem,tenant|system.cpu"; got != want {
		t.Fatalf("named %s, want %s", got, want)
	}
}

// skipLines is the salt switchover skip lines among the log's, each decoded.
func skipLines(t *testing.T, log string) []map[string]any {
	t.Helper()
	var said []map[string]any
	for _, text := range strings.Split(strings.TrimSpace(log), "\n") {
		var line map[string]any
		if text == "" || json.Unmarshal([]byte(text), &line) != nil || line["stage"] != saltSwitchoverSkipStage {
			continue
		}
		said = append(said, line)
	}
	return said
}

// A round skipped for a salt switchover is named on an info line - the table, the switchover, the seconds the read
// spans, the Plan and the round - once a skip interval for each switchover of a table, the counter counting every
// round; another switchover of the table, or another table, is named at once.
func TestASaltSwitchoverSkipIsNamedOnceAnIntervalForEachSwitchover(t *testing.T) {
	var lines bytes.Buffer
	clock := time.Unix(1_700_000_000, 0)
	skipped := saltSwitchoverSkipLogger(observability.New(observability.ComponentRuntime, &lines), func() time.Time { return clock })
	skip := func(table string, from int64) saltswitch.Skip {
		return saltswitch.Skip{Plan: execution.PlanIdentity{TenantID: "tenant", BusinessID: "2", StrategyID: "7"},
			EvaluationTime: 200_000, Result: saltswitch.RoundSkipped, Table: table,
			Switchover: saltswitch.Window{Kind: saltswitch.KindEnable, From: from, To: from + 60, Applied: true},
			ReadStart:  199_580, ReadEnd: 199_940}
	}
	skipped(skip("tenant|system.cpu", 199_900))
	clock = clock.Add(saltSwitchoverSkipInterval - time.Second)
	skipped(skip("tenant|system.cpu", 199_900))
	skipped(skip("tenant|system.cpu", 300_000))
	skipped(skip("tenant|system.mem", 199_900))
	clock = clock.Add(time.Second)
	skipped(skip("tenant|system.cpu", 199_900))
	said := skipLines(t, lines.String())
	var named []string
	for _, line := range said {
		if line["level"] != "INFO" || line["result"] != saltswitch.RoundSkipped {
			t.Fatalf("line %v, want an INFO skipped", line)
		}
		named = append(named, fmt.Sprintf("%v/%v", line["table"], line["from"]))
	}
	if got, want := strings.Join(named, ","), "tenant|system.cpu/199900,tenant|system.cpu/300000,tenant|system.mem/199900,tenant|system.cpu/199900"; got != want {
		t.Fatalf("named %s, want %s", got, want)
	}
	first := said[0]
	for field, want := range map[string]any{"kind": saltswitch.KindEnable, "to": float64(199_960), "applied": true,
		"read_start": float64(199_580), "read_end": float64(199_940), "evaluation_time": float64(200_000), "strategy_id": "7",
		"tenant": "tenant", "bk_biz_id": "2"} {
		if first[field] != want {
			t.Errorf("the first line's %s = %v, want %v (line %v)", field, first[field], want, first)
		}
	}
}
