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

// The published content says which Query Groups are pieces of a split strategy detecting no-data - whatever cuts
// it, its series' digest or a host key - whether the index was built from the Catalog its publisher compiled or read
// cold from the objects by a process that inherited the publication, so a Leader places them only on workers that
// judge absence across pieces (016 B9 6.2). A piece judging thresholds alone, and an unsplit Query Group detecting
// no-data, are not such Query Groups.
func TestThePublishedContentSaysWhichQueryGroupsArePiecesDetectingNoData(t *testing.T) {
	series := execution.SeriesHashShard(1, 2)
	host := execution.ShardRef{Dimension: "bk_host_id", Index: 1, Count: 2, MatcherDigest: strings.Repeat("d", 64)}
	for name, test := range map[string]struct {
		catalog func(*testing.T) controlplane.Catalog
		noData  bool
		shard   *execution.ShardRef
		want    bool
	}{
		"a piece cut by its series' digest, detecting no-data": {noDataSourceCatalog, true, &series, true},
		"a piece cut by a host key, detecting no-data":         {noDataSourceCatalog, true, &host, true},
		"a piece judging thresholds alone":                     {func(t *testing.T) controlplane.Catalog { return validCatalog(t, 80) }, false, &series, false},
		"an unsplit Query Group detecting no-data":             {noDataSourceCatalog, true, nil, false},
	} {
		catalog := test.catalog(t)
		detecting := false
		for g := range catalog.QueryGroups {
			for p := range catalog.QueryGroups[g].Plans {
				plan := &catalog.QueryGroups[g].Plans[p]
				detecting = detecting || plan.Plan.NoData != nil
				if test.shard != nil {
					piece := *test.shard
					plan.Shard = &piece
				}
			}
		}
		// The content changed under the revision the Catalog was sealed with.
		catalog.SnapshotRevision = execution.SnapshotRevision(mustDigest(t, "alarmd-strategy-snapshot-v1", catalog.QueryGroups))
		if detecting != test.noData {
			t.Fatalf("%s: the Catalog detects no-data %t, want %t", name, detecting, test.noData)
		}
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
				if entry.Split != test.want {
					t.Errorf("%s, %s: %s split %t, want %t", name, who, identity, entry.Split, test.want)
				}
			}
		}
	}
}
