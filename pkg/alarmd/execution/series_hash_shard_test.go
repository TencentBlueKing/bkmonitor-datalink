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
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// A series falls in the piece the first eight bytes of its identity's
// SHA-256 name, read big endian, modulo the count (016 B9 section 4). The
// count is a power of two, so a series of piece i of 4 falls in piece i or
// i + 4 of 8: a split never moves a series between pieces of the count
// before it. One piece holds every series, and the pieces of 8 each take a
// fair share of a thousand series.
func TestASeriesFallsInThePieceItsIdentitysHashNames(t *testing.T) {
	byHand := func(identity string, count int) int {
		sum := sha256.Sum256([]byte(identity))
		return int(binary.BigEndian.Uint64(sum[:8]) % uint64(count))
	}
	held := make([]int, 8)
	for index := range 1000 {
		identity := fmt.Sprintf("8:cpu_util4:host%d:10.0.0.%d", len(fmt.Sprint(index))+8, index)
		of4, of8 := execution.SeriesHashPiece(identity, 4), execution.SeriesHashPiece(identity, 8)
		if want := byHand(identity, 4); of4 != want {
			t.Fatalf("%q falls in piece %d of 4, want %d", identity, of4, want)
		}
		if want := byHand(identity, 8); of8 != want {
			t.Fatalf("%q falls in piece %d of 8, want %d", identity, of8, want)
		}
		if of8 != of4 && of8 != of4+4 {
			t.Fatalf("%q falls in piece %d of 4 and %d of 8, want %d or %d", identity, of4, of8, of4, of4+4)
		}
		if one := execution.SeriesHashPiece(identity, 1); one != 0 {
			t.Fatalf("%q falls in piece %d of one, want the one", identity, one)
		}
		// A group not split names no piece count (SeriesHashShard(0, 1) is
		// the zero ShardRef).
		if none := execution.SeriesHashPiece(identity, 0); none != 0 {
			t.Fatalf("%q falls in piece %d of a group not split, want the one", identity, none)
		}
		held[of8]++
	}
	for piece, series := range held {
		if series < 80 || series > 170 {
			t.Fatalf("piece %d of 8 holds %d of 1000 series, want about 125 (pieces %v)", piece, series, held)
		}
	}
}

// A piece of a group split by series hash is named by its dimension,
// series_hash, its place and its count, and by the digest of
// "series_hash/<count>/<index>" as its matcher digest: a re-split to
// another count names other pieces, as a changed matcher does. One piece is
// no split: the zero ShardRef.
func TestASeriesHashPieceIsNamedByItsPlaceAndCount(t *testing.T) {
	shard := execution.SeriesHashShard(1, 4)
	sum := sha256.Sum256([]byte("series_hash/4/1"))
	want := execution.ShardRef{Dimension: "series_hash", Index: 1, Count: 4, MatcherDigest: hex.EncodeToString(sum[:])}
	if shard != want {
		t.Fatalf("piece 1 of 4 is %+v, want %+v", shard, want)
	}
	if err := shard.Validate(); err != nil {
		t.Fatalf("piece 1 of 4: %v", err)
	}
	if other := execution.SeriesHashShard(1, 8); other.MatcherDigest == shard.MatcherDigest {
		t.Fatalf("piece 1 of 8 is named as piece 1 of 4: %s", other.MatcherDigest)
	}
	if other := execution.SeriesHashShard(2, 4); other.MatcherDigest == shard.MatcherDigest {
		t.Fatalf("piece 2 of 4 is named as piece 1 of 4: %s", other.MatcherDigest)
	}
	if one := execution.SeriesHashShard(0, 1); !one.IsZero() {
		t.Fatalf("one piece is %+v, want no split", one)
	}
}

// A realtime group is split into the fewest pieces, a power of two, whose
// pieces each take no more than 0.8 of the series a piece holds of what it
// observed - five times a piece's at once into eight, not two then four
// then eight; never into fewer than it is split into now, and never into
// more than 64 (016 B9 section 4).
func TestARealtimeGroupIsSplitIntoTheFewestPiecesItsObservedSeriesFit(t *testing.T) {
	const perPiece = 180_000
	for _, tc := range []struct {
		name     string
		observed uint64
		current  int
		want     int
	}{
		{name: "within 0.8 of a piece", observed: 144_000, current: 1, want: 1},
		{name: "past 0.8 of a piece", observed: 144_001, current: 1, want: 2},
		{name: "past one piece, within 0.8 of two", observed: 288_000, current: 1, want: 2},
		{name: "five pieces' at once", observed: 5 * perPiece, current: 1, want: 8},
		{name: "fewer than it is split into", observed: 1_000, current: 8, want: 8},
		{name: "more than it is split into", observed: 5 * perPiece, current: 4, want: 8},
		{name: "past 64 pieces'", observed: 100 * 64 * perPiece, current: 1, want: 64},
		{name: "split into 64", observed: 1_000, current: 64, want: 64},
	} {
		if got := execution.SeriesHashPieces(tc.observed, perPiece, tc.current); got != tc.want {
			t.Errorf("%s: %d series observed, split into %d: %d pieces, want %d", tc.name, tc.observed, tc.current, got, tc.want)
		}
	}
}

// A bound of zero, a share that holds not one series, doubles the pieces a group that observed any has, up to 64,
// one step a reading (016 B9 section 4); a group that observed none keeps its pieces.
func TestABoundOfZeroDoublesTheSeriesHashPiecesUpToTheMost(t *testing.T) {
	for _, tc := range []struct {
		name     string
		observed uint64
		current  int
		want     int
	}{
		{name: "one piece, any observed", observed: 1, current: 1, want: 2},
		{name: "eight pieces, past a piece's whole bound", observed: 1 << 40, current: 8, want: 16},
		{name: "thirty-two pieces", observed: 1, current: 32, want: 64},
		{name: "the most", observed: 1, current: 64, want: 64},
		{name: "none observed", observed: 0, current: 4, want: 4},
	} {
		if got := execution.SeriesHashPieces(tc.observed, 0, tc.current); got != tc.want {
			t.Errorf("%s: %d observed against a bound of zero, split into %d: %d pieces, want %d", tc.name, tc.observed, tc.current, got, tc.want)
		}
	}
}
