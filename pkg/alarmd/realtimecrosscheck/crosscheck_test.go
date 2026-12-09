// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package realtimecrosscheck_test

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	accessuq "github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/access/uq"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimecrosscheck"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeinput"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeperiod"
)

type phases struct {
	ok, known bool
	err       error
}

func (p phases) PhaseOK(context.Context, string, string) (bool, bool, error) {
	return p.ok, p.known, p.err
}

// vm is the aggregation link as ProbePresence answers it - the points in
// [Start, End), the provider's own grid pinned in access/uq - each point
// queryable lag after its event time, read at *clock; err is every answer's
// failure.
type vm struct {
	points []int64
	lag    time.Duration
	clock  *time.Time
	err    error
	asked  []accessuq.PresenceProbe
}

func (v *vm) ProbePresence(_ context.Context, probe accessuq.PresenceProbe) accessuq.PresenceAnswer {
	v.asked = append(v.asked, probe)
	if v.err != nil {
		return accessuq.PresenceAnswer{Err: v.err}
	}
	for _, point := range v.points {
		if point >= probe.Start && point < probe.End && !time.Unix(point, 0).Add(v.lag).After(*v.clock) {
			return accessuq.PresenceAnswer{Present: true}
		}
	}
	return accessuq.PresenceAnswer{}
}

const s = 1700000040

var (
	closing = time.Unix(s+90, 0)
	byClock = time.Unix(s+150, 0)
	group   = realtimeperiod.RealtimeGroupRef{QueryGroup: "qg-1", TenantID: "tenant-a", SpaceScope: "bkcc__2", Timezone: "Asia/Shanghai", ResultTableID: "system.cpu"}
	metrics = []string{"usage", "idle"}
	ok      = phases{ok: true, known: true}
	notOK   = phases{ok: false, known: true}
)

// topic is two partitions read up to date with their last point ago before at.
func topic(at time.Time, ago time.Duration) map[int32]realtimeinput.PartitionProgress {
	last := at.Add(-ago).UnixMilli()
	return map[int32]realtimeinput.PartitionProgress{
		0: {MaxEventTimeMs: last, CaughtUp: true, Ready: true}, 1: {MaxEventTimeMs: last, CaughtUp: true, Ready: true}}
}

func silentAt(at time.Time) map[int32]realtimeinput.PartitionProgress {
	return topic(at, realtimeperiod.ClockLag+time.Second)
}

func every(reason string) map[string]string {
	if reason == "" {
		return nil
	}
	return map[string]string{"usage": reason, "idle": reason}
}

func cell(counts realtimecrosscheck.Counts, trigger, result string) uint64 {
	return counts.Crosschecks[realtimecrosscheck.Count{Trigger: trigger, Result: result}]
}

// A healthy channel - phase Ok, a point within the clock's lag - is not
// crosschecked: no question to the query service, nothing counted.
func TestAHealthyChannelIsNotCrosschecked(t *testing.T) {
	clock := closing
	link := &vm{clock: &clock}
	crosscheck := realtimecrosscheck.New(ok, link)
	got, retry := crosscheck.PeriodPartial(context.Background(), group, metrics, s, topic(clock, time.Second), true, clock)
	if got != nil || !retry.IsZero() || len(link.asked) != 0 {
		t.Fatalf("reasons %v retry %v, %d questions, want none", got, retry, len(link.asked))
	}
	for cell, count := range crosscheck.Counts().Crosschecks {
		if count != 0 {
			t.Fatalf("%+v counted %d", cell, count)
		}
	}
}

