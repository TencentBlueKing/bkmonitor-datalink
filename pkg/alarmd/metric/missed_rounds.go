// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package metric

import (
	"github.com/prometheus/client_golang/prometheus"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
)

// missedRoundsMetrics is the rounds whose query was not answered: what became
// of each, and the reads sent for them. Every cell exists from the start, so
// a zero is a reading.
type missedRoundsMetrics struct {
	rounds, reads, readSeconds   *prometheus.CounterVec
	recordLost, dependencyFailed prometheus.Counter
	withoutInput                 prometheus.Counter
}

// missedReadResults are how a read of missed rounds came back, and
// missedReadParts where its time went.
var (
	missedReadResults = []string{"answered", "failed"}
	missedReadParts   = []string{"waiting", "reading"}
)

func newMissedRoundsMetrics() missedRoundsMetrics {
	metrics := missedRoundsMetrics{
		rounds: prometheus.NewCounterVec(prometheus.CounterOpts{
			Subsystem: metricSubsystem, Name: "missed_rounds_total",
			Help: "Rounds whose query was not answered, or given up with their events not written, the output away, once each " +
				"as it is accounted for, by what became of it. A round missed is asked for again by the first round after it that " +
				"is answered and can write, before that one is judged. " +
				"reasked: judged on the later answer, its alerts at their own time. Every other outcome is a round " +
				"not judged, by why: too_many, older than the rounds one round asks for (its longest trigger window, " +
				"5 to 10); contract_expired, past what is kept of it; config_changed, of a strategy or query since " +
				"changed; no_time, the answered round had no time left for it; busy, no permit of the query budget came " +
				"in that time; ask_failed, the read was not answered or was refused - one of several rounds refused for the samples it " +
				"reads is sent again for the newest half of them, until it is answered; no_room, no memory for its answer; " +
				"near_group_cap, the log store's group limit too near to ask for several at once; not_combinable, a query " +
				"several rounds of which cannot be asked for at once, the newest asked for alone; reads_query_time, a " +
				"query of the time it is received; salt_switchover, a table's switchover lies between; partial, only a " +
				"part was answered again, and what came is judged - one a round of a Query Group whose storage keeps " +
				"answering in part; not_transient, it failed for a reason asking again does not answer; plan_failed, it " +
				"could not be planned; supplement_failed, judging it failed or what it decided was refused. Rounds " +
				"still waiting for an answered round are not here yet.",
		}, []string{"outcome"}),
		reads: prometheus.NewCounterVec(prometheus.CounterOpts{
			Subsystem: metricSubsystem, Name: "missed_round_reads_total",
			Help: "Queries sent for missed rounds, by how the read they are of came back: answered, or failed when one of " +
				"its queries did or, for that of another slice, asked for fewer rounds. One read sends as many as the round " +
				"does, and one refused for the samples it reads again for fewer rounds; one read is sent for each slice of " +
				"a round read in slices. They are queries beyond the rounds' own.",
		}, []string{"result"}),
		readSeconds: prometheus.NewCounterVec(prometheus.CounterOpts{
			Subsystem: metricSubsystem, Name: "missed_round_read_seconds_total",
			Help: "Seconds the reads of missed rounds took, by part: waiting for a permit, and reading, the slowest query of " +
				"each. The answered round is judged that much later.",
		}, []string{"part"}),
		recordLost: prometheus.NewCounter(prometheus.CounterOpts{
			Subsystem: metricSubsystem, Name: "missed_rounds_record_lost_total",
			Help: "Times the missed rounds of a Query Group were lost with the process that held them: it had begun to skip " +
				"a range of expired rounds and ended before writing it. How many rounds is not known, and " +
				"missed_rounds_total counts none of them.",
		}),
		dependencyFailed: prometheus.NewCounter(prometheus.CounterOpts{
			Subsystem: metricSubsystem, Name: "dependency_failed_rounds_total",
			Help: "Rounds whose own query was answered and a query for another input of theirs - the history a ring ratio " +
				"compares with - was not, for a reason asking again may answer. Such a round is judged without the input " +
				"and is not judged again. A missed round judged so is not here but in missed_rounds_without_input_total.",
		}),
		withoutInput: prometheus.NewCounter(prometheus.CounterOpts{
			Subsystem: metricSubsystem, Name: "missed_rounds_without_input_total",
			Help: "Missed rounds asked for again and judged, of missed_rounds_total's reasked, without an input beside their own " +
				"query - the history a comparison is with: it was not answered, or not asked for, the round asking having " +
				"had no answer to its own or no time left for it. What compares with it says nothing of the round, neither " +
				"an alert nor its end; what does not is judged as ever.",
		}),
	}
	for _, outcome := range execution.ReaskOutcomes {
		metrics.rounds.WithLabelValues(string(outcome))
	}
	for _, result := range missedReadResults {
		metrics.reads.WithLabelValues(result)
	}
	for _, part := range missedReadParts {
		metrics.readSeconds.WithLabelValues(part)
	}
	return metrics
}

func (m missedRoundsMetrics) collectors() []prometheus.Collector {
	return []prometheus.Collector{m.rounds, m.reads, m.readSeconds, m.recordLost, m.dependencyFailed, m.withoutInput}
}

// RecordMissedRounds counts rounds that ended in outcome; one outside
// execution.ReaskOutcomes is dropped.
func (r *Recorder) RecordMissedRounds(outcome string, rounds uint64) {
	if r == nil || execution.ReaskOutcome(outcome).Validate() != nil {
		return
	}
	r.phaseTwo.missedRounds.rounds.WithLabelValues(outcome).Add(float64(rounds))
}

// RecordMissedRead counts one read of missed rounds that was sent.
func (r *Recorder) RecordMissedRead(read execution.MissedRead) {
	if r == nil {
		return
	}
	metrics, result := r.phaseTwo.missedRounds, "answered"
	if read.Failure != "" {
		result = "failed"
	}
	metrics.reads.WithLabelValues(result).Add(float64(read.Queries))
	metrics.readSeconds.WithLabelValues("waiting").Add(max(read.Waited, 0).Seconds())
	metrics.readSeconds.WithLabelValues("reading").Add(max(read.Took, 0).Seconds())
}

// RecordMissedRoundsRecordLost counts a range committed whose missed rounds
// went with the process that began it.
func (r *Recorder) RecordMissedRoundsRecordLost() {
	if r != nil {
		r.phaseTwo.missedRounds.recordLost.Inc()
	}
}

// RecordMissedRoundsWithoutInput counts missed rounds judged without an input
// beside their primary.
func (r *Recorder) RecordMissedRoundsWithoutInput(rounds uint64) {
	if r != nil {
		r.phaseTwo.missedRounds.withoutInput.Add(float64(rounds))
	}
}

// RecordDependencyFailedRound counts a round judged without an input whose
// query was not answered.
func (r *Recorder) RecordDependencyFailedRound() {
	if r != nil {
		r.phaseTwo.missedRounds.dependencyFailed.Inc()
	}
}

// observeSkipped counts the missed rounds a skip of the cursor took with it.
func (m missedRoundsMetrics) observeSkipped(facts observability.CursorAdvanceFacts) {
	if facts.Status != observability.CursorAdvanceApplied || facts.MissedRounds == 0 {
		return
	}
	m.rounds.WithLabelValues(string(execution.SkippedMissedRounds(execution.ReasonCode(facts.Reason)))).Add(float64(facts.MissedRounds))
}
