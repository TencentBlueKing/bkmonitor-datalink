// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2025 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package fleet

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/go-redis/redis/v8"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/redisscript"
)

// Publishing a snapshot per replica keeps the read side free of fan-out: any
// replica answers for the whole deployment by reading what the others wrote,
// so the API needs no topology awareness and no peer discovery.
//
// Both bounds below are enforced rather than advisory. An unenforced cap is
// worse than none: it reads as a guarantee in configuration and is discovered
// to be absent only when the data has already grown.
const (
	// DefaultTTL keeps a snapshot readable for a few publishing intervals, so a
	// single slow round does not make a live replica look missing, while a
	// stopped replica disappears rather than lingering as stale truth.
	DefaultTTL = 2 * time.Minute
	// DefaultMaxAnomalyBytes bounds the encoded anomaly list rather than its
	// length, because length does not bound what actually gets written: one
	// anomaly carries up to maxStrategiesPerQueryGroup strategy references, so
	// records differ in size by about four times.
	//
	// The budget is set above what a replica can realistically produce and below
	// what the tracker's own bound allows. A replica owning every object of a
	// deployment this size reports at most a few hundred anomalies at roughly
	// 500 bytes each, and under two megabytes even if every one of them carried
	// a full strategy list; the tracker permits far more objects than that, and
	// that case is what this stops.
	//
	// The previous bound was a flat 200 records, which sat below the population
	// a healthy deployment reports during an incident -- so it truncated during
	// normal operation, which is when the list is worth reading. A bound that
	// fires routinely is not a safety valve.
	//
	// The full count travels alongside the list either way, so reaching the
	// bound is visible as truncation instead of silently shortening it.
	DefaultMaxAnomalyBytes = 2 << 20
)

// RedisStore publishes and reads replica snapshots on the control plane.
type RedisStore struct {
	client          redis.Cmdable
	prefix          string
	ttl             time.Duration
	maxAnomalyBytes int
	meter           StoreMeter
	// admitLoad asks the observation memory line for what a load of
	// snapshots will hold decoded (AdmitLoads); nil admits every load.
	// holdLoad holds it instead, for a page that releases it when its answer
	// is written (HoldLoads).
	admitLoad func(bytes uint64) bool
	holdLoad  func(bytes uint64) (release func(), held bool)
	// ownedWritten is, by replica, the digest of the owned list this store
	// last wrote: a publish whose set is the same only extends the list's
	// life, and writes it whole again when it is gone.
	ownedMu      sync.Mutex
	ownedWritten map[string]SetDigest
}

// ErrSnapshotsDeferred is a load of snapshots the observation memory line
// had no room for: nothing was read.
var ErrSnapshotsDeferred = errors.New("alarmd fleet: snapshots deferred: no room under the observation memory line")

// snapshotDecodedCharge is how many times its length a snapshot holds once
// decoded, which a load is admitted as: measured 2.80 on a replica of half
// a megabyte.
const snapshotDecodedCharge = 3

// AdmitLoads has every load of snapshots a reader asks for (Load: the
// objects route, the diagnosis, the strategy standing) ask admit for what
// the snapshots will hold decoded -- their lengths, read first, times
// snapshotDecodedCharge -- before any is read, and read none when it says
// no (ErrSnapshotsDeferred). A view is read whole or not at all. The
// verdict scrape's read does not ask (loadUnadmitted).
func (store *RedisStore) AdmitLoads(admit func(bytes uint64) bool) {
	if store != nil {
		store.admitLoad = admit
	}
}

// HoldLoads has a load a page reads under its collector of holds
// (pageHolds) hold what the snapshots and the view built of them come to --
// their lengths times pageReadCharge -- instead of being admitted, the hold
// kept on the collector and released with it once the page's answer is
// written. A load under no collector is admitted as AdmitLoads says; a view
// kept past its page is admitted as it is kept (admitKept).
func (store *RedisStore) HoldLoads(hold func(bytes uint64) (release func(), held bool)) {
	if store != nil {
		store.holdLoad = hold
	}
}

// admitKept asks the memory line for a view kept past the page that read
// it, as AdmitLoads's admit; nil admits it.
func (store *RedisStore) admitKept(bytes uint64) bool {
	if store == nil || store.admitLoad == nil {
		return true
	}
	return store.admitLoad(bytes)
}

// StoreMeter is what the store reports its own Redis traffic to. A fleet
// view is one MGET over every replica's snapshot and it runs on every page
// load and every OB channel invocation, but it rides the state store's
// connection: on a running deployment the per-connection counters could not
// tell two hundred views a minute from the baseline's own drift. These are
// written by this store alone, so a difference over a window is the views'.
type StoreMeter interface {
	// SnapshotPublished is the size of the snapshot just written.
	SnapshotPublished(bytes int)
	// SnapshotsLoaded is one view's read: how many snapshots came back and
	// how many bytes they were.
	SnapshotsLoaded(loaded int, bytes int)
	// SummaryPublished is the size of the summary just written beside the
	// snapshot.
	SummaryPublished(bytes int)
	// SummariesLoaded and OwnedLoaded are one summarized read: the summaries,
	// and the owned lists read when the digests disagreed.
	SummariesLoaded(loaded int, bytes int)
	OwnedLoaded(loaded int, bytes int)
}

