// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package activecopy

import (
	"context"
	"errors"
	"hash/maphash"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/go-redis/redis/v8"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
)

// What a process's recovery gate and no-data end answer from, a word for
// its startup line and metric: GateOwn, the alerts this process opened
// (Own), on a deployment with no phase_two.linkd block; GateCopy, alarmd's
// copy of the link's active alerts (Copy), on one with it. Closed: a metric
// label.
const (
	GateOwn  = "own"
	GateCopy = "copy"
)

// Gates lists both, for the metric that pre-creates them.
var Gates = []string{GateOwn, GateCopy}

// Own is the recovery gate's answer on a deployment whose alerts do not go
// to the link (no phase_two.linkd block): the record of the alerts alarmd
// opened, and nothing else. There is no link to search, so the Copy above is
// not built; without an answer at all the gate would hold every RECOVERY, the
// alerts alarmd opened included, and they would stay open for ever. Passing
// every RECOVERY instead is not the answer either: a healthy series says
// RECOVERY every cycle, and every one of them would reach the consumer as an
// orphan.
//
// A RECOVERY passes for an alert whose ABNORMAL was sent and the broker took,
// until the consumer has ended it. The consumer keeps an alert at one
// standing level - the most severe level triggered since it opened - and ends
// it only on a RECOVERY at that level; a RECOVERY at any other level, or any
// after the end, is an orphan there. That is the link's rule (lifecycle
// preparePlan); where Own runs, the consumer is the platform's own alert
// pipeline (config.LinkdConfig.Present), and the same rule is assumed of it:
// a pipeline that ended alerts later or at another level would show as
// held_no_open_alert on series it still holds; one that ended them on any
// level's RECOVERY would receive the later RECOVERYs as orphans.
// So the record keeps the standing level the same way: an ABNORMAL raises
// it to its primary level (the most severe one it triggers), and one that
// also says RECOVERY at the standing level starts the alert again at its
// primary, as the consumer rotates it. The broker taking a RECOVERY at the
// standing level ends the record, and the series' later RECOVERYs are held.
//
// A RECOVERY without the standing level ends nothing at the consumer, and
// the standing level may never say RECOVERY at all (a level edited out of
// the strategy). The first such RECOVERY starts the alert's grace, after which
// the record goes: the bound the self-maintained index (openalerts
// indexGate, PolicySelfMaintain, with no Console) put on every alert.
//
// The record is kept in the runtime Redis (OwnStore, 019), so an owner that
// was killed, or lost its lease, leaves it to the next one. An alert is
// written before its ABNORMAL is sent and removed after its RECOVERY was
// taken (Opening, Settle): killed anywhere between, the record holds an alert
// too many and never one too few, and an alert too many costs one RECOVERY
// the consumer has nothing for. What a write did not land stays unwritten
// here: it is written after the events were taken, and then at the start of
// the strategy's next Slot. No Slot fails for it.
//
// It is read (Load) before a strategy's first Slot here, its first after its
// Query Group came from another owner or after rounds enough were lost for
// one to have had it (Tracking.Gone) - either way it may be changed - and
// once a day, when alerts whose series has said nothing for ownEntryLife go.
//
// A record that is not there says nothing: the strategy's alerts are unknown,
// not none. For ownUnknownFor from the record's start every series' RECOVERY
// then passes once, so an alert opened before there was a record ends, at the
// price of one orphan a series - a new strategy's series too, which nothing
// tells from an old one's for certain. One that did not read passes nothing
// it does not know: a series says RECOVERY every cycle, and the next Slot
// reads again.
//
// A strategy's Query Groups may be in several processes, all of them writing
// its one hash, and an owner that lost its lease may still be at its last
// write: an alert is removed only while its entry is the one this process
// wrote or read (OwnStore.write), so not one another process opened since.
//
// At MaxEntries the alert whose grace runs goes first, then the one sent
// longest ago.
type Own struct {
	now   func() time.Time
	store *OwnStore

	mu         sync.Mutex
	strategies map[StrategyKey]*ownStrategy
	// groups is the strategies each Query Group's Slots read the record of
	// here: one of a group that was taken over since is read again.
	groups map[string]map[StrategyKey]struct{}
	// held is the alerts of every strategy together.
	held int
	// swept is when Track last let go of what expired: at most once a
	// minute, not once a Slot.
	swept    time.Time
	seed     maphash.Seed
	outcomes map[string]uint64
}

