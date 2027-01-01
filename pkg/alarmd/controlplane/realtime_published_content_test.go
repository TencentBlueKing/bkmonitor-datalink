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
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/controlplane"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// The published content says which Query Groups carry a realtime part - the ones a worker that does not read
// realtime input refuses - whether the index was built from the Catalog its publisher compiled or read cold from
// the objects by a process that inherited the publication, so a Leader places them only where they can run (016 B7).
func TestThePublishedContentSaysWhichQueryGroupsAreRealtime(t *testing.T) {
	now := time.Unix(1700000700, 0).UTC()
	realtime, polled := defaultRealtimeStrategy(101), defaultRealtimeStrategy(102)
	// The channel has not applied the second item: it is read polled, in a queried Query Group of its own.
	catalog := buildRealtimeCatalog(t, routed(controlplane.RealtimeInput{Admission: admitted(), Channels: appliedChannel(realtime.ref())}),
		now, realtime, polled)
	want := map[execution.QueryGroupIdentity]bool{}
	for _, group := range catalog.QueryGroups {
		for _, plan := range group.Plans {
			want[group.Identity] = want[group.Identity] || plan.Plan.Realtime != nil
		}
	}
	realtimeGroups := 0
	for _, isRealtime := range want {
		if isRealtime {
			realtimeGroups++
		}
	}
	if len(want) != 2 || realtimeGroups != 1 {
		t.Fatalf("the Catalog's groups %v, want one realtime and one polled", want)
	}
	harness := newObjectCatalogHarness(t)
	published := harness.publish(t, catalog)
	for name, repository := range map[string]*controlplane.RedisCatalogRepository{
		"the publisher": harness.repository, "a process inheriting the publication": harness.newRepository(t),
	} {
		content, err := repository.LoadPublishedContent(harness.ctx, published.Publication)
		if err != nil {
			t.Fatalf("%s: LoadPublishedContent() error = %v", name, err)
		}
		if len(content.Groups) != len(want) {
			t.Fatalf("%s: the content names %d Query Groups, want %d", name, len(content.Groups), len(want))
		}
		for identity, entry := range content.Groups {
			if entry.Realtime != want[identity] {
				t.Errorf("%s: %s realtime %t, want %t", name, identity, entry.Realtime, want[identity])
			}
		}
	}
}
