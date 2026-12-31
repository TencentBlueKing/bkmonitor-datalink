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
	"math"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeperiod"
)

// pointValueTexts is a value a point can carry and the text its record carries for it - the text the polled path's
// record carries for the same value (access/uq TestARowsValueIsTheTextUnifyQueryWrites): unify-query writes a row's
// value with encoding/json (its gin renderer), in fixed notation from 1e-6 up to below 1e21 and with an exponent
// outside, and alarmd keeps the token as written (contract.CanonicalScalarV2).
var pointValueTexts = []struct {
	value float64
	text  string
}{
	{999999, "999999"}, {1000000, "1000000"}, {1000001, "1000001"}, {123456789, "123456789"},
	{0.5, "0.5"}, {0.0001, "0.0001"}, {0.00001234, "0.00001234"}, {-12.5, "-12.5"}, {-1e7, "-10000000"}, {0, "0"},
	{1e21, "1e+21"}, {1e-7, "1e-7"},
}

// A point's record carries its value as the polled path's record of the same value does, so that one series reads
// the same whichever path judged its period: a value of a million or more is not written in the shortest form's
// exponent in this range. A value JSON has no number for is not judged.
func TestAPointsRecordCarriesItsValueAsThePolledPathWritesIt(t *testing.T) {
	facts := realtimeFacts(t)
	for _, tc := range pointValueTexts {
		record, _, ok, err := realtimeperiod.PeriodRecordOfPoint(facts, periodStart, periodStart+10, at("h1", tc.value, periodStart, 0))
		if err != nil || !ok {
			t.Fatalf("%v: record ok=%v err=%v", tc.value, ok, err)
		}
		if got := string(record.Values["value"]); got != tc.text {
			t.Fatalf("%v: the record carries %q, want %q as the polled path writes it", tc.value, got, tc.text)
		}
	}
	for _, value := range []float64{math.NaN(), math.Inf(1), math.Inf(-1)} {
		if _, _, ok, err := realtimeperiod.PeriodRecordOfPoint(facts, periodStart, periodStart+10, at("h1", value, periodStart, 0)); ok || err != nil {
			t.Fatalf("%v: ok=%v err=%v, want no record and no error", value, ok, err)
		}
	}
}