// ownStrategy is a strategy's record as this process holds it.
type ownStrategy struct {
	// writing is held through a write, taken before Own's mutex: of two at
	// once, the older could land last.
	writing sync.Mutex
	tracked Tracking
	read    time.Time
	opened  map[string]ownRecord
	// unwritten is the alerts whose entry in Redis is not what opened says:
	// one removed here has no opened.
	unwritten map[string]ownChange
	changes   uint64
	// reading counts the reads under way, and touched the alerts changed
	// since the first began: what such a read saw of them is older.
	reading int
	touched map[string]struct{}
	// unread is that the record may hold what this process does not know of,
	// and unknownUntil when a record that was not there stops being unknown;
	// passed is the series whose RECOVERY the broker took meanwhile.
	unread       bool
	unknownUntil time.Time
	passed       map[uint64]struct{}
	// holders is how many Query Groups of groups read it.
	holders int
}

// ownChange is an alert's change yet to be written: which one it was, of the
// strategy's, and the entry it changes in Redis, empty for none.
type ownChange struct {
	number uint64
	was    string
}

// RecoveredGrace is how long an alert alarmd opened still passes its
// RECOVERY after the broker took the first one that did not carry its
// standing level: the rounds of the grace give the standing level's
// RECOVERY its turn. The self-maintained index's grace, its calibration
// interval; a strategy evaluated less often is given untrackedPeriods of its
// periods. The record has the grace's end, not its start: the items of a
// strategy are evaluated in several processes, each every period of its own.
const RecoveredGrace = 30 * time.Minute

func (strategy *ownStrategy) grace() time.Duration {
	return max(RecoveredGrace, untrackedPeriods*strategy.tracked.period)
}

const (
	// ownRewriteAfter is how often an alert that only repeats its ABNORMAL is
	// written again, for ownEntryLife to count from, and the record read.
	ownRewriteAfter = 24 * time.Hour
	// ownEntryLife is how long an alert whose series says nothing stays in
	// the record: a destroyed pod's never recovers, and its entry would stay
	// as long as the strategy runs.
	ownEntryLife = 30 * 24 * time.Hour
	// ownUnknownFor is how long a record that was not there leaves its
	// strategy's alerts unknown: a series judged once a day has its turn.
	ownUnknownFor = 24 * time.Hour
	// ownForgetAfter is how long a strategy nobody evaluates here stays in
	// memory at least: longer than ownUnknownFor, for one judged every few
	// hours to remember what passed. One of a longer period stays until
	// UntrackedAfter. One that comes back later is read again.
	ownForgetAfter = 48 * time.Hour
)

// What became of the record's reads, writes and alerts, a metric label.
const (
	OwnWritten       = "written"
	OwnWriteFailed   = "write_failed"
	OwnGivenUp       = "given_up"
	OwnLoaded        = "loaded"
	OwnAbsent        = "absent"
	OwnReadFailed    = "read_failed"
	OwnPassedUnknown = "passed_unknown"
	OwnExpired       = "expired"
	OwnEvicted       = "evicted"
)

// OwnOutcomes is every one, for the metric that pre-creates them.
var OwnOutcomes = []string{OwnWritten, OwnWriteFailed, OwnGivenUp, OwnLoaded, OwnAbsent, OwnReadFailed, OwnPassedUnknown,
	OwnExpired, OwnEvicted}

// ownRecord is an open alert: when its ABNORMAL was last sent, when its grace
// ends, zero before one began, its standing level, and the lastSent its entry
// in Redis has, zero where it has none.
type ownRecord struct {
	lastSent, graceEnds, kept time.Time
	standing                  standingLevel
}

// entry is what Redis has of an alert that has nothing unwritten.
func (record ownRecord) entry() string {
	if record.kept.IsZero() {
		return ""
	}
	record.lastSent = record.kept
	return encodeOwnRecord(record)
}

// standingLevel is the level the consumer keeps the alert at.
type standingLevel struct {
	id, priority uint32
}

// moreSevere orders levels as the primary level is chosen: lower priority,
// then lower level id.
func (l standingLevel) moreSevere(than standingLevel) bool {
	return l.priority < than.priority || (l.priority == than.priority && l.id < than.id)
}

