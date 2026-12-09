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
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"strconv"
)

// SeriesHashDimension is the dimension of a realtime Query Group split by
// its series' hash (016 B9 section 4): a piece holds the series whose
// identity's hash falls in it, not those a matcher on a dimension selects.
const SeriesHashDimension = "series_hash"

// MaxSeriesHashPieces is the most pieces a realtime Query Group is split
// into (016 B9 section 4): 64 pieces of 0.8 of some 180,000 series each
// hold some 9.2 million. Past it, the bucket and the Slot's share refuse
// what does not fit (section 3).
const MaxSeriesHashPieces = 64

// seriesHashFillNumerator over seriesHashFillDenominator is the share of
// the series a piece holds that the series it observed may take as a
// group's pieces are counted (016 B9 section 4): room for the series a
// group gains before it is split again.
const seriesHashFillNumerator, seriesHashFillDenominator = 4, 5

// SeriesHashPiece is the piece of count a series of identity falls in: the
// first eight bytes of the SHA-256 of its identity, big endian, modulo
// count (016 B9 section 4). count is a power of two: a series of piece i of
// N falls in piece i or i + N of 2N, a split moving none between two pieces
// of the count before it. One piece, or none, holds every series.
func SeriesHashPiece(identity string, count int) int {
	if count <= 1 {
		return 0
	}
	sum := sha256.Sum256([]byte(identity))
	return int(binary.BigEndian.Uint64(sum[:8]) % uint64(count))
}

// SeriesHashPiecesShare says piece leftIndex of leftCount and piece
// rightIndex of rightCount hold series in common (016 B9 section 6): of counts
// that are powers of two, the one of the smaller count holds every series of
// the other whose index it is modulo that count. One piece of one holds every
// series.
func SeriesHashPiecesShare(leftIndex, leftCount, rightIndex, rightCount int) bool {
	if leftCount <= rightCount {
		return rightIndex%leftCount == leftIndex
	}
	return leftIndex%rightCount == rightIndex
}

// SeriesHashShard is the ShardRef of piece index of count of a realtime
// Query Group split by series hash (016 B9 section 4): its dimension
// series_hash, its place, and as its matcher digest the digest of what
// selects it, "series_hash/<count>/<index>" - a re-split to another count
// names other pieces, as a changed matcher does, and the per-Plan records
// keyed by it start anew. One piece is no split: the zero ShardRef.
func SeriesHashShard(index, count int) ShardRef {
	if count <= 1 {
		return ShardRef{}
	}
	sum := sha256.Sum256([]byte(SeriesHashDimension + "/" + strconv.Itoa(count) + "/" + strconv.Itoa(index)))
	return ShardRef{Dimension: SeriesHashDimension, Index: index, Count: count, MatcherDigest: hex.EncodeToString(sum[:])}
}

// SeriesHashPieces is how many pieces a realtime Query Group that observed
// observed series - those in its pieces' buckets and those they refused
// over quota - is split into, a piece holding perPiece of them (N_max), now
// split into current (016 B9 section 4): the fewest, a power of two, whose
// pieces each take no more than 0.8 x perPiece of observed - five pieces'
// at once into eight, not two, four, eight round by round - never fewer
// than current, as a group is split and not joined back in this first
// stage, and never more than MaxSeriesHashPieces: current is a count this
// split it into, no more than that. A perPiece of zero is a share that holds
// not one: a group that observed any is split into twice the pieces it has,
// no more than the most, and judged again once its new pieces have readings
// - a split is not joined back, so one reading of zero, a State that peaked
// as a group was taken over, is one step more, not the most at once - and
// one that observed none keeps the pieces it has. A bound not known is no
// reading, and its group is not counted here at all.
func SeriesHashPieces(observed, perPiece uint64, current int) int {
	pieces := max(current, 1)
	if perPiece == 0 {
		if observed == 0 {
			return pieces
		}
		return max(pieces, min(2*pieces, MaxSeriesHashPieces))
	}
	fit := 1
	// observed / fit <= 0.8 x perPiece, in integers.
	for fit < MaxSeriesHashPieces && observed*seriesHashFillDenominator > perPiece*seriesHashFillNumerator*uint64(fit) {
		fit *= 2
	}
	return max(pieces, fit)
}
