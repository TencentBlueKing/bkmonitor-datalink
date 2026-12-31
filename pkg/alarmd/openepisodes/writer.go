// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package openepisodes

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
)

// The writer's outcomes, closed: a metric label is made of them.
const (
	// OutcomeOpened and OutcomeEnded are entries written and removed.
	OutcomeOpened = "opened"
	OutcomeEnded  = "ended"
	// OutcomeRefreshed is a hash whose life was set again without a
	// change: a strategy that only repeats its ABNORMALs.
	OutcomeRefreshed = "refreshed"
	// OutcomeQueueFull is a change not queued because the queue was full:
	// the ACK path never waits on the record. Counted per change.
	OutcomeQueueFull = "queue_full"
	// OutcomeWriteFailed is a change in a pipeline the Redis did not take,
	// counted per change. An ABNORMAL lost so is written again by the
	// series' next ABNORMAL past ReensureEvery (OutcomeReensured); until
	// then the strategy's next close may see a dry run past its count and
	// refuse, counted - no close on a short record.
	OutcomeWriteFailed = "write_failed"
	// OutcomeReensured is an entry written again for an episode the copy
	// held an own send of, at most once a ReensureEvery per series: the
	// write is set-if-absent, so it changes nothing where the entry stands,
	// and writes back one a close pruned -- possibly on another replica,
	// whose copy this process's is not -- or one a lost write left out.
	OutcomeReensured = "reensured"
	// OutcomeEnsuredFull is a series not remembered because the writer
	// already remembers MaxEnsured: it is written only on the copy's word
	// until one is let go.
	OutcomeEnsuredFull = "ensured_full"
)

// ReensureEvery is how often a series that only repeats its ABNORMAL has
// its entry written again (OutcomeReensured): one set-if-absent write per
// open series an hour, so a record that lost an entry learns it back
// within the hour.
const ReensureEvery = time.Hour

// MaxEnsured bounds the series whose last write the writer remembers. Past
// it a series it does not remember is not written again; the copy's word
// alone decides for it, as before, counted (OutcomeEnsuredFull).
const MaxEnsured = 1 << 20

// ensuredLife is how long a series is remembered without a write: a series
// the writer no longer sees -- closed on the leader, no longer reported, moved
// to another worker -- goes, and is written at once, set-if-absent, if it is
// seen again. Without it the memory only grew, past MaxEnsured within weeks
// of a strategy that opens a new series a minute.
const ensuredLife = 2 * ReensureEvery

// ensuredSweepEvery is how often the remembered series are swept.
const ensuredSweepEvery = time.Minute

// series is one strategy's series in the record.
type series struct {
	key         Key
	fingerprint string
}

// Outcomes lists every writer outcome.
var Outcomes = []string{OutcomeOpened, OutcomeEnded, OutcomeRefreshed, OutcomeQueueFull, OutcomeWriteFailed, OutcomeReensured,
	OutcomeEnsuredFull}

// QueueBatches bounds the acknowledged batches waiting for the writer.
const QueueBatches = 4096

// writeTimeout bounds one pipeline.
const writeTimeout = 5 * time.Second

// flushWait bounds what letting go of a Query Group waits for the record.
const flushWait = time.Second

type batch struct {
	changes []Change
	refresh []Key
}

// Writer takes acknowledged envelopes on the worker's ACK path, without
// waiting, and writes them to the record from its own goroutine, in the
// order they were acknowledged (one queue, one writer: an ABNORMAL and the
// RECOVERY after it land in that order).
type Writer struct {
	recent     [500]recentOpening
	nextRecent int
	store      *Store
	now        func() time.Time
	queue      chan batch
	// queued tells Run of a batch; writing is held by the one that writes
	// the queue, Run or a Flush, so batches land in order.
	queued  chan struct{}
	writing sync.Mutex
	// pending is the batches queued or being written.
	pending atomic.Int64
	// unanswered is that a Flush ran out of time and nothing landed since.
	unanswered atomic.Bool

	mu sync.Mutex
	// refreshed is when each strategy's hash life was last set by this
	// process.
	refreshed map[Key]time.Time
	// ensured is when each open series' entry was last written by this
	// process.
	ensured map[series]time.Time
	swept   time.Time
	counts  map[string]uint64
}