// NewOwn builds the record on its store; now is the process clock (time.Now
// when nil).
func NewOwn(store *OwnStore, now func() time.Time) *Own {
	if now == nil {
		now = time.Now
	}
	return &Own{now: now, store: store, strategies: map[StrategyKey]*ownStrategy{}, groups: map[string]map[StrategyKey]struct{}{},
		seed: maphash.MakeSeed(), outcomes: map[string]uint64{}}
}

func (o *Own) strategyLocked(key StrategyKey) *ownStrategy {
	strategy := o.strategies[key]
	if strategy == nil {
		strategy = &ownStrategy{opened: map[string]ownRecord{}, unwritten: map[string]ownChange{}, touched: map[string]struct{}{},
			passed: map[uint64]struct{}{}, unread: true}
		o.strategies[key] = strategy
	}
	return strategy
}

// setLocked puts an alert, write saying the record in Redis has yet to have
// it so.
func (o *Own) setLocked(strategy *ownStrategy, fingerprint string, record ownRecord, write bool) {
	held, ok := strategy.opened[fingerprint]
	if !ok {
		if o.held >= MaxEntries {
			o.evictStalestLocked(o.now())
		}
		o.held++
	}
	strategy.opened[fingerprint] = record
	strategy.changedLocked(fingerprint, held, write)
}

// dropLocked lets an alert go, remove saying the record in Redis has yet to:
// without it, what is there stays, unwritten or not.
func (o *Own) dropLocked(strategy *ownStrategy, fingerprint string, remove bool) {
	held, ok := strategy.opened[fingerprint]
	if ok {
		delete(strategy.opened, fingerprint)
		o.held--
	}
	if !remove {
		delete(strategy.unwritten, fingerprint)
	}
	strategy.changedLocked(fingerprint, held, remove)
}

// changedLocked notes that an alert is no longer as it was.
func (strategy *ownStrategy) changedLocked(fingerprint string, was ownRecord, write bool) {
	if strategy.reading > 0 {
		strategy.touched[fingerprint] = struct{}{}
	}
	if write {
		change, pending := strategy.unwritten[fingerprint]
		if !pending {
			change.was = was.entry()
		}
		strategy.changes++
		change.number = strategy.changes
		strategy.unwritten[fingerprint] = change
	}
}

func (record ownRecord) graceOver(now time.Time) bool {
	return !record.graceEnds.IsZero() && now.After(record.graceEnds)
}

// Contains is the recovery gate's question (contract.OpenAlertSet).
func (o *Own) Contains(tenantID, strategyID, fingerprint string) bool {
	if o == nil {
		return false
	}
	now := o.now()
	o.mu.Lock()
	defer o.mu.Unlock()
	strategy := o.strategies[StrategyKey{TenantID: tenantID, StrategyID: strategyID}]
	if strategy == nil {
		return false
	}
	if record, ok := strategy.opened[fingerprint]; ok {
		if !record.graceOver(now) {
			return true
		}
		o.dropLocked(strategy, fingerprint, true)
		return false
	}
	_, passed := strategy.passed[maphash.String(o.seed, fingerprint)]
	return !passed && now.Before(strategy.unknownUntil)
}

// ownEvent says which alert of which strategy an event is of; false for one
// with no fingerprint or on another protocol than the consumer's, which count
// for nothing here, as in Copy.Acknowledged.
func ownEvent(event contract.TriggerEventV1) (StrategyKey, bool) {
	return StrategyKey{TenantID: event.TenantID, StrategyID: event.PlanRef.StrategyID},
		event.DedupeMD5 != "" && event.StrategyRef != nil && event.LegacyOutput == nil
}

// opens is the alert as an ABNORMAL leaves it, and whether the record in
// Redis must say so: it repeats most rounds, and is written once a day then.
func (record ownRecord) opens(known bool, event contract.TriggerEventV1, now time.Time) (ownRecord, bool, bool) {
	primary, found := levelOf(event, event.PrimaryLevelID)
	if !found {
		// Unreachable on a built event: the primary is one of its levels.
		return ownRecord{}, false, false
	}
	next := ownRecord{lastSent: now, standing: primary, kept: record.kept}
	if known && !recoversAt(event, record.standing) && record.standing.moreSevere(primary) {
		next.standing = record.standing
	}
	return next, !known || next.standing != record.standing || !record.graceEnds.IsZero() || now.Sub(record.kept) >= ownRewriteAfter, true
}

