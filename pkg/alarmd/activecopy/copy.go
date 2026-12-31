// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

// Package activecopy is alarmd's own copy of which of its series the alert
// link holds an active alert on, as the recovery gate and the no-data end
// ask it (contract.OpenAlertSet, execution.OpenAlertJudge).
//
// The copy knows a fingerprint in one of four ways: this process sent its
// ABNORMAL and the broker took it (own_sent); the link's search found an
// active alert of it (search_hit); the search found none (search_miss); or
// alarmd's record of the episodes it opened held it open when this process
// first evaluated its strategy (recorded).
// Anything else is unknown. Only what a caller asks about is ever refreshed:
// a fingerprint the gate holds a RECOVERY for, or the no-data end needs a
// judgement on, that the copy has no current word on is queued, and a pass
// asks the link for the queued fingerprints in batches of at most 500 per
// request (terms fingerprint), scoped by tenant, this deployment's event
// source and status active, across strategies: a fingerprint already names
// its strategy (contract.MonitorDedupeMD5 hashes the strategy id), so a
// strategy term would only split the batches.
//
// The gate never waits for the link. The realtime worker separately
// checks a batch of first lows following a previous holder's high
// before landing its results (PriorOpenings). A RECOVERY whose fingerprint the copy
// has no current word on is held this round, and the pass that runs before
// the next round answers it: hold one round. Deciding, checking and sending
// inside the evaluation (decide/check/send) would put the link's latency and
// its 429s inside every Slot's evaluation; holding costs one evaluation
// interval of delay, only for fingerprints the copy had no word on - after a
// RECOVERY was sent, or once a word aged out. After this process started, the
// record answers the first question, and has the link asked for the next: a
// round held at every start is a day of a strategy evaluated once a day.
//
// A read that failed or was refused (429) answers nothing: the fingerprints
// stay queued and held, counted. A miss is the link's word only once a
// search made at least MissMinAge after the first miss of its run missed
// too: the link's search sees an alert only after the store's refresh
// (alert-search.md "搜索可见性受现有 ES refresh 周期影响"), so one miss right
// after the alert opened is not "not open", and the no-data end, which
// deletes its record on "not open", is only ever answered not-open on two.
//
// The next question may come an hour or a day after the one an answer was
// asked for - a strategy evaluated every hour, a series with a point now and
// then - so an answer that an alert is open answers past its life too: the
// question it answers then has the link asked again, for the next one.
// Gone at the end of its life, an answer to a question asked less often than
// that was never there for the next one: asked again, held again, and the
// alert never recovered.
package activecopy

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/linkdmanage"
)

// The bounds and lives, program constants: the deployment knows no better.
const (
	// BatchSize is the fingerprints one request names: the link's page
	// bound (linkdmanage.MaxLimit), so one active alert per fingerprint
	// fits one page.
	BatchSize = linkdmanage.MaxLimit
	// MinBatchSize is how far a batch is cut after the link failed one
	// (a page past the link's response bound answers 502).
	MinBatchSize = 50
	// PassInterval is how often a pass runs: well inside the shortest
	// evaluation period, so a fingerprint held one round is answered
	// before the next.
	PassInterval = 10 * time.Second
	// RequestsPerPass bounds one pass, sent one at a time: at most 120
	// requests a minute from one process, never two at once.
	RequestsPerPass = 20
	// passTimeout bounds one pass; what it did not reach waits for the
	// next.
	passTimeout = 8 * time.Second
	// HitLife is the life of a search hit: past it the next question has the
	// fingerprint asked again.
	HitLife = 5 * time.Minute
	// MissLife is the life of a miss. It bounds how long an alert opened
	// elsewhere - by another owner around a handover - is held.
	MissLife = time.Hour
	// MissMinAge is how long a run of misses must last before it is the
	// link's word: several of the store's refresh periods.
	MissMinAge = 2 * time.Minute
	// OwnLife is the life of a send of this process.
	OwnLife = 24 * time.Hour
	// HitWaits is how long a hit waits for the next question:
	// untrackedPeriods of the longest period a strategy may have, a day. The
	// points of a series evaluated every minute may be as far apart.
	HitWaits = untrackedPeriods * 24 * time.Hour
	// untrackedGap is how long a strategy may go without being tracked
	// before what the copy knows of it is dropped: another owner may have
	// opened or closed its alerts meanwhile. One evaluated less often is
	// given untrackedPeriods of its periods (UntrackedAfter).
	untrackedGap     = 10 * time.Minute
	untrackedPeriods = 4
	// HeldReportEvery is how often the recoveries held past their round are
	// told (Options.Held), while there are any.
	HeldReportEvery = 10 * time.Minute
	// MaxHeldSamples bounds the held recoveries named in one reading.
	MaxHeldSamples = 8
	// MaxEntries bounds the fingerprints the copy knows and has queued.
	MaxEntries = 1 << 20
	// UnsupportedRetryMin and UnsupportedRetryMax bound the wait before the
	// copy asks again a link that answered it cannot search: a rollback or
	// a proxy's 404 during a rollout passes, so the copy never stops for
	// good. The wait doubles from the first to the second while the link
	// keeps answering so; the second is filterclose's recheck.
	UnsupportedRetryMin = time.Minute
	UnsupportedRetryMax = 10 * time.Minute
)

// UntrackedAfter is how long a strategy evaluated every period may go
// untracked before it is taken for one another owner held meanwhile: two
// rounds lost in a row, and the third late, are still this owner's.
func UntrackedAfter(period time.Duration) time.Duration {
	return max(untrackedGap, untrackedPeriods*period)
}

