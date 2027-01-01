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
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/activecopy"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/linkdmanage"
)

// The gate's bounds and lives, program constants: the deployment knows no better.
const (
	// GateReadEvery is how often a strategy's word is read again: a period of the commonest strategies. An alert
	// opened elsewhere is tracked a read later at most - its entry written a minute late, never a close early.
	GateReadEvery = time.Minute
	// GateReadsPerPass bounds the records one pass reads, the oldest words first.
	GateReadsPerPass = 500
	// BackfillAfter is how long past a record's start its backfill waits before it asks the link: the link's search
	// sees an alert only after its store's refresh (activecopy MissMinAge), so an alert opened just before the start
	// and not yet searchable would otherwise be missed. One opened after the start is the record's own.
	BackfillAfter = 2 * time.Minute
	// BackfillsPerPass bounds the strategies one pass asks the link for, one at a time.
	BackfillsPerPass = 4
	// BackfillPages bounds the pages of one strategy's backfill: a strategy with more alerts open than that is not
	// marked backfilled, and its rounds track every series, as before.
	BackfillPages = 20
	// backfillClaimLife is how long one process holds a strategy's backfill.
	backfillClaimLife = 5 * time.Minute
	// openedWait bounds what a round waits for the records of the strategies it is the first to evaluate here.
	openedWait = time.Second
	// DetailRequestsPerPass bounds the link searches one pass makes for details, linkdmanage.MaxLimit fingerprints
	// each.
	DetailRequestsPerPass = 4
	// MaxDetails bounds the details one process keeps: the open episodes of strategies whose series were gone before
	// alarmd kept their entries, a rollout's backlog at most.
	MaxDetails = 1 << 16
)

// The outcomes of the gate, closed: a metric label.
const (
	GateReadKnown       = "read_known"
	GateReadUnknown     = "read_unknown"
	GateReadFailed      = "read_failed"
	GateRefreshed       = "refreshed"
	GateForgot          = "forgot"
	GateForgetFailed    = "forget_failed"
	GateBackfilled      = "backfilled"
	GateBackfillWaiting = "backfill_waiting"
	GateBackfillElse    = "backfill_elsewhere"
	GateBackfillTooMany = "backfill_too_many"
	GateBackfillFailed  = "backfill_failed"
	GateDetailRead      = "detail_read"
	GateDetailMissing   = "detail_missing"
	GateDetailFailed    = "detail_failed"
	GateDetailFull      = "detail_full"
)

// GateOutcomes is the closed list.
var GateOutcomes = []string{GateReadKnown, GateReadUnknown, GateReadFailed, GateRefreshed, GateForgot, GateForgetFailed,
	GateBackfilled, GateBackfillWaiting, GateBackfillElse, GateBackfillTooMany, GateBackfillFailed, GateDetailRead, GateDetailMissing,
	GateDetailFailed, GateDetailFull}

// Searcher is the link's search (linkdmanage.Client.Search).
type Searcher interface {
	Search(ctx context.Context, tenantID string, query json.RawMessage, after string, limit int) (linkdmanage.SearchPage, error)
}

// GateOptions configures a Gate.
type GateOptions struct {
	Store         *Store
	Link          Searcher
	EventSourceID string
	// Owner names this process on a backfill claim.
	Owner string
	Now   func() time.Time
}