// Opening takes the ABNORMALs about to be sent into the record and writes
// it: before the send, for the next owner to know an alert whose sender was
// killed before it knew the broker had it. The events are sent whether it
// landed or not.
func (o *Own) Opening(ctx context.Context, events []contract.TriggerEventV1) {
	if o == nil {
		return
	}
	now := o.now()
	o.mu.Lock()
	for _, event := range events {
		if key, counts := ownEvent(event); counts && event.EventKind == contract.TriggerEventAbnormal {
			o.openLocked(o.strategyLocked(key), event, now)
		}
	}
	o.mu.Unlock()
	o.Settle(ctx, events)
}

func (o *Own) openLocked(strategy *ownStrategy, event contract.TriggerEventV1, now time.Time) {
	record, known := strategy.opened[event.DedupeMD5]
	if next, write, ok := record.opens(known, event, now); ok {
		o.setLocked(strategy, event.DedupeMD5, next, write)
	}
}

// Acknowledged takes the envelopes the broker acknowledged; see Own for
// what each does to the record. An ABNORMAL Opening took changes nothing.
func (o *Own) Acknowledged(events []contract.TriggerEventV1) {
	if o == nil || len(events) == 0 {
		return
	}
	now := o.now()
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, event := range events {
		key, counts := ownEvent(event)
		if !counts {
			continue
		}
		strategy, fingerprint := o.strategyLocked(key), event.DedupeMD5
		switch event.EventKind {
		case contract.TriggerEventAbnormal:
			o.openLocked(strategy, event, now)
		case contract.TriggerEventRecovery:
			record, known := strategy.opened[fingerprint]
			switch {
			case !known:
				if !now.Before(strategy.unknownUntil) {
					continue
				}
				// It passed because the strategy's alerts are unknown. One
				// that leaves a level out may not have ended the alert, at a
				// level this process does not know: its grace starts.
				o.outcomes[OwnPassedUnknown]++
				strategy.passed[maphash.String(o.seed, fingerprint)] = struct{}{}
				if !closesTheAlert(event) && !everyLevelRecovers(event) {
					o.setLocked(strategy, fingerprint, ownRecord{lastSent: now, graceEnds: now.Add(strategy.grace())}, false)
				}
			case closesTheAlert(event), recoversAt(event, record.standing), record.standing == standingLevel{} && everyLevelRecovers(event):
				o.dropLocked(strategy, fingerprint, true)
			case record.graceEnds.IsZero():
				record.graceEnds = now.Add(strategy.grace())
				o.setLocked(strategy, fingerprint, record, true)
			}
		}
	}
}

func everyLevelRecovers(event contract.TriggerEventV1) bool {
	for _, level := range event.LevelResults {
		if level.Result != contract.LevelResultRecovery {
			return false
		}
	}
	return true
}

// levelOf finds one of the event's levels.
func levelOf(event contract.TriggerEventV1, id uint32) (standingLevel, bool) {
	for _, level := range event.LevelResults {
		if level.LevelID == id {
			return standingLevel{id: level.LevelID, priority: level.Priority}, true
		}
	}
	return standingLevel{}, false
}

// recoversAt says the event ends the alert at the consumer: RECOVERY at its
// standing level, written resolved or closed.
func recoversAt(event contract.TriggerEventV1, standing standingLevel) bool {
	for _, level := range event.LevelResults {
		if level.LevelID == standing.id && level.Result == contract.LevelResultRecovery {
			return true
		}
	}
	return false
}

// Settle writes what of the events' strategies is unwritten: after the broker
// took them, the alerts they ended.
func (o *Own) Settle(ctx context.Context, events []contract.TriggerEventV1) {
	if o == nil {
		return
	}
	settled := map[StrategyKey]struct{}{}
	for _, event := range events {
		key, counts := ownEvent(event)
		if _, done := settled[key]; counts && !done {
			settled[key] = struct{}{}
			_ = o.flush(ctx, key) // stays unwritten, counted
		}
	}
}

