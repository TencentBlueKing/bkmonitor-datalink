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
	"strings"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// Two pieces share series by what cut them, either way round: none shares with every piece; two of a series hash
// split by their index modulo the smaller count; two of a salt split where some salt of 0 to 127 falls in both - a
// salt whose remainders agree, not just counts whose remainders could, so 99 of 100 and 98 of 99 share none, the one
// salt of the first, 99, falling in piece 0 of the second; a piece of one dimension with every piece of another, a
// series' salt key and its series' digest being unrelated; a piece cut by a key this build does not know with every
// piece, so that no history is passed over.
func TestTwoPiecesShareSeriesByWhatCutThem(t *testing.T) {
	host := execution.ShardRef{Dimension: "bk_host_id", Index: 1, Count: 2, MatcherDigest: strings.Repeat("d", 64)}
	hash, salt := execution.SeriesHashShard, execution.SaltShard
	for _, cell := range []struct {
		name        string
		left, right execution.ShardRef
		want        bool
	}{
		{"none and a salt piece", execution.ShardRef{}, salt(3, 12), true},
		{"hash 1 of 2 and 3 of 4", hash(1, 2), hash(3, 4), true},
		{"hash 0 of 2 and 1 of 4", hash(0, 2), hash(1, 4), false},
		{"salt 3 of 8 and 3 of 8", salt(3, 8), salt(3, 8), true},
		{"salt 3 of 8 and 5 of 8", salt(3, 8), salt(5, 8), false},
		{"salt 0 of 8 and 4 of 12, salt 16", salt(0, 8), salt(4, 12), true},
		{"salt 1 of 8 and 0 of 12, odd and a multiple of 12", salt(1, 8), salt(0, 12), false},
		{"salt 1 of 8 and 5 of 12, salt 17", salt(1, 8), salt(5, 12), true},
		{"salt 2 of 8 and 1 of 12", salt(2, 8), salt(1, 12), false},
		{"salt 99 of 100 and 98 of 99", salt(99, 100), salt(98, 99), false},
		{"salt 99 of 100 and 0 of 99", salt(99, 100), salt(0, 99), true},
		{"hash 1 of 8 and salt 1 of 8", hash(1, 8), salt(1, 8), true},
		{"hash 0 of 2 and salt 1 of 12", hash(0, 2), salt(1, 12), true},
		{"a host key and salt 1 of 8", host, salt(1, 8), true},
	} {
		left, right := cell.left, cell.right
		if got := execution.PiecesShare(&left, &right); got != cell.want {
			t.Errorf("%s: PiecesShare = %t, want %t", cell.name, got, cell.want)
		}
		if got := execution.PiecesShare(&right, &left); got != cell.want {
			t.Errorf("%s, the other way round: PiecesShare = %t, want %t", cell.name, got, cell.want)
		}
	}
	none := execution.SaltShard(2, 12)
	if !execution.PiecesShare(nil, &none) || !execution.PiecesShare(&none, nil) {
		t.Error("no piece shares with every piece")
	}
}

// The pieces of a salt split judge the no-data groups spanning them as those of a series hash split do (016 B9
// section 6.2): a piece of either is a cross-piece identity, its split's pieces named as it names them - piece 0 of
// a salt split reads salt pieces, not series hash pieces of the same places; a piece cut by a host key still is not.
func TestTheNoDataOfASaltSplitIsJudgedAcrossItsPieces(t *testing.T) {
	plan := execution.PlanIdentity{TenantID: "tenant", BusinessID: "2", StrategyID: "1001"}
	for _, cell := range []struct {
		name  string
		shard execution.ShardRef
		piece func(int, int) execution.ShardRef
	}{
		{"series hash", execution.SeriesHashShard(1, 4), execution.SeriesHashShard},
		{"salt", execution.SaltShard(5, 12), execution.SaltShard},
	} {
		if !execution.JudgesAbsenceAcrossPieces(cell.shard) {
			t.Errorf("%s: its pieces do not judge absence across them", cell.name)
		}
		identity := execution.CrossPieceIdentity{Plan: plan, StateGeneration: "g1", Shard: cell.shard}
		if err := identity.Validate(); err != nil {
			t.Errorf("%s: %v", cell.name, err)
			continue
		}
		pieces := identity.Pieces()
		if len(pieces) != cell.shard.Count {
			t.Fatalf("%s: %d pieces, want %d", cell.name, len(pieces), cell.shard.Count)
		}
		for index, piece := range pieces {
			if want := cell.piece(index, cell.shard.Count); piece.Shard != want || piece.Plan != plan || piece.StateGeneration != "g1" {
				t.Errorf("%s: piece %d is %+v, want %+v of the same Plan and generation", cell.name, index, piece, want)
			}
		}
	}
	host := execution.ShardRef{Dimension: "bk_host_id", Index: 1, Count: 2, MatcherDigest: strings.Repeat("d", 64)}
	if execution.JudgesAbsenceAcrossPieces(host) || execution.JudgesAbsenceAcrossPieces(execution.ShardRef{}) {
		t.Error("a piece cut by a host key, or no piece, judges absence across pieces")
	}
	if err := (execution.CrossPieceIdentity{Plan: plan, StateGeneration: "g1", Shard: host}).Validate(); err == nil {
		t.Error("a piece cut by a host key is a cross-piece identity")
	}
}
