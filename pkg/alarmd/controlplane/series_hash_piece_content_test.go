// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package controlplane_test

import (
	"strings"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/controlplane"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// The published content says which Query Groups are pieces of one split by series hash, whether they detect no-data
// or judge thresholds alone, whether the index was built from the Catalog its publisher compiled or read cold from the
// objects by a process that inherited the publication, so a Leader places them only on workers that take their
// piece's series alone (016 B9 section 5). A piece cut by a host key, and an unsplit Query Group, are not such Query
// Groups.
func TestThePublishedContentSaysWhichQueryGroupsArePiecesOfASeriesHashSplit(t *testing.T) {
	series := execution.SeriesHashShard(1, 2)
	host := execution.ShardRef{Dimension: "bk_host_id", Index: 1, Count: 2, MatcherDigest: strings.Repeat("d", 64)}
	for name, test := range map[string]struct {
		catalog func(*testing.T) controlplane.Catalog
		shard   *execution.ShardRef
		want    bool
	}{
		"a piece of a series hash split judging thresholds alone": {func(t *testing.T) controlplane.Catalog { return validCatalog(t, 80) }, &series, true},
		"a piece of a series hash split detecting no-data":        {noDataSourceCatalog, &series, true},
		"a piece cut by a host key":                               {noDataSourceCatalog, &host, false},
		"an unsplit Query Group":                                  {func(t *testing.T) controlplane.Catalog { return validCatalog(t, 80) }, nil, false},
	} {
		catalog := test.catalog(t)
		for g := range catalog.QueryGroups {
			for p := range catalog.QueryGroups[g].Plans {
				if test.shard != nil {
					piece := *test.shard
					catalog.QueryGroups[g].Plans[p].Shard = &piece
				}
			}
		}
		// The content changed under the revision the Catalog was sealed with.
		catalog.SnapshotRevision = execution.SnapshotRevision(mustDigest(t, "alarmd-strategy-snapshot-v1", catalog.QueryGroups))
		harness := newObjectCatalogHarness(t)
		published := harness.publish(t, catalog)
		for who, repository := range map[string]*controlplane.RedisCatalogRepository{
			"the publisher": harness.repository, "a process inheriting the publication": harness.newRepository(t),
		} {
			content, err := repository.LoadPublishedContent(harness.ctx, published.Publication)
			if err != nil {
				t.Fatalf("%s, %s: LoadPublishedContent() error = %v", name, who, err)
			}
			if len(content.Groups) == 0 {
				t.Fatalf("%s, %s: the content names no Query Group", name, who)
			}
			for identity, entry := range content.Groups {
				if entry.Piece != test.want {
					t.Errorf("%s, %s: %s a piece of a series hash split %t, want %t", name, who, identity, entry.Piece, test.want)
				}
			}
		}
	}
}