// flush writes a strategy's unwritten alerts. One changed again meanwhile
// stays unwritten.
func (o *Own) flush(ctx context.Context, key StrategyKey) error {
	o.mu.Lock()
	strategy := o.strategies[key]
	if strategy == nil || len(strategy.unwritten) == 0 {
		o.mu.Unlock()
		return nil
	}
	o.mu.Unlock()
	strategy.writing.Lock()
	defer strategy.writing.Unlock()
	o.mu.Lock()
	writing := maps.Clone(strategy.unwritten)
	put, remove := map[string]ownRecord{}, map[string]string{}
	for fingerprint, change := range writing {
		if record, ok := strategy.opened[fingerprint]; ok {
			put[fingerprint] = record
		} else if change.was != "" {
			remove[fingerprint] = change.was
		}
	}
	o.mu.Unlock()
	err := o.store.write(ctx, key, put, remove)
	o.mu.Lock()
	defer o.mu.Unlock()
	if err != nil {
		o.outcomes[OwnWriteFailed] += uint64(len(put) + len(remove))
		return err
	}
	o.outcomes[OwnWritten] += uint64(len(put) + len(remove))
	for fingerprint, wrote := range writing {
		change, pending := strategy.unwritten[fingerprint]
		if !pending {
			continue
		}
		record := put[fingerprint]
		record.kept = record.lastSent
		if change.number != wrote.number {
			change.was = record.entry()
			strategy.unwritten[fingerprint] = change
			continue
		}
		delete(strategy.unwritten, fingerprint)
		if held, ok := strategy.opened[fingerprint]; ok {
			held.kept = record.kept
			strategy.opened[fingerprint] = held
		}
	}
	return nil
}

// unanswered says the Redis did not answer, whatever it was asked: nothing
// else is to be asked of it for the same Slot.
func unanswered(err error) bool {
	var reply redis.Error
	return err != nil && !errors.As(err, &reply)
}

// holdLocked notes that a Query Group's Slots evaluate the strategy here, and
// that its record is to be read before the first of them.
func (o *Own) holdLocked(group string, key StrategyKey) *ownStrategy {
	strategy := o.strategyLocked(key)
	if _, holding := o.groups[group][key]; !holding {
		if o.groups[group] == nil {
			o.groups[group] = map[StrategyKey]struct{}{}
		}
		o.groups[group][key] = struct{}{}
		strategy.holders++
		strategy.unread = true
	}
	return strategy
}

// Load readies the strategies a Slot of the Query Group is about to evaluate:
// the record is read of the ones another owner may have changed it of since it
// was read here, and of the ones read a day ago (see Own), and what is
// unwritten of them is written. It fails nothing: a record that did not read
// is read again at the strategy's next Slot. A Redis that does not answer is
// waited for once.
func (o *Own) Load(ctx context.Context, group string, keys ...StrategyKey) {
	if o == nil {
		return
	}
	var down error
	for _, key := range keys {
		now := o.now()
		o.mu.Lock()
		strategy := o.holdLocked(group, key)
		reads := strategy.unread || now.Sub(strategy.read) >= ownRewriteAfter
		if reads {
			strategy.reading++
		}
		o.mu.Unlock()
		if reads {
			records, since, err := map[string]ownRecord(nil), time.Time{}, down
			if down == nil {
				records, since, err = o.store.read(ctx, key, now)
			}
			o.mu.Lock()
			o.takeLocked(strategy, records, since, now, err)
			o.mu.Unlock()
			if unanswered(err) {
				down = err
			}
		}
		if down == nil {
			if err := o.flush(ctx, key); unanswered(err) {
				down = err
			}
		}
	}
}

