// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package execution

import (
	"context"
	"errors"
	"fmt"
)

// CrossPieceIdentity names one piece of a Plan split into pieces whose no-data groups span them (016 B9 section 6.2):
// the Plan, the generation it holds its records under, and the piece.
type CrossPieceIdentity struct {
	Plan            PlanIdentity
	StateGeneration StateGeneration
	Shard           ShardRef
}

// Validate refuses an identity that names no piece - a Plan not split has no group spanning pieces - and one of a
// split other than by series hash or by salt (JudgesAbsenceAcrossPieces): their pieces are named by their place
// alone (Pieces), and a piece cut by a host key, which judges its groups in itself in this first stage (016 B9 section
// 6.2, item 1), would be read as N pieces that never wrote.
func (identity CrossPieceIdentity) Validate() error {
	if identity.Shard.IsZero() {
		return errors.New("alarmd execution: a cross-piece identity names a piece")
	}
	if !JudgesAbsenceAcrossPieces(identity.Shard) {
		return fmt.Errorf("alarmd execution: a cross-piece identity is a piece of a %s or %s split, not one cut by %s",
			SeriesHashDimension, SaltDimension, identity.Shard.Dimension)
	}
	return identity.Shard.Validate()
}

// Pieces is the identity of each piece of identity's split, by index, named as its dimension names them -
// SeriesHashShard or SaltShard: what piece 0 reads to judge a period.
func (identity CrossPieceIdentity) Pieces() []CrossPieceIdentity {
	piece := SeriesHashShard
	if identity.Shard.Dimension == SaltDimension {
		piece = SaltShard
	}
	pieces := make([]CrossPieceIdentity, identity.Shard.Count)
	for index := range pieces {
		pieces[index] = CrossPieceIdentity{Plan: identity.Plan, StateGeneration: identity.StateGeneration,
			Shard: piece(index, identity.Shard.Count)}
	}
	return pieces
}

// Why a piece's record of a period is incomplete, the closed set CrossPieceIncompleteReasons lists: partial, its
// period read PARTIAL; answer_truncated, its answer cut short; roster_unresolved, its expected groups not resolved;
// not_kept, its memory of the period not kept - its round skipped, its output withheld, or its memory's write refused
// - so its candidates are not all listed. Piece 0 judges no group spanning pieces off a period any piece's record of
// is incomplete.
const (
	CrossPieceIncompletePartial          = "partial"
	CrossPieceIncompleteAnswerTruncated  = "answer_truncated"
	CrossPieceIncompleteRosterUnresolved = "roster_unresolved"
	CrossPieceIncompleteNotKept          = "not_kept"
)

// CrossPieceIncompleteReasons is the closed set of why a piece's record of a period is incomplete.
func CrossPieceIncompleteReasons() []string {
	return []string{CrossPieceIncompletePartial, CrossPieceIncompleteAnswerTruncated, CrossPieceIncompleteRosterUnresolved,
		CrossPieceIncompleteNotKept}
}

// CrossPieceRecord is what one piece wrote of one period (016 B9 section 6.2, item 2): whether it read the period
// whole and, when not, why; whether it saw anything, for a group the whole item is one of; and how many groups it
// lists in its candidates. The candidates themselves are its candidate hash's (CrossPieceCandidates), kept
// incrementally, not written whole each period.
type CrossPieceRecord struct {
	Incomplete string `json:"incomplete,omitempty"`
	SawAny     bool   `json:"saw_any"`
	Candidates int    `json:"candidates"`
}

// Complete is whether the piece read the period whole.
func (record CrossPieceRecord) Complete() bool { return record.Incomplete == "" }

// How a piece's record of a period was read.
const (
	CrossPieceRecordFound      = "found"
	CrossPieceRecordMissing    = "missing"
	CrossPieceRecordUnreadable = "unreadable"
)

// CrossPieceConfirmation is piece 0's confirmed watermark J of its split (016 B9 section 6.2, item 4): the last period
// it read whole and judged. While J stands still it says since which period, waiting on which piece and why. Every
// piece reads it once a Slot and forgets a group absent here only once J is a whole period past the group's last sight
// here; a watermark not read is unknown, never 0, and nothing is forgotten.
type CrossPieceConfirmation struct {
	Confirmed   EvaluationTime `json:"confirmed"`
	StuckSince  EvaluationTime `json:"stuck_since,omitempty"`
	StuckPiece  int            `json:"stuck_piece,omitempty"`
	StuckReason string         `json:"stuck_reason,omitempty"`
}