// Meter attaches a meter to the store. Nil leaves it unmetered, which is
// what a test or a tool that is not a running replica gets.
func (store *RedisStore) Meter(meter StoreMeter) {
	if store != nil {
		store.meter = meter
	}
}

// NewRedisStore builds a store. A non-positive ttl or cap falls back to the
// package default rather than meaning "unbounded".
func NewRedisStore(client redis.Cmdable, prefix string, ttl time.Duration, maxAnomalyBytes int) (*RedisStore, error) {
	if client == nil {
		return nil, errors.New("alarmd fleet: Redis client is required")
	}
	if prefix == "" {
		return nil, errors.New("alarmd fleet: key prefix is required")
	}
	if ttl <= 0 {
		ttl = DefaultTTL
	}
	if maxAnomalyBytes <= 0 {
		maxAnomalyBytes = DefaultMaxAnomalyBytes
	}
	return &RedisStore{client: client, prefix: prefix, ttl: ttl, maxAnomalyBytes: maxAnomalyBytes}, nil
}

// TTL reports how long a published snapshot stays readable. Callers use it to
// keep their freshness budget shorter, so a replica that stops publishing is
// seen as stale before it is seen as absent.
func (store *RedisStore) TTL() time.Duration { return store.ttl }

// snapshotKey is where a replica on an earlier build wrote its snapshot as
// JSON, compressedSnapshotKey where this build writes it compressed
// (snapshot_codec.go). A key of its own rather than the earlier one in a new
// form: through a rolling update a reader on the earlier build reads only
// snapshotKey, and finds a replica on this build without a snapshot, as it
// finds one that has not published - the replica's rows missing from its
// page until it is updated too - where a compressed value under the key it
// reads would fail its whole read of the deployment. Its health is read from
// the summaries, which keep their form. A reader on this build reads either.
func (store *RedisStore) snapshotKey(replica string) string {
	return store.replicaKey("fleet-snapshot", replica)
}

func (store *RedisStore) compressedSnapshotKey(replica string) string {
	return store.replicaKey("fleet-snapshot-z", replica)
}

// summaryKey and ownedKey are the keys a replica's summary and its owned
// list are written to, beside its snapshot.
func (store *RedisStore) summaryKey(replica string) string {
	return store.replicaKey("fleet-summary", replica)
}

func (store *RedisStore) ownedKey(replica string) string {
	return store.replicaKey("fleet-owned", replica)
}

// lookbackPlanKey is where the control plane keeps its lookback plan set:
// one key for the deployment, under the fleet's prefix.
func (store *RedisStore) lookbackPlanKey() string {
	return store.prefix + ":lookback-plan"
}

// LookbackPlanEntry is one Query Group of the control plane's lookback plan
// set as it is kept: the rung its late series were seen at and when the
// entry expires.
type LookbackPlanEntry struct {
	Rung        int   `json:"rung"`
	ExpiresAtMs int64 `json:"expires_at_ms"`
}

// SaveLookbackPlan writes the control plane's whole lookback plan set, to
// live until its latest entry expires: a deployment that stops planning
// leaves nothing behind. An empty set deletes the key.
//
// A plain SET, like the fleet control record: during a takeover the previous
// Leader may still save once before it learns it lost the lease, over what
// the new one loaded. What it writes is advice that expires within
// lookback.PlanLife, and the new Leader's next change of the set writes it
// whole again; a restart in between plans from the older set, which a
// Worker's own samples override anyway.
func (store *RedisStore) SaveLookbackPlan(ctx context.Context, entries map[string]LookbackPlanEntry, now time.Time) error {
	var latest int64
	for _, entry := range entries {
		latest = max(latest, entry.ExpiresAtMs)
	}
	life := time.Duration(latest-now.UnixMilli()) * time.Millisecond
	if len(entries) == 0 || life <= 0 {
		if err := store.client.Del(ctx, store.lookbackPlanKey()).Err(); err != nil {
			return fmt.Errorf("alarmd fleet: clear lookback plan: %w", err)
		}
		return nil
	}
	payload, err := json.Marshal(entries)
	if err != nil {
		return fmt.Errorf("alarmd fleet: encode lookback plan: %w", err)
	}
	if err := store.client.Set(ctx, store.lookbackPlanKey(), payload, life).Err(); err != nil {
		return fmt.Errorf("alarmd fleet: save lookback plan: %w", err)
	}
	return nil
}