// Answer is how a lookup was answered. Closed: a metric label.
type Answer string

const (
	AnswerOwnSent   Answer = "own_sent"
	AnswerSearchHit Answer = "search_hit"
	// AnswerRecorded is an alert open by alarmd's own record, as the process
	// before this one left it: it answers until the link does.
	AnswerRecorded   Answer = "recorded"
	AnswerSearchMiss Answer = "search_miss"
	// AnswerYoungMiss is a run of misses shorter than MissMinAge: held by
	// the gate, not judged by the no-data end.
	AnswerYoungMiss Answer = "young_miss"
	// AnswerUnknown is a fingerprint the copy has no current word on:
	// queued, and held or not judged until a pass answers it.
	AnswerUnknown Answer = "unknown"
	// AnswerFull is an unknown fingerprint not queued because the copy is
	// at MaxEntries.
	AnswerFull Answer = "full"
	// AnswerLinkUnsupported is an unknown fingerprint while the link
	// answers it cannot search: queued for the retry, held meanwhile.
	AnswerLinkUnsupported Answer = "link_unsupported"
)

// Answers lists every Answer, for the metric that pre-creates them all.
var Answers = []Answer{AnswerOwnSent, AnswerSearchHit, AnswerRecorded, AnswerSearchMiss, AnswerYoungMiss, AnswerUnknown, AnswerFull,
	AnswerLinkUnsupported}

// Pass outcomes. Closed: a metric label.
const (
	OutcomeRequest = "request"
	// OutcomeLinkBusy is a request the link refused for its search slots
	// (429, no queueing): the pass stops, the fingerprints stay queued.
	OutcomeLinkBusy = "link_busy"
	// OutcomeLinkUnsupported is a link that cannot search (501) or does
	// not serve the route (404, 405): the pass stops and the copy asks
	// again after a bounded wait (UnsupportedRetryMin..Max); nothing is
	// judged meanwhile.
	OutcomeLinkUnsupported = "link_unsupported"
	// OutcomeFingerprintRefused is a queued fingerprint that is not a
	// native one (32 lowercase hex digits): it is taken out of its batch,
	// unasked, and the rest of the batch is sent. Counted per fingerprint.
	OutcomeFingerprintRefused = "fingerprint_refused"
	// OutcomeLinkRefused is a request the link refused for its credential
	// (401, 403): the token is missing, wrong or not allowed. The pass
	// stops and the fingerprints stay queued and held, as for read_failed;
	// the word is filterclose's for the same answer. A 401 or 403 never
	// clears by waiting, so it is told once per run of them (Refused).
	OutcomeLinkRefused = "link_refused"
	// OutcomeReadFailed is any other failed request: the fingerprints stay
	// queued and held.
	OutcomeReadFailed = "read_failed"
	OutcomeHit        = "hit"
	OutcomeMiss       = "miss"
	// OutcomeForeignItem is an item the search returned that is not an
	// active alert of a queued fingerprint, this source and its strategy.
	OutcomeForeignItem = "foreign_item"
	// OutcomeDropped is what an untracked strategy's drop let go.
	OutcomeDropped = "dropped"
)

// Outcomes lists every pass outcome.
var Outcomes = []string{OutcomeRequest, OutcomeLinkBusy, OutcomeLinkUnsupported, OutcomeReadFailed, OutcomeHit, OutcomeMiss,
	OutcomeForeignItem, OutcomeDropped, OutcomeFingerprintRefused, OutcomeLinkRefused}

// Searcher is the link's search (linkdmanage.Client).
type Searcher interface {
	Search(ctx context.Context, tenantID string, query json.RawMessage, after string, limit int) (linkdmanage.SearchPage, error)
}

// Options builds a copy.
type Options struct {
	Link Searcher
	// EventSourceID is the link's source alarmd's events arrive under;
	// every read names it.
	EventSourceID string
	Now           func() time.Time
	// Warn is told once each time the link starts answering that it cannot
	// search.
	Warn func(error)
	// Refused is told once each time the link starts refusing the
	// credential (401, 403), until a search is answered again.
	Refused func(error)
	// Held is told the recoveries held past the round the gate means to
	// hold, every HeldReportEvery while there are any.
	Held func(HeldRecoveries)
}

// StrategyKey names one strategy.
type StrategyKey struct {
	TenantID   string
	StrategyID string
}

type member struct {
	key         StrategyKey
	fingerprint string
}

type kind uint8

const (
	kindOwnSent kind = iota + 1
	kindHit
	kindMiss
	kindRecorded
)

// A speculative lookup can prove more than absence only after a confirmed
// close of this runner's own opening. Never use a read begun before the ACK.
type postRecovery struct {
	verifyOpen bool // unknown open Levels still require a real answer
	at         time.Time
	holding    uint64
}

type word struct {
	// An early high can appear in search before the preceding low commits.
	// Keep that low's negative answer until its last retry or the next ACK.
	refreshAfter int64
	source       int64  // latest acknowledged anomaly in event time
	holding      uint64 // runner that acknowledged this send, local to this process
	kind         kind
	refresh      bool // first miss of a just recovered unsplit realtime alert
	// at is when the send was acknowledged or the search that found it was
	// sent; firstMiss is the first search of a run of misses.
	at, firstMiss time.Time
	// levels are the Levels of an own send still open: added by the
	// ABNORMAL results this process acknowledged, removed by RECOVERY ones.
	// Nil is not known - a word from a search, or one from before a restart.
	levels []uint32
	// recoveredAt is when the broker took a RECOVERY of the alert a search
	// found or the record holds, zero for none.
	recoveredAt time.Time
}

