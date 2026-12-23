// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package elasticsearch

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	elastic "github.com/olivere/elastic/v7"
	"github.com/stretchr/testify/require"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/internal/function"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/log"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/metadata"
)

// 独立运行：设置 BKMONITOR_TEST_ES_URL，可另设 BKMONITOR_TEST_ES_SECOND_URL 比较新旧集群。
// 只创建和删除本次测试命名的索引；未配置真实 ES 时跳过。
// 哪些维度没有返回全部分组，按写入的分组数和上限算出，不取自被测代码。
func TestTruncatedDimensionsIntegration(t *testing.T) {
	if os.Getenv("BKMONITOR_TEST_ES_URL") == "" {
		t.Skip("设置 BKMONITOR_TEST_ES_URL 后独立运行真实 ES 分组截断测试")
	}
	log.InitTestLogger()
	metadata.InitMetadata()
	const maxSize = 5
	// names 返回 count 个分组名，第 n 个（从 1 起）有 n 个文档，所以各组的先后和文档数都不会并列。
	names := func(prefix string, count int) map[string]int {
		groups := make(map[string]int, count)
		for n := 1; n <= count; n++ {
			groups[fmt.Sprintf("%s-%02d", prefix, n)] = n
		}
		return groups
	}
	for _, prefix := range []string{"BKMONITOR_TEST_ES", "BKMONITOR_TEST_ES_SECOND"} {
		address := os.Getenv(prefix + "_URL")
		if address == "" {
			continue
		}
		t.Run(prefix, func(t *testing.T) {
			setup, cancel := context.WithTimeout(metadata.InitHashID(context.Background()), 2*time.Minute)
			defer cancel()
			instance, err := NewInstance(setup, &InstanceOption{
				Connect: Connect{Address: address, UserName: os.Getenv(prefix + "_USERNAME"), Password: os.Getenv(prefix + "_PASSWORD")},
				Timeout: 10 * time.Second, MaxSize: maxSize,
			})
			require.NoError(t, err)
			version, err := instance.serverVersion(setup)
			require.NoError(t, err)
			t.Logf("ES version=%s", version)
			client, err := instance.getClient(setup, instance.connect)
			require.NoError(t, err)
			t.Cleanup(client.Stop)

			for _, tc := range []struct {
				name string
				// hosts 是每个 host 的文档数；空名字表示文档没有这个字段。
				hosts map[string]int
				// services 非空时，每个 host 的每个文档各写一份到每个 service，按 host、service 两层分组。
				services map[string]int
				size     int
				include  []string
				// orAny 是条件的另一个 OR 分支命中所有文档：include 没有限制所有命中的文档，terms 不再只要那几个分组。
				orAny bool
				want  []string
			}{
				{name: "exactly_at_the_limit", hosts: names("h", maxSize)},
				{name: "one_over", hosts: names("h", maxSize+1), want: []string{"host"}},
				// 条件是 host 属于这几个，文档的 host 是数组，另有一个没有选中的值：terms 的 include 把没有选中的分组排除在外，它们不算没有返回。
				{name: "include_within_the_limit", hosts: names("h", maxSize+4), include: []string{"h-01", "h-02", "h-03"}},
				{name: "include_over_the_limit", hosts: names("h", maxSize+4), include: []string{"h-02", "h-03", "h-04", "h-05", "h-06", "h-07"}, want: []string{"host"}},
				{name: "or_with_a_condition_on_another_field", hosts: names("h", maxSize+4), include: []string{"h-01", "h-02", "h-03"}, orAny: true, want: []string{"host"}},
				// 没有这个字段的文档自成一组：文档最多时占掉一个名额，最少时就是没有返回的那组。
				{name: "missing_field_returned", hosts: map[string]int{"": 9, "h-1": 1, "h-2": 2, "h-3": 3, "h-4": 4, "h-5": 5}, want: []string{"host"}},
				{name: "missing_field_omitted", hosts: map[string]int{"": 1, "h-2": 2, "h-3": 3, "h-4": 4, "h-5": 5, "h-6": 6}, want: []string{"host"}},
				// 写在后面的维度在外层。外层的 service 超出上限，内层的 host 只有 2 组。
				{name: "outer_level_only", hosts: names("h", 2), services: names("s", maxSize+1), want: []string{"service"}},
				// 外层 2 组都返回，各自少了内层的 h-01。
				{name: "inner_level_only", hosts: names("h", maxSize+1), services: names("s", 2), want: []string{"host"}},
				{name: "both_levels", hosts: names("h", maxSize+1), services: names("s", maxSize+2), want: []string{"host", "service"}},
				{name: "fewer_asked_for", hosts: names("h", maxSize+1), size: 2},
				{name: "more_asked_for_than_allowed", hosts: names("h", maxSize+1), size: maxSize + 1, want: []string{"host"}},
			} {
				t.Run(tc.name, func(t *testing.T) {
					ctx, cancel := context.WithTimeout(metadata.InitHashID(context.Background()), time.Minute)
					defer cancel()
					start, end := time.Unix(1700000040, 0), time.Unix(1700000100, 0)
					metadata.GetQueryParams(ctx).SetTime(start, start, end, time.Minute, function.Millisecond, "UTC")
					index := fmt.Sprintf("uq_truncated_%d", time.Now().UnixNano())
					keyword := map[string]any{"type": "keyword"}
					mappings := map[string]any{"properties": map[string]any{
						"time": map[string]any{"type": "date", "format": "epoch_millis"}, "value": map[string]any{"type": "long"}, "host": keyword, "service": keyword,
					}}
					if version.Major < 7 {
						mappings = map[string]any{"doc": mappings}
					}
					// 多个分片：各分片先各自取前几组再合并，与线上一样。
					_, err := client.CreateIndex(index).BodyJson(map[string]any{
						"settings": map[string]any{"number_of_shards": 3, "number_of_replicas": 0}, "mappings": mappings,
					}).Do(ctx)
					require.NoError(t, err)
					t.Cleanup(func() {
						cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
						defer cancel()
						_, err := client.DeleteIndex(index).Do(cleanup)
						require.NoError(t, err)
					})
					bulk := client.Bulk().Refresh("wait_for")
					add := func(document map[string]any, copies int) {
						for range copies {
							request := elastic.NewBulkIndexRequest().Index(index).Doc(document)
							if version.Major < 7 {
								request.Type("doc")
							}
							bulk.Add(request)
						}
					}
					for host, documents := range tc.hosts {
						document := map[string]any{"time": start.UnixMilli(), "value": 1}
						if host != "" {
							document["host"] = host
						}
						if len(tc.include) > 0 {
							document["host"] = []string{host, "not-selected-" + host}
						}
						if len(tc.services) == 0 {
							add(document, documents)
							continue
						}
						for service, copies := range tc.services {
							add(map[string]any{"time": start.UnixMilli(), "value": 1, "host": host, "service": service}, documents*copies)
						}
					}
					indexed, err := bulk.Do(ctx)
					require.NoError(t, err)
					require.False(t, indexed.Errors)

					dimensions := []string{"host"}
					if len(tc.services) > 0 {
						dimensions = append(dimensions, "service")
					}
					query := &metadata.Query{
						DB: index, DBs: []string{index}, Field: "value", Size: tc.size,
						TimeField:  metadata.TimeField{Name: "time", Type: Date, Unit: function.Millisecond},
						Aggregates: metadata.Aggregates{{Name: Sum, Dimensions: dimensions, Window: time.Minute, TimeZone: "UTC"}},
					}
					if len(tc.include) > 0 {
						query.AllConditions = metadata.AllConditions{{{DimensionName: "host", Value: tc.include, Operator: metadata.ConditionEqual}}}
						if tc.orAny {
							query.AllConditions = append(query.AllConditions, []metadata.ConditionField{{DimensionName: "value", Value: []string{"0"}, Operator: metadata.ConditionGte}})
						}
					}
					series := instance.QuerySeriesSet(ctx, query, start, end)
					returned := 0
					for series.Next() {
						returned++
					}
					require.NoError(t, series.Err())
					require.Equal(t, tc.want, metadata.GetTruncatedDimensions(ctx))
					require.Nil(t, metadata.GetStatus(ctx))

					// 没有返回的分组确实存在：返回的条数加上它们，才是写入的分组数。
					limit := maxSize
					if tc.size > 0 && tc.size < maxSize {
						limit = tc.size
					}
					within := func(groups int) int { return min(groups, limit) }
					want := within(len(tc.hosts))
					if len(tc.include) > 0 && !tc.orAny {
						want = within(len(tc.include))
					}
					if len(tc.services) > 0 {
						want *= within(len(tc.services))
					}
					require.Equal(t, want, returned)
				})
			}
		})
	}
}
