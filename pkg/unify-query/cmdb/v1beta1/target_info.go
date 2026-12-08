// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package v1beta1

import (
	"sort"
	"strconv"
	"strings"

	"github.com/prometheus/prometheus/model/labels"
	pl "github.com/prometheus/prometheus/promql"
)

// targetKey 把目标主键的取值编成一个键，每个值带长度前缀，取值里有分隔符也不会撞键。
func targetKey(get func(string) string, index []string) string {
	var b strings.Builder
	for _, field := range index {
		value := get(field)
		b.WriteString(strconv.Itoa(len(value)))
		b.WriteByte(':')
		b.WriteString(value)
	}
	return b.String()
}

type targetInfoPoint struct {
	t   int64
	key string
}

// mergeTargetInfo 把 info 查询的 Info 字段按主键和时间戳合到主查询的结果上，代替改动前的
// `(主查询) * on(主键) group_left(Info 字段) info`：
//   - 同一目标同一时间戳有多条 info 序列（换机架、改名的切换时刻）时，按字段取字典序较大的值，
//     和 v1beta3 节点属性的合并规则相同；group_left 遇到这种情况报重复。
//   - 和 group_left 一样是内连接：某个时间戳上目标没有 info 序列，这个点不输出。
//   - 空值的 Info 字段不带（group_left 复制空标签等于没有这个标签）。
//
// 一条主序列在 Info 字段变化前后拆成多条输出序列；输出按标签排序，与读取顺序无关。
// 值取主查询的值；改动前 group_left 的值是两边相乘（count_over_time 窗口内样本数可以大于 1）。
// 读方（doRequest 汇总结果处）只用标签和时间戳、不读值，所以结果不变；以后加读值的地方要留意这一点。
func mergeTargetInfo(main, info pl.Matrix, targetIndex, infoFields []string) pl.Matrix {
	infoAt := make(map[targetInfoPoint]map[string]string)
	for _, series := range info {
		key := targetKey(series.Metric.Get, targetIndex)
		for _, p := range series.Points {
			at := targetInfoPoint{t: p.T, key: key}
			values := infoAt[at]
			if values == nil {
				values = make(map[string]string, len(infoFields))
				infoAt[at] = values
			}
			for _, field := range infoFields {
				value := series.Metric.Get(field)
				if value == "" {
					continue
				}
				if current, ok := values[field]; !ok || value > current {
					values[field] = value
				}
			}
		}
	}

	out := make(map[string]*pl.Series)
	for _, series := range main {
		key := targetKey(series.Metric.Get, targetIndex)
		for _, p := range series.Points {
			values, ok := infoAt[targetInfoPoint{t: p.T, key: key}]
			if !ok {
				continue
			}
			builder := labels.NewBuilder(series.Metric)
			for _, field := range infoFields {
				if value := values[field]; value != "" {
					builder.Set(field, value)
				}
			}
			lbs := builder.Labels(nil)
			id := lbs.String()
			merged, exists := out[id]
			if !exists {
				merged = &pl.Series{Metric: lbs}
				out[id] = merged
			}
			merged.Points = append(merged.Points, pl.Point{T: p.T, V: p.V})
		}
	}

	ids := make([]string, 0, len(out))
	for id := range out {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	result := make(pl.Matrix, 0, len(ids))
	for _, id := range ids {
		series := out[id]
		sort.Slice(series.Points, func(i, j int) bool { return series.Points[i].T < series.Points[j].T })
		result = append(result, *series)
	}
	return result
}