// Gate is one process's word, strategy by strategy, on the episodes alarmd's record holds open, for a round's stale
// closes to ask without I/O (016 B16 sections 7 and 10): a strategy whose record was backfilled from the link and
// holds nothing has no alert open, and its series' rounds need not compute their fingerprints or ask the consumer's
// set; one that holds some has open just those. A strategy whose record is not there, not backfilled or not read is
// not known, and its rounds track every series as before - nothing is closed for want of a word, only later.
//
// A pass, every GateReadEvery at least per strategy the process evaluates (Track), reads the records, sets the life
// again of one that holds an episode (once per RefreshEvery: a strategy whose alerts wait for their stale close keeps
// its record while it is evaluated, though nothing new is sent), removes the episodes the consumer's set judged not
// open (Forget), and backfills a record not known: its start set, and once BackfillAfter past it, every alert of the
// strategy the link lists active written in where the record has none of its own, and the record marked backfilled.
type Gate struct {
	options GateOptions

	mu sync.Mutex
	// tracked says how long a strategy went untracked: past activecopy.UntrackedAfter, what the gate holds of it is
	// dropped.
	tracked map[Key]activecopy.Tracking
	// holders is the Query Groups whose Slots evaluate each strategy here.
	holders   map[Key]map[string]struct{}
	words     map[Key]gateWord
	forgets   map[Key]map[string]struct{}
	refreshed map[Key]time.Time
	counts    map[string]uint64
	// details is what the link holds of open episodes a round asked about (WantDetails); wanted is what it asked
	// for and the next pass reads.
	details map[Key]map[string]Detail
	wanted  map[Key]map[string]struct{}
}

// Detail is what the link holds of an open alert a round seeds an absent entry for (016 B16 section 7): the alert's
// dimensions, and the business it was raised under (its bk_biz_id label).
type Detail struct {
	Dimensions map[string]json.RawMessage
	BusinessID string
}

// gateWord is one strategy's word as last read. open is never changed once set: a new word replaces it.
type gateWord struct {
	read  time.Time
	known bool
	open  map[string]struct{}
}

func NewGate(options GateOptions) (*Gate, error) {
	if options.Store == nil || options.Link == nil || options.EventSourceID == "" || options.Now == nil {
		return nil, errors.New("alarmd openepisodes: the gate's store, link, event source and clock are required")
	}
	return &Gate{options: options, tracked: map[Key]activecopy.Tracking{}, holders: map[Key]map[string]struct{}{}, words: map[Key]gateWord{}, forgets: map[Key]map[string]struct{}{},
		refreshed: map[Key]time.Time{}, counts: map[string]uint64{}, details: map[Key]map[string]Detail{},
		wanted: map[Key]map[string]struct{}{}}, nil
}

// Track says a Query Group's Slots evaluate the strategies here, every period, and returns those it is new to: another
// process may have opened alerts of its series since. New is a Query Group come here, though another one here evaluates
// the strategy already - the slices of a strategy are Query Groups of their own - and one back after so long that what
// the gate held of the strategy is let go of.
func (gate *Gate) Track(group string, period time.Duration, keys ...Key) (first []Key) {
	if gate == nil {
		return nil
	}
	now := gate.options.Now()
	gate.mu.Lock()
	defer gate.mu.Unlock()
	for _, key := range keys {
		if gate.tracked[key].Gone(now) {
			delete(gate.holders, key)
		}
		if _, holds := gate.holders[key][group]; !holds {
			first = append(first, key)
			if gate.holders[key] == nil {
				gate.holders[key] = map[string]struct{}{}
			}
			gate.holders[key][group] = struct{}{}
		}
		gate.tracked[key] = gate.tracked[key].Again(period, now)
	}
	return first
}

// LetGo says this process lets a Query Group go: back here, it is new to its strategies.
func (gate *Gate) LetGo(group string) {
	if gate == nil {
		return
	}
	gate.mu.Lock()
	defer gate.mu.Unlock()
	for key, groups := range gate.holders {
		if delete(groups, group); len(groups) == 0 {
			delete(gate.holders, key)
		}
	}
}

// Opened is the episodes the records of the strategies hold open, whether or not the record is whole: the first round
// of a strategy's Query Group here reads them, before any pass does, so the RECOVERY of an alert the process before
// this one opened need not wait a round for the link. A strategy not read within openedWait, or not readable, has none.
func (gate *Gate) Opened(ctx context.Context, keys []Key) map[Key][]string {
	if gate == nil || len(keys) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, openedWait)
	defer cancel()
	opened := make(map[Key][]string, len(keys))
	for _, key := range keys {
		record, err := gate.options.Store.Load(ctx, key)
		if err != nil {
			gate.count(GateReadFailed, 1)
			return opened
		}
		for _, entry := range record.Entries {
			opened[key] = append(opened[key], entry.Fingerprint)
		}
	}
	return opened
}