// life is how long a word is current; past it the next question has the
// fingerprint asked again.
func (w word) life() time.Duration {
	switch w.kind {
	case kindOwnSent:
		return OwnLife
	case kindHit:
		return HitLife
	case kindRecorded:
		return 0
	}
	return MissLife
}

// stands says the word on m still answers. A hit waits HitWaits, and so does a
// recorded alert, but once a RECOVERY of its alert was taken no more than its
// life: that alert is over, or open at another Level, which the link is asked.
// The others wait for their life, or for the next rounds of a strategy
// evaluated less often: there is a miss of every series asked about, and a send
// of every event that opened an alert nothing ends, and a longer wait would
// keep them all.
func (c *Copy) stands(m member, w word, now time.Time) bool {
	waits := HitWaits
	switch {
	case w.kind == kindOwnSent || w.kind == kindMiss:
		waits = max(w.life(), untrackedPeriods*c.tracked[m.key].period)
	case !w.recoveredAt.IsZero():
		waits = w.life()
	}
	return now.Sub(w.at) <= waits
}

func (w word) dueForRefresh(now time.Time) bool {
	return w.kind == kindMiss && !w.judgedMiss() && now.Unix() > w.refreshAfter && now.Sub(w.firstMiss) >= MissMinAge
}

// judgedMiss is a miss that is the link's word: its run lasted MissMinAge.
func (w word) judgedMiss() bool {
	return w.kind == kindMiss && w.at.Sub(w.firstMiss) >= MissMinAge
}

// Tracking is when a strategy was last tracked, and how often it is evaluated:
// the longest period of its items', each of which tracks it by its own.
type Tracking struct {
	at, longestAt time.Time
	period        time.Duration
}

// Again is the tracking of the strategy once an item of it evaluated every
// period is evaluated now.
func (t Tracking) Again(period time.Duration, now time.Time) Tracking {
	if period >= t.period || now.Sub(t.longestAt) > UntrackedAfter(t.period) {
		t.period, t.longestAt = period, now
	}
	t.at = now
	return t
}

// Gone says the strategy went untracked for UntrackedAfter.
func (t Tracking) Gone(now time.Time) bool { return now.Sub(t.at) > UntrackedAfter(t.period) }

// heldRecovery is a RECOVERY the gate holds for want of the link's answer:
// kept until one passes, an ABNORMAL or a close of the series is sent, a
// search finds no alert of it, or its strategy is evaluated here no more. It
// is kept apart from the words, so that an answer lost before it was used
// still shows as a recovery held, and since when.
type heldRecovery struct {
	since, last time.Time
	rounds      int
	// open is set once a search found its alert active.
	open bool
}

// Copy is the copy. Its lookups are memory only.
type Copy struct {
	checks     chan struct{}
	checkFrom  time.Time
	checkCount int
	options    Options

	mu    sync.Mutex
	words map[member]word
	// open counts, per strategy, the words that are a send or a hit,
	// current or not: a screen, never an answer.
	open    map[StrategyKey]int
	queued  map[member]*postRecovery
	tracked map[StrategyKey]Tracking
	held    map[member]heldRecovery
	// heldTold is when Options.Held was last told.
	heldTold time.Time
	batch    int
	// unsupported is set while the link answers it cannot search: from its
	// first such answer to the next search it answers. retryAt is when the
	// copy asks again, retryWait the wait that set it.
	unsupported bool
	// refused is set from the link's first 401 or 403 to the next search it
	// answers: the run Refused is told about once.
	refused   bool
	retryAt   time.Time
	retryWait time.Duration
	answers   map[Answer]uint64
	outcomes  map[string]uint64
	// forgotten counts the misses ForgetMisses let go of.
	forgotten uint64
}

// New builds the copy.
func New(options Options) (*Copy, error) {
	if options.Link == nil || options.EventSourceID == "" {
		return nil, errors.New("alarmd activecopy: a link and the event source are required")
	}
	if options.Now == nil {
		options.Now = time.Now
	}
	return &Copy{checks: make(chan struct{}, 1), options: options, words: map[member]word{}, open: map[StrategyKey]int{}, queued: map[member]*postRecovery{}, tracked: map[StrategyKey]Tracking{},
		held: map[member]heldRecovery{}, batch: BatchSize, answers: map[Answer]uint64{}, outcomes: map[string]uint64{}}, nil
}

// Linked says a link stands behind the copy (execution.OpenAlertLink).
func (c *Copy) Linked() bool { return c != nil }

// Contains is the recovery gate's question (contract.OpenAlertSet): pass a
// RECOVERY only on this process's own send or a current search hit.
func (c *Copy) Contains(tenantID, strategyID, fingerprint string) bool {
	if c == nil {
		return false
	}
	m := member{key: StrategyKey{TenantID: tenantID, StrategyID: strategyID}, fingerprint: fingerprint}
	now := c.options.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	answer, open := c.lookup(m, now)
	c.answers[answer]++
	switch answer {
	case AnswerUnknown, AnswerFull, AnswerLinkUnsupported:
		c.hold(m, now)
	default:
		// Passed, or a search found no alert of it to recover.
		delete(c.held, m)
	}
	return open
}

// hold notes a RECOVERY the gate holds for want of an answer. Called with
// the lock held.
func (c *Copy) hold(m member, now time.Time) {
	held, ok := c.held[m]
	if !ok {
		if len(c.held) >= MaxEntries {
			return
		}
		held.since = now
	}
	held.last = now
	held.rounds++
	c.held[m] = held
}

