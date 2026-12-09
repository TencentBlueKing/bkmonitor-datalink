// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package realtimeperiod

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/detect"
)

// LevelJudge judges one point's value against a Plan's levels.
type LevelJudge interface {
	// Crossed is, by the Plan's levels in their order, whether value crosses
	// each: the level's detection judges it anomalous.
	Crossed(ctx context.Context, value float64) ([]bool, error)
}

// DetectJudge judges a point's value by the Plan's own detection, as the
// Slot's evaluation judges the record the period closes with: the record
// carries the value under the one value field a realtime Plan reads
// (pointValueField), so the levels a point crosses as it is filed are the
// levels its record is judged to cross as the period closes.
type DetectJudge struct {
	Evaluator *detect.Evaluator
	Prepared  detect.PreparedPlan
}

// pointValueField is the value field a Plan's threshold detectors read the
// record's value from (contract.InputProjectionV2.ValueFields).
const pointValueField = "value"

// Crossed judges value by the prepared Plan: a level crosses when its fact
// is anomalous, and not when it is normal, unavailable or an error - a value
// the detection cannot read crosses nothing.
func (judge DetectJudge) Crossed(ctx context.Context, value float64) ([]bool, error) {
	if judge.Evaluator == nil {
		return nil, errors.New("alarmd realtimeperiod: a judge needs its evaluator")
	}
	facts, _, _, err := judge.Evaluator.EvaluatePreparedRecord(ctx, judge.Prepared, pointValue(value))
	if err != nil {
		return nil, err
	}
	crossed := make([]bool, len(facts))
	for index, fact := range facts {
		crossed[index] = fact.Result == detect.FactResultAnomalous
	}
	return crossed, nil
}

// pointValue is a point's value as a record's values view: the one value
// field, as JSON.
type pointValue float64

// Value is value's JSON under pointValueField; none for another field, nor
// for a value JSON has no number for.
func (value pointValue) Value(name string) (json.RawMessage, bool) {
	if name != pointValueField {
		return nil, false
	}
	text := strconv.FormatFloat(float64(value), 'g', -1, 64)
	if !json.Valid([]byte(text)) {
		return nil, false
	}
	return json.RawMessage(text), true
}
