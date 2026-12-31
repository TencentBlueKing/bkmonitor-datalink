// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package controlplane

import (
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/strategy"
)

// LevelPartialCapabilitiesForTest is levelPartialCapabilities: what each of a
// Plan's levels may conclude from a period read PARTIAL.
func LevelPartialCapabilitiesForTest(plan FrozenPlan, compiled *strategy.CompiledPlan) []execution.LevelPartialCapability {
	return levelPartialCapabilities(plan, compiled)
}

// RealtimeItemOfForTest is realtimeItemOf: the item a due Plan is frozen
// with.
func RealtimeItemOfForTest(plan FrozenPlan) *contract.RealtimeItemKey { return realtimeItemOf(plan) }

// RealtimeMissingAtForTest is when the Catalog's earliest pending REAL_TIME
// item turns missing, zero when none is pending.
func (catalog Catalog) RealtimeMissingAtForTest() time.Time { return catalog.realtimeMissingAt }

// KeyForTest is the input as the round key carries it.
func (input RealtimeInput) KeyForTest() string { return input.key() }

// DecidedForTest is the input as a round over lastGood decides it before it builds the Catalog.
func (input RealtimeInput) DecidedForTest(t *testing.T, lastGood *PublishedSnapshot) RealtimeInput {
	t.Helper()
	decided, err := input.decided(lastGood)
	if err != nil {
		t.Fatal(err)
	}
	return decided
}
