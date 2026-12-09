// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package realtimeperiod_test

import (
	"bytes"
	"encoding/json"
	"maps"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeinput"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeperiod"
)

// Under dynamic dimensions a point's salt label is no dimension, whatever the contract excludes: a point of a salted
// table has the dimensions it had before the table was salted, as a queried series of it does.
func TestADynamicPointsDimensionsLeaveOutTheSaltLabel(t *testing.T) {
	facts := realtimeFacts(t)
	facts.Normalization.DatasetContract.IdentityFields = []string{}
	facts.Normalization.DatasetContract.DynamicDimensions = true
	facts.Normalization.DatasetContract.DynamicDimensionsExclude = []string{"bk_supplier_id"}
	point := at("a", 95, periodStart, 10)
	before, err := realtimeperiod.PointDimensions(facts, point)
	if err != nil {
		t.Fatal(err)
	}
	point.Labels = append(point.Labels, realtimeinput.Label{Name: "bk_salt", Value: "3"})
	after, err := realtimeperiod.PointDimensions(facts, point)
	if err != nil {
		t.Fatal(err)
	}
	if !maps.EqualFunc(before, after, func(left, right json.RawMessage) bool { return bytes.Equal(left, right) }) {
		t.Fatalf("salted dimensions %v, want the unsalted %v", after, before)
	}
}