// CrossPieceConfirmationRead is a split's watermark as read, with a record's statuses: found; missing - piece 0 has
// written none for this split, or it expired; unreadable - one this build cannot read. Only a found one is known.
type CrossPieceConfirmationRead struct {
	Status       string
	Confirmation CrossPieceConfirmation
}

// CrossPieceJudgedIdentity names piece 0's record of the groups it took over in a split Plan (016 B9 section 6.2, item
// 3): by Plan and generation, not by piece, so a split cut again within the generation keeps it, and a new generation
// starts it empty.
type CrossPieceJudgedIdentity struct {
	Plan            PlanIdentity
	StateGeneration StateGeneration
}

// CrossPieceJudgedGroup is a group piece 0 judged absent in every piece and took over: FirstAbsent the first period it
// judged it so - a period no piece read PARTIAL - LastSeen the latest period any piece last saw it in, and
// SuppressedAt the period its absence ran past the tracking horizon, zero while it has not. Periods are evaluation
// times of the periods judged.
type CrossPieceJudgedGroup struct {
	FirstAbsent  int64
	LastSeen     int64
	SuppressedAt int64
}

// CrossPieceRoster is a piece's account of a period against a target roster (016 B9 section 6.2, item 5): every piece
// expects every target, so it lists none it did not see and says instead which it saw - one bit a roster group, in key
// order, set for a group seen here (Seen[i/8] bit i%8) - with the roster's version and when the host snapshot it was
// resolved on was published (unix milliseconds, zero for none). Piece 0 ors the pieces' bits; a group no piece saw is
// absent everywhere. Pieces that resolved the roster apart say so by version: on different snapshots, a passing skew;
// on one snapshot, a defect.
type CrossPieceRoster struct {
	Version           string `json:"roster_version"`
	PublishedAtMillis int64  `json:"published_at_ms,omitempty"`
	Seen              []byte `json:"seen"`
}

// CrossPieceRosterRead is one piece's roster account of a period as read, with a record's statuses.
type CrossPieceRosterRead struct {
	Status string
	Roster CrossPieceRoster
}

// CrossPieceRecordRead is one piece's record of a period as read: found, missing - the piece has not finished the
// period, or its record expired - or unreadable, a record this build cannot read.
type CrossPieceRecordRead struct {
	Status string
	Record CrossPieceRecord
}

// CrossPieceGroupSet names one of a piece's two hashes of groups spanning pieces (016 B9 section 6.2, items 2 and
// 3): candidates, the groups it remembers and did not see, each with the last period it saw it, until piece 0
// confirms the period after; returned, the groups it saw again after a period it did not, each with the period it saw
// it in, kept as long.
type CrossPieceGroupSet string

const (
	CrossPieceCandidates CrossPieceGroupSet = "candidates"
	CrossPieceReturned   CrossPieceGroupSet = "returned"
)

// CrossPieceJudgeLagPeriods is how many periods after a period piece 0 judges the groups spanning pieces in it: one,
// its Slot p judging period p - 1, so the pieces' Slots of p - 1 have committed (016 B9 section 6.2, item 3).
const CrossPieceJudgeLagPeriods = 1

// CrossPieceRecordPeriods is how many periods a piece's record of a period is kept: the lag piece 0 judges it after,
// the periods a realtime Slot may run late by (RealtimeCompletionDeadlineOffsetSeconds), and one more, so piece 0's
// latest Slot still reads it (016 B9 section 6.2, item 4).
const CrossPieceRecordPeriods = CrossPieceJudgeLagPeriods + RealtimeCompletionDeadlineOffsetSeconds/RealtimePeriodSeconds + 1

// CrossPieceReturn is a group's entry in a piece's returned hash (016 B9 section 6.2, item 3): At the round the piece
// saw it in again, or first; Since the last round the piece saw it in before that, zero for a group its memory did not
// hold. The piece did not see the group in the rounds between: a period piece 0 judges inside that gap is one the
// piece did not see it in, whatever the piece has seen of it since.
type CrossPieceReturn struct {
	At    EvaluationTime
	Since EvaluationTime
}

// ErrCrossPieceGroupsUnreadable is a piece's hash of groups this build cannot read: a header or an entry of a shape it
// does not know. Piece 0 stops at it by name (groups_unreadable) rather than read it some other way.
var ErrCrossPieceGroupsUnreadable = errors.New("alarmd execution: a cross-piece group hash this build cannot read")