func NewWriter(store *Store, now func() time.Time) (*Writer, error) {
	if store == nil {
		return nil, errors.New("alarmd openepisodes: the writer needs the record")
	}
	if now == nil {
		now = time.Now
	}
	return &Writer{store: store, now: now, queue: make(chan batch, QueueBatches), queued: make(chan struct{}, 1),
		refreshed: map[Key]time.Time{}, ensured: map[series]time.Time{}, counts: map[string]uint64{}}, nil
}

// Acknowledged queues what one acknowledged batch changes: changed is the
// copy's word on which envelopes open or end an episode
// (activecopy.Copy.Acknowledged), acked the whole batch, whose strategies'
// hashes have their life set again once a RefreshEvery.
func (writer *Writer) Acknowledged(acked, changed []contract.TriggerEventV1) {
	writer.AcknowledgedBy(0, acked, changed)
}

// AcknowledgedBy remembers a bounded tail of new sends for a planned move.
func (writer *Writer) AcknowledgedBy(holding uint64, acked, changed []contract.TriggerEventV1) {
	if writer == nil {
		return
	}
	now := writer.now()
	var next batch
	writer.mu.Lock()
	if now.Sub(writer.swept) >= ensuredSweepEvery {
		writer.swept = now
		for s, last := range writer.ensured {
			if now.Sub(last) > ensuredLife {
				delete(writer.ensured, s)
			}
		}
	}
	full := 0
	written := map[series]bool{}
	for _, event := range changed {
		if change, ok := ChangeOf(event, now); ok {
			next.changes = append(next.changes, change)
			writer.refreshed[change.Key] = now
			s := series{key: change.Key, fingerprint: change.Fingerprint}
			written[s] = true
			if change.Open {
				if holding != 0 && event.UnsplitRealtime {
					writer.recent[writer.nextRecent] = recentOpening{holding, change, now}
					writer.nextRecent = (writer.nextRecent + 1) % len(writer.recent)
				}
				writer.ensured[s] = now
			} else {
				delete(writer.ensured, s)
			}
		}
	}
	for _, event := range acked {
		if event.EventKind != contract.TriggerEventAbnormal || event.DedupeMD5 == "" || event.StrategyRef == nil ||
			event.LegacyOutput != nil {
			continue
		}
		key := Key{TenantID: event.TenantID, StrategyID: event.PlanRef.StrategyID}
		if last, ok := writer.refreshed[key]; !ok || now.Sub(last) >= RefreshEvery {
			writer.refreshed[key] = now
			next.refresh = append(next.refresh, key)
		}
		s := series{key: key, fingerprint: event.DedupeMD5}
		if written[s] {
			continue
		}
		last, known := writer.ensured[s]
		if known && now.Sub(last) < ReensureEvery {
			continue
		}
		if !known && len(writer.ensured) >= MaxEnsured {
			full++
			continue
		}
		if change, ok := ChangeOf(event, now); ok {
			// Written back, an entry opens now: an alert that opened before
			// the record vouches is then counted in the recent part's
			// expectation. The expectation is a bound; this widens it by
			// those alerts, all this process's own, and closes none.
			change.Reensure = true
			next.changes = append(next.changes, change)
			writer.ensured[s] = now
			written[s] = true
		}
	}
	writer.mu.Unlock()
	writer.count(OutcomeEnsuredFull, full)
	writer.enqueue(next)
}

type recentOpening struct {
	holding uint64
	change  Change
	at      time.Time
}

// ReensureBeforeRelease queues one bounded set-if-absent write before
// Flush. A repeat never replaces another episode. A recovery has already
// removed the series from ensured. No walk over all tracked series.
func (writer *Writer) ReensureBeforeRelease(holding uint64) {
	if writer == nil || holding == 0 {
		return
	}
	var next batch
	now := writer.now()
	writer.mu.Lock()
	for i, entry := range writer.recent {
		if entry.holding != holding {
			continue
		}
		writer.recent[i] = recentOpening{}
		change := entry.change
		if now.Sub(entry.at) > 2*time.Minute || writer.ensured[series{key: change.Key, fingerprint: change.Fingerprint}] != entry.at {
			continue
		}
		change.Reensure = true
		next.changes = append(next.changes, change)
	}
	writer.mu.Unlock()
	writer.enqueue(next)
}

