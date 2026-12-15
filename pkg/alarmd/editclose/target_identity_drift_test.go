// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package editclose

import (
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
)

// An alert open under a host model's plugin item from before it was read a series per label set (016 B11) - raised
// under the grouping of its target identity, model_id and model_inst_id - is closed dimensions_changed once its Plans
// group by every dimension, at the version it was raised under: the build that moved the item's
// grouping ends it, by this rule, not by a RECOVERY. An alert raised under the dynamic grouping is kept.
func TestAnAlertOpenUnderTheTargetIdentityGroupingClosesOnceThePlansGroupByEveryDimension(t *testing.T) {
	raised := planWithFacts()
	raised.Facts.DimensionDigest = contract.GroupingDigest([]string{"model_id", "model_inst_id"})
	dynamic := planWithFacts()
	dynamic.DynamicDimensions, dynamic.Facts.DimensionDigest = true, ""
	for name, test := range map[string]struct {
		group      Group
		want, note string
	}{
		"raised under the target identity, this version": {groupOf(9, "metric_algorithm", raised, "critical"), OutcomeDimensionsChanged, NoteGroupingDrift},
		"raised under every dimension":                   {groupOf(9, "metric_algorithm", dynamic, "critical"), OutcomeCurrentRevision, ""},
	} {
		if got, note := DecideGroup(dynamic, test.group); got != test.want || note != test.note {
			t.Fatalf("%s: %s, %q; want %s, %q", name, got, note, test.want, test.note)
		}
	}
}