// takeLocked puts a read record in place of what the strategy held, but for
// what this process changed since the read began or has not written, and lets
// go of the alerts it says are over.
func (o *Own) takeLocked(strategy *ownStrategy, records map[string]ownRecord, since, now time.Time, err error) {
	touched := strategy.touched
	if strategy.reading--; strategy.reading == 0 {
		strategy.touched = map[string]struct{}{}
	}
	if err != nil {
		o.outcomes[OwnReadFailed]++
		return
	}
	ours := func(fingerprint string) bool {
		_, changed := touched[fingerprint]
		_, unwritten := strategy.unwritten[fingerprint]
		return changed || unwritten
	}
	if since.IsZero() {
		// No record: what this process holds is all there is of it.
		o.outcomes[OwnAbsent]++
		since = now
		for fingerprint := range strategy.opened {
			strategy.changedLocked(fingerprint, ownRecord{}, true)
		}
	} else {
		o.outcomes[OwnLoaded]++
		for fingerprint := range strategy.opened {
			if _, kept := records[fingerprint]; !kept && !ours(fingerprint) {
				o.dropLocked(strategy, fingerprint, false)
			}
		}
	}
	if strategy.unread {
		// Read a day later it is no less known than it was, whatever became
		// of it in Redis.
		strategy.unknownUntil = since.Add(ownUnknownFor)
	}
	strategy.unread, strategy.read = false, now
	if !now.Before(strategy.unknownUntil) {
		strategy.passed = map[uint64]struct{}{}
	}
	for fingerprint, record := range records {
		if ours(fingerprint) {
			continue
		}
		silent := now.Sub(record.lastSent) > ownEntryLife
		if silent {
			o.outcomes[OwnExpired]++
		}
		if silent || record.graceOver(now) {
			o.dropLocked(strategy, fingerprint, false)
			strategy.changedLocked(fingerprint, record, true)
			continue
		}
		if held, ok := strategy.opened[fingerprint]; ok && !held.lastSent.Before(record.lastSent) {
			continue
		}
		// One that did not read is written again as it is now taken.
		o.setLocked(strategy, fingerprint, record, record.kept.IsZero())
	}
}