func (writer *Writer) enqueue(next batch) {
	if len(next.changes) == 0 && len(next.refresh) == 0 {
		return
	}
	writer.pending.Add(1)
	select {
	case writer.queue <- next:
	default:
		writer.pending.Add(-1)
		writer.count(OutcomeQueueFull, len(next.changes))
		writer.forgetRefresh(next)
	}
	select {
	case writer.queued <- struct{}{}:
	default:
	}
}

// Run writes the queue until ctx ends.
func (writer *Writer) Run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-writer.queued:
			writer.drain()
		}
	}
}

// Flush waits for what is queued to be written, before a Query Group this
// process lets go of is released: its next owner takes the alerts the record
// holds as open, and one not there yet recovers a round late. A Redis that
// does not answer is waited for once: until a write lands, the next Flush
// waits for nothing.
func (writer *Writer) Flush(ctx context.Context) {
	if writer == nil || writer.pending.Load() == 0 || writer.unanswered.Load() {
		return
	}
	written := make(chan struct{})
	go func() { defer close(written); writer.drain() }()
	wait := time.NewTimer(flushWait)
	defer wait.Stop()
	select {
	case <-written:
	case <-ctx.Done():
	case <-wait.C:
		writer.unanswered.Store(true)
	}
}

// drain writes the queue until it is empty, each batch with its own time and
// whatever the caller's context: a process that stops still writes it.
func (writer *Writer) drain() {
	writer.writing.Lock()
	defer writer.writing.Unlock()
	for {
		select {
		case next := <-writer.queue:
			writer.write(next)
			writer.pending.Add(-1)
		default:
			return
		}
	}
}

func (writer *Writer) write(next batch) {
	write, cancel := context.WithTimeout(context.Background(), writeTimeout)
	defer cancel()
	if err := writer.store.Apply(write, next.changes, next.refresh); err != nil {
		writer.count(OutcomeWriteFailed, len(next.changes))
		writer.forgetRefresh(next)
		return
	}
	writer.unanswered.Store(false)
	opened, reensured := 0, 0
	for _, change := range next.changes {
		switch {
		case change.Reensure:
			reensured++
		case change.Open:
			opened++
		}
	}
	writer.count(OutcomeOpened, opened)
	writer.count(OutcomeReensured, reensured)
	writer.count(OutcomeEnded, len(next.changes)-opened-reensured)
	writer.count(OutcomeRefreshed, len(next.refresh))
}

// Remembered is how many series the writer remembers a write of.
func (writer *Writer) Remembered() int {
	if writer == nil {
		return 0
	}
	writer.mu.Lock()
	defer writer.mu.Unlock()
	return len(writer.ensured)
}

// Pending is the batches queued or being written.
func (writer *Writer) Pending() int64 {
	if writer == nil {
		return 0
	}
	return writer.pending.Load()
}

// forgetRefresh lets the next batch set the lives a lost one did not.
func (writer *Writer) forgetRefresh(lost batch) {
	writer.mu.Lock()
	for _, key := range lost.refresh {
		delete(writer.refreshed, key)
	}
	for _, change := range lost.changes {
		delete(writer.refreshed, change.Key)
	}
	writer.mu.Unlock()
}

func (writer *Writer) count(outcome string, n int) {
	if n <= 0 {
		return
	}
	writer.mu.Lock()
	writer.counts[outcome] += uint64(n)
	writer.mu.Unlock()
}

// Stats is every outcome's count.
func (writer *Writer) Stats() map[string]uint64 {
	counts := make(map[string]uint64, len(Outcomes))
	for _, outcome := range Outcomes {
		counts[outcome] = 0
	}
	if writer == nil {
		return counts
	}
	writer.mu.Lock()
	defer writer.mu.Unlock()
	for _, outcome := range Outcomes {
		counts[outcome] = writer.counts[outcome]
	}
	return counts
}