// Each way a channel is not healthy: the period's own minute asked of the
// aggregation link; points there read the period PARTIAL under the
// trigger's reason (the phase's when both hold), a failure reads it PARTIAL
// as unanswered - neither asked again; one question each, counted.
func TestAChannelNotHealthyIsCrosscheckedOnThePeriodsOwnMinute(t *testing.T) {
	for _, c := range []struct {
		name    string
		phase   phases
		silent  bool
		err     error
		trigger string
		result  string
		reason  string
	}{
		{"phase, present", notOK, false, nil, realtimecrosscheck.TriggerPhaseNotOK, realtimecrosscheck.ResultVMPresent, realtimeperiod.PeriodPartialPhaseNotOKVMPresent},
		{"phase, failed", notOK, false, errors.New("x"), realtimecrosscheck.TriggerPhaseNotOK, realtimecrosscheck.ResultFailed, realtimeperiod.PeriodPartialCrosscheckFailed},
		{"silent, present", ok, true, nil, realtimecrosscheck.TriggerTopicSilent, realtimecrosscheck.ResultVMPresent, realtimeperiod.PeriodPartialTopicSilentVMPresent},
		{"silent, failed", ok, true, errors.New("x"), realtimecrosscheck.TriggerTopicSilent, realtimecrosscheck.ResultFailed, realtimeperiod.PeriodPartialCrosscheckFailed},
		{"both, present", notOK, true, nil, realtimecrosscheck.TriggerPhaseNotOK, realtimecrosscheck.ResultVMPresent, realtimeperiod.PeriodPartialPhaseNotOKVMPresent},
	} {
		clock := closing
		link := &vm{points: []int64{s + 10}, clock: &clock, err: c.err}
		partitions := topic(clock, time.Second)
		if c.silent {
			partitions = silentAt(clock)
		}
		crosscheck := realtimecrosscheck.New(c.phase, link)
		got, retry := crosscheck.PeriodPartial(context.Background(), group, metrics, s, partitions, true, clock)
		if !reflect.DeepEqual(got, every(c.reason)) || !retry.IsZero() {
			t.Errorf("%s: reasons %v retry %v, want %v and an answer", c.name, got, retry, every(c.reason))
		}
		if len(link.asked) != 1 {
			t.Errorf("%s: %d questions, want one", c.name, len(link.asked))
			continue
		}
		probe := link.asked[0]
		if probe.TenantID != "tenant-a" || probe.SpaceScope != "bkcc__2" || probe.Timezone != "Asia/Shanghai" || probe.TableID != "system.cpu" ||
			!reflect.DeepEqual(probe.Metrics, []string{"idle", "usage"}) || probe.Start != s || probe.End != s+60 {
			t.Errorf("%s: asked %+v, want the period's own minute", c.name, probe)
		}
		counts := crosscheck.Counts()
		for _, trigger := range realtimecrosscheck.Triggers() {
			for _, result := range realtimecrosscheck.Results() {
				want := uint64(0)
				if trigger == c.trigger && result == c.result {
					want = 1
				}
				if count, present := counts.Crosschecks[realtimecrosscheck.Count{Trigger: trigger, Result: result}]; !present || count != want {
					t.Errorf("%s: %s/%s = %d (present %v), want %d", c.name, trigger, result, count, present, want)
				}
			}
		}
	}
}

// The windows the leader set (11-28), a silent topic each time: a sparse
// topic with no point this minute and points in the minutes before is not
// PARTIAL; a collection stopped before the period is judged as usual the
// first period after; a link writing 40 s late has no point at the first
// question and has one at the second, PARTIAL; none at either is judged as
// usual, the period closing 60 s later.
func TestTheAggregationLinkIsAskedTheMinuteAgainAtTheClocksLimit(t *testing.T) {
	for _, c := range []struct {
		name   string
		points []int64
		lag    time.Duration
		reason string
		reask  string
	}{
		{"a sparse topic, quiet this minute", []int64{s - 120, s - 30}, 0, "", realtimecrosscheck.ResultVMAbsent},
		{"the collection stopped before the period", []int64{s - 70, s - 10}, 0, "", realtimecrosscheck.ResultVMAbsent},
		{"the link writing 40 s late", []int64{s + 55}, 40 * time.Second, realtimeperiod.PeriodPartialTopicSilentVMPresent, realtimecrosscheck.ResultVMPresent},
		{"none at either question", nil, 0, "", realtimecrosscheck.ResultVMAbsent},
	} {
		clock := closing
		link := &vm{points: c.points, lag: c.lag, clock: &clock}
		crosscheck := realtimecrosscheck.New(ok, link)
		got, retry := crosscheck.PeriodPartial(context.Background(), group, metrics, s, silentAt(clock), true, clock)
		if got != nil || !retry.Equal(byClock) {
			t.Errorf("%s: first question: reasons %v retry %v, want asked again at %v", c.name, got, retry, byClock)
			continue
		}
		clock = retry
		got, retry = crosscheck.PeriodPartial(context.Background(), group, metrics, s, silentAt(clock), true, clock)
		if !reflect.DeepEqual(got, every(c.reason)) || !retry.IsZero() {
			t.Errorf("%s: second question: reasons %v retry %v, want %v and an answer", c.name, got, retry, every(c.reason))
		}
		for _, probe := range link.asked {
			if probe.Start != s || probe.End != s+60 {
				t.Errorf("%s: asked [%d, %d), want the period's own minute", c.name, probe.Start, probe.End)
			}
		}
		counts := crosscheck.Counts()
		if len(link.asked) != 2 || cell(counts, realtimecrosscheck.TriggerTopicSilent, realtimecrosscheck.ResultDeferred) != 1 ||
			cell(counts, realtimecrosscheck.TriggerTopicSilent, c.reask) != 1 || counts.Reasks[c.reask] != 1 {
			t.Errorf("%s: %d questions, counts %+v, want one deferred and one %s asked again", c.name, len(link.asked), counts, c.reask)
		}
	}
}