// Holds is the no-data end's question (execution.OpenAlertJudge): judged
// only on a send, a current hit, or a miss run of at least MissMinAge.
func (c *Copy) Holds(tenantID, strategyID, fingerprint string) (held, judged bool) {
	if c == nil {
		return false, false
	}
	m := member{key: StrategyKey{TenantID: tenantID, StrategyID: strategyID}, fingerprint: fingerprint}
	c.mu.Lock()
	defer c.mu.Unlock()
	answer, open := c.lookup(m, c.options.Now())
	c.answers[answer]++
	switch answer {
	case AnswerOwnSent, AnswerSearchHit, AnswerRecorded:
		return open, true
	case AnswerSearchMiss:
		return false, true
	}
	return false, false
}

// ExcludesRecovery requires a stable miss or a closed episode witnessed
// by this same runner AND a negative search after the recovery ACK. It
// never turns a young miss into a judged answer for other callers.
func (c *Copy) ExcludesRecovery(holding uint64, tenant, strategy, fingerprint string, through time.Time) bool {
	if c == nil {
		return false
	}
	m := member{key: StrategyKey{TenantID: tenant, StrategyID: strategy}, fingerprint: fingerprint}
	now := c.options.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	w := c.words[m]
	_, pending := c.queued[m]
	expires := w.at.Add(MissLife)
	if pending || w.kind != kindMiss || !now.Before(expires) || !through.Before(expires) {
		return false
	}
	if w.judgedMiss() {
		return true
	}
	if holding == 0 || w.holding != holding || !w.refresh {
		return false
	}
	w.refreshAfter = max(w.refreshAfter, through.Unix())
	c.words[m] = w
	return true
}

// Known is what the copy knows of a fingerprint without queueing it: the
// superseded-identity close judges only on the copy's existing word (an
// offer is not a decision the copy refreshes for). held is a send or a
// current hit, judged also a judged miss.
func (c *Copy) Known(tenantID, strategyID, fingerprint string) (held, judged bool) {
	if c == nil {
		return false, false
	}
	m := member{key: StrategyKey{TenantID: tenantID, StrategyID: strategyID}, fingerprint: fingerprint}
	now := c.options.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	w, ok := c.words[m]
	switch {
	case !ok:
		return false, false
	case !c.stands(m, w, now):
		return false, false
	case w.kind != kindMiss:
		return true, true
	}
	return false, w.judgedMiss()
}

// KnowsOpen says the copy holds a send or a hit, current or not, for some
// fingerprint of the strategy: a screen before Known, never an answer.
func (c *Copy) KnowsOpen(tenantID, strategyID string) bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.open[StrategyKey{TenantID: tenantID, StrategyID: strategyID}] > 0
}

