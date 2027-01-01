// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package observability

import (
	"log/slog"
	"strings"
)

// StageMissedRoundsRead names a round that asked for its missed rounds again
// once it was answered, before it was judged (018): which, what became of
// each, and the reads it sent for them - one line a slice of a round read in
// slices. A round that sent none writes the line too: why is by its rounds.
const StageMissedRoundsRead = "missed_rounds_read"

// ReasonMissedRoundsGivenUp is the reason of a StageMissedRoundsRead line
// some of whose rounds were not judged: which became of each is in its
// outcomes.
const ReasonMissedRoundsGivenUp ReasonCode = "missed_rounds_given_up"

// ReasonMissedRoundsHeld is the reason of a StageMissedRoundsRead line whose
// attempt ended there: a missed round was not judged for a reason the next
// attempt at the Slot need not meet, and it asks again.
const ReasonMissedRoundsHeld ReasonCode = "missed_rounds_held"

// MissedRoundsReadFacts is the facts of one StageMissedRoundsRead line.
type MissedRoundsReadFacts struct {
	// First and Last are the missed rounds the line is of, Rounds how many,
	// and Outcomes what became of them, "<outcome>:<rounds>" each.
	First, Last int64
	Rounds      int
	Outcomes    []string
	// Queries is the queries sent for them, WaitedMillis their wait for
	// permits, TookMillis how long the slowest ran, and JudgedMillis how long
	// judging the rounds took.
	Queries                                int
	WaitedMillis, TookMillis, JudgedMillis int64
	// Failure is what a query failed for - or why the rounds could not be
	// planned, for a line of none asked for - and TraceID the trace it was
	// sent under; empty where none failed or none was sent.
	Failure, TraceID string
	// WithoutInput is how many of the rounds asked for again were judged
	// without an input beside their primary, and LeftOut why one was not
	// asked for or kept (execution.MissedRead); empty when each was.
	WithoutInput int
	LeftOut      string
	// Slice is the slice the round's read was of, empty for a round read
	// whole.
	Slice string
}

func normalizeMissedRoundsRead(observation Observation) *MissedRoundsReadFacts {
	if observation.MissedRoundsRead == nil || observation.Stage != StageMissedRoundsRead {
		return nil
	}
	facts := *observation.MissedRoundsRead
	if !validTraceID(facts.TraceID) {
		facts.TraceID = ""
	}
	return &facts
}

func appendMissedRoundsRead(attributes []slog.Attr, facts *MissedRoundsReadFacts) []slog.Attr {
	if facts == nil {
		return attributes
	}
	attributes = append(attributes,
		slog.Int64("missed_first", facts.First), slog.Int64("missed_last", facts.Last), slog.Int("missed_rounds", facts.Rounds),
		slog.String("missed_outcomes", strings.Join(facts.Outcomes, ",")), slog.Int("missed_queries", facts.Queries),
		slog.Int64("missed_waited_ms", facts.WaitedMillis), slog.Int64("missed_took_ms", facts.TookMillis),
		slog.Int64("missed_judged_ms", facts.JudgedMillis))
	if facts.WithoutInput > 0 {
		attributes = append(attributes, slog.Int("missed_without_input", facts.WithoutInput))
	}
	for _, named := range []struct{ key, value string }{
		{"missed_left_out", facts.LeftOut}, {"missed_failure", facts.Failure}, {"missed_trace_id", facts.TraceID}, {"missed_slice", facts.Slice},
	} {
		if named.value != "" {
			attributes = append(attributes, slog.String(named.key, named.value))
		}
	}
	return attributes
}