// Word is the strategy's word: known false when the record cannot say; known with the fingerprints of its open
// episodes otherwise, none when it holds none. open is not to be changed.
func (gate *Gate) Word(key Key) (open map[string]struct{}, known bool) {
	if gate == nil {
		return nil, false
	}
	gate.mu.Lock()
	defer gate.mu.Unlock()
	word := gate.words[key]
	return word.open, word.known
}

// Forget queues the removal of episodes the consumer's set judged not open, for the next pass, and drops them from
// the word now.
func (gate *Gate) Forget(key Key, fingerprints ...string) {
	if gate == nil || len(fingerprints) == 0 {
		return
	}
	gate.mu.Lock()
	defer gate.mu.Unlock()
	queued := gate.forgets[key]
	if queued == nil {
		queued = map[string]struct{}{}
		gate.forgets[key] = queued
	}
	for _, fingerprint := range fingerprints {
		delete(gate.details[key], fingerprint)
	}
	word := gate.words[key]
	var open map[string]struct{}
	for _, fingerprint := range fingerprints {
		queued[fingerprint] = struct{}{}
		if _, held := word.open[fingerprint]; !held {
			continue
		}
		if open == nil {
			// A word handed out is never changed: this one replaces it.
			open = make(map[string]struct{}, len(word.open))
			for kept := range word.open {
				open[kept] = struct{}{}
			}
		}
		delete(open, fingerprint)
	}
	if open != nil {
		word.open = open
		gate.words[key] = word
	}
}

// Detail is what the link holds of one open episode, read on a pass after a round wanted it.
func (gate *Gate) Detail(key Key, fingerprint string) (Detail, bool) {
	if gate == nil {
		return Detail{}, false
	}
	gate.mu.Lock()
	defer gate.mu.Unlock()
	detail, ok := gate.details[key][fingerprint]
	return detail, ok
}

// WantDetails queues open episodes whose details the next pass reads from the link.
func (gate *Gate) WantDetails(key Key, fingerprints ...string) {
	if gate == nil || len(fingerprints) == 0 {
		return
	}
	gate.mu.Lock()
	defer gate.mu.Unlock()
	queued := gate.wanted[key]
	if queued == nil {
		queued = map[string]struct{}{}
		gate.wanted[key] = queued
	}
	for _, fingerprint := range fingerprints {
		if _, known := gate.details[key][fingerprint]; !known {
			queued[fingerprint] = struct{}{}
		}
	}
}

// Stats is the gate's outcome counts since it started.
func (gate *Gate) Stats() map[string]uint64 {
	stats := make(map[string]uint64, len(GateOutcomes))
	if gate == nil {
		return stats
	}
	gate.mu.Lock()
	defer gate.mu.Unlock()
	for _, outcome := range GateOutcomes {
		stats[outcome] = gate.counts[outcome]
	}
	return stats
}

// Run runs a pass every GateReadEvery / 6 until ctx ends.
func (gate *Gate) Run(ctx context.Context) {
	ticker := time.NewTicker(GateReadEvery / 6)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			gate.Pass(ctx)
		}
	}
}

// Pass removes the queued episodes, reads the words due, and backfills what is not known.
func (gate *Gate) Pass(ctx context.Context) {
	if gate == nil {
		return
	}
	now := gate.options.Now()
	forgets, due := gate.takeWork(now)
	for key, fingerprints := range forgets {
		if err := gate.options.Store.Forget(ctx, key, fingerprints); err != nil {
			gate.count(GateForgetFailed, uint64(len(fingerprints)))
			continue
		}
		gate.count(GateForgot, uint64(len(fingerprints)))
	}
	var unknown []Key
	for _, key := range due {
		word, refresh, err := gate.read(ctx, key, now)
		if err != nil {
			gate.count(GateReadFailed, 1)
		}
		if refresh {
			if err := gate.options.Store.Refresh(ctx, key); err == nil {
				gate.count(GateRefreshed, 1)
				gate.mu.Lock()
				gate.refreshed[key] = now
				gate.mu.Unlock()
			}
		}
		gate.mu.Lock()
		gate.words[key] = word
		gate.mu.Unlock()
		if !word.known {
			unknown = append(unknown, key)
		}
	}
	// Only a backfill that asks the link takes a place in the pass: a record
	// just started, or claimed elsewhere, costs it nothing, and counted would
	// keep the ones ready to ask waiting behind it.
	asked := 0
	for _, key := range unknown {
		if asked == BackfillsPerPass {
			break
		}
		if gate.backfill(ctx, key, now) {
			asked++
		}
	}
	gate.readDetails(ctx)
}

