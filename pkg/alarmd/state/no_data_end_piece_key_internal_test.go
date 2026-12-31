// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2025 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package state

import (
	"strings"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// A Plan not split keeps the name its no-data end index always had, byte for byte; each piece of a split strategy has
// one of its own (016 B9).
func TestAPiecesNoDataEndIndexHasItsOwnNameAndAPlanNotSplitKeepsItsOwn(t *testing.T) {
	plan := execution.PlanIdentity{TenantID: "tenant", BusinessID: "2", StrategyID: "32"}
	key := func(shard execution.ShardRef) string {
		t.Helper()
		name, err := NoDataEndKeyV2("alarmd", execution.NoDataEndKey{Plan: plan, StateGeneration: "generation", Shard: shard})
		if err != nil {
			t.Fatal(err)
		}
		return name
	}
	if got, want := key(execution.ShardRef{}), executionKey("alarmd", "nodata-end", plan, "generation", ""); got != want {
		t.Fatalf("a Plan not split: %s, want the name it had %s", got, want)
	}
	piece := func(index int, digest string) execution.ShardRef {
		return execution.ShardRef{Dimension: execution.SeriesHashDimension, Index: index, Count: 2, MatcherDigest: strings.Repeat(digest, 64)}
	}
	first, second := key(piece(0, "a")), key(piece(1, "b"))
	if first == second || !strings.Contains(first, ":nodata-end-shard:") || first == key(execution.ShardRef{}) {
		t.Fatalf("pieces: %s and %s, want a name each under nodata-end-shard", first, second)
	}
}