// What the period source holds the crosscheck to: asked again
// only once and never after the clock's limit - a second question answers
// even before the limit, a first question at or after it answers - and a
// failure is not asked again.
func TestAPeriodIsAskedAgainOnceAndNeverPastTheClocksLimit(t *testing.T) {
	clock := closing
	link := &vm{clock: &clock}
	crosscheck := realtimecrosscheck.New(ok, link)
	if _, retry := crosscheck.PeriodPartial(context.Background(), group, metrics, s, silentAt(clock), true, clock); !retry.After(clock) || retry.After(byClock) {
		t.Fatalf("retry %v, want after %v and not after %v", retry, clock, byClock)
	}
	clock = closing.Add(10 * time.Second)
	if got, retry := crosscheck.PeriodPartial(context.Background(), group, metrics, s, silentAt(clock), true, clock); got != nil || !retry.IsZero() {
		t.Fatalf("a second question before the limit: reasons %v retry %v, want an answer", got, retry)
	}
	late := time.Unix(s+200, 0)
	clock = late
	if got, retry := crosscheck.PeriodPartial(context.Background(), group, metrics, s-60*10, silentAt(clock), true, clock); got != nil || !retry.IsZero() {
		t.Fatalf("a first question past the limit: reasons %v retry %v, want an answer", got, retry)
	}
	failing := realtimecrosscheck.New(ok, &vm{clock: &clock, err: errors.New("x")})
	clock = closing
	if got, retry := failing.PeriodPartial(context.Background(), group, metrics, s, silentAt(clock), true, clock); !reflect.DeepEqual(got, every(realtimeperiod.PeriodPartialCrosscheckFailed)) || !retry.IsZero() {
		t.Fatalf("a failure: reasons %v retry %v, want crosscheck_failed and no second question", got, retry)
	}
}

// A topic is silent only when every partition is read up to date and its
// last point is older than the clock's lag: one behind, one not placed, the
// partitions not known, none listed, a point exactly at the lag, is not.
func TestATopicIsSilentOnlyWhenEveryPartitionIsUpToDateAndQuiet(t *testing.T) {
	behind := silentAt(closing)
	behind[1] = realtimeinput.PartitionProgress{MaxEventTimeMs: behind[1].MaxEventTimeMs, CaughtUp: false, Ready: true}
	unplaced := silentAt(closing)
	unplaced[1] = realtimeinput.PartitionProgress{MaxEventTimeMs: unplaced[1].MaxEventTimeMs, CaughtUp: true, Ready: false}
	for _, c := range []struct {
		name       string
		partitions map[int32]realtimeinput.PartitionProgress
		known      bool
	}{
		{"one partition behind", behind, true},
		{"one partition not placed", unplaced, true},
		{"partitions not known", silentAt(closing), false},
		{"no partition listed", map[int32]realtimeinput.PartitionProgress{}, true},
		{"a point exactly at the lag", topic(closing, realtimeperiod.ClockLag), true},
	} {
		clock := closing
		link := &vm{clock: &clock}
		if got, retry := realtimecrosscheck.New(ok, link).PeriodPartial(context.Background(), group, metrics, s, c.partitions, c.known, clock); got != nil || !retry.IsZero() || len(link.asked) != 0 {
			t.Errorf("%s: reasons %v retry %v, %d questions, want not silent", c.name, got, retry, len(link.asked))
		}
	}
}