// CrossPieceStore holds each piece's records of its periods and its two hashes of groups spanning pieces (016 B9
// section 6.2). A piece writes its record of a period, and its hashes' changes, before its Progress commits; piece 0
// reads every piece's.
type CrossPieceStore interface {
	// WriteCrossPieceRecord writes a piece's record of the period starting at period, kept CrossPieceRecordPeriods.
	// Writing it again writes the same record: an attempt retried overwrites its own.
	WriteCrossPieceRecord(ctx context.Context, piece CrossPieceIdentity, period EvaluationTime, record CrossPieceRecord) error
	// ReadCrossPieceRecords reads each piece's record of the period, in the order asked.
	ReadCrossPieceRecords(ctx context.Context, pieces []CrossPieceIdentity, period EvaluationTime) ([]CrossPieceRecordRead, error)
	// ApplyCrossPieceGroups puts groups into a piece's candidate hash, each with its last sighting there, and drops
	// others, at once; a group in both is a caller defect. The returned hash is ApplyCrossPieceReturned's.
	ApplyCrossPieceGroups(ctx context.Context, piece CrossPieceIdentity, set CrossPieceGroupSet, put map[string]EvaluationTime,
		drop []string) error
	// ReadCrossPieceGroups reads a piece's candidate hash whole; none when the piece has written none. One this build
	// cannot read is ErrCrossPieceGroupsUnreadable.
	ReadCrossPieceGroups(ctx context.Context, piece CrossPieceIdentity, set CrossPieceGroupSet) (map[string]EvaluationTime, error)
	// ApplyCrossPieceReturned puts groups into a piece's returned hash, each with its return and the last sighting
	// before it, and drops others, at once; a group in both is a caller defect.
	ApplyCrossPieceReturned(ctx context.Context, piece CrossPieceIdentity, put map[string]CrossPieceReturn, drop []string) error
	// ReadCrossPieceReturned reads a piece's returned hash whole; none when the piece has written none. One this build
	// cannot read is ErrCrossPieceGroupsUnreadable.
	ReadCrossPieceReturned(ctx context.Context, piece CrossPieceIdentity) (map[string]CrossPieceReturn, error)
	// WriteCrossPieceConfirmation writes the watermark of piece's split; piece is its piece 0, the one writer.
	WriteCrossPieceConfirmation(ctx context.Context, piece CrossPieceIdentity, confirmation CrossPieceConfirmation) error
	// ReadCrossPieceConfirmations reads the watermark of each piece's split, in the order asked.
	ReadCrossPieceConfirmations(ctx context.Context, pieces []CrossPieceIdentity) ([]CrossPieceConfirmationRead, error)
	// ApplyCrossPieceJudged puts groups into piece 0's record of the groups it took over and drops others, at once; it
	// lives as the Plan's no-data memory does, for retention. A group in both is a caller defect.
	ApplyCrossPieceJudged(ctx context.Context, identity CrossPieceJudgedIdentity, retention GenerationRetention,
		put map[string]CrossPieceJudgedGroup, drop []string) error
	// WriteCrossPieceRoster writes a piece's account of the period against its target roster, kept as its record is.
	WriteCrossPieceRoster(ctx context.Context, piece CrossPieceIdentity, period EvaluationTime, roster CrossPieceRoster) error
	// ReadCrossPieceRosters reads each piece's roster account of the period, in the order asked.
	ReadCrossPieceRosters(ctx context.Context, pieces []CrossPieceIdentity, period EvaluationTime) ([]CrossPieceRosterRead, error)
	// ReadCrossPieceJudged reads it whole, renewing it for retention as a no-data memory read is; none when piece 0
	// has taken over no group in the generation.
	ReadCrossPieceJudged(ctx context.Context, identity CrossPieceJudgedIdentity, retention []StateRetentionRequirement,
	) (map[string]CrossPieceJudgedGroup, error)
	// ClearCrossPieceSplit clears what a split of identity's Plan kept of its groups spanning pieces - pieces are its
	// pieces - once the Plan is joined back unsplit and its memory holds where each absence began (016 B9 section 6.1,
	// item 3, point 4). Clearing what is already gone clears nothing.
	ClearCrossPieceSplit(ctx context.Context, identity CrossPieceJudgedIdentity, pieces []CrossPieceIdentity) error
}

// AlertWindow is the single-level decision shared by the pieces of a
// realtime plan. Compatibility includes the level and recovery policy.
type AlertWindow struct {
	Plan          PlanIdentity
	Shard         ShardRef
	At            EvaluationTime
	Compatibility string
	// Completed indexes from Progress, when an older peer has no marker.
	Passed string
}

type AlertChoice struct {
	Fingerprint, HighID string
	// A claim alone cannot prove delivery. Only AcknowledgeAt publishes
	// an actual sink acknowledgement. ReadACK returns its source time.
	AcknowledgeAt int64
	ReadACK       bool
}

type AlertWindowStore interface {
	SelectAlerts(context.Context, AlertWindow, []AlertChoice, bool) (ids []string, complete bool, err error)
}
