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
	"encoding/hex"
	"slices"
	"strconv"
)

// SaltDimension is the dimension of a realtime Query Group split by its rows' salt (016 section 4): the ingestion
// writes each row a bk_salt, a stable hash of the row's salt key modulo SaltValues, and its Kafka partition is the salt
// modulo the topic's partitions; a piece holds the series whose rows carry a salt that falls in it.
const SaltDimension = "salt"

// SaltValues is how many salts there are: a row's bk_salt is one of 0 to SaltValues - 1.
const SaltValues = 128

// SaltPiece is the piece of count a row of salt falls in: the salt modulo count. count need not be a power of two nor
// divide SaltValues. One piece, or none, holds every row. A salt outside 0 to SaltValues - 1 is none of a split
// group's: -1.
func SaltPiece(salt, count int) int {
	if salt < 0 || salt >= SaltValues {
		return -1
	}
	if count <= 1 {
		return 0
	}
	return salt % count
}

// SaltShard is the ShardRef of piece index of count of a realtime Query Group split by salt: its dimension salt, its
// place, and as its matcher digest the digest of "salt/<count>/<index>" - another count names other pieces, their
// per-Plan records starting anew, as SeriesHashShard's do, and no piece of a salt split is named as one of a series
// hash split of the same count. One piece is no split: the zero ShardRef.
func SaltShard(index, count int) ShardRef {
	if count <= 1 {
		return ShardRef{}
	}
	sum := sha256.Sum256([]byte(SaltDimension + "/" + strconv.Itoa(count) + "/" + strconv.Itoa(index)))
	return ShardRef{Dimension: SaltDimension, Index: index, Count: count, MatcherDigest: hex.EncodeToString(sum[:])}
}

// SaltPartitions is the partitions of a topic of partitions piece index of count of a group split by salt reads: those
// its salts are written to, {s mod partitions : s mod count = index}, in order (016 section 4). With count dividing
// partitions, the pieces read apart; else a partition may be read by several, each claiming its own rows of it. No
// partitions known, or no split, is nil: every partition.
func SaltPartitions(index, count, partitions int) []int32 {
	if partitions <= 0 || count <= 1 {
		return nil
	}
	seen := make(map[int32]bool, partitions)
	var out []int32
	for salt := 0; salt < SaltValues; salt++ {
		if salt%count != index {
			continue
		}
		if partition := int32(salt % partitions); !seen[partition] {
			seen[partition] = true
			out = append(out, partition)
		}
	}
	slices.Sort(out)
	return out
}
