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

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/controlplane"
)

// withheldTotal is every object the composition says did not run.
func withheldTotal(composition controlplane.CatalogComposition) int {
	total := 0
	for _, count := range composition.Withheld {
		total += count
	}
	return total
}

// A REAL_TIME item of a table with no channel record, as every one is on a
// deployment that has not set up realtime input, is polled and runs: its note
// is counted among the noted objects, once, and withheld - what did not run -
// stays as it was without the item.
func TestARealtimeItemWithoutAChannelRecordIsNotedAndNotWithheld(t *testing.T) {
	catalog := buildRealtimeCatalog(t, routed(controlplane.RealtimeInput{Admission: admitted()}), realtimeNow, defaultRealtimeStrategy(101))
	composition := controlplane.ComposeCatalog(catalog)
	if total := withheldTotal(composition); total != 0 || len(composition.WithheldObjects) != 0 {
		t.Fatalf("withheld %v (%d records), want nothing: the item runs", composition.Withheld, len(composition.WithheldObjects))
	}
	if composition.Noted[controlplane.ReasonRealtimeChannelAbsent] != 1 || len(composition.NotedObjects) != 1 ||
		composition.NotedObjects[0].SourceID != "101" {
		t.Fatalf("noted %v %+v, want the item once under %s", composition.Noted, composition.NotedObjects, controlplane.ReasonRealtimeChannelAbsent)
	}
	for _, reason := range controlplane.AlwaysReportedNoted {
		if _, published := composition.Noted[reason]; !published {
			t.Fatalf("noted %s is not published; its zero is a claim", reason)
		}
	}
}

// An object that did not run is counted in withheld as before, and not among
// the noted.
func TestARejectedObjectIsWithheldAndNotNoted(t *testing.T) {
	strategy := defaultRealtimeStrategy(102)
	strategy.algorithm = `{"level":1,"type":"Threshold","config":[[{"method":"bogus","threshold":1}]]}`
	composition := controlplane.ComposeCatalog(buildRealtimeCatalog(t, routed(controlplane.RealtimeInput{}), realtimeNow, strategy))
	rejected := 0
	for key, count := range composition.Withheld {
		if key.Disposition == controlplane.DispositionConfigNoted && count != 0 {
			t.Fatalf("withheld %v holds a noted object", composition.Withheld)
		}
		if key.Disposition == controlplane.DispositionConfigRejected {
			rejected += count
			if composition.Noted[key.Reason] != 0 {
				t.Fatalf("%s is both withheld and noted", key.Reason)
			}
		}
	}
	if rejected == 0 || len(composition.WithheldObjects) != withheldTotal(composition) {
		t.Fatalf("withheld %v, %d records, want the rejected strategy counted and listed", composition.Withheld, len(composition.WithheldObjects))
	}
}

// A note this package wrote before the realtime path, a period the strategy
// did not write, is counted the same way: noted, not withheld.
func TestAnAggIntervalDefaultedNoteIsNotedAndNotWithheld(t *testing.T) {
	strategy := defaultRealtimeStrategy(103)
	strategy.interval = 0
	composition := controlplane.ComposeCatalog(buildRealtimeCatalog(t, routed(controlplane.RealtimeInput{}), realtimeNow, strategy))
	if composition.Noted[controlplane.ReasonAggIntervalDefaulted] != 1 {
		t.Fatalf("noted %v, want one %s", composition.Noted, controlplane.ReasonAggIntervalDefaulted)
	}
	if total := withheldTotal(composition); total != 0 {
		t.Fatalf("withheld %v, want nothing: the strategy runs on the default period", composition.Withheld)
	}
}
