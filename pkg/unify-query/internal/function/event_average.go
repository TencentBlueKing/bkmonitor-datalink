// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package function

import (
	"sort"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/prompb"
	"github.com/prometheus/prometheus/storage"
	"github.com/prometheus/prometheus/storage/remote"
)

type averagePoint struct {
	timestamp  int64
	sum, count float64
}

// AverageParts 保存每组每个桶的分子和分母。单路迭代仍返回普通均值。
type AverageParts map[*prompb.TimeSeries][]averagePoint

func (p AverageParts) Append(series *prompb.TimeSeries, timestamp int64, sum, count float64) {
	p[series] = append(p[series], averagePoint{timestamp: timestamp, sum: sum, count: count})
	series.Samples = append(series.Samples, prompb.Sample{Timestamp: timestamp, Value: sum / count})
}

func (p AverageParts) SeriesSet(result *prompb.QueryResult) storage.SeriesSet {
	if p == nil {
		return remote.FromQueryResult(true, result)
	}
	// 先按输入顺序关联同一行的 sum/count，再按 Prometheus 合并要求排序。
	set := remote.FromQueryResult(false, result)
	if set.Err() != nil {
		return set
	}
	rows := make([]averageSeries, 0, len(result.Timeseries))
	for set.Next() {
		points := p[result.Timeseries[len(rows)]]
		rows = append(rows, averageSeries{Series: set.At(), points: points})
	}
	sort.Slice(rows, func(i, j int) bool { return labels.Compare(rows[i].Labels(), rows[j].Labels()) < 0 })
	return &averageSeriesSet{rows: rows}
}

type averageSeriesSet struct {
	rows  []averageSeries
	index int
}

func (s *averageSeriesSet) Next() bool {
	s.index++
	return s.index <= len(s.rows)
}

func (s *averageSeriesSet) At() storage.Series { return &s.rows[s.index-1] }

func (s *averageSeriesSet) Err() error { return nil }

func (s *averageSeriesSet) Warnings() storage.Warnings { return nil }

type averageSeries struct {
	storage.Series
	points []averagePoint
}
