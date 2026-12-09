// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2025 Tencent. All rights reserved.
// Licensed under the MIT License.

package scheduler

import (
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/ownership"
)

// QueryGroupCostReport is one Query Group's cost as the Worker running it
// reported on its heartbeat (decision-020 section 5.2): the largest
// retained bytes one Slot held in the last round, and the smoothed
// evaluation-and-query wall time per second of schedule, in thousandths.
type QueryGroupCostReport struct {
	QueryGroup         execution.QueryGroupIdentity
	RetainedBytesPeak  uint64
	CostPerSecondMilli uint64
}

// CostEntry is what the ledger holds for one Query Group on one Worker.
// Provisional marks a reading carried over from the Query Group's previous
// holder when it moved: the peak is the Query Group's, not the Worker's,
// and the new holder's sum must include it from the round it lands rather
// than read empty until the holder's next heartbeat replaces it.
type CostEntry struct {
	QueryGroupCostReport
	WorkerID    string
	ReportedAt  time.Time
	Provisional bool
}

// CostLedger is the Control Leader's memory of what each Worker reported
// its Query Groups cost, the placement side of decision-020 section 5.2.
// Entries are keyed by Worker and Query Group and replaced by the latest
// report. A Worker reports only readings that moved and never a Query
// Group it no longer runs, so an entry is cleared by the assignment roster
// (Retain) and never by its absence from a later heartbeat; between a move
// and the new holder's first heartbeat the Query Group has no reading, and
// the readings say so rather than carry the old holder's number over.
type CostLedger struct {
	mu      sync.Mutex
	now     func() time.Time
	entries map[string]map[execution.QueryGroupIdentity]CostEntry
	// moving is the term's account of the Query Groups landing on and gone
	// from each Worker (014 C1 section 8.3).
	moving inFlight
	// cut is the round's pieces of re-split Query Groups, each with the
	// Query Groups it was cut from (Cut); retired is the peaks of those of
	// them gone from the roster that a piece with no reading of its own
	// still reads.
	cut     map[execution.QueryGroupIdentity][]execution.QueryGroupIdentity
	retired map[execution.QueryGroupIdentity]uint64
}

func NewCostLedger(now func() time.Time) *CostLedger {
	if now == nil {
		now = time.Now
	}
	return &CostLedger{now: now, entries: map[string]map[execution.QueryGroupIdentity]CostEntry{}}
}

// Record replaces the Worker's entries for the Query Groups reported.
func (ledger *CostLedger) Record(workerID string, reports []QueryGroupCostReport) {
	if ledger == nil || workerID == "" || len(reports) == 0 {
		return
	}
	at := ledger.now()
	ledger.mu.Lock()
	defer ledger.mu.Unlock()
	byGroup := ledger.entries[workerID]
	if byGroup == nil {
		byGroup = map[execution.QueryGroupIdentity]CostEntry{}
		ledger.entries[workerID] = byGroup
	}
	for _, report := range reports {
		if report.QueryGroup == "" {
			continue
		}
		byGroup[report.QueryGroup] = CostEntry{QueryGroupCostReport: report, WorkerID: workerID, ReportedAt: at}
	}
}

// Retain brings the ledger to the roster: an entry for a Query Group the
// roster no longer names is dropped, and an entry a Worker other than the
// roster's holder made is carried over to the holder as provisional unless
// the holder has reported it itself. Called once per Leader round with the
// round's final owners. The carry-over is what keeps a move from making
// its destination look empty: the peak is the Query Group's property, and
// the Worker it just landed on holds it from this round on.
func (ledger *CostLedger) Retain(owners map[execution.QueryGroupIdentity]string) {
	if ledger == nil {
		return
	}
	ledger.mu.Lock()
	defer ledger.mu.Unlock()
	// The holders that changed, before the carry-over below takes the old
	// holder's entry: whether it had run the Query Group is read from it.
	ledger.recordMovesLocked(owners)
	// The sources a piece with no reading of its own reads: one that leaves
	// the roster keeps its peak for it (Cut).
	read := ledger.cutReadLocked()
	needed := map[execution.QueryGroupIdentity]bool{}
	for piece, sources := range ledger.cut {
		if read[piece] {
			continue
		}
		for _, source := range sources {
			needed[source] = true
		}
	}
	for workerID, byGroup := range ledger.entries {
		for queryGroup, entry := range byGroup {
			holder := owners[queryGroup]
			if holder == workerID {
				continue
			}
			delete(byGroup, queryGroup)
			if holder == "" {
				if needed[queryGroup] {
					if ledger.retired == nil {
						ledger.retired = map[execution.QueryGroupIdentity]uint64{}
					}
					ledger.retired[queryGroup] = max(ledger.retired[queryGroup], entry.RetainedBytesPeak)
				}
				continue
			}
			if _, reported := ledger.entries[holder][queryGroup]; reported {
				continue
			}
			if ledger.entries[holder] == nil {
				ledger.entries[holder] = map[execution.QueryGroupIdentity]CostEntry{}
			}
			entry.WorkerID, entry.Provisional = holder, true
			ledger.entries[holder][queryGroup] = entry
		}
	}
	for workerID, byGroup := range ledger.entries {
		if len(byGroup) == 0 {
			delete(ledger.entries, workerID)
		}
	}
	for source := range ledger.retired {
		if !needed[source] {
			delete(ledger.retired, source)
		}
	}
}

