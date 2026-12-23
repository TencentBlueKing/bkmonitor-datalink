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
// 每个用例的文档分布不同，没有返回的文档数按写入的文档独立算出，不取自被测代码。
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
				want     []metadata.TruncatedDimension
			}{
				{name: "exactly_at_the_limit", hosts: names("h", maxSize)},
				// 6 个分组只返回文档最多的 5 个，剩下 1 个文档。
				{name: "one_over", hosts: names("h", maxSize+1), want: []metadata.TruncatedDimension{{Dimension: "host", OmittedDocCount: 1}}},
				// 9 个分组剩下 1+2+3+4 个文档：计的是文档，不是 4 个分组。
				{name: "documents_not_groups", hosts: names("h", maxSize+4), want: []metadata.TruncatedDimension{{Dimension: "host", OmittedDocCount: 10}}},
				// 条件是「host 属于这几个，或 value=1」：全部文档都命中，只有 terms 的 include 把其余分组排除在外，它们不算没有返回。
				{name: "include_within_the_limit", hosts: names("h", maxSize+4), include: []string{"h-01", "h-02", "h-03"}},
				{name: "include_over_the_limit", hosts: names("h", maxSize+4), include: []string{"h-02", "h-03", "h-04", "h-05", "h-06", "h-07"}, want: []metadata.TruncatedDimension{{Dimension: "host", OmittedDocCount: 2}}},
				// 没有这个字段的文档自成一组：文档最多时占掉一个名额，最少时就是没有返回的那组。
				{name: "missing_field_returned", hosts: map[string]int{"": 9, "h-1": 1, "h-2": 2, "h-3": 3, "h-4": 4, "h-5": 5}, want: []metadata.TruncatedDimension{{Dimension: "host", OmittedDocCount: 1}}},
				{name: "missing_field_omitted", hosts: map[string]int{"": 1, "h-2": 2, "h-3": 3, "h-4": 4, "h-5": 5, "h-6": 6}, want: []metadata.TruncatedDimension{{Dimension: "host", OmittedDocCount: 1}}},
				// 写在后面的维度在外层。外层的 service 有 6 组，没有返回的 s-01 有 1×(1+2) 个文档；内层的 host 只有 2 组。
				{name: "outer_level_only", hosts: names("h", 2), services: names("s", maxSize+1), want: []metadata.TruncatedDimension{{Dimension: "service", OmittedDocCount: 3}}},
				// 外层 2 组都返回，各自少了内层的 h-01：1×(1+2) 个文档。
				{name: "inner_level_only", hosts: names("h", maxSize+1), services: names("s", 2), want: []metadata.TruncatedDimension{{Dimension: "host", OmittedDocCount: 3}}},
				// 外层没有返回 s-01、s-02：(1+2)×(1+…+6) 个文档；内层只计返回的 s-03…s-07 各自少的 h-01：3+4+5+6+7 个。
				{name: "both_levels", hosts: names("h", maxSize+1), services: names("s", maxSize+2), want: []metadata.TruncatedDimension{{Dimension: "host", OmittedDocCount: 25}, {Dimension: "service", OmittedDocCount: 63}}},
				{name: "fewer_asked_for", hosts: names("h", maxSize+1), size: 2},
				{name: "more_asked_for_than_allowed", hosts: names("h", maxSize+1), size: maxSize + 1, want: []metadata.TruncatedDimension{{Dimension: "host", OmittedDocCount: 1}}},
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
						query.AllConditions = metadata.AllConditions{
							{{DimensionName: "host", Value: tc.include, Operator: metadata.ConditionEqual}},
							{{DimensionName: "value", Value: []string{"1"}, Operator: metadata.ConditionEqual}},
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
					if len(tc.include) > 0 {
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
