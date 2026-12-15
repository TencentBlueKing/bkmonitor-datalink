// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package execution_test

import (
	"slices"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// A row's salt falls in the piece of its salt modulo the count (016 section 4), whether the count divides the 128
// salts or not; one piece holds every salt, and a salt outside 0 to 127 falls in none.
func TestASaltFallsInThePieceOfItsSaltModuloTheCount(t *testing.T) {
	for _, cell := range []struct{ salt, count, want int }{
		{0, 4, 0}, {5, 4, 1}, {127, 4, 3}, {64, 8, 0},
		{5, 3, 2}, {10, 3, 1}, {127, 3, 1}, {126, 12, 6},
		{93, 1, 0}, {93, 0, 0},
		{-1, 4, -1}, {128, 4, -1}, {128, 1, -1},
	} {
		if got := execution.SaltPiece(cell.salt, cell.count); got != cell.want {
			t.Errorf("SaltPiece(%d, %d) = %d, want %d", cell.salt, cell.count, got, cell.want)
		}
	}
}

// A piece of a salt split is a whole ShardRef of dimension salt, named apart from the piece of the same place of a
// series hash split; one piece is no split; a split into more pieces than the 128 salts is refused, 128 accepted.
func TestASaltPieceIsAShardRefOfItsOwn(t *testing.T) {
	piece := execution.SaltShard(2, 12)
	if piece.Dimension != execution.SaltDimension || piece.Index != 2 || piece.Count != 12 || piece.Validate() != nil {
		t.Fatalf("SaltShard(2, 12) = %+v (%v), want a valid piece 2 of 12 of dimension salt", piece, piece.Validate())
	}
	if hashed := execution.SeriesHashShard(2, 12); hashed.MatcherDigest == piece.MatcherDigest {
		t.Fatalf("a salt piece and a series hash piece of the same place share a matcher digest %s", piece.MatcherDigest)
	}
	if other := execution.SaltShard(2, 8); other.MatcherDigest == piece.MatcherDigest {
		t.Fatalf("pieces 2 of 12 and of 8 share a matcher digest %s", piece.MatcherDigest)
	}
	if !execution.SaltShard(0, 1).IsZero() {
		t.Fatalf("one piece is %+v, want no split", execution.SaltShard(0, 1))
	}
	if err := execution.SaltShard(127, 128).Validate(); err != nil {
		t.Fatalf("a split into the 128 salts refused: %v", err)
	}
	if err := execution.SaltShard(0, 129).Validate(); err == nil {
		t.Fatal("a split into 129 pieces of 128 salts accepted")
	}
}

// A piece of a salt split reads the partitions its salts are written to, {s mod P : s mod Count = index}: with the
// count dividing the partitions, the pieces read apart and together every partition; with a count that does not, a
// partition may be read by several pieces, every one still read. No partitions known, or no split, is every partition.
func TestAPieceOfASaltSplitReadsThePartitionsItsSaltsAreWrittenTo(t *testing.T) {
	for _, cell := range []struct {
		index, count, partitions int
		want                     []int32
	}{
		{1, 4, 8, []int32{1, 5}},
		{1, 4, 12, []int32{1, 5, 9}},
		{0, 2, 4, []int32{0, 2}},
		{3, 8, 8, []int32{3}},
	} {
		if got := execution.SaltPartitions(cell.index, cell.count, cell.partitions); !slices.Equal(got, cell.want) {
			t.Errorf("SaltPartitions(%d, %d, %d) = %v, want %v", cell.index, cell.count, cell.partitions, got, cell.want)
		}
	}
	for _, split := range []struct{ count, partitions int }{{4, 8}, {4, 12}, {3, 8}, {12, 8}} {
		read := map[int32]int{}
		for index := 0; index < split.count; index++ {
			for _, partition := range execution.SaltPartitions(index, split.count, split.partitions) {
				read[partition]++
			}
		}
		if len(read) != split.partitions {
			t.Errorf("%d pieces of %d partitions read %d of them, want every one", split.count, split.partitions, len(read))
		}
		for partition, pieces := range read {
			if split.partitions%split.count == 0 && pieces != 1 {
				t.Errorf("%d pieces of %d partitions: partition %d read by %d, want one", split.count, split.partitions, partition, pieces)
			}
		}
	}
	if got := execution.SaltPartitions(1, 4, 0); got != nil {
		t.Errorf("no partitions known: %v, want every partition", got)
	}
	if got := execution.SaltPartitions(0, 1, 8); got != nil {
		t.Errorf("no split: %v, want every partition", got)
	}
}