// LoadLookbackPlan reads the control plane's lookback plan set, without the
// entries expired by now: a set read after a longer gap than an entry's life
// is empty whatever the key held.
func (store *RedisStore) LoadLookbackPlan(ctx context.Context, now time.Time) (map[string]LookbackPlanEntry, error) {
	payload, err := store.client.Get(ctx, store.lookbackPlanKey()).Bytes()
	if errors.Is(err, redis.Nil) {
		return map[string]LookbackPlanEntry{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("alarmd fleet: read lookback plan: %w", err)
	}
	var entries map[string]LookbackPlanEntry
	if err := json.Unmarshal(payload, &entries); err != nil {
		return nil, fmt.Errorf("alarmd fleet: decode lookback plan: %w", err)
	}
	for queryGroup, entry := range entries {
		if entry.ExpiresAtMs <= now.UnixMilli() {
			delete(entries, queryGroup)
		}
	}
	if entries == nil {
		entries = map[string]LookbackPlanEntry{}
	}
	return entries, nil
}

// lookbackKey is where a replica's lookback late list is written, beside
// its snapshot.
func (store *RedisStore) lookbackKey(replica string) string {
	return store.replicaKey("fleet-lookback", replica)
}

// seriesPlansKey is where a replica's series plan readings are written,
// beside its snapshot.
func (store *RedisStore) seriesPlansKey(replica string) string {
	return store.replicaKey("fleet-series-plans", replica)
}

// LoadSeriesPlans reads the named replicas' series plan readings: by replica,
// each realtime Query Group it holds and what it observed of it. A replica
// with none readable is absent - expired with its snapshot, or of a build
// before them - and is no reading, never zero.
func (store *RedisStore) LoadSeriesPlans(ctx context.Context, replicas []string) (map[string]map[string]SeriesPlanReading, error) {
	readings := make(map[string]map[string]SeriesPlanReading, len(replicas))
	var decodeErr error
	_, err := store.read(ctx, replicas, store.seriesPlansKey, nil, func(index int, text string) error {
		var reading map[string]SeriesPlanReading
		if err := json.Unmarshal([]byte(text), &reading); err != nil {
			decodeErr = fmt.Errorf("alarmd fleet: decode series plan readings for %s: %w", replicas[index], err)
			return decodeErr
		}
		readings[replicas[index]] = reading
		return nil
	})
	if err != nil && decodeErr == nil {
		return nil, fmt.Errorf("alarmd fleet: read series plan readings: %w", err)
	}
	if decodeErr != nil {
		return nil, decodeErr
	}
	return readings, nil
}

func (store *RedisStore) replicaKey(kind, replica string) string {
	digest := sha256.Sum256([]byte(replica))
	return store.prefix + ":" + kind + ":" + hex.EncodeToString(digest[:])
}

// withinAnomalyBudget keeps the longest prefix of the list that fits the budget.
// The caller has already sorted by age, so the prefix is the oldest objects --
// the ones that have been wrong longest -- rather than an arbitrary subset that
// changes on every tick.
func withinAnomalyBudget(anomalies []Anomaly, budget int) []Anomaly {
	if budget <= 0 {
		return anomalies
	}
	spent := 0
	for index, anomaly := range anomalies {
		encoded, err := json.Marshal(anomaly)
		if err != nil {
			// Cut here rather than publish a list whose size cannot be accounted
			// for. The count beside it still reports the untruncated total, so
			// the gap stays visible.
			return anomalies[:index]
		}
		// The separator that joins this record to the previous one counts too;
		// a budget that ignores it is not the size of what gets written.
		spent += len(encoded) + 1
		if spent > budget {
			return anomalies[:index]
		}
	}
	return anomalies
}

// withinObjectBudget keeps the longest prefix of the identifier list that fits.
// The list is sorted, so the prefix is stable between ticks rather than an
// arbitrary subset that changes on every publish.
func withinObjectBudget(objects []string, budget int) []string {
	if budget <= 0 {
		return objects
	}
	spent := 0
	for index, object := range objects {
		spent += len(object) + 3 // quotes and separator
		if spent > budget {
			return objects[:index]
		}
	}
	return objects
}

// Publish writes this replica's snapshot, truncating the anomaly list to the
// configured byte budget. TotalAnomalies always carries the untruncated count so
// the reader can tell a short list from a complete one.
func (store *RedisStore) Publish(ctx context.Context, snapshot Snapshot) error {
	snapshot, err := store.written(snapshot)
	if err != nil {
		return err
	}
	payload, err := encodedSnapshot(snapshot)
	if err != nil {
		return err
	}
	if err := store.client.Set(ctx, store.compressedSnapshotKey(snapshot.Replica), payload, store.ttl).Err(); err != nil {
		return fmt.Errorf("alarmd fleet: publish snapshot: %w", err)
	}
	if store.meter != nil {
		store.meter.SnapshotPublished(len(payload))
	}
	return nil
}

// encodedSnapshot is a snapshot as it is stored: its JSON compressed.
func encodedSnapshot(snapshot Snapshot) ([]byte, error) {
	raw, err := json.Marshal(snapshot)
	if err != nil {
		return nil, fmt.Errorf("alarmd fleet: encode snapshot: %w", err)
	}
	return encodeSnapshotPayload(raw)
}

// PublishSummarized writes this replica's snapshot as Publish does, and
// beside it its summary and its whole owned list, in one script, and
// returns the summary it wrote: a
// reader finds the three from one publish, or the three from the one before
// until they expire -- never a summary of one snapshot beside another. The
// summary is of the snapshot as written, its rows decided at stallAfter; its
// owned digest and list are the whole set, before the snapshot's list is cut.
//
// The owned list is kept once, in its own key: the snapshot is written
// without one, and a reader takes the list from the key (loadEach). The key
// is written whole when the set differs from the one this store wrote last,
// and otherwise only has its life extended; found gone, it is written whole
// in a second run of the script.
func (store *RedisStore) PublishSummarized(ctx context.Context, snapshot Snapshot, stallAfter time.Duration) (ReplicaSummary, error) {
	owned := snapshot.OwnedObjects
	snapshot, err := store.written(snapshot)
	if err != nil {
		return ReplicaSummary{}, err
	}
	summary := SummaryOf(snapshot, owned, stallAfter)
	snapshot.OwnedObjects, snapshot.OwnedInKey = nil, true
	payload, err := encodedSnapshot(snapshot)
	if err != nil {
		return ReplicaSummary{}, err
	}
	summaryPayload, err := json.Marshal(summary)
	if err != nil {
		return ReplicaSummary{}, fmt.Errorf("alarmd fleet: encode summary: %w", err)
	}
	if owned == nil {
		owned = []string{}
	}
	ownedPayload, err := json.Marshal(owned)
	if err != nil {
		return ReplicaSummary{}, fmt.Errorf("alarmd fleet: encode owned objects: %w", err)
	}
	late := withinLookbackBudget(snapshot.LookbackLate, store.maxAnomalyBytes)
	latePayload, err := json.Marshal(late)
	if err != nil {
		return ReplicaSummary{}, fmt.Errorf("alarmd fleet: encode lookback late list: %w", err)
	}
	seriesPlansPayload, err := json.Marshal(snapshot.SeriesPlans)
	if err != nil {
		return ReplicaSummary{}, fmt.Errorf("alarmd fleet: encode series plan readings: %w", err)
	}
	ttl := max(store.ttl.Milliseconds(), 1)
	keys := []string{store.compressedSnapshotKey(snapshot.Replica), store.summaryKey(snapshot.Replica), store.ownedKey(snapshot.Replica),
		store.lookbackKey(snapshot.Replica), store.snapshotKey(snapshot.Replica), store.seriesPlansKey(snapshot.Replica)}
	store.ownedMu.Lock()
	same := store.ownedWritten[snapshot.Replica] == summary.Owned
	store.ownedMu.Unlock()
	for _, whole := range []bool{!same, true} {
		ownedArg := []byte(nil)
		if whole {
			ownedArg = ownedPayload
		}
		result, err := publishSummarizedWrite.Run(ctx, store.client, keys, payload, summaryPayload, ownedArg, ttl, latePayload,
			boolArg(whole), seriesPlansPayload).Int()
		if err != nil {
			return ReplicaSummary{}, fmt.Errorf("alarmd fleet: publish snapshot and summary: %w", err)
		}
		if result == 1 {
			break
		}
		// The list was gone (it outlived no publish of the same set, or the
		// server lost it): written whole now.
	}
	store.ownedMu.Lock()
	if store.ownedWritten == nil {
		store.ownedWritten = map[string]SetDigest{}
	}
	store.ownedWritten[snapshot.Replica] = summary.Owned
	store.ownedMu.Unlock()
	if store.meter != nil {
		store.meter.SnapshotPublished(len(payload))
		store.meter.SummaryPublished(len(summaryPayload))
	}
	return summary, nil
}

func boolArg(value bool) string {
	if value {
		return "1"
	}
	return "0"
}

// publishSummarizedWrite sets a replica's compressed snapshot, summary,
// lookback late list and series plan readings, each with the store's life, and its owned list whole
// when ARGV[6] says so, else only the list's life, as one script rather than
// a MULTI/EXEC (see redisatomic for why); and lets go of the JSON snapshot an
// earlier build left, which a reader on this build would never read again
// and one on the earlier build would read stale. It answers 0 for a list
// that was to have its life extended and was gone, having written the rest:
// the caller runs it again with the list whole. A script of its own rather
// than a redisatomic write, which answers nothing, for that answer is read.
// The keys share no hash tag: like the activation scripts
// (controlplane/activation_rebuild.go) this runs on a standalone or Sentinel
// server, and the configuration refuses Cluster (config/redis.go).
var publishSummarizedWrite = redisscript.New("fleet_publish_summarized", `
redis.call('SET', KEYS[1], ARGV[1], 'PX', ARGV[4])
redis.call('SET', KEYS[2], ARGV[2], 'PX', ARGV[4])
redis.call('SET', KEYS[4], ARGV[5], 'PX', ARGV[4])
redis.call('SET', KEYS[6], ARGV[7], 'PX', ARGV[4])
redis.call('DEL', KEYS[5])
if ARGV[6] == '1' then
  redis.call('SET', KEYS[3], ARGV[3], 'PX', ARGV[4])
  return 1
end
return redis.call('PEXPIRE', KEYS[3], ARGV[4])
`)

// written is the snapshot as it is written: checked, its totals at least
// its lists, and its lists cut to the budget.
func (store *RedisStore) written(snapshot Snapshot) (Snapshot, error) {
	if snapshot.Replica == "" {
		return snapshot, errors.New("alarmd fleet: snapshot requires a replica identity")
	}
	if snapshot.TakenAt.IsZero() {
		return snapshot, errors.New("alarmd fleet: snapshot requires a capture time")
	}
	if snapshot.TotalAnomalies < len(snapshot.Anomalies) {
		snapshot.TotalAnomalies = len(snapshot.Anomalies)
	}
	if snapshot.TotalDemoted < len(snapshot.Demoted) {
		snapshot.TotalDemoted = len(snapshot.Demoted)
	}
	if snapshot.TotalUndecidable < len(snapshot.Undecidable) {
		snapshot.TotalUndecidable = len(snapshot.Undecidable)
	}
	if snapshot.TotalByDesign < len(snapshot.ByDesign) {
		snapshot.TotalByDesign = len(snapshot.ByDesign)
	}
	// Each column gets the budget, rather than the two sharing one. Sharing would
	// let a long pool shorten the anomaly list, which is the reading this package
	// exists to prevent -- and it would do it during exactly the backend outage
	// that fills the pool.
	// The owned set gets the same budget and the same treatment: Owned keeps the
	// true count, so a replica past the budget publishes a short set beside a
	// full count. The aggregate notices the shortfall and refuses to compare,
	// rather than reporting set arithmetic done on half the objects.
	snapshot.OwnedObjects = withinObjectBudget(snapshot.OwnedObjects, store.maxAnomalyBytes)
	// The due lists likewise, each its own budget, cut on a copy so the
	// caller's lists stay whole, and each cut said: a cut list is a lower
	// bound and the page must never present it as the exact count.
	if snapshot.Due != nil {
		due := *snapshot.Due
		late, overdue, never := withinObjectBudget(due.Late, store.maxAnomalyBytes),
			withinObjectBudget(due.Overdue, store.maxAnomalyBytes), withinObjectBudget(due.Never, store.maxAnomalyBytes)
		due.LateCut = due.LateCut || len(late) < len(due.Late)
		due.OverdueCut = due.OverdueCut || len(overdue) < len(due.Overdue)
		due.NeverCut = due.NeverCut || len(never) < len(due.Never)
		due.Late, due.Overdue, due.Never = late, overdue, never
		snapshot.Due = &due
	}
	held := withinReadHoldBudget(snapshot.ReadHolds, store.maxAnomalyBytes)
	snapshot.ReadHoldsCut = snapshot.ReadHoldsCut || len(held) < len(snapshot.ReadHolds)
	snapshot.ReadHolds = held
	snapshot.Anomalies = withinAnomalyBudget(snapshot.Anomalies, store.maxAnomalyBytes)
	snapshot.Demoted = withinAnomalyBudget(snapshot.Demoted, store.maxAnomalyBytes)
	snapshot.Undecidable = withinAnomalyBudget(snapshot.Undecidable, store.maxAnomalyBytes)
	snapshot.ByDesign = withinAnomalyBudget(snapshot.ByDesign, store.maxAnomalyBytes)
	return snapshot, nil
}

// Load reads the named replicas' snapshots. A replica with no readable snapshot
// is simply absent from the result: the caller turns that into a gap, because
// only the caller knows which replicas were expected.
//
// A decode failure is reported rather than skipped. Silently dropping a corrupt
// snapshot would shorten the anomaly list, which is the exact reading this
// package exists to prevent.
func (store *RedisStore) Load(ctx context.Context, replicas []string) ([]Snapshot, error) {
	return store.load(ctx, replicas, store.admitLoad != nil || store.holdLoad != nil)
}

// loadUnadmitted is Load without asking the memory line: the reads a
// verdict is decided from (the scrape, and the health route's reads of
// replicas that published no summary). The verdict must not turn unknown because observation is
// short of memory -- which is when detection is busiest -- so it reads
// whatever the line says, until it reads replicas' summaries instead.
func (store *RedisStore) loadUnadmitted(ctx context.Context, replicas []string) ([]Snapshot, error) {
	return store.load(ctx, replicas, false)
}

func (store *RedisStore) load(ctx context.Context, replicas []string, admitted bool) ([]Snapshot, error) {
	snapshots := make([]Snapshot, 0, len(replicas))
	if err := store.loadEach(ctx, replicas, admitted, func(snapshot Snapshot) { snapshots = append(snapshots, snapshot) }); err != nil {
		return nil, err
	}
	return snapshots, nil
}

// summarizeUnadmitted reads the named replicas' snapshots as the verdict
// reads them, without asking the memory line, and keeps of each only its
// summary (summaryFromSnapshot): a snapshot is let go once it is
// summarized, where reading them all first held every one decoded at once.
// A replica with no readable snapshot is absent, as from Load.
func (store *RedisStore) summarizeUnadmitted(ctx context.Context, replicas []string, stallAfter time.Duration) ([]ReplicaSummary, error) {
	summaries := make([]ReplicaSummary, 0, len(replicas))
	if err := store.loadEach(ctx, replicas, false, func(snapshot Snapshot) {
		summaries = append(summaries, summaryFromSnapshot(snapshot, stallAfter))
	}); err != nil {
		return nil, err
	}
	return summaries, nil
}

// loadEach is load handing keep each snapshot as it is decoded, in order.
// On an error keep may have been handed some of them; the caller drops
// what it kept, as load does.
func (store *RedisStore) loadEach(ctx context.Context, replicas []string, admitted bool, keep func(Snapshot)) error {
	loaded := 0
	var decodeErr error
	var admit func(uint64) bool
	switch holds := pageHoldsOf(ctx); {
	case admitted && holds != nil && store.holdLoad != nil:
		admit = func(total uint64) bool {
			release, held := store.holdLoad(total * pageReadChargeNum / pageReadChargeDen)
			if held {
				holds.add(release, total)
			}
			return held
		}
	case admitted && store.admitLoad != nil:
		// No page reads without a collector: every one reads through the
		// shared read, which brings its own. A reader that does not is
		// admitted until the next collection, rather than read unasked.
		admit = func(total uint64) bool { return store.admitLoad(total * snapshotDecodedCharge) }
	}
	bytes, err := store.readSnapshots(ctx, replicas, admit, func(index int, stored string) error {
		raw, err := decodeSnapshotPayload([]byte(stored))
		if err != nil {
			decodeErr = fmt.Errorf("alarmd fleet: decode snapshot for %s: %w", replicas[index], err)
			return decodeErr
		}
		var snapshot Snapshot
		if err := json.Unmarshal(raw, &snapshot); err != nil {
			decodeErr = fmt.Errorf("alarmd fleet: decode snapshot for %s: %w", replicas[index], err)
			return decodeErr
		}
		if snapshot.Replica != replicas[index] {
			decodeErr = fmt.Errorf("alarmd fleet: snapshot for %s reports replica %q", replicas[index], snapshot.Replica)
			return decodeErr
		}
		// A summarized publish keeps the owned list in its own key, not in
		// the snapshot: the reader takes it from there, whole, where an
		// earlier build's snapshot carried it cut to its budget.
		if snapshot.OwnedInKey {
			owned, err := store.ownedOf(ctx, replicas[index])
			if err != nil {
				decodeErr = err
				return decodeErr
			}
			snapshot.OwnedObjects, snapshot.OwnedInKey = owned, false
		}
		// A replica on a build before cause_origin publishes reasons without
		// one: unknown, not physical.
		for row := range snapshot.Anomalies {
			settleCauseOrigin(&snapshot.Anomalies[row])
		}
		keep(snapshot)
		loaded++
		return nil
	})
	if errors.Is(err, ErrSnapshotsDeferred) {
		return err
	}
	if err != nil && decodeErr == nil {
		return fmt.Errorf("alarmd fleet: read snapshots: %w", err)
	}
	// Counted whether or not what came back decoded: a read that decodes
	// badly still cost the round trips and the bytes.
	if store.meter != nil && len(replicas) > 0 {
		store.meter.SnapshotsLoaded(loaded, bytes)
	}
	return decodeErr
}

// LoadSummaries reads the named replicas' summaries. A replica with none
// readable -- one that has not published since this build, or whose summary
// expired -- is absent from the result, and the reader summarizes its
// snapshot instead. A decode failure is reported, as Load reports one.
func (store *RedisStore) LoadSummaries(ctx context.Context, replicas []string) ([]ReplicaSummary, error) {
	summaries := make([]ReplicaSummary, 0, len(replicas))
	var decodeErr error
	bytes, err := store.read(ctx, replicas, store.summaryKey, nil, func(index int, text string) error {
		var summary ReplicaSummary
		if err := json.Unmarshal([]byte(text), &summary); err != nil {
			decodeErr = fmt.Errorf("alarmd fleet: decode summary for %s: %w", replicas[index], err)
			return decodeErr
		}
		if summary.Head.Replica != replicas[index] {
			decodeErr = fmt.Errorf("alarmd fleet: summary for %s reports replica %q", replicas[index], summary.Head.Replica)
			return decodeErr
		}
		summaries = append(summaries, summary)
		return nil
	})
	if err != nil && decodeErr == nil {
		return nil, fmt.Errorf("alarmd fleet: read summaries: %w", err)
	}
	if store.meter != nil && len(replicas) > 0 {
		store.meter.SummariesLoaded(len(summaries), bytes)
	}
	if decodeErr != nil {
		return nil, decodeErr
	}
	return summaries, nil
}

// LoadOwned reads the named replicas' whole owned lists, by replica. A
// replica with none readable is absent from the result.
func (store *RedisStore) LoadOwned(ctx context.Context, replicas []string) (map[string][]string, error) {
	owned := make(map[string][]string, len(replicas))
	var decodeErr error
	bytes, err := store.read(ctx, replicas, store.ownedKey, nil, func(index int, text string) error {
		var list []string
		if err := json.Unmarshal([]byte(text), &list); err != nil {
			decodeErr = fmt.Errorf("alarmd fleet: decode owned objects for %s: %w", replicas[index], err)
			return decodeErr
		}
		owned[replicas[index]] = list
		return nil
	})
	if err != nil && decodeErr == nil {
		return nil, fmt.Errorf("alarmd fleet: read owned objects: %w", err)
	}
	if store.meter != nil && len(replicas) > 0 {
		store.meter.OwnedLoaded(len(owned), bytes)
	}
	if decodeErr != nil {
		return nil, decodeErr
	}
	return owned, nil
}

// LoadLookbackLate reads the named replicas' lookback late lists: by
// replica, the Query Groups its lookback reads directed and the rung each
// was seen late at. A replica with no readable list is absent, as with the
// snapshots.
func (store *RedisStore) LoadLookbackLate(ctx context.Context, replicas []string) (map[string]map[string]int, error) {
	lists := make(map[string]map[string]int, len(replicas))
	var decodeErr error
	_, err := store.read(ctx, replicas, store.lookbackKey, nil, func(index int, text string) error {
		var list map[string]int
		if err := json.Unmarshal([]byte(text), &list); err != nil {
			decodeErr = fmt.Errorf("alarmd fleet: decode lookback late list for %s: %w", replicas[index], err)
			return decodeErr
		}
		lists[replicas[index]] = list
		return nil
	})
	if err != nil && decodeErr == nil {
		return nil, fmt.Errorf("alarmd fleet: read lookback late lists: %w", err)
	}
	if decodeErr != nil {
		return nil, decodeErr
	}
	return lists, nil
}

// withinLookbackBudget keeps as much of a lookback late list as fits the
// budget, the Query Groups in their order, so the cut is the same on every
// publish of the same list.
func withinLookbackBudget(late map[string]int, budget int) map[string]int {
	kept := make(map[string]int, len(late))
	names := make([]string, 0, len(late))
	for queryGroup := range late {
		names = append(names, queryGroup)
	}
	sort.Strings(names)
	used := 2
	for _, queryGroup := range names {
		// "name":rung, plus the comma: the rung is at most two digits.
		cost := len(queryGroup) + 6
		if budget > 0 && used+cost > budget {
			break
		}
		used += cost
		kept[queryGroup] = late[queryGroup]
	}
	return kept
}

// readChunkBytes is the most one MGET of a read asks for: the budget one of
// a snapshot's lists is cut to, so a larger list budget reads in larger
// MGETs with it.
func (store *RedisStore) readChunkBytes() int64 { return int64(store.maxAnomalyBytes) }

// read reads the named replicas' keys of one kind and hands visit each
// value that came back, in order, with the replica's position; it says how
// many bytes came back. The values' lengths are read first, in one pipeline,
// and the values in MGETs of at most maxAnomalyBytes each -- the budget one
// of a snapshot's lists is cut to -- or of one value when that alone is more:
// each MGET's replies are decoded and let go before the next is read, where
// one MGET of every replica held every reply, and a copy of each, beside
// everything decoded from them. A replica with nothing readable is skipped.
//
// admit, when there is one, is asked for the lengths' total before anything
// is read, and a refusal reads nothing (ErrSnapshotsDeferred).
func (store *RedisStore) read(ctx context.Context, replicas []string, key func(string) string, admit func(total uint64) bool,
	visit func(index int, text string) error) (int, error) {
	if len(replicas) == 0 {
		return 0, nil
	}
	keys := make([]string, 0, len(replicas))
	for _, replica := range replicas {
		keys = append(keys, key(replica))
	}
	lengths := make([]*redis.IntCmd, len(keys))
	if _, err := store.client.Pipelined(ctx, func(pipe redis.Pipeliner) error {
		for index, name := range keys {
			lengths[index] = pipe.StrLen(ctx, name)
		}
		return nil
	}); err != nil {
		return 0, err
	}
	if admit != nil {
		total := uint64(0)
		for _, length := range lengths {
			total += uint64(length.Val())
		}
		if !admit(total) {
			return 0, ErrSnapshotsDeferred
		}
	}
	bytes, bound := 0, store.readChunkBytes()
	for start := 0; start < len(keys); {
		end, spent := start, int64(0)
		for end < len(keys) && (end == start || spent+lengths[end].Val() <= bound) {
			spent += lengths[end].Val()
			end++
		}
		// This MGET's replies are referred to in this pass alone: what visit
		// keeps it decodes from them, and they go with the pass.
		values, err := store.client.MGet(ctx, keys[start:end]...).Result()
		if err != nil {
			return bytes, err
		}
		for offset, value := range values {
			if value == nil {
				continue
			}
			text, ok := value.(string)
			if !ok {
				return bytes, fmt.Errorf("value for %s has an unexpected type", replicas[start+offset])
			}
			bytes += len(text)
			if err := visit(start+offset, text); err != nil {
				return bytes, err
			}
		}
		start = end
	}
	return bytes, nil
}

// ownedOf is a replica's whole owned list from its key, nil when it is gone
// (the snapshot is then read as one whose list was cut: Owned more than it
// names).
func (store *RedisStore) ownedOf(ctx context.Context, replica string) ([]string, error) {
	text, err := store.client.Get(ctx, store.ownedKey(replica)).Result()
	if errors.Is(err, redis.Nil) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("alarmd fleet: read owned objects of %s: %w", replica, err)
	}
	if store.meter != nil {
		store.meter.OwnedLoaded(1, len(text))
	}
	var owned []string
	if err := json.Unmarshal([]byte(text), &owned); err != nil {
		return nil, fmt.Errorf("alarmd fleet: decode owned objects for %s: %w", replica, err)
	}
	return owned, nil
}

