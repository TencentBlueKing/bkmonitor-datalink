// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package access

import (
	"reflect"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// A Slot's header carries the Plans its frozen activation names sources for, as its frozen Plans said them: the
// Slot says them Sourced as it applies its Plans (016 B9 6.1). Frozen Plans that said nothing leave the header
// saying nothing.
func TestASlotsHeaderCarriesThePlansItsFrozenActivationNamesSourcesFor(t *testing.T) {
	contractRef, frozen := frozenExecution(t)
	sourced := &execution.PlansSourced{Plans: []execution.PlanSourcesFrom{
		{Plan: execution.PlanKeyOf(frozen.DuePlans[0].Identity, execution.ShardRef{}), From: 60}}}
	for name, said := range map[string]*execution.PlansSourced{"said": sourced, "not said": nil} {
		frozen.Sourced = said
		prepared, err := Prepare(contractRef, frozen, time.Second)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if !reflect.DeepEqual(prepared.Header.Sourced, said) {
			t.Fatalf("%s: the header carries sourced %+v, want %+v", name, prepared.Header.Sourced, said)
		}
	}
}
