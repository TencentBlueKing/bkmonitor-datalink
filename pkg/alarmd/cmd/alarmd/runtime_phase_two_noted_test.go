// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package main

import (
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/controlplane"
)

// The fleet is handed the round's noted objects with its withheld ones and
// files them apart: the noted under the notes, the withheld as before.
func TestTheFleetIsHandedTheNotedObjectsApartFromTheWithheld(t *testing.T) {
	composition := controlplane.ComposeCatalog(controlplane.Catalog{Dispositions: []controlplane.ObjectDisposition{
		{SourceID: "11", Scope: "PLAN", Disposition: controlplane.DispositionConfigNoted, Reason: controlplane.ReasonRealtimeChannelAbsent},
		{SourceID: "11", Scope: "PLAN", Disposition: controlplane.DispositionAccepted},
		{SourceID: "12", Scope: "PLAN", Disposition: controlplane.DispositionConfigRejected, Reason: "LEVEL_INVALID"},
	}})
	facts := sourceFactsOf(phaseTwoControlRefreshResult{Composition: &composition}, time.Unix(7000, 0))
	if len(facts.Withheld) != 1 || facts.Withheld[0].Reason != "LEVEL_INVALID" {
		t.Fatalf("withheld %+v, want only the rejected strategy", facts.Withheld)
	}
	if len(facts.Noted) != 1 || facts.Noted[0].Reason != controlplane.ReasonRealtimeChannelAbsent || facts.Noted[0].Samples[0].StrategyID != "11" {
		t.Fatalf("noted %+v, want the noted strategy", facts.Noted)
	}
}
