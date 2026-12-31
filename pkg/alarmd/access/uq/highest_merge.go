// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package uq

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

var errPartsInfinite = errors.New("alarmd access uq: the metric merge comes to an infinite value")

// highestMerge makes one answer of a query's parts: at each time the highest
// of all their series, and of those what the metric merge makes.
type highestMerge struct {
	of      execution.HighestInParts
	queries []execution.QueryClause

	mu     sync.Mutex
	series []partSeries
}

// partSeries is a series of one part's answer: its rows' times and values,
// and rows the ones among the highest of all.
type partSeries struct {
	responseSeries
	bytes  uint64
	column int
	times  []int64
	values []float64
	among  []bool
	// called tells it from every other series, for the ones with one value.
	called string
}

func newHighestMerge(of execution.HighestInParts, queries []execution.QueryClause) *highestMerge {
	return &highestMerge{of: of, queries: queries}
}

// readPartSeries is a part's series as it is ranked. A row without a number is
// no point: the storage ranks none.
func readPartSeries(series responseSeries, encodedBytes uint64, queries []execution.QueryClause) (partSeries, error) {
	columns := rowColumnsOf(series.Columns, queries)
	if columns.err != nil {
		return partSeries{}, columns.err
	}
	read := partSeries{responseSeries: series, bytes: encodedBytes, column: columns.valueIndex,
		times: make([]int64, len(series.Values)), values: make([]float64, len(series.Values)), among: make([]bool, len(series.Values))}
	for index, row := range series.Values {
		if len(row) != len(series.Columns) {
			return partSeries{}, errors.New("alarmd access uq: row width differs from columns")
		}
		var err error
		if read.times[index], err = rowSourceTime(row[columns.timeIndex]); err != nil {
			return partSeries{}, err
		}
		read.values[index] = math.NaN()
		if raw := bytes.TrimSpace(row[columns.valueIndex]); !bytes.Equal(raw, []byte("null")) {
			if err := json.Unmarshal(raw, &read.values[index]); err != nil {
				return partSeries{}, errors.New("alarmd access uq: a ranked value is no number")
			}
		}
	}
	var called strings.Builder
	for index, key := range series.GroupKeys {
		called.WriteString(key + "=")
		if index < len(series.GroupValues) {
			called.Write(series.GroupValues[index])
		}
		called.WriteByte(0)
	}
	read.called = called.String()
	return read, nil
}

// add takes the whole answer of one part.
func (merge *highestMerge) add(part []partSeries) {
	merge.mu.Lock()
	defer merge.mu.Unlock()
	merge.series = append(merge.series, part...)
}

// whole is the answer, accept called with each of its series. It is none where
// the metric merge comes to an infinite value, which an answer has no way to
// say: the provider answers nothing of such a query.
func (merge *highestMerge) whole(accept func(responseSeries, uint64) error) error {
	merge.mu.Lock()
	defer merge.mu.Unlock()
	// The same whichever part came first.
	slices.SortStableFunc(merge.series, func(left, right partSeries) int { return strings.Compare(left.called, right.called) })
	type place struct{ series, row int }
	at := map[int64][]place{}
	for index, series := range merge.series {
		for row, time := range series.times {
			if !math.IsNaN(series.values[row]) {
				at[time] = append(at[time], place{index, row})
			}
		}
	}
	for _, places := range at {
		slices.SortStableFunc(places, func(left, right place) int {
			return cmp.Compare(merge.series[right.series].values[right.row], merge.series[left.series].values[left.row])
		})
		for _, place := range places[:min(len(places), merge.of.Keep)] {
			merge.series[place.series].among[place.row] = true
		}
	}
	answered := 0
	for _, series := range merge.series {
		var rows [][]json.RawMessage
		for index, row := range series.Values {
			if !series.among[index] {
				continue
			}
			if merge.of.Outside != nil {
				value, some := merge.of.Outside.Of(series.values[index])
				if !some {
					continue
				}
				if math.IsInf(value, 0) {
					return errPartsInfinite
				}
				row = slices.Clone(row)
				row[series.column] = json.RawMessage(strconv.FormatFloat(value, 'g', -1, 64))
			}
			rows = append(rows, row)
		}
		if len(rows) == 0 {
			continue
		}
		own := series.responseSeries
		own.Name, own.Values = "_result"+strconv.Itoa(answered), rows
		answered++
		if err := accept(own, max(series.bytes*uint64(len(rows))/uint64(len(series.Values)), 1)); err != nil {
			return err
		}
	}
	return nil
}