// ForgetMisses lets go of every miss of the given strategies, judged or
// young, any tenant: the next lookup of their fingerprints asks the link
// again, as for one never asked. For the strategies of a Query Group this
// process let go of: given back after another owner held it, an alert that
// owner opened would otherwise read as missed for up to MissLife, its
// RECOVERY held and its no-data end let go of. Sends and hits stay - they
// say an alert is open, which a later search confirms or ends. The
// recoveries held of the strategies are the next owner's to send, and are
// let go of too. Says how many misses it let go of.
func (c *Copy) ForgetMisses(strategyIDs []string) int {
	if c == nil || len(strategyIDs) == 0 {
		return 0
	}
	strategies := make(map[string]struct{}, len(strategyIDs))
	for _, strategy := range strategyIDs {
		strategies[strategy] = struct{}{}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	forgotten := 0
	for m, w := range c.words {
		if _, ours := strategies[m.key.StrategyID]; ours && w.kind == kindMiss {
			c.forget(m)
			forgotten++
		}
	}
	for m := range c.held {
		if _, ours := strategies[m.key.StrategyID]; ours {
			delete(c.held, m)
		}
	}
	c.forgotten += uint64(forgotten)
	return forgotten
}

// set and forget change a word, keeping open. Called with the lock held.
func (c *Copy) set(m member, w word) {
	if old, ok := c.words[m]; ok && old.kind != kindMiss {
		c.open[m.key]--
	}
	c.words[m] = w
	if w.kind != kindMiss {
		c.open[m.key]++
	}
}

func (c *Copy) forget(m member) {
	old, ok := c.words[m]
	if !ok {
		return
	}
	delete(c.words, m)
	if old.kind != kindMiss {
		if c.open[m.key]--; c.open[m.key] <= 0 {
			delete(c.open, m.key)
		}
	}
}

// lookup answers m by its word, and queues it when it has none that answers,
// or one whose life since it was learned is over: that one answers this
// question, and the next has the link's new answer. Called with the lock
// held.
func (c *Copy) lookup(m member, now time.Time) (Answer, bool) {
	if w, ok := c.words[m]; ok && c.stands(m, w, now) {
		// A young miss is asked again only once a search can see what the
		// first could not.
		if now.Sub(w.at) >= w.life() || w.dueForRefresh(now) {
			c.queue(m)
		}
		switch {
		case w.kind == kindOwnSent:
			return AnswerOwnSent, true
		case w.kind == kindHit:
			return AnswerSearchHit, true
		case w.kind == kindRecorded:
			return AnswerRecorded, true
		case w.judgedMiss():
			return AnswerSearchMiss, false
		}
		return AnswerYoungMiss, false
	}
	if !c.queue(m) {
		return AnswerFull, false
	}
	if c.unsupported {
		return AnswerLinkUnsupported, false
	}
	return AnswerUnknown, false
}

// queue adds m to the next pass, within MaxEntries.
func (c *Copy) queue(m member) bool {
	if _, ok := c.queued[m]; ok {
		c.queued[m] = nil
		return true
	}
	if len(c.queued)+len(c.words) >= MaxEntries {
		return false
	}
	c.queued[m] = nil
	return true
}

// Acknowledged takes the envelopes the broker acknowledged: an ABNORMAL is
// the copy's own word that the alert is open; a RECOVERY makes the copy
// forget it, so the next question about the fingerprint is asked of the
// link, and has the link asked again about an alert a search found or the
// record holds. Only envelopes the link sees count: a compatibility-protocol
// one goes elsewhere, and one without a fingerprint opens nothing.
//
// It returns the envelopes that change alarmd's record of the episodes it
// opened (package openepisodes): an ABNORMAL the copy held no own send of
// before - the episode's first, or its first since this process started
// or the strategy was tracked again - and a RECOVERY that ends it. A
// repeated ABNORMAL of an episode returns nothing, so the record is written
// once an episode, not once a round.
//
// The link keeps one alert per fingerprint across its Levels, at the most
// severe Level it was raised to, and resolves it on that Level's RECOVERY
// alone: a RECOVERY of a less severe Level leaves the alert active, and
// ending the episode then would leave the record short of the link.
// So the copy keeps the open Levels of each
// own send, and a RECOVERY ends the episode when it recovers the most
// severe of them or leaves none open; one whose open Levels the copy does
// not know (after a restart, or a series it learned of by a search) keeps
// the episode, the direction the record may err in, which a close that
// settles prunes. A close at every Level (closesTheAlert) ends it whatever
// the copy knows of its Levels.
func (c *Copy) Acknowledged(events []contract.TriggerEventV1) []contract.TriggerEventV1 {
	return c.AcknowledgedBy(0, events)
}

// AcknowledgedBy distinguishes a send by the current runner from one
// still in this process after the group left and returned.
func (c *Copy) AcknowledgedBy(holding uint64, events []contract.TriggerEventV1) []contract.TriggerEventV1 {
	if c == nil || len(events) == 0 {
		return nil
	}
	now := c.options.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	var changed []contract.TriggerEventV1
	for _, event := range events {
		if event.DedupeMD5 == "" || event.StrategyRef == nil || event.LegacyOutput != nil {
			continue
		}
		m := member{key: StrategyKey{TenantID: event.TenantID, StrategyID: event.PlanRef.StrategyID}, fingerprint: event.DedupeMD5}
		delete(c.held, m)
		old, known := c.words[m]
		var levels []uint32
		if known && old.kind == kindOwnSent {
			levels = old.levels
		}
		switch event.EventKind {
		case contract.TriggerEventAbnormal:
			// An ABNORMAL that also recovers the Level the alert is at ends
			// that alert at the link, which opens a new one on the Level it
			// triggers: a new episode, as the same two in two envelopes are.
			if !known || old.kind != kindOwnSent || len(levels) > 0 && recoversAt(event, mostSevere(levels)) {
				changed = append(changed, event)
				levels = nil
			}
			if known || len(c.words)+len(c.queued) < MaxEntries {
				source := event.RecordRef.SourceTime
				if known && old.kind == kindOwnSent {
					source = max(source, old.source)
				}
				c.set(m, word{kind: kindOwnSent, source: source, holding: holding, at: now, levels: openLevels(levels, event.LevelResults)})
			}
			delete(c.queued, m)
		case contract.TriggerEventRecovery:
			if closesTheAlert(event) {
				// Closed at every Level, whichever are open: the episode is
				// over, known to this process or not.
				c.forget(m)
				delete(c.queued, m)
				changed = append(changed, event)
				continue
			}
			if levels == nil {
				// Which Levels are open is not known: the episode stays, and
				// the link is asked whether the alert does. Until it says so,
				// the RECOVERY is sent again for no longer than a hit's life.
				if known && (old.kind == kindHit || old.kind == kindRecorded) {
					old.recoveredAt = now
					c.set(m, old)
					if c.queue(m) && event.UnsplitRealtime && len(event.LevelResults) == 1 {
						c.queued[m] = &postRecovery{at: now, verifyOpen: true}
					}
				}
				continue
			}
			if remaining := openLevels(levels, event.LevelResults); len(remaining) > 0 && !recoversAt(event, mostSevere(levels)) {
				c.set(m, word{kind: kindOwnSent, holding: old.holding, source: old.source, at: old.at, levels: remaining})
				continue
			}
			c.forget(m)
			delete(c.queued, m)
			// Start the two real negative reads now. Waiting another full
			// period for a low can make a new crossing miss the second one.
			if event.UnsplitRealtime && len(event.LevelResults) == 1 && c.queue(m) {
				post := &postRecovery{at: now}
				if old.holding == holding && event.RecordRef.SourceTime > old.source && old.source > 0 {
					post.holding = holding
				}
				c.queued[m] = post
			}
			changed = append(changed, event)
		}
	}
	return changed
}

// closesTheAlert is whether a RECOVERY closes its alert at every Level: the
// close of an alert whose series is gone (016 B16), which the link takes
// whatever Level the alert is at.
func closesTheAlert(event contract.TriggerEventV1) bool {
	return slices.ContainsFunc(event.LevelResults, func(result contract.LevelResultV1) bool {
		return result.Result == contract.LevelResultRecovery &&
			result.DecisionWindow.Recovery.EndedBy == contract.RecoveryEndedBySeriesAbsent
	})
}

// OpenLevels is the Levels of the series' own send still open
// (contract.OpenLevelSet): known only for a series whose ABNORMAL this
// process acknowledged since it was last forgotten.
func (c *Copy) OpenLevels(tenantID, strategyID, fingerprint string) ([]uint32, bool) {
	if c == nil {
		return nil, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	w, ok := c.words[member{key: StrategyKey{TenantID: tenantID, StrategyID: strategyID}, fingerprint: fingerprint}]
	if !ok || w.kind != kindOwnSent || w.levels == nil {
		return nil, false
	}
	return slices.Clone(w.levels), true
}

// mostSevere is the open Level the link keeps the alert at: it raises the
// alert to a more severe Level and never lowers it, so while the most
// severe Level is open no other has been. Most severe is the lowest Level
// id, as the link's severity table and Python rank Levels, not the Plan's
// detect priority, which a strategy may set against the ids.
func mostSevere(open []uint32) standingLevel {
	return standingLevel{id: slices.Min(open)}
}

// openLevels is the open Levels after one envelope's results: an ABNORMAL
// result opens its Level, a RECOVERY one closes it, any other leaves it.
// Always a known set (empty, not nil, when none is open), and a new slice:
// the word's own is never changed in place.
func openLevels(open []uint32, results []contract.LevelResultV1) []uint32 {
	next := make([]uint32, 0, len(open)+len(results))
	next = append(next, open...)
	for _, result := range results {
		at := slices.Index(next, result.LevelID)
		switch {
		case result.Result == contract.LevelResultAbnormal && at < 0:
			next = append(next, result.LevelID)
		case result.Result == contract.LevelResultRecovery && at >= 0:
			next = slices.Delete(next, at, at+1)
		}
	}
	return next
}

// Recorded takes the alerts alarmd's record holds open of a strategy this
// process evaluates for the first time. What the copy knows already stands.
func (c *Copy) Recorded(key StrategyKey, fingerprints []string) {
	if c == nil {
		return
	}
	now := c.options.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, fingerprint := range fingerprints {
		m := member{key: key, fingerprint: fingerprint}
		if _, known := c.words[m]; !known && len(c.words)+len(c.queued) < MaxEntries {
			c.set(m, word{kind: kindRecorded, at: now})
		}
	}
}

// Track notes strategies this process evaluates, every period. A strategy
// tracked again after UntrackedAfter starts from nothing: what it knew may be
// another owner's to change since.
func (c *Copy) Track(period time.Duration, keys ...StrategyKey) {
	if c == nil {
		return
	}
	now := c.options.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	var dropped map[StrategyKey]bool
	for _, key := range keys {
		if last, ok := c.tracked[key]; ok && last.Gone(now) {
			if dropped == nil {
				dropped = map[StrategyKey]bool{}
			}
			dropped[key] = true
		}
		c.tracked[key] = c.tracked[key].Again(period, now)
	}
	if dropped != nil {
		c.dropLocked(func(key StrategyKey) bool { return dropped[key] })
	}
}

// dropLocked lets go of what the copy knows of the strategies, but for the
// hits: one is the link's answer to the last question, and dropped it would be
// asked for and lost again every round of a strategy evaluated further apart
// than the gap. Another owner may have ended its alert since: that is one
// RECOVERY the link has no alert for, and the question it answers has the link
// asked again.
func (c *Copy) dropLocked(drop func(StrategyKey) bool) {
	n := 0
	for m, w := range c.words {
		if drop(m.key) && w.kind != kindHit {
			c.forget(m)
			n++
		}
	}
	for m := range c.queued {
		if drop(m.key) {
			delete(c.queued, m)
			n++
		}
	}
	for m := range c.held {
		if drop(m.key) {
			delete(c.held, m)
		}
	}
	c.outcomes[OutcomeDropped] += uint64(n)
}

// Run runs a pass every PassInterval until ctx ends.
func (c *Copy) Run(ctx context.Context) {
	ticker := time.NewTicker(PassInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			pass, cancel := context.WithTimeout(ctx, passTimeout)
			c.Pass(pass)
			cancel()
		}
	}
}

// Pass asks the link for the queued fingerprints, at most RequestsPerPass
// requests, one at a time, and prunes what aged out.
func (c *Copy) Pass(ctx context.Context) {
	if c == nil {
		return
	}
	now := c.options.Now()
	c.tellHeld(now)
	c.mu.Lock()
	c.pruneLocked(now)
	if c.unsupported && now.Before(c.retryAt) {
		c.mu.Unlock()
		return
	}
	byTenant := map[string][]member{}
	for m := range c.queued {
		byTenant[m.key.TenantID] = append(byTenant[m.key.TenantID], m)
	}
	size := c.batch
	c.mu.Unlock()
	tenants := make([]string, 0, len(byTenant))
	for tenant := range byTenant {
		tenants = append(tenants, tenant)
		sort.Slice(byTenant[tenant], func(i, j int) bool { return less(byTenant[tenant][i], byTenant[tenant][j]) })
	}
	sort.Strings(tenants)
	requests := 0
	for _, tenant := range tenants {
		members := byTenant[tenant]
		for start := 0; start < len(members); start += size {
			if requests == RequestsPerPass || ctx.Err() != nil {
				return
			}
			requests++
			if !c.ask(ctx, tenant, members[start:min(len(members), start+size)]) {
				return
			}
		}
	}
}

// ask sends one batch; false stops the pass. A fingerprint the read
// cannot name is taken out of the batch and counted, so it never holds up
// the rest.
func (c *Copy) ask(ctx context.Context, tenant string, batch []member) bool {
	asked := make([]member, 0, len(batch))
	fingerprints := make([]string, 0, len(batch))
	refused := 0
	for _, m := range batch {
		if !nativeFingerprint(m.fingerprint) {
			refused++
			continue
		}
		asked = append(asked, m)
		fingerprints = append(fingerprints, m.fingerprint)
	}
	if refused > 0 {
		c.mu.Lock()
		for _, m := range batch {
			if !nativeFingerprint(m.fingerprint) {
				delete(c.queued, m)
			}
		}
		c.outcomes[OutcomeFingerprintRefused] += uint64(refused)
		c.mu.Unlock()
	}
	if len(asked) == 0 {
		return true
	}
	batch = asked
	query, err := ReadQuery(c.options.EventSourceID, fingerprints)
	if err != nil {
		c.count(OutcomeReadFailed, 1)
		return true
	}
	sentAt := c.options.Now()
	c.count(OutcomeRequest, 1)
	var items []linkdmanage.Alert
	after := ""
	// One active alert per fingerprint: the batch fits one page. A link
	// that pages anyway is followed for as many pages as the batch could
	// fill, counted as requests.
	for page := 0; ; page++ {
		got, err := c.options.Link.Search(ctx, tenant, query, after, linkdmanage.MaxLimit)
		if err != nil {
			return c.failed(err)
		}
		items = append(items, got.Items...)
		if got.Next == "" {
			break
		}
		if page+1 >= (len(batch)+linkdmanage.MaxLimit-1)/linkdmanage.MaxLimit+1 {
			c.count(OutcomeReadFailed, 1)
			return true
		}
		after = got.Next
		c.count(OutcomeRequest, 1)
	}
	byFingerprint := make(map[string]member, len(batch))
	for _, m := range batch {
		byFingerprint[m.fingerprint] = m
	}
	hit := map[member]bool{}
	foreign := 0
	for _, item := range items {
		m, ok := byFingerprint[item.Fingerprint]
		strategy, labelled := item.Label("strategy_id")
		if !ok || item.EventSourceID != c.options.EventSourceID || item.Status != "active" || item.TenantID != tenant ||
			!labelled || strategy != m.key.StrategyID {
			foreign++
			continue
		}
		hit[m] = true
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.unsupported, c.retryAt, c.retryWait = false, time.Time{}, 0
	c.refused = false
	if c.batch < BatchSize {
		c.batch = min(BatchSize, c.batch*2)
	}
	c.outcomes[OutcomeForeignItem] += uint64(foreign)
	for _, m := range batch {
		if _, still := c.queued[m]; !still {
			// Answered meanwhile by this process's own send, or dropped.
			continue
		}
		if c.words[m].recoveredAt.After(sentAt) {
			// Found before the RECOVERY of it was taken: asked again.
			continue
		}
		post := c.queued[m]
		// A hit within the first refresh cycle can be the alert whose
		// close is still in transit. Keep the question for the next pass.
		// A lasting hit must still answer an unknown-Level recovery.
		if post != nil && (post.at.After(sentAt) || hit[m] && sentAt.Sub(post.at) < PassInterval) {
			continue
		}
		prefetch := post != nil && !post.verifyOpen
		delete(c.queued, m)
		// The link may not have consumed our close yet. A speculative
		// hit never reinstates the alert; the next real low asks as usual.
		if prefetch && hit[m] {
			continue
		}
		if hit[m] {
			c.set(m, word{kind: kindHit, at: sentAt})
			if post != nil && post.verifyOpen {
				// A close may still be in transit on the first usable hit.
				// Keep the hit for real lows, but ask once more. A failed
				// read must not hide an alert that actually stayed open.
				c.queued[m] = nil
			}
			if held, ok := c.held[m]; ok {
				held.open = true
				c.held[m] = held
			}
			c.outcomes[OutcomeHit]++
			continue
		}
		delete(c.held, m)
		w, ok := c.words[m]
		if ok && w.kind == kindMiss {
			w.at = sentAt
		} else {
			w = word{kind: kindMiss, at: sentAt, firstMiss: sentAt, refresh: prefetch}
			if prefetch {
				w.holding = post.holding
			}
		}
		c.set(m, w)
		c.outcomes[OutcomeMiss]++
	}
	return true
}

// failed counts a failed request and says whether the pass goes on.
func (c *Copy) failed(err error) bool {
	switch {
	case linkdmanage.Status(err) == 429:
		c.count(OutcomeLinkBusy, 1)
		return false
	case linkdmanage.Unsupported(err):
		c.count(OutcomeLinkUnsupported, 1)
		c.mu.Lock()
		first := !c.unsupported
		c.unsupported = true
		c.retryWait = min(UnsupportedRetryMax, max(UnsupportedRetryMin, c.retryWait*2))
		c.retryAt = c.options.Now().Add(c.retryWait)
		c.mu.Unlock()
		if first && c.options.Warn != nil {
			c.options.Warn(err)
		}
		return false
	case linkdmanage.Status(err) == http.StatusUnauthorized, linkdmanage.Status(err) == http.StatusForbidden:
		c.count(OutcomeLinkRefused, 1)
		c.mu.Lock()
		first := !c.refused
		c.refused = true
		c.mu.Unlock()
		if first && c.options.Refused != nil {
			c.options.Refused(err)
		}
		return false
	}
	c.count(OutcomeReadFailed, 1)
	if linkdmanage.Status(err) == 502 {
		c.mu.Lock()
		c.batch = max(MinBatchSize, c.batch/2)
		c.mu.Unlock()
	}
	return false
}

// pruneLocked forgets the words that answer no more.
func (c *Copy) pruneLocked(now time.Time) {
	for m, w := range c.words {
		if !c.stands(m, w, now) {
			c.forget(m)
		} else if w.refresh && w.dueForRefresh(now) {
			c.queue(m)
		}
	}
	for m, held := range c.held {
		if now.Sub(held.last) > HitWaits {
			delete(c.held, m)
		}
	}
	// A strategy untracked past the gap is let go whole: its tracked moment
	// and every word on it. Letting the moment go alone made Track see the
	// strategy as new rather than as returning, so its own sends -- kept for
	// OwnLife -- survived the absence: a returning strategy's ABNORMALs then
	// read as repeats, its new episodes were never recorded, and the
	// strategy-wide closes counted it short and were refused.
	var expired map[StrategyKey]bool
	for key, last := range c.tracked {
		if last.Gone(now) {
			delete(c.tracked, key)
			if expired == nil {
				expired = map[StrategyKey]bool{}
			}
			expired[key] = true
		}
	}
	if expired != nil {
		c.dropLocked(func(key StrategyKey) bool { return expired[key] })
	}
}

// HeldRecoveries is the recoveries the gate holds for want of the link's
// answer. One round of holding is how the gate works; Again is the ones held
// longer, which an alert's reader sees as an alert that does not recover.
type HeldRecoveries struct {
	// Held is every one held, Again the ones held two rounds or more, and
	// AgainOpen those of Again whose alert the link's search found active.
	Held, Again, AgainOpen int
	// AgainOldest is how long the longest of Again has been held.
	AgainOldest time.Duration
	// Samples is the longest held of Again, at most MaxHeldSamples.
	Samples []HeldSample
}

// HeldSample is one recovery held past its round.
type HeldSample struct {
	TenantID, StrategyID, Fingerprint string
	Since                             time.Time
	Rounds                            int
	Open                              bool
}

// heldLocked reads the recoveries held. Called with the lock held.
func (c *Copy) heldLocked(now time.Time) HeldRecoveries {
	read := HeldRecoveries{Held: len(c.held)}
	for m, held := range c.held {
		if held.rounds < 2 {
			continue
		}
		read.Again++
		if held.open {
			read.AgainOpen++
		}
		read.AgainOldest = max(read.AgainOldest, now.Sub(held.since))
		if kept := len(read.Samples); kept == MaxHeldSamples && !held.since.Before(read.Samples[kept-1].Since) {
			continue
		}
		read.Samples = append(read.Samples, HeldSample{TenantID: m.key.TenantID, StrategyID: m.key.StrategyID, Fingerprint: m.fingerprint,
			Since: held.since, Rounds: held.rounds, Open: held.open})
		if len(read.Samples) >= MaxHeldSamples {
			read.Samples = longestHeld(read.Samples)
		}
	}
	read.Samples = longestHeld(read.Samples)
	return read
}

// longestHeld orders the samples by how long each has been held and keeps
// MaxHeldSamples of them.
func longestHeld(samples []HeldSample) []HeldSample {
	slices.SortFunc(samples, func(a, b HeldSample) int {
		if order := a.Since.Compare(b.Since); order != 0 {
			return order
		}
		return strings.Compare(a.StrategyID+a.Fingerprint, b.StrategyID+b.Fingerprint)
	})
	return samples[:min(len(samples), MaxHeldSamples)]
}

// tellHeld tells Options.Held the recoveries held past their round, every
// HeldReportEvery while there are any.
func (c *Copy) tellHeld(now time.Time) {
	if c.options.Held == nil {
		return
	}
	var read HeldRecoveries
	c.mu.Lock()
	if c.heldTold.IsZero() || now.Sub(c.heldTold) >= HeldReportEvery {
		if read = c.heldLocked(now); read.Again > 0 {
			c.heldTold = now
		}
	}
	c.mu.Unlock()
	if read.Again > 0 {
		c.options.Held(read)
	}
}

func (c *Copy) count(outcome string, n int) {
	c.mu.Lock()
	c.outcomes[outcome] += uint64(n)
	c.mu.Unlock()
}

// Stats is the copy's counts and sizes.
type Stats struct {
	Answers  map[Answer]uint64
	Outcomes map[string]uint64
	Known    int
	Queued   int
	// Unsupported is a link that answers it cannot search, until it answers
	// a search again.
	Unsupported bool
	// MissesForgotten is the misses ForgetMisses let go of.
	MissesForgotten uint64
	// Held is the recoveries the gate holds for want of the link's answer.
	Held HeldRecoveries
}

// Stats reads the counts, every word present.
func (c *Copy) Stats() Stats {
	stats := Stats{Answers: make(map[Answer]uint64, len(Answers)), Outcomes: make(map[string]uint64, len(Outcomes))}
	for _, answer := range Answers {
		stats.Answers[answer] = 0
	}
	for _, outcome := range Outcomes {
		stats.Outcomes[outcome] = 0
	}
	if c == nil {
		return stats
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for answer, n := range c.answers {
		stats.Answers[answer] = n
	}
	for outcome, n := range c.outcomes {
		stats.Outcomes[outcome] = n
	}
	stats.Known, stats.Queued, stats.Unsupported = len(c.words), len(c.queued), c.unsupported
	stats.MissesForgotten = c.forgotten
	stats.Held = c.heldLocked(c.options.Now())
	return stats
}

func less(a, b member) bool {
	if a.key.StrategyID != b.key.StrategyID {
		return a.key.StrategyID < b.key.StrategyID
	}
	return a.fingerprint < b.fingerprint
}