// Cut takes the round's pieces of re-split Query Groups, each with the
// Query Groups of the publication before that it shares series with (016 B9
// section 6.1, level 0): a piece is read at their peaks until its holder
// reports it. It replaces what the round before gave.
func (ledger *CostLedger) Cut(pieces map[execution.QueryGroupIdentity][]execution.QueryGroupIdentity) {
	if ledger == nil {
		return
	}
	cut := make(map[execution.QueryGroupIdentity][]execution.QueryGroupIdentity, len(pieces))
	for piece, sources := range pieces {
		if len(sources) > 0 {
			cut[piece] = append([]execution.QueryGroupIdentity(nil), sources...)
		}
	}
	ledger.mu.Lock()
	defer ledger.mu.Unlock()
	ledger.cut = cut
}

// cutReadLocked is the pieces some Worker has reported, which read their
// own peaks: a report from other than the holder is carried over to it
// (Retain).
func (ledger *CostLedger) cutReadLocked() map[execution.QueryGroupIdentity]bool {
	read := make(map[execution.QueryGroupIdentity]bool, len(ledger.cut))
	for _, byGroup := range ledger.entries {
		for piece := range ledger.cut {
			if _, reported := byGroup[piece]; reported {
				read[piece] = true
			}
		}
	}
	return read
}

// cutPeakLocked is a piece's peak read off the Query Groups it was cut from:
// theirs added, the piece holding series of each - the whole of one it was
// cut from alone, not a share of it. None where it is no piece or one of
// them has no reading.
func (ledger *CostLedger) cutPeakLocked(piece execution.QueryGroupIdentity) (uint64, bool) {
	sources := ledger.cut[piece]
	if len(sources) == 0 {
		return 0, false
	}
	var sum uint64
	for _, source := range sources {
		peak, known := ledger.sourcePeakLocked(source)
		if !known {
			return 0, false
		}
		sum += peak
	}
	return sum, true
}

// sourcePeakLocked is the peak of a Query Group pieces were cut from: kept
// since it left the roster, or as reported while it is still on it - the
// largest, where a report beside its holder's is not cleared yet.
func (ledger *CostLedger) sourcePeakLocked(source execution.QueryGroupIdentity) (uint64, bool) {
	if peak, kept := ledger.retired[source]; kept {
		return peak, true
	}
	peak, known := uint64(0), false
	for _, byGroup := range ledger.entries {
		if entry, reported := byGroup[source]; reported {
			peak, known = max(peak, entry.RetainedBytesPeak), true
		}
	}
	return peak, known
}

// Readings is what the byte constraint is judged from this round: each
// Worker's pool as its registration carries it, and each Query Group's
// peak as reported by the Worker the owners name for it. A report from
// any other Worker is not the running holder's and is not read. A piece of
// a re-split Query Group with no reading of its own, placed or not, is read
// at its sources' peaks and named in Cut.
func (ledger *CostLedger) Readings(
	owners map[execution.QueryGroupIdentity]string,
	workers []ownership.WorkerRegistration,
) ByteReadings {
	readings := ByteReadings{Pool: map[string]uint64{}, Peak: map[execution.QueryGroupIdentity]uint64{}, Share: map[string]uint64{}}
	for _, worker := range workers {
		if worker.Load != nil && worker.Load.RetainedPoolBytes > 0 {
			readings.Pool[worker.WorkerID] = worker.Load.RetainedPoolBytes
		}
		if worker.Load != nil && worker.Load.RetainedShareBytes > 0 {
			readings.Share[worker.WorkerID] = worker.Load.RetainedShareBytes
		}
	}
	if ledger == nil {
		return readings
	}
	ledger.mu.Lock()
	defer ledger.mu.Unlock()
	for queryGroup, owner := range owners {
		if entry, reported := ledger.entries[owner][queryGroup]; reported {
			readings.Peak[queryGroup] = entry.RetainedBytesPeak
		}
	}
	for piece := range ledger.cut {
		if _, read := readings.Peak[piece]; read {
			continue
		}
		peak, known := ledger.cutPeakLocked(piece)
		if !known {
			readings.CutUnread = append(readings.CutUnread, piece)
			continue
		}
		if readings.Cut == nil {
			readings.Cut = map[execution.QueryGroupIdentity]bool{}
		}
		readings.Peak[piece], readings.Cut[piece] = peak, true
	}
	slices.Sort(readings.CutUnread)
	ledger.occupancyLocked(&readings, owners, workers)
	return readings
}

// Entries is every entry the ledger holds, ordered by Worker then Query
// Group, for a reader that lists costs across the fleet.
func (ledger *CostLedger) Entries() []CostEntry {
	if ledger == nil {
		return nil
	}
	ledger.mu.Lock()
	defer ledger.mu.Unlock()
	var entries []CostEntry
	for _, byGroup := range ledger.entries {
		for _, entry := range byGroup {
			entries = append(entries, entry)
		}
	}
	sort.Slice(entries, func(left, right int) bool {
		if entries[left].WorkerID != entries[right].WorkerID {
			return entries[left].WorkerID < entries[right].WorkerID
		}
		return entries[left].QueryGroup < entries[right].QueryGroup
	})
	return entries
}