// readDetails reads the wanted details from the link, linkdmanage.MaxLimit fingerprints a search, at most
// DetailRequestsPerPass searches; what a pass did not reach waits for the next.
func (gate *Gate) readDetails(ctx context.Context) {
	gate.mu.Lock()
	type batch struct {
		key          Key
		fingerprints []string
	}
	var batches []batch
	for key, queued := range gate.wanted {
		for len(queued) > 0 && len(batches) < DetailRequestsPerPass {
			one := batch{key: key}
			for fingerprint := range queued {
				one.fingerprints = append(one.fingerprints, fingerprint)
				delete(queued, fingerprint)
				if len(one.fingerprints) == linkdmanage.MaxLimit {
					break
				}
			}
			batches = append(batches, one)
		}
		if len(queued) == 0 {
			delete(gate.wanted, key)
		}
	}
	gate.mu.Unlock()
	for _, one := range batches {
		query, err := gate.detailQuery(one.key, one.fingerprints)
		var found linkdmanage.SearchPage
		if err == nil {
			found, err = gate.options.Link.Search(ctx, one.key.TenantID, query, "", linkdmanage.MaxLimit)
		}
		if err != nil {
			gate.count(GateDetailFailed, 1)
			gate.WantDetails(one.key, one.fingerprints...)
			continue
		}
		read := map[string]Detail{}
		for _, alert := range found.Items {
			business, _ := alert.Label("bk_biz_id")
			read[alert.Fingerprint] = Detail{Dimensions: alert.Dimensions, BusinessID: business}
		}
		gate.mu.Lock()
		size := 0
		for _, kept := range gate.details {
			size += len(kept)
		}
		for fingerprint, detail := range read {
			if size >= MaxDetails {
				gate.counts[GateDetailFull]++
				continue
			}
			if gate.details[one.key] == nil {
				gate.details[one.key] = map[string]Detail{}
			}
			gate.details[one.key][fingerprint] = detail
			size++
		}
		gate.counts[GateDetailRead] += uint64(len(read))
		gate.counts[GateDetailMissing] += uint64(len(one.fingerprints) - len(read))
		gate.mu.Unlock()
	}
}

// detailQuery is the link's search for the strategy's active alerts of this deployment's events among fingerprints.
func (gate *Gate) detailQuery(key Key, fingerprints []string) (json.RawMessage, error) {
	type object = map[string]any
	term := func(field, value string) object { return object{"term": object{field: value}} }
	return json.Marshal(object{"bool": object{"filter": []any{
		term("bk_tenant_id", key.TenantID), term("event_source_id", gate.options.EventSourceID),
		term("labels.strategy_id", key.StrategyID), term("status", "active"),
		object{"terms": object{"fingerprint": fingerprints}},
	}}})
}

// takeWork is the queued removals, and the tracked strategies whose word is due, oldest first, at most
// GateReadsPerPass; words of strategies no longer tracked are dropped.
func (gate *Gate) takeWork(now time.Time) (map[Key][]string, []Key) {
	gate.mu.Lock()
	defer gate.mu.Unlock()
	forgets := make(map[Key][]string, len(gate.forgets))
	for key, queued := range gate.forgets {
		for fingerprint := range queued {
			forgets[key] = append(forgets[key], fingerprint)
		}
	}
	gate.forgets = map[Key]map[string]struct{}{}
	var due []Key
	for key, last := range gate.tracked {
		if last.Gone(now) {
			delete(gate.tracked, key)
			delete(gate.holders, key)
			delete(gate.words, key)
			delete(gate.refreshed, key)
			delete(gate.details, key)
			delete(gate.wanted, key)
			continue
		}
		if now.Sub(gate.words[key].read) >= GateReadEvery {
			due = append(due, key)
		}
	}
	slices.SortFunc(due, func(a, b Key) int { return gate.words[a].read.Compare(gate.words[b].read) })
	if len(due) > GateReadsPerPass {
		due = due[:GateReadsPerPass]
	}
	return forgets, due
}

