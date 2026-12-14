// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package execution

// PiecesShare says two pieces of a Plan may hold series in common (016 B9 section 6.1, 016 section 4), either way
// round: none is a piece of one and shares with every piece; two of a series hash split as SeriesHashPiecesShare says;
// two of a salt split where some salt of 0 to SaltValues - 1 falls in both (SaltPiecesShare); a piece of one dimension
// with every piece of another, a series' salt and its digest being unrelated, and a piece cut by a key this build does
// not know with every piece, so that no history is passed over.
func PiecesShare(left, right *ShardRef) bool {
	one, other := ShardOf(left), ShardOf(right)
	if one.IsZero() || other.IsZero() || one.Dimension != other.Dimension {
		return true
	}
	switch one.Dimension {
	case SeriesHashDimension:
		return SeriesHashPiecesShare(one.Index, one.Count, other.Index, other.Count)
	case SaltDimension:
		return SaltPiecesShare(one.Index, one.Count, other.Index, other.Count)
	}
	return true
}

// SaltPiecesShare says piece leftIndex of leftCount and piece rightIndex of rightCount of salt splits hold a salt in
// common: some salt of 0 to SaltValues - 1 falls in both. Remainders that agree modulo the counts' divisor are not
// enough, the salts stopping short of the counts' multiple: piece 99 of 100 holds salt 99 alone.
func SaltPiecesShare(leftIndex, leftCount, rightIndex, rightCount int) bool {
	for salt := 0; salt < SaltValues; salt++ {
		if SaltPiece(salt, leftCount) == leftIndex && SaltPiece(salt, rightCount) == rightIndex {
			return true
		}
	}
	return false
}

// JudgesAbsenceAcrossPieces is whether the pieces of a split cut as shard is keep the records piece 0 judges the
// no-data groups spanning them by (016 B9 section 6.2): those of a series hash split and of a salt split, whose pieces
// are named by their place alone (CrossPieceIdentity.Pieces); not a piece cut by a host key, nor none.
func JudgesAbsenceAcrossPieces(shard ShardRef) bool {
	return shard.Dimension == SeriesHashDimension || shard.Dimension == SaltDimension
}
