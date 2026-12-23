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
	"slices"
	"strings"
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
// 期望的分组由 hit 从写入的文档里挑出命中的，再取它们的字段值，不取自被测代码。
func TestIncludeValuesIntegration(t *testing.T) {
	if os.Getenv("BKMONITOR_TEST_ES_URL") == "" {
		t.Skip("设置 BKMONITOR_TEST_ES_URL 后独立运行真实 ES 分组 include 测试")
	}
	log.InitTestLogger()
	metadata.InitMetadata()

	// folded 和 host 的值相同，mapping 里会转成小写；tags 是数组；code 是数值；cost 是单精度浮点；day 是日期；ip 是 IP。
	type document struct {
		host, level string
		code        int
		tags        []string
		cost        float32
		day, ip     string
	}
	documents := []document{
		{"Web-1", "error", 500, []string{"x", "y"}, 0.1, "2024-01-01T00:00:00.000Z", "192.0.2.1"},
		{"Web-2", "error", 502, []string{"y", "z"}, 0.5, "2024-01-01T08:00:00.000Z", "192.0.2.2"},
		{"Web-3", "warn", 500, []string{"x"}, 0.1, "2024-01-02T00:00:00.000Z", "198.51.100.1"},
		{"db-1", "info", 200, []string{"z"}, 0.5, "2024-01-02T08:00:00.000Z", "198.51.100.2"},
		{"", "warn", 404, nil, 0.1, "2024-01-03T00:00:00.000Z", "192.0.2.3"},
	}
	eq := func(name string, values ...string) metadata.ConditionField {
		return metadata.ConditionField{DimensionName: name, Value: values, Operator: metadata.ConditionEqual}
	}

	for _, prefix := range []string{"BKMONITOR_TEST_ES", "BKMONITOR_TEST_ES_SECOND"} {
		address := os.Getenv(prefix + "_URL")
		if address == "" {
			continue
		}
		t.Run(prefix, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(metadata.InitHashID(context.Background()), 2*time.Minute)
			defer cancel()
			instance, err := NewInstance(ctx, &InstanceOption{
				Connect: Connect{Address: address, UserName: os.Getenv(prefix + "_USERNAME"), Password: os.Getenv(prefix + "_PASSWORD")},
				Timeout: 10 * time.Second, MaxSize: 100,
			})
			require.NoError(t, err)
			version, err := instance.serverVersion(ctx)
			require.NoError(t, err)
			t.Logf("ES version=%s", version)
			client, err := instance.getClient(ctx, instance.connect)
			require.NoError(t, err)
			t.Cleanup(client.Stop)

			start, end := time.Unix(1700000040, 0), time.Unix(1700000100, 0)
			index := fmt.Sprintf("uq_include_%d", time.Now().UnixNano())
			keyword := map[string]any{"type": "keyword"}
			mappings := map[string]any{"properties": map[string]any{
				"time": map[string]any{"type": "date", "format": "epoch_millis"}, "value": map[string]any{"type": "long"},
				"host": keyword, "level": keyword, "tags": keyword, "code": map[string]any{"type": "long"},
				"folded": map[string]any{"type": "keyword", "normalizer": "fold"}, "ok": map[string]any{"type": "boolean"},
				"cost": map[string]any{"type": "float"}, "day": map[string]any{"type": "date"}, "ip": map[string]any{"type": "ip"},
			}}
			if version.Major < 7 {
				mappings = map[string]any{"doc": mappings}
			}
			_, err = client.CreateIndex(index).BodyJson(map[string]any{
				"settings": map[string]any{"number_of_shards": 1, "number_of_replicas": 0, "analysis": map[string]any{
					"normalizer": map[string]any{"fold": map[string]any{"type": "custom", "filter": []string{"lowercase"}}},
				}}, "mappings": mappings,
			}).Do(ctx)
			require.NoError(t, err)
			t.Cleanup(func() {
				cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				_, err := client.DeleteIndex(index).Do(cleanup)
				require.NoError(t, err)
			})
			bulk := client.Bulk().Refresh("wait_for")
			for _, document := range documents {
				source := map[string]any{"time": start.UnixMilli(), "value": 1, "level": document.level, "code": document.code, "tags": document.tags,
					"ok": document.code < 500, "cost": document.cost, "day": document.day, "ip": document.ip}
				if document.host != "" {
					source["host"], source["folded"] = document.host, document.host
				}
				request := elastic.NewBulkIndexRequest().Index(index).Doc(source)
				if version.Major < 7 {
					request.Type("doc")
				}
				bulk.Add(request)
			}
			indexed, err := bulk.Do(ctx)
			require.NoError(t, err)
			require.False(t, indexed.Errors)

			host := func(d document) []string { return []string{d.host} }
			code := func(d document) []string { return []string{fmt.Sprint(d.code)} }
			folded := func(d document) []string { return []string{strings.ToLower(d.host)} }
			tags := func(d document) []string { return d.tags }
			// ES 的布尔分组名是 1 和 0。
			ok := func(d document) []string {
				if d.code < 500 {
					return []string{"1"}
				}
				return []string{"0"}
			}
			cost := func(d document) []string { return []string{fmt.Sprint(float64(d.cost))} }
			ip := func(d document) []string { return []string{d.ip} }
			day := func(d document) []string {
				at, err := time.Parse(time.RFC3339, d.day)
				require.NoError(t, err)
				return []string{fmt.Sprint(at.UnixMilli())}
			}
			for _, tc := range []struct {
				name       string
				by         string
				conditions metadata.AllConditions
				query      string
				hit        func(document) bool
				groups     func(document) []string
				// only 非空时，数组里没有被条件选中的值不成组。
				only []string
			}{
				{name: "另一个分支不限制", by: "host", groups: host, conditions: metadata.AllConditions{{eq("host", "Web-1")}, {eq("level", "warn")}},
					hit: func(d document) bool { return d.host == "Web-1" || d.level == "warn" }},
				{name: "查询串的另一个分支不限制", by: "host", groups: host, query: `host:"Web-1" OR level:warn`,
					hit: func(d document) bool { return d.host == "Web-1" || d.level == "warn" }},
				{name: "查询串不等于", by: "code", groups: code, query: `code:!=500`,
					hit: func(d document) bool { return d.code != 500 }},
				{name: "查询串大于等于", by: "code", groups: code, query: `code:>=500`,
					hit: func(d document) bool { return d.code >= 500 }},
				{name: "查询串里有一个值带比较", by: "code", groups: code, query: `code:200 OR code:>=500`,
					hit: func(d document) bool { return d.code == 200 || d.code >= 500 }},
				{name: "查询串里有一个值是通配", by: "host", groups: host, query: `host:("db-1" OR Web*)`,
					hit: func(d document) bool { return d.host != "" }},
				{name: "取值转成小写", by: "folded", groups: folded, conditions: metadata.AllConditions{{eq("folded", "Web-1", "Web-2")}},
					hit: func(d document) bool { return d.host == "Web-1" || d.host == "Web-2" }},
				{name: "数值", by: "code", groups: code, conditions: metadata.AllConditions{{eq("code", "500", "200")}},
					hit: func(d document) bool { return d.code == 500 || d.code == 200 }},
				{name: "布尔", by: "ok", groups: ok, conditions: metadata.AllConditions{{eq("ok", "true")}},
					hit: func(d document) bool { return d.code < 500 }},
				{name: "单精度浮点", by: "cost", groups: cost, conditions: metadata.AllConditions{{eq("cost", "0.1")}},
					hit: func(d document) bool { return d.cost == 0.1 }},
				{name: "日期只写到天", by: "day", groups: day, query: `day:"2024-01-01"`,
					hit: func(d document) bool { return strings.HasPrefix(d.day, "2024-01-01") }},
				{name: "网段", by: "ip", groups: ip, conditions: metadata.AllConditions{{eq("ip", "192.0.2.0/24")}},
					hit: func(d document) bool { return strings.HasPrefix(d.ip, "192.0.2.") }},
				{name: "数组只留选中的值", by: "tags", groups: tags, conditions: metadata.AllConditions{{eq("tags", "x")}}, only: []string{"x"},
					hit: func(d document) bool { return slices.Contains(d.tags, "x") }},
				{name: "数组在每个分支各选一个值", by: "tags", groups: tags, conditions: metadata.AllConditions{{eq("tags", "x")}, {eq("tags", "z"), eq("level", "error")}}, only: []string{"x", "z"},
					hit: func(d document) bool {
						return slices.Contains(d.tags, "x") || (slices.Contains(d.tags, "z") && d.level == "error")
					}},
				{name: "数组由查询串选值", by: "tags", groups: tags, query: `tags:x AND level:error`, only: []string{"x"},
					hit: func(d document) bool { return slices.Contains(d.tags, "x") && d.level == "error" }},
				{name: "数组在条件和查询串各选一个值", by: "tags", groups: tags, conditions: metadata.AllConditions{{eq("tags", "x")}, {eq("level", "info")}}, query: `tags:y`, only: []string{"x", "y"},
					hit: func(d document) bool {
						return (slices.Contains(d.tags, "x") || d.level == "info") && slices.Contains(d.tags, "y")
					}},
				{name: "数组在查询串里还选了通配", by: "tags", groups: tags, conditions: metadata.AllConditions{{eq("tags", "y")}}, query: `tags:(x OR z*)`,
					hit: func(d document) bool {
						return slices.Contains(d.tags, "y") && (slices.Contains(d.tags, "x") || slices.Contains(d.tags, "z"))
					}},
				{name: "数组在另一个分支不限制", by: "tags", groups: tags, conditions: metadata.AllConditions{{eq("tags", "x")}, {eq("level", "info")}},
					hit: func(d document) bool { return slices.Contains(d.tags, "x") || d.level == "info" }},
			} {
				t.Run(tc.name, func(t *testing.T) {
					want := map[string]float64{}
					for _, document := range documents {
						if !tc.hit(document) {
							continue
						}
						for _, group := range tc.groups(document) {
							if len(tc.only) == 0 || slices.Contains(tc.only, group) {
								want[group]++
							}
						}
					}
					ctx := metadata.InitHashID(ctx)
					metadata.GetQueryParams(ctx).SetTime(start, start, end, time.Minute, function.Millisecond, "UTC")
					series := instance.QuerySeriesSet(ctx, &metadata.Query{
						DB: index, DBs: []string{index}, Field: "value", AllConditions: tc.conditions, QueryString: tc.query,
						TimeField:  metadata.TimeField{Name: "time", Type: Date, Unit: function.Millisecond},
						Aggregates: metadata.Aggregates{{Name: Sum, Dimensions: []string{tc.by}, Window: time.Minute, TimeZone: "UTC"}},
					}, start, end)
					got := map[string]float64{}
					for series.Next() {
						points := series.At().Iterator(nil)
						for points.Next() != 0 {
							_, value := points.At()
							got[strings.TrimSpace(series.At().Labels().Get(tc.by))] += value
						}
					}
					require.NoError(t, series.Err())
					require.Equal(t, want, got)
				})
			}
		})
	}
}