// TakenOver notes that a Query Group came here from another owner: what this
// process still holds of its strategies is from before that one, and they are
// read again before its next Slot. What is unwritten of them is given up,
// counted: written now, it would undo what the other owner wrote.
func (o *Own) TakenOver(group string) {
	if o == nil {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, key := range o.letGoLocked(group) {
		o.forgetLocked(key)
	}
}

// letGoLocked ends a Query Group's hold of its strategies, and returns them.
func (o *Own) letGoLocked(group string) []StrategyKey {
	keys := slices.Collect(maps.Keys(o.groups[group]))
	for _, key := range keys {
		o.strategies[key].holders--
	}
	delete(o.groups, group)
	return keys
}

// Leave writes what is unwritten of a Query Group this process lets go of,
// and lets go of the strategies no other one here evaluates. It says whether
// all of it landed. What did not is given up, counted, with its strategy; it
// stays, and is still written, while another Query Group here evaluates it.
func (o *Own) Leave(ctx context.Context, group string) bool {
	if o == nil {
		return true
	}
	o.mu.Lock()
	keys := slices.Collect(maps.Keys(o.groups[group]))
	o.mu.Unlock()
	var failed error
	for _, key := range keys {
		if unanswered(failed) {
			break
		}
		if err := o.flush(ctx, key); err != nil {
			failed = err
		}
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, key := range o.letGoLocked(group) {
		o.forgetLocked(key)
	}
	return failed == nil
}

// leftLocked ends every Query Group's hold of a strategy none of them has now.
func (o *Own) leftLocked(key StrategyKey) {
	for _, held := range o.groups {
		if _, holding := held[key]; holding {
			delete(held, key)
			o.strategies[key].holders--
		}
	}
}

// forgetLocked lets go of a strategy, unless a Query Group here holds it.
func (o *Own) forgetLocked(key StrategyKey) {
	strategy := o.strategies[key]
	if strategy == nil || strategy.reading > 0 || strategy.holders > 0 {
		return
	}
	o.outcomes[OwnGivenUp] += uint64(len(strategy.unwritten))
	o.held -= len(strategy.opened)
	delete(o.strategies, key)
}

// Track notes strategies this process evaluates, every period, and lets go of
// the alerts whose grace is over and the strategies nobody evaluates here.
func (o *Own) Track(period time.Duration, keys ...StrategyKey) {
	if o == nil {
		return
	}
	now := o.now()
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, key := range keys {
		strategy := o.strategyLocked(key)
		strategy.unread = strategy.unread || strategy.tracked.Gone(now)
		strategy.tracked = strategy.tracked.Again(period, now)
	}
	if now.Sub(o.swept) < time.Minute {
		return
	}
	o.swept = now
	for key, strategy := range o.strategies {
		if last := strategy.tracked.at; now.Sub(last) > max(ownForgetAfter, UntrackedAfter(strategy.tracked.period)) {
			// One a Query Group here was handed and has yet to evaluate is held.
			if !last.IsZero() {
				o.leftLocked(key)
			}
			o.forgetLocked(key)
			continue
		}
		for fingerprint, record := range strategy.opened {
			if record.graceOver(now) {
				o.dropLocked(strategy, fingerprint, true)
			}
		}
	}
}

// OwnStats is what the record counted since the process started, the alerts
// it holds, and the ones whose entry in Redis is yet to be written.
type OwnStats struct {
	Outcomes         map[string]uint64
	Known, Unwritten int
}

// Stats reads it.
func (o *Own) Stats() OwnStats {
	stats := OwnStats{Outcomes: map[string]uint64{}}
	if o == nil {
		return stats
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, outcome := range OwnOutcomes {
		stats.Outcomes[outcome] = o.outcomes[outcome]
	}
	stats.Known = o.held
	for _, strategy := range o.strategies {
		stats.Unwritten += len(strategy.unwritten)
	}
	return stats
}

// evictStalestLocked lets one alert go to make room: an expired one, else
// one whose RECOVERY was sent, else the one sent longest ago.
func (o *Own) evictStalestLocked(now time.Time) {
	var from *ownStrategy
	var stalest string
	var at ownRecord
	for _, strategy := range o.strategies {
		for fingerprint, record := range strategy.opened {
			if record.graceOver(now) {
				o.dropLocked(strategy, fingerprint, true)
				return
			}
			if from == nil || ownStaler(record, at) {
				from, stalest, at = strategy, fingerprint, record
			}
		}
	}
	if from != nil {
		o.outcomes[OwnEvicted]++
		o.dropLocked(from, stalest, false)
	}
}

func ownStaler(a, b ownRecord) bool {
	if a.graceEnds.IsZero() != b.graceEnds.IsZero() {
		return !a.graceEnds.IsZero()
	}
	return a.lastSent.Before(b.lastSent)
}

// OwnRecord is one alert of the record as one owner of its Query Group hands
// it to the next in the handover ledger: the alert, when its ABNORMAL was last
// sent and when its grace began (zero for none), and its standing level. The
// version before the record was kept in Redis reads and writes nothing else,
// so one upgraded from is taken from here and one rolled back to finds the
// alerts here; the next version drops both.
type OwnRecord struct {
	TenantID      string `json:"t,omitempty"`
	StrategyID    string `json:"s"`
	Fingerprint   string `json:"f"`
	LastSentMs    int64  `json:"l"`
	RecoveredAtMs int64  `json:"r,omitempty"`
	LevelID       uint32 `json:"i"`
	LevelPriority uint32 `json:"p"`
}

// Export is the record's alerts of the given strategies.
func (o *Own) Export(keys []StrategyKey) []OwnRecord {
	if o == nil {
		return nil
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	var records []OwnRecord
	for _, key := range keys {
		strategy := o.strategies[key]
		if strategy == nil {
			continue
		}
		for fingerprint, record := range strategy.opened {
			exported := OwnRecord{TenantID: key.TenantID, StrategyID: key.StrategyID, Fingerprint: fingerprint,
				LastSentMs: record.lastSent.UnixMilli(), LevelID: record.standing.id, LevelPriority: record.standing.priority}
			if !record.graceEnds.IsZero() {
				exported.RecoveredAtMs = record.graceEnds.Add(-strategy.grace()).UnixMilli()
			}
			records = append(records, exported)
		}
	}
	return records
}

// Import takes the alerts the previous owner of a Query Group handed over
// that Redis does not have: each joins the record as if this process had sent
// it, unless the record holds one sent later, and is written at the
// strategy's first Slot. A grace begins again: how long it is, the strategy's
// first Slot says. Says how many it took.
func (o *Own) Import(group string, records []OwnRecord) int {
	if o == nil {
		return 0
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	taken := 0
	for _, imported := range records {
		if imported.Fingerprint == "" || imported.StrategyID == "" {
			continue
		}
		record := ownRecord{lastSent: time.UnixMilli(imported.LastSentMs),
			standing: standingLevel{id: imported.LevelID, priority: imported.LevelPriority}}
		strategy := o.holdLocked(group, StrategyKey{TenantID: imported.TenantID, StrategyID: imported.StrategyID})
		if held, ok := strategy.opened[imported.Fingerprint]; ok && !held.lastSent.Before(record.lastSent) {
			continue
		}
		o.setLocked(strategy, imported.Fingerprint, record, true)
		taken++
	}
	return taken
}