// A phase that could not be read, or a table with no record, is not a phase
// other than Ok: the channel is judged by its topic alone, and the read is
// counted by how it went.
func TestAPhaseNotReadIsNotAPhaseNotOk(t *testing.T) {
	for _, c := range []struct {
		name  string
		phase phases
		read  string
	}{
		{"no record", phases{}, realtimecrosscheck.PhaseAbsent},
		{"read failed", phases{err: errors.New("x")}, realtimecrosscheck.PhaseReadFailed},
		{"Ok", ok, realtimecrosscheck.PhaseRead},
	} {
		clock := closing
		link := &vm{clock: &clock}
		crosscheck := realtimecrosscheck.New(c.phase, link)
		if got, retry := crosscheck.PeriodPartial(context.Background(), group, metrics, s, topic(clock, time.Second), true, clock); got != nil || !retry.IsZero() || len(link.asked) != 0 {
			t.Errorf("%s: reasons %v retry %v, %d questions, want healthy", c.name, got, retry, len(link.asked))
		}
		reads := crosscheck.Counts().PhaseReads
		for _, read := range realtimecrosscheck.PhaseReads() {
			want := uint64(0)
			if read == c.read {
				want = 1
			}
			if count, present := reads[read]; !present || count != want {
				t.Errorf("%s: phase read %s = %d (present %v), want %d", c.name, read, count, present, want)
			}
		}
	}
}

// A table of many metrics is asked about a few of them, the first by name:
// one collection reports them together, so a few answer for all, and a
// table at its bound of a thousand fields is not one question of a thousand
// clauses. Every metric still takes the answer.
func TestATableOfManyMetricsIsAskedAboutTheFirstFewByName(t *testing.T) {
	many := make([]string, 0, 20)
	for index := 19; index >= 0; index-- {
		many = append(many, string(rune('a'+index))+"_field")
	}
	clock := closing
	link := &vm{points: []int64{s + 10}, clock: &clock}
	got, _ := realtimecrosscheck.New(notOK, link).PeriodPartial(context.Background(), group, many, s, topic(clock, time.Second), true, clock)
	if len(link.asked) != 1 {
		t.Fatalf("%d questions, want one", len(link.asked))
	}
	asked := link.asked[0].Metrics
	want := []string{"a_field", "b_field", "c_field", "d_field", "e_field", "f_field", "g_field", "h_field"}
	if !reflect.DeepEqual(asked, want) || len(want) != realtimecrosscheck.ProbedMetricsMax {
		t.Fatalf("asked about %v, want the first %d by name %v", asked, realtimecrosscheck.ProbedMetricsMax, want)
	}
	if len(got) != len(many) {
		t.Fatalf("%d metrics given a reason, want every one of %d", len(got), len(many))
	}
}

// A period asked again whose channel is healthy by then - the phase Ok, the
// topic no longer silent - is judged as usual without asking the link again,
// and counted among the second questions as healthy: every period deferred
// is found among them.
func TestAPeriodAskedAgainWithItsChannelHealthyAgainIsCountedHealthy(t *testing.T) {
	clock := closing
	link := &vm{clock: &clock}
	crosscheck := realtimecrosscheck.New(ok, link)
	if got, retry := crosscheck.PeriodPartial(context.Background(), group, metrics, s, silentAt(clock), true, clock); got != nil || !retry.Equal(byClock) {
		t.Fatalf("first question: reasons %v retry %v, want asked again at %v", got, retry, byClock)
	}
	clock = byClock
	got, retry := crosscheck.PeriodPartial(context.Background(), group, metrics, s, topic(clock, time.Second), true, clock)
	if got != nil || !retry.IsZero() || len(link.asked) != 1 {
		t.Fatalf("second question: reasons %v retry %v, %d asked, want judged as usual and the link not asked again", got, retry, len(link.asked))
	}
	counts := crosscheck.Counts()
	var deferred, reasked uint64
	for count, n := range counts.Crosschecks {
		if count.Result == realtimecrosscheck.ResultDeferred {
			deferred += n
		}
	}
	for _, n := range counts.Reasks {
		reasked += n
	}
	if counts.Reasks[realtimecrosscheck.ResultHealthy] != 1 || deferred != 1 || reasked != deferred {
		t.Fatalf("counts %+v: want the second question counted healthy, %d deferred against %d asked again", counts, deferred, reasked)
	}
}