// readSnapshots is read for the named replicas' snapshots, each from the key
// it was last written to: the compressed key a replica on this build writes,
// else the JSON key one on an earlier build wrote (snapshotKey). In one
// pipeline it reads each replica's two lengths and the compressed value's
// header; admit is asked for what the snapshots hold decoded - a compressed
// one's JSON length from its header, an earlier one's stored length - and
// the values are read in order, in MGETs bounded as read's, and handed visit.
func (store *RedisStore) readSnapshots(ctx context.Context, replicas []string, admit func(total uint64) bool,
	visit func(index int, stored string) error) (int, error) {
	if len(replicas) == 0 {
		return 0, nil
	}
	type found struct {
		zLength, length *redis.IntCmd
		head            *redis.StringCmd
	}
	looks := make([]found, len(replicas))
	if _, err := store.client.Pipelined(ctx, func(pipe redis.Pipeliner) error {
		for index, replica := range replicas {
			looks[index] = found{zLength: pipe.StrLen(ctx, store.compressedSnapshotKey(replica)),
				length: pipe.StrLen(ctx, store.snapshotKey(replica)),
				head:   pipe.GetRange(ctx, store.compressedSnapshotKey(replica), 0, int64(snapshotCodecHeader-1))}
		}
		return nil
	}); err != nil {
		return 0, err
	}
	type pick struct {
		index  int
		key    string
		stored int64
	}
	picks := make([]pick, 0, len(replicas))
	total := uint64(0)
	for index, look := range looks {
		switch {
		case look.zLength.Val() > 0:
			raw, ok := snapshotRawLength([]byte(look.head.Val()))
			if !ok {
				raw = uint64(look.zLength.Val())
			}
			picks = append(picks, pick{index: index, key: store.compressedSnapshotKey(replicas[index]), stored: look.zLength.Val()})
			total += raw
		case look.length.Val() > 0:
			picks = append(picks, pick{index: index, key: store.snapshotKey(replicas[index]), stored: look.length.Val()})
			total += uint64(look.length.Val())
		}
	}
	if admit != nil && !admit(total) {
		return 0, ErrSnapshotsDeferred
	}
	bytes, bound := 0, store.readChunkBytes()
	for start := 0; start < len(picks); {
		end, spent := start, int64(0)
		for end < len(picks) && (end == start || spent+picks[end].stored <= bound) {
			spent += picks[end].stored
			end++
		}
		keys := make([]string, 0, end-start)
		for _, chosen := range picks[start:end] {
			keys = append(keys, chosen.key)
		}
		values, err := store.client.MGet(ctx, keys...).Result()
		if err != nil {
			return bytes, err
		}
		for offset, value := range values {
			if value == nil {
				// Expired between the lengths and the read: absent, as a
				// replica that has not published.
				continue
			}
			chosen := picks[start+offset]
			text, ok := value.(string)
			if !ok {
				return bytes, fmt.Errorf("value for %s has an unexpected type", replicas[chosen.index])
			}
			bytes += len(text)
			if err := visit(chosen.index, text); err != nil {
				return bytes, err
			}
		}
		start = end
	}
	return bytes, nil
}