// read is one strategy's word from its record, and whether its life is due to be set again: a record that holds an
// episode, not refreshed for RefreshEvery.
func (gate *Gate) read(ctx context.Context, key Key, now time.Time) (gateWord, bool, error) {
	record, err := gate.options.Store.Load(ctx, key)
	if err != nil {
		return gateWord{read: now}, false, err
	}
	if !record.Exists || record.Backfilled.IsZero() || record.Truncated {
		gate.count(GateReadUnknown, 1)
		return gateWord{read: now}, false, nil
	}
	gate.count(GateReadKnown, 1)
	open := make(map[string]struct{}, len(record.Entries))
	for _, entry := range record.Entries {
		open[entry.Fingerprint] = struct{}{}
	}
	gate.mu.Lock()
	refresh := len(open) > 0 && now.Sub(gate.refreshed[key]) >= RefreshEvery
	gate.mu.Unlock()
	return gateWord{read: now, known: true, open: open}, refresh, nil
}

// backfill backfills one strategy's record, its start set first; before BackfillAfter past the start it waits for a
// later pass. It says whether it asked the link.
func (gate *Gate) backfill(ctx context.Context, key Key, now time.Time) bool {
	since, err := gate.options.Store.Begin(ctx, key, now)
	if err != nil {
		gate.count(GateBackfillFailed, 1)
		return false
	}
	if now.Sub(since) < BackfillAfter {
		gate.count(GateBackfillWaiting, 1)
		return false
	}
	claimed, err := gate.options.Store.Claim(ctx, key, gate.options.Owner, backfillClaimLife)
	if err != nil {
		gate.count(GateBackfillFailed, 1)
		return false
	}
	if !claimed {
		gate.count(GateBackfillElse, 1)
		return false
	}
	query, err := gate.strategyQuery(key)
	if err != nil {
		gate.count(GateBackfillFailed, 1)
		return false
	}
	var entries []Entry
	after := ""
	for page := 0; ; page++ {
		if page == BackfillPages {
			gate.count(GateBackfillTooMany, 1)
			return true
		}
		found, err := gate.options.Link.Search(ctx, key.TenantID, query, after, linkdmanage.MaxLimit)
		if err != nil {
			gate.count(GateBackfillFailed, 1)
			return true
		}
		for _, alert := range found.Items {
			version, ok := alert.Label("strategy_version")
			if !ok || alert.Fingerprint == "" {
				// Not an alert of alarmd's events: nothing of it is recorded.
				continue
			}
			entries = append(entries, Entry{Fingerprint: alert.Fingerprint, Version: version, OpenedAt: alert.CreateAt.Unix()})
		}
		if found.Next == "" || len(found.Items) == 0 {
			break
		}
		after = found.Next
	}
	if err := gate.options.Store.Backfill(ctx, key, entries, now); err != nil {
		gate.count(GateBackfillFailed, 1)
		return true
	}
	gate.count(GateBackfilled, 1)
	// Read again on the next pass.
	gate.mu.Lock()
	gate.words[key] = gateWord{}
	gate.mu.Unlock()
	return true
}

// strategyQuery is the link's search for the strategy's active alerts of this deployment's events.
func (gate *Gate) strategyQuery(key Key) (json.RawMessage, error) {
	type object = map[string]any
	term := func(field, value string) object { return object{"term": object{field: value}} }
	return json.Marshal(object{"bool": object{"filter": []any{
		term("bk_tenant_id", key.TenantID), term("event_source_id", gate.options.EventSourceID),
		term("labels.strategy_id", key.StrategyID), term("status", "active"),
	}}})
}

func (gate *Gate) count(outcome string, n uint64) {
	gate.mu.Lock()
	defer gate.mu.Unlock()
	gate.counts[outcome] += n
}
