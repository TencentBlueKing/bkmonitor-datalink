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
	"crypto/sha256"
	"encoding/hex"
	"strconv"
)

// MergeShardDimension names the Shard of the record a piece's several sources' no-data memories are merged into
// (016 B9 6.1, item 3, point 14).
const MergeShardDimension = "merge"

// MergeShardOf is the Shard of the record target's sources are merged into: one per piece, held under a piece's
// memory's key kind and apart from every piece's own by its digest.
func MergeShardOf(target ShardRef) ShardRef {
	sum := sha256.Sum256([]byte("alarmd-no-data-merge\x00" + target.Dimension + "\x00" + strconv.Itoa(target.Index) +
		"\x00" + strconv.Itoa(target.Count) + "\x00" + target.MatcherDigest))
	return ShardRef{Dimension: MergeShardDimension, Index: 0, Count: 2, MatcherDigest: hex.EncodeToString(sum[:])}
}

// NoDataMergeStatus is how a merge of a piece's sources' no-data memories ended.
type NoDataMergeStatus string

const (
	// NoDataMerged: the record is whole and sealed, readable as any memory.
	NoDataMerged NoDataMergeStatus = "MERGED"
	// NoDataMergeLost: another merge started over the record since this one did; it is that merge's.
	NoDataMergeLost NoDataMergeStatus = "LOST"
	// NoDataMergeUnavailable: the store did not answer, or holds no record of this kind.
	NoDataMergeUnavailable NoDataMergeStatus = "UNAVAILABLE"
	// NoDataMergeUnreadable: a source holds a group this build cannot read.
	NoDataMergeUnreadable NoDataMergeStatus = "UNREADABLE"
)

// NoDataMergeRequest merges the no-data memories of a piece's several sources into one record under Target (016 B9
// 6.1, item 3, point 14), one source page at a time, each page's groups merged with what the record holds of them by
// Merge; then the groups piece 0 took over (Judged; nil where the piece is a split's), over the groups absent
// everywhere; then, past Limit groups - the Plan's own bound, zero for the store's, the bound its write is held to -
// the record keeps the first by (taken over, absent, present;
// latest seen first; group key). Marker is this merge's own, a fresh value each: a merge another starts over loses the
// record to it. The header it seals the record with says PresentAsOf and TrackingExhaustedAt as the sources merged
// read them, and the version, schedule revision and roster version given.
type NoDataMergeRequest struct {
	Target              PlanNoDataIdentity
	Sources             []NoDataMemorySnapshot
	Judged              map[string]CrossPieceJudgedGroup
	Limit               int
	Marker              []byte
	Merge               func(entries []NoDataGroupMemory, judged *CrossPieceJudgedGroup) NoDataGroupMemory
	PresentAsOf         int64
	TrackingExhaustedAt int64
	ApplyVersion        ApplyVersion
	ScheduleRevision    PlanScheduleRevision
	RosterVersion       string
}

// NoDataMerger merges a piece's several sources' no-data memories into one record, and clears that record once the
// round that took it up is done with it (016 B9 6.1, item 3, point 14).
type NoDataMerger interface {
	MergeNoDataSources(ctx context.Context, request NoDataMergeRequest) (NoDataMergeResult, error)
	ClearNoDataMerge(ctx context.Context, identity PlanNoDataIdentity) error
}

// NoDataMergeResult is how a merge ended, the groups the record holds and those it dropped past its limit.
type NoDataMergeResult struct {
	Status  NoDataMergeStatus
	Groups  int
	Dropped int
}
