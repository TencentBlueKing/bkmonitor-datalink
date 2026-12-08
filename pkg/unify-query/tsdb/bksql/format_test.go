// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package bksql_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/prometheus/prompb"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/log"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/metadata"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/mock"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/tsdb/bksql"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/tsdb/bksql/sql_expr"
)

func TestQueryFactory_SearchAfterValues(t *testing.T) {
	query := &metadata.Query{
		Field: "gseIndex",
		Orders: metadata.Orders{
			{Name: sql_expr.FieldTime, Ast: false},
			{Name: "level", Ast: false},
			{Name: sql_expr.FieldValue, Ast: true},
		},
	}
	factory := bksql.NewQueryFactory(metadata.InitHashID(context.Background()), query)

	values, err := factory.SearchAfterValues(map[string]any{
		sql_expr.TimeStamp: json.Number("1745234704000"),
		"level":            "info",
		sql_expr.Value:     json.Number("4281730"),
	})
	assert.NoError(t, err)
	assert.Equal(t, []any{json.Number("1745234704000"), "info", json.Number("4281730")}, values)

	values, err = factory.SearchAfterValues(map[string]any{
		sql_expr.TimeStamp: json.Number("1745234704000"),
		"level":            nil,
		sql_expr.Value:     json.Number("4281730"),
	})
	assert.NoError(t, err)
	assert.Equal(t, []any{json.Number("1745234704000"), nil, json.Number("4281730")}, values)

	_, err = factory.SearchAfterValues(map[string]any{
		sql_expr.TimeStamp: json.Number("1745234704000"),
		"level":            "info",
	})
	assert.EqualError(t, err, "search_after order field _value is missing from query result")
}

func TestQueryFactory_SearchAfterRejectsFrom(t *testing.T) {
	query := &metadata.Query{
		From:          1,
		IsSearchAfter: true,
		Orders: metadata.Orders{
			{Name: "dtEventTimeStamp", Ast: false},
		},
	}

	_, err := bksql.NewQueryFactory(metadata.InitHashID(context.Background()), query).SQL()
	assert.EqualError(t, err, "from cannot be combined with is_search_after")
}

func TestNewSqlFactory(t *testing.T) {
	start := time.Unix(1741795260, 0)
	end := time.Unix(1741796260, 0)

	for name, c := range map[string]struct {
		query     *metadata.Query
		expected  string
		fieldsMap metadata.FieldsMap

		start time.Time
		end   time.Time
	}{
		"doris sum-count_over_time-with-promql-1": {
			query: &metadata.Query{
				DB:          "5000140_bklog_container_log_demo_analysis",
				Measurement: "doris",
				Field:       "gseIndex",
				Aggregates: metadata.Aggregates{
					{
						Name: "count",
						Dimensions: []string{
							"level",
						},
						Window: time.Minute,
					},
				},
				AllConditions: metadata.AllConditions{
					{
						{
							DimensionName: "gseIndex",
							Operator:      metadata.ConditionGt,
							Value:         []string{"0"},
						},
						{
							DimensionName: "level",
							Operator:      metadata.ConditionEqual,
							Value:         []string{"ERROR"},
						},
					},
				},
				From: 0,
				Size: 0,
				Orders: metadata.Orders{
					{
						Name: "level",
						Ast:  true,
					},
				},
			},
			expected: "SELECT `level`, COUNT(`gseIndex`) AS `_value_`, ((CAST((FLOOR(__shard_key__ / 1000) + 0) / 1 AS INT) * 1 - 0) * 60 * 1000) AS `_timestamp_` FROM `5000140_bklog_container_log_demo_analysis`.doris WHERE `dtEventTimeStamp` >= 1741795260000 AND `dtEventTimeStamp` <= 1741796260000 AND `dtEventTime` >= '2025-03-13 00:01:00' AND `dtEventTime` <= '2025-03-13 00:17:41' AND `thedate` = '20250313' AND `gseIndex` > 0 AND `level` = 'ERROR' GROUP BY `level`, _timestamp_ ORDER BY `level` ASC",
		},
		"doris sum-count_over_time-with-promql-seconds": {
			query: &metadata.Query{
				DB:          "5000140_bklog_container_log_demo_analysis",
				Measurement: "doris",
				Field:       "gseIndex",
				Aggregates: metadata.Aggregates{
					{
						Name: "count",
						Dimensions: []string{
							"level",
						},
						Window: time.Minute + time.Second*15,
					},
				},
				AllConditions: metadata.AllConditions{
					{
						{
							DimensionName: "gseIndex",
							Operator:      metadata.ConditionGt,
							Value:         []string{"0"},
						},
						{
							DimensionName: "level",
							Operator:      metadata.ConditionEqual,
							Value:         []string{"ERROR"},
						},
					},
				},
				From: 0,
				Size: 0,
				Orders: metadata.Orders{
					{
						Name: "level",
						Ast:  true,
					},
				},
			},
			expected: "SELECT `level`, COUNT(`gseIndex`) AS `_value_`, (CAST((FLOOR(dtEventTimeStamp + 0) / 75000) AS INT) * 75000 - 0) AS `_timestamp_` FROM `5000140_bklog_container_log_demo_analysis`.doris WHERE `dtEventTimeStamp` >= 1741795260000 AND `dtEventTimeStamp` <= 1741796260000 AND `dtEventTime` >= '2025-03-13 00:01:00' AND `dtEventTime` <= '2025-03-13 00:17:41' AND `thedate` = '20250313' AND `gseIndex` > 0 AND `level` = 'ERROR' GROUP BY `level`, _timestamp_ ORDER BY `level` ASC",
		},
		"doris sum-with-promql-1": {
			query: &metadata.Query{
				DB:          "100133_ieod_logsearch4_errorlog_p",
				Measurement: "doris",
				Field:       "gseIndex",
				Aggregates: metadata.Aggregates{
					{
						Name: "sum",
						Dimensions: []string{
							"ip",
						},
					},
				},
				AllConditions: metadata.AllConditions{
					{
						{
							DimensionName: "gseIndex",
							Operator:      metadata.ConditionGt,
							Value:         []string{"0"},
						},
					},
				},
				From:   0,
				Size:   10,
				Orders: nil,
			},
			expected: "SELECT `ip`, SUM(`gseIndex`) AS `_value_` FROM `100133_ieod_logsearch4_errorlog_p`.doris WHERE `dtEventTimeStamp` >= 1741795260000 AND `dtEventTimeStamp` <= 1741796260000 AND `dtEventTime` >= '2025-03-13 00:01:00' AND `dtEventTime` <= '2025-03-13 00:17:41' AND `thedate` = '20250313' AND `gseIndex` > 0 GROUP BY `ip` LIMIT 10",
		},
		"doris count-with-count-promql-1": {
			query: &metadata.Query{
				DB:          "100133_ieod_logsearch4_errorlog_p",
				Measurement: "doris",
				Field:       "gseIndex",
				Aggregates: metadata.Aggregates{
					{
						Name: "count",
						Dimensions: []string{
							"ip",
						},
						Window: time.Minute,
					},
				},
			},
			expected: "SELECT `ip`, COUNT(`gseIndex`) AS `_value_`, ((CAST((FLOOR(__shard_key__ / 1000) + 0) / 1 AS INT) * 1 - 0) * 60 * 1000) AS `_timestamp_` FROM `100133_ieod_logsearch4_errorlog_p`.doris WHERE `dtEventTimeStamp` >= 1741795260000 AND `dtEventTimeStamp` <= 1741796260000 AND `dtEventTime` >= '2025-03-13 00:01:00' AND `dtEventTime` <= '2025-03-13 00:17:41' AND `thedate` = '20250313' GROUP BY `ip`, _timestamp_",
		},
		"doris count-with-count-promql-2": {
			// 2024-12-07 21:36:40	UTC
			// 2024-12-08 05:36:40  Asia/Shanghai
			start: time.Unix(1733607400, 0),
			// 2024-12-11 17:49:35 	UTC
			// 2024-12-12 01:49:35  Asia/Shanghai
			end: time.Unix(1733939375, 0),
			query: &metadata.Query{
				DB:          "100133_ieod_logsearch4_errorlog_p",
				Measurement: "doris",
				Field:       "gseIndex",
				Aggregates: metadata.Aggregates{
					{
						Name: "count",
						Dimensions: []string{
							"ip",
						},
						Window: time.Minute,
					},
				},
				AllConditions: metadata.AllConditions{
					[]metadata.ConditionField{
						{
							DimensionName: "gseIndex",
							Value:         []string{"0"},
							Operator:      metadata.ConditionGt,
						},
					},
				},
			},
			expected: "SELECT `ip`, COUNT(`gseIndex`) AS `_value_`, ((CAST((FLOOR(__shard_key__ / 1000) + 0) / 1 AS INT) * 1 - 0) * 60 * 1000) AS `_timestamp_` FROM `100133_ieod_logsearch4_errorlog_p`.doris WHERE `dtEventTimeStamp` >= 1733607400000 AND `dtEventTimeStamp` <= 1733939375000 AND `dtEventTime` >= '2024-12-08 05:36:40' AND `dtEventTime` <= '2024-12-12 01:49:36' AND `thedate` >= '20241208' AND `thedate` <= '20241212' AND `gseIndex` > 0 GROUP BY `ip`, _timestamp_",
		},
		"doris count by day with UTC": {
			// 2025-03-14 15:05:45  Asia/Shanghai
			start: time.UnixMilli(1741935945000),
			// 2025-03-20 15:35:46 Asia/Shanghai
			end: time.UnixMilli(1742456145000),
			query: &metadata.Query{
				DB:          "5000140_bklog_container_log_demo_analysis",
				Measurement: "doris",
				Field:       "__ext.container_id",
				Aggregates: metadata.Aggregates{
					{
						Name:   "count",
						Window: time.Hour * 24,
					},
				},
			},
			expected: "SELECT COUNT(CAST(__ext['container_id'] AS STRING)) AS `_value_`, ((CAST((FLOOR(__shard_key__ / 1000) + 0) / 1440 AS INT) * 1440 - 0) * 60 * 1000) AS `_timestamp_` FROM `5000140_bklog_container_log_demo_analysis`.doris WHERE `dtEventTimeStamp` >= 1741935945000 AND `dtEventTimeStamp` <= 1742456145000 AND `dtEventTime` >= '2025-03-14 15:05:45' AND `dtEventTime` <= '2025-03-20 15:35:46' AND `thedate` >= '20250314' AND `thedate` <= '20250320' GROUP BY _timestamp_",
		},
		"doris count by day with Asia/Shanghai": {
			// 2025-03-14 15:05:45  Asia/Shanghai
			start: time.UnixMilli(1741935945000),
			// 2025-03-20 15:35:46 Asia/Shanghai
			end: time.UnixMilli(1742456145000),
			query: &metadata.Query{
				DB:          "5000140_bklog_container_log_demo_analysis",
				Measurement: "doris",
				Field:       "__ext.container_id",
				Aggregates: metadata.Aggregates{
					{
						Name:           "count",
						Window:         time.Hour * 24,
						TimeZone:       "Asia/Shanghai",
						TimeZoneOffset: (time.Hour * -8).Milliseconds(),
					},
				},
			},
			expected: "SELECT COUNT(CAST(__ext['container_id'] AS STRING)) AS `_value_`, ((CAST((FLOOR(__shard_key__ / 1000) + 480) / 1440 AS INT) * 1440 - 480) * 60 * 1000) AS `_timestamp_` FROM `5000140_bklog_container_log_demo_analysis`.doris WHERE `dtEventTimeStamp` >= 1741935945000 AND `dtEventTimeStamp` <= 1742456145000 AND `dtEventTime` >= '2025-03-14 15:05:45' AND `dtEventTime` <= '2025-03-20 15:35:46' AND `thedate` >= '20250314' AND `thedate` <= '20250320' GROUP BY _timestamp_",
		},
		"doris count by dimension with object": {
			// 2025-03-14 15:05:45  Asia/Shanghai
			start: time.UnixMilli(1741935945000),
			// 2025-03-20 15:35:46 Asia/Shanghai
			end: time.UnixMilli(1742456145000),
			query: &metadata.Query{
				DB:          "5000140_bklog_container_log_demo_analysis",
				Measurement: "doris",
				Field:       "__ext.container_id",
				Aggregates: metadata.Aggregates{
					{
						Name:       "count",
						Window:     time.Hour * 24,
						Dimensions: []string{"__ext.container_id"},
					},
				},
			},
			expected: "SELECT CAST(__ext['container_id'] AS STRING) AS `__ext__bk_46__container_id`, COUNT(CAST(__ext['container_id'] AS STRING)) AS `_value_`, ((CAST((FLOOR(__shard_key__ / 1000) + 0) / 1440 AS INT) * 1440 - 0) * 60 * 1000) AS `_timestamp_` FROM `5000140_bklog_container_log_demo_analysis`.doris WHERE `dtEventTimeStamp` >= 1741935945000 AND `dtEventTimeStamp` <= 1742456145000 AND `dtEventTime` >= '2025-03-14 15:05:45' AND `dtEventTime` <= '2025-03-20 15:35:46' AND `thedate` >= '20250314' AND `thedate` <= '20250320' GROUP BY __ext__bk_46__container_id, _timestamp_",
		},
		"Doris 原始查询携带字段别名时不应生成 NULL 投影和排序": {
			start: time.Unix(1784108029, 336*int64(time.Millisecond)),
			end:   time.Unix(1784108929, 336*int64(time.Millisecond)),
			query: &metadata.Query{
				DB:          "2_bklog_2_p8oibru8se2clq50",
				Measurement: sql_expr.Doris,
				Field:       "dtEventTimeStamp",
				FieldAlias: metadata.FieldAlias{
					"dtEventTimeStamp": "dtEventTimeStampNanos",
				},
				Size: 10000,
				Orders: metadata.Orders{
					{
						Name: "dtEventTimeStamp",
						Ast:  false,
					},
				},
			},
			expected: "SELECT *, `dtEventTimeStamp` AS `_timestamp_` FROM `2_bklog_2_p8oibru8se2clq50`.doris WHERE `dtEventTimeStamp` >= 1784108029336 AND `dtEventTimeStamp` <= 1784108929336 AND `dtEventTime` >= '2026-07-15 17:33:49' AND `dtEventTime` <= '2026-07-15 17:48:50' AND `thedate` = '20260715' ORDER BY `dtEventTimeStamp` DESC LIMIT 10000",
		},
		"Doris 原始查询未投影 _value_ 时应跳过 _value 排序": {
			start: time.Unix(1784108029, 336*int64(time.Millisecond)),
			end:   time.Unix(1784108929, 336*int64(time.Millisecond)),
			query: &metadata.Query{
				DB:          "2_bklog_2_p8oibru8se2clq50",
				Measurement: sql_expr.Doris,
				Field:       "dtEventTimeStamp",
				FieldAlias: metadata.FieldAlias{
					"dtEventTimeStamp": "dtEventTimeStampNanos",
				},
				Size: 10000,
				Orders: metadata.Orders{
					{
						Name: sql_expr.FieldValue,
						Ast:  false,
					},
				},
			},
			expected: "SELECT *, `dtEventTimeStamp` AS `_timestamp_` FROM `2_bklog_2_p8oibru8se2clq50`.doris WHERE `dtEventTimeStamp` >= 1784108029336 AND `dtEventTimeStamp` <= 1784108929336 AND `dtEventTime` >= '2026-07-15 17:33:49' AND `dtEventTime` <= '2026-07-15 17:48:50' AND `thedate` = '20260715' LIMIT 10000",
		},
		"Doris 原始查询缺失非时间字段别名时应跳过排序": {
			start: time.Unix(1784108029, 336*int64(time.Millisecond)),
			end:   time.Unix(1784108929, 336*int64(time.Millisecond)),
			query: &metadata.Query{
				DB:          "2_bklog_2_p8oibru8se2clq50",
				Measurement: sql_expr.Doris,
				Field:       "dtEventTimeStamp",
				FieldAlias: metadata.FieldAlias{
					"pod_namespace": "__ext.pod.namespace",
				},
				Size: 10000,
				Orders: metadata.Orders{
					{
						Name: "pod_namespace",
						Ast:  false,
					},
				},
			},
			expected: "SELECT *, `dtEventTimeStamp` AS `_value_`, `dtEventTimeStamp` AS `_timestamp_` FROM `2_bklog_2_p8oibru8se2clq50`.doris WHERE `dtEventTimeStamp` >= 1784108029336 AND `dtEventTimeStamp` <= 1784108929336 AND `dtEventTime` >= '2026-07-15 17:33:49' AND `dtEventTime` <= '2026-07-15 17:48:50' AND `thedate` = '20260715' LIMIT 10000",
		},
		"Doris search_after 缺少唯一键时使用旧日志组合游标": {
			query: &metadata.Query{
				DB:            "legacy_doris_log",
				Measurement:   sql_expr.Doris,
				Field:         "dtEventTimeStamp",
				Source:        []string{"log"},
				Size:          10,
				IsSearchAfter: true,
				Orders: metadata.Orders{
					{Name: "dtEventTimeStamp", Ast: false},
				},
			},
			fieldsMap: metadata.FieldsMap{
				"dtEventTimeStamp": {FieldType: sql_expr.DorisTypeBigInt},
				"gseIndex":         {FieldType: sql_expr.DorisTypeInt},
				"iterationIndex":   {FieldType: sql_expr.DorisTypeInt},
				"log":              {FieldType: sql_expr.DorisTypeText},
			},
			expected: "SELECT `log`, `dtEventTimeStamp` AS `_value_`, `dtEventTimeStamp` AS `_timestamp_`, `dtEventTimeStamp` AS `__search_after_0`, `gseIndex` AS `__search_after_1`, `iterationIndex` AS `__search_after_2` FROM `legacy_doris_log`.doris WHERE `dtEventTimeStamp` >= 1741795260000 AND `dtEventTimeStamp` <= 1741796260000 AND `dtEventTime` >= '2025-03-13 00:01:00' AND `dtEventTime` <= '2025-03-13 00:17:41' AND `thedate` = '20250313' ORDER BY `dtEventTimeStamp` DESC, `gseIndex` DESC, `iterationIndex` DESC LIMIT 10",
		},
		"Doris search_after 缺少组合字段时降级 offset": {
			query: &metadata.Query{
				DB:            "legacy_doris_log",
				Measurement:   sql_expr.Doris,
				Field:         "dtEventTimeStamp",
				Source:        []string{"log"},
				From:          7,
				Size:          10,
				IsSearchAfter: true,
				Orders: metadata.Orders{
					{Name: "dtEventTimeStamp", Ast: false},
				},
			},
			fieldsMap: metadata.FieldsMap{
				"dtEventTimeStamp": {FieldType: sql_expr.DorisTypeBigInt},
				"log":              {FieldType: sql_expr.DorisTypeText},
			},
			expected: "SELECT `log`, `dtEventTimeStamp` AS `_value_`, `dtEventTimeStamp` AS `_timestamp_` FROM `legacy_doris_log`.doris WHERE `dtEventTimeStamp` >= 1741795260000 AND `dtEventTimeStamp` <= 1741796260000 AND `dtEventTime` >= '2025-03-13 00:01:00' AND `dtEventTime` <= '2025-03-13 00:17:41' AND `thedate` = '20250313' ORDER BY `dtEventTimeStamp` DESC LIMIT 10 OFFSET 7",
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := metadata.InitHashID(context.Background())
			if c.start.Unix() <= 0 {
				c.start = start
			}
			if c.end.Unix() <= 0 {
				c.end = end
			}

			log.Infof(ctx, "start: %s, end: %s", c.start, c.end)
			fieldsMap := c.fieldsMap
			if fieldsMap == nil {
				fieldsMap = metadata.FieldsMap{
					"level": {
						FieldType: sql_expr.DorisTypeString,
					},
					"ip": {
						FieldType: sql_expr.DorisTypeString,
					},
					"__ext.container_id": {
						FieldType: sql_expr.DorisTypeString,
					},
					"gseIndex": {
						FieldType: sql_expr.DorisTypeInt,
					},
				}
			}

			fact := bksql.NewQueryFactory(ctx, c.query).
				WithRangeTime(c.start, c.end).
				WithFieldsMap(fieldsMap).
				WithKeepColumns(c.query.Source)
			sql, err := fact.SQL()
			assert.Nil(t, err)
			assert.Equal(t, c.expected, sql)
		})
	}
}

// TestNewQueryFactory_BkSql_TSpider_UserSQL 单段 table_id（Measurement 空）走用户 SQL 时，应选用 TSpider 表达式并完成 ParserSQL，表名仍为 `db` 无 .suffix。
//
// 子测试 without_fields_map：仅调用 NewQueryFactory（未 WithFieldsMap）时，DorisSQLExpr.dimTransform 对「表结构中未知」的列会改写为 NULL，
// golden 中大量 NULL AS … 是这一单元路径的预期，不等于线上 Instance.InitQueryFactory 在注入 FieldsMap 后的行为。
// 子测试 with_fields_map：模拟 InitQueryFactory 已注入 SHOW CREATE 得到的字段映射时，业务列应为反引号标识符，而非因缺映射而产生的 NULL AS。
// wantSQL 为完整 golden（start=1741795260,end=1741796260 时 BuildWhere 追加的区间固定）；解析器改写子句时同步更新本期望值。
func TestNewQueryFactory_BkSql_TSpider_UserSQL(t *testing.T) {
	ctx := metadata.InitHashID(context.Background())
	start := time.Unix(1741795260, 0)
	end := time.Unix(1741796260, 0)

	const whereTime = "(`dtEventTimeStamp` >= 1741795260000 AND `dtEventTimeStamp` < 1741796260000 AND `dtEventTime` >= '2025-03-13 00:01:00' AND `dtEventTime` <= '2025-03-13 00:17:41' AND `thedate` = '20250313')"

	t.Run("without_fields_map", func(t *testing.T) {
		tests := []struct {
			name    string
			db      string
			dbs     []string
			field   string
			userSQL string
			size    int
			wantSQL string
			// wantErr: the visitor does not model this construct, so the query is rejected instead of rewritten
			wantErr string
		}{
			{
				name:    "basic_dtEventTimeStamp_limit10",
				db:      "132_lol_new_login_queue_login_1min",
				field:   "login_rate",
				userSQL: "SELECT dtEventTimeStamp FROM tbl WHERE dtEventTimeStamp > 0 LIMIT 10",
				wantSQL: "SELECT NULL AS dtEventTimeStamp FROM `132_lol_new_login_queue_login_1min` WHERE (NULL > 0) AND (" + whereTime + ") LIMIT 10",
			},
			{
				name:    "count_star_alias",
				db:      "132_lol_new_login_queue_login_1min",
				field:   "login_rate",
				userSQL: "SELECT COUNT(*) AS cnt FROM tbl WHERE id > 0",
				wantSQL: "SELECT COUNT(*) AS cnt FROM `132_lol_new_login_queue_login_1min` WHERE (NULL > 0) AND (" + whereTime + ") LIMIT 100",
			},
			{
				name:    "select_with_explicit_limit",
				db:      "132_lol_new_login_queue_login_1min",
				field:   "login_rate",
				userSQL: "SELECT serverIp FROM tbl WHERE 1 = 1 LIMIT 5",
				wantSQL: "SELECT NULL AS serverIp FROM `132_lol_new_login_queue_login_1min` WHERE (1 = 1) AND (" + whereTime + ") LIMIT 5",
			},
			{
				name:    "different_table_id_db",
				db:      "5000140_bklog_demo",
				field:   "cnt",
				userSQL: "SELECT dtEventTimeStamp FROM tbl WHERE 1 = 1 LIMIT 3",
				wantSQL: "SELECT NULL AS dtEventTimeStamp FROM `5000140_bklog_demo` WHERE (1 = 1) AND (" + whereTime + ") LIMIT 3",
			},
			{
				name:    "multi_db_union_combined",
				db:      "unused_when_dbs_set",
				dbs:     []string{"db_a", "db_b"},
				field:   "login_rate",
				userSQL: "SELECT 1 FROM tbl",
				wantSQL: "SELECT 1 FROM (SELECT 1 FROM `db_b` WHERE " + whereTime + " UNION ALL SELECT 1 FROM `db_a` WHERE " + whereTime + ") AS combined_data LIMIT 100",
			},
			{
				name:    "multi_db_select_all_allowed",
				db:      "unused_when_dbs_set",
				dbs:     []string{"db_a", "db_b"},
				field:   "login_rate",
				userSQL: "SELECT * FROM tbl",
				wantSQL: "SELECT * FROM (SELECT * FROM `db_b` WHERE " + whereTime + " UNION ALL SELECT * FROM `db_a` WHERE " + whereTime + ") AS combined_data LIMIT 100",
			},
			{
				name:    "parenthesized_or_and_is_not_null_limit_offset",
				db:      "132_lol_new_login_queue_login_1min",
				field:   "login_rate",
				userSQL: "SELECT a, b FROM tbl WHERE (dim1 = 'x' OR dim2 > 1) AND dim3 IS NOT NULL ORDER BY a DESC, b ASC LIMIT 20 OFFSET 2",
				wantSQL: "SELECT NULL AS a, NULL AS b FROM `132_lol_new_login_queue_login_1min` WHERE (( NULL = 'x' OR NULL > 1 ) AND NULL IS NOT NULL) AND (" + whereTime + ") LIMIT 20 OFFSET 2",
			},
			{
				name:    "match_phrase_count_order_by",
				db:      "132_lol_new_login_queue_login_1min",
				field:   "login_rate",
				userSQL: "SELECT serverIp, COUNT(*) AS c FROM tbl WHERE log MATCH_PHRASE 'Error' GROUP BY serverIp ORDER BY c DESC LIMIT 30",
				wantSQL: "SELECT NULL AS serverIp, COUNT(*) AS c FROM `132_lol_new_login_queue_login_1min` WHERE (NULL MATCH_PHRASE 'Error') AND (" + whereTime + ") ORDER BY `c` DESC LIMIT 30",
			},
			{
				name:    "case_when_in_select",
				db:      "132_lol_new_login_queue_login_1min",
				field:   "login_rate",
				userSQL: "SELECT CASE WHEN level = 'error' THEN 1 ELSE 0 END AS err_flag, dtEventTimeStamp FROM tbl WHERE 1=1",
				wantSQL: "SELECT CASE WHEN NULL = 'error' THEN 1 ELSE 0 END AS err_flag, NULL AS dtEventTimeStamp FROM `132_lol_new_login_queue_login_1min` WHERE (1 = 1) AND (" + whereTime + ") LIMIT 100",
			},
			{
				name:    "inner_join_qualifiers",
				db:      "132_lol_new_login_queue_login_1min",
				field:   "login_rate",
				userSQL: "SELECT t1.a FROM tbl t1 INNER JOIN tbl t2 ON t1.id = t2.parent_id WHERE t1.x > 0",
				wantErr: "unsupported Doris SQL: JOIN in FROM clause",
			},
			{
				name:    "in_list_count_order_by",
				db:      "132_lol_new_login_queue_login_1min",
				field:   "login_rate",
				userSQL: "SELECT city, COUNT(*) AS c FROM tbl WHERE status IN ('ok', 'fail') GROUP BY city HAVING c > 10 ORDER BY c DESC LIMIT 50",
				wantSQL: "SELECT NULL AS city, COUNT(*) AS c FROM `132_lol_new_login_queue_login_1min` WHERE (NULL IN ('ok', 'fail')) AND (" + whereTime + ") HAVING `c` > 10 ORDER BY `c` DESC LIMIT 50",
			},
			{
				name:    "subquery_preserved_outer_where",
				db:      "132_lol_new_login_queue_login_1min",
				field:   "login_rate",
				userSQL: "SELECT * FROM (SELECT id, cnt FROM tbl WHERE cnt > 0) AS sub WHERE id < 100",
				wantSQL: "SELECT * FROM (SELECT NULL AS id, NULL AS cnt FROM `132_lol_new_login_queue_login_1min` WHERE (NULL > 0) AND (" + whereTime + ")) sub WHERE NULL < 100 LIMIT 100",
			},
			{
				name:    "json_extract_split_part_match_all",
				db:      "132_lol_new_login_queue_login_1min",
				field:   "login_rate",
				userSQL: "SELECT JSON_EXTRACT_STRING(__ext, '$.pod') AS pod, split_part(log, '|', 2) AS seg FROM tbl WHERE log MATCH_ALL 'timeout' LIMIT 99",
				wantSQL: "SELECT JSON_EXTRACT_STRING(NULL, '$.pod') AS pod, split_part(NULL, '|', 2) AS seg FROM `132_lol_new_login_queue_login_1min` WHERE (NULL MATCH_ALL 'timeout') AND (" + whereTime + ") LIMIT 99",
			},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				q := &metadata.Query{
					StorageType: metadata.BkSqlStorageType,
					DB:          tt.db,
					DBs:         tt.dbs,
					Measurement: "",
					Field:       tt.field,
					SQL:         tt.userSQL,
					Size:        tt.size,
				}
				got, err := bksql.NewQueryFactory(ctx, q).WithRangeTime(start, end).SQL()
				if tt.wantErr != "" {
					require.ErrorContains(t, err, tt.wantErr)
					return
				}
				require.NoError(t, err)
				require.NotEmpty(t, got)
				assert.Equal(t, tt.wantSQL, got)
				assert.NotContains(t, got, ".tspider")
			})
		}
	})

	t.Run("with_fields_map", func(t *testing.T) {
		fieldsMap := metadata.FieldsMap{
			"dtEventTimeStamp": {FieldType: sql_expr.DorisTypeBigInt},
			"serverIp":         {FieldType: sql_expr.DorisTypeString},
		}
		withMapTests := []struct {
			name    string
			userSQL string
			wantSQL string
		}{
			{
				name:    "dtEventTimeStamp_resolved",
				userSQL: "SELECT dtEventTimeStamp FROM tbl WHERE dtEventTimeStamp > 0 LIMIT 10",
				wantSQL: "SELECT `dtEventTimeStamp` FROM `132_lol_new_login_queue_login_1min` WHERE (`dtEventTimeStamp` > 0) AND (" + whereTime + ") LIMIT 10",
			},
			{
				name:    "serverIp_resolved",
				userSQL: "SELECT serverIp FROM tbl WHERE 1 = 1 LIMIT 5",
				wantSQL: "SELECT `serverIp` FROM `132_lol_new_login_queue_login_1min` WHERE (1 = 1) AND (" + whereTime + ") LIMIT 5",
			},
		}
		for _, tt := range withMapTests {
			t.Run(tt.name, func(t *testing.T) {
				q := &metadata.Query{
					StorageType: metadata.BkSqlStorageType,
					DB:          "132_lol_new_login_queue_login_1min",
					Measurement: "",
					Field:       "login_rate",
					SQL:         tt.userSQL,
				}
				got, err := bksql.NewQueryFactory(ctx, q).WithRangeTime(start, end).WithFieldsMap(fieldsMap).SQL()
				require.NoError(t, err)
				require.NotEmpty(t, got)
				assert.Equal(t, tt.wantSQL, got)
			})
		}
	})
}

func TestWindowWithTimezone(t *testing.T) {
	mock.Init()

	testCases := []struct {
		name     string
		start    time.Time
		timezone string
		window   time.Duration

		expected time.Time
	}{
		{
			name:     "test window 1m - 1",
			start:    time.UnixMilli(1742267704000),
			timezone: "Asia/Shanghai",
			window:   time.Minute,

			expected: time.UnixMilli(1742267700000),
		},
		{
			name:   "test window 1d +8 - 1",
			start:  time.UnixMilli(1742267704000),
			window: time.Hour * 24,

			expected: time.UnixMilli(1742256000000),
		},
		{
			name:     "test window 1d +6 - 1",
			start:    time.UnixMilli(1742267704000),
			timezone: "Asia/Urumqi",
			window:   time.Hour * 24,

			expected: time.UnixMilli(1742234400000),
		},
		{
			name:     "test window 1d -6 - 1",
			start:    time.UnixMilli(1742267704000),
			timezone: "America/Guatemala",
			window:   time.Hour * 24,

			expected: time.UnixMilli(1742191200000),
		},
		{
			name:     "test window 1d +8 - 1",
			start:    time.UnixMilli(1742267704000),
			timezone: "Asia/Shanghai",
			window:   time.Hour * 24,

			expected: time.UnixMilli(1742227200000),
		},
		{
			name:     "test window 1d +8 - 2",
			start:    time.UnixMilli(1741885200000),
			timezone: "Asia/Shanghai",
			window:   time.Hour * 24,

			expected: time.UnixMilli(1741881600000),
		},
		{
			name:     "test window 26h +8 - 1",
			start:    time.UnixMilli(1742267704000),
			timezone: "Asia/Shanghai",
			window:   time.Hour*24 + time.Hour*2,

			expected: time.UnixMilli(1742176800000),
		},
		{
			name:     "test window 3d +8 - 1",
			start:    time.UnixMilli(1742267704000),
			timezone: "Asia/Shanghai",
			window:   time.Hour * 24 * 3,

			expected: time.UnixMilli(1742054400000),
		},
		{
			name:     "test window 1m +8 - 2",
			start:    time.UnixMilli(1742266099000),
			timezone: "Asia/Shanghai",
			window:   time.Minute,

			expected: time.UnixMilli(1742266080000),
		},
		{
			name:     "test window 6h +8 - 2",
			start:    time.UnixMilli(1742266099000), // 2025-03-18 10:48:19 +0800
			timezone: "Asia/Shanghai",
			window:   time.Hour * 6,

			expected: time.UnixMilli(1742256000000), // 2025-03-18 08:00:00 +0800 CST
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			cTime := tc.start.UnixMilli()
			window := tc.window.Milliseconds()

			var offset int64
			var loc *time.Location
			var err error

			if tc.timezone != "" {
				loc, err = time.LoadLocation(tc.timezone)
				if err != nil {
					t.Fatalf("Failed to load timezone %s: %v", tc.timezone, err)
				}
			} else {
				loc = time.UTC
			}

			if window%(time.Hour*24).Milliseconds() == 0 {
				_, z := time.Now().In(loc).Zone()
				offset = int64(z) * 1000
			}

			nTime1 := (cTime + offset) - (cTime+offset)%window - offset
			nTime2 := (cTime+offset)/window*window - offset

			milliUnixToString := func(milliUnix int64) string {
				return time.UnixMilli(milliUnix).In(loc).String()
			}

			log.Debugf(context.TODO(), "window: %d, nTime: %s, nTime1: %s nTime2: %s", window/1000, milliUnixToString(cTime), milliUnixToString(nTime1), milliUnixToString(nTime2))
			log.Debugf(context.TODO(), "nTime1: (%d + %d) - (%d + %d) %% %d - %d", cTime, offset, cTime, offset, window, offset)
			log.Debugf(context.TODO(), "nTime2: (%d + %d) / %d * %d - %d", cTime, offset, window, window, offset)

			assert.Equal(t, nTime1, nTime2)
			assert.Equal(t, tc.expected.UnixMilli(), nTime1)
		})
	}
}

// TestTimeZone 时区聚合测试
func TestTimeZone(t *testing.T) {
	timezones := []string{
		"Asia/Shanghai",
		"UTC",
	}

	var s strings.Builder

	for _, tz := range timezones {
		s.WriteString(tz + "\n")
		loc, _ := time.LoadLocation(tz)
		_, z := time.Now().In(loc).Zone()
		offset := int64(z) * 1000
		window := (time.Hour * 24).Milliseconds()

		st := time.Date(2025, 3, 18, 0, 0, 0, 0, time.UTC)
		for i := 0; i < 50; i++ {
			// milli := (st.UnixMilli() + offset) - (st.UnixMilli()+offset)%window - offset
			milli := (st.UnixMilli())/window*window - offset
			ct := st.In(loc).String()
			ot := time.UnixMilli(milli).In(loc).String()

			s.WriteString(fmt.Sprintf("%s => %s => %s\n", st, ct, ot))

			st = st.Add(time.Hour)
		}
	}

	assert.Equal(t, s.String(), `Asia/Shanghai
2025-03-18 00:00:00 +0000 UTC => 2025-03-18 08:00:00 +0800 CST => 2025-03-18 00:00:00 +0800 CST
2025-03-18 01:00:00 +0000 UTC => 2025-03-18 09:00:00 +0800 CST => 2025-03-18 00:00:00 +0800 CST
2025-03-18 02:00:00 +0000 UTC => 2025-03-18 10:00:00 +0800 CST => 2025-03-18 00:00:00 +0800 CST
2025-03-18 03:00:00 +0000 UTC => 2025-03-18 11:00:00 +0800 CST => 2025-03-18 00:00:00 +0800 CST
2025-03-18 04:00:00 +0000 UTC => 2025-03-18 12:00:00 +0800 CST => 2025-03-18 00:00:00 +0800 CST
2025-03-18 05:00:00 +0000 UTC => 2025-03-18 13:00:00 +0800 CST => 2025-03-18 00:00:00 +0800 CST
2025-03-18 06:00:00 +0000 UTC => 2025-03-18 14:00:00 +0800 CST => 2025-03-18 00:00:00 +0800 CST
2025-03-18 07:00:00 +0000 UTC => 2025-03-18 15:00:00 +0800 CST => 2025-03-18 00:00:00 +0800 CST
2025-03-18 08:00:00 +0000 UTC => 2025-03-18 16:00:00 +0800 CST => 2025-03-18 00:00:00 +0800 CST
2025-03-18 09:00:00 +0000 UTC => 2025-03-18 17:00:00 +0800 CST => 2025-03-18 00:00:00 +0800 CST
2025-03-18 10:00:00 +0000 UTC => 2025-03-18 18:00:00 +0800 CST => 2025-03-18 00:00:00 +0800 CST
2025-03-18 11:00:00 +0000 UTC => 2025-03-18 19:00:00 +0800 CST => 2025-03-18 00:00:00 +0800 CST
2025-03-18 12:00:00 +0000 UTC => 2025-03-18 20:00:00 +0800 CST => 2025-03-18 00:00:00 +0800 CST
2025-03-18 13:00:00 +0000 UTC => 2025-03-18 21:00:00 +0800 CST => 2025-03-18 00:00:00 +0800 CST
2025-03-18 14:00:00 +0000 UTC => 2025-03-18 22:00:00 +0800 CST => 2025-03-18 00:00:00 +0800 CST
2025-03-18 15:00:00 +0000 UTC => 2025-03-18 23:00:00 +0800 CST => 2025-03-18 00:00:00 +0800 CST
2025-03-18 16:00:00 +0000 UTC => 2025-03-19 00:00:00 +0800 CST => 2025-03-18 00:00:00 +0800 CST
2025-03-18 17:00:00 +0000 UTC => 2025-03-19 01:00:00 +0800 CST => 2025-03-18 00:00:00 +0800 CST
2025-03-18 18:00:00 +0000 UTC => 2025-03-19 02:00:00 +0800 CST => 2025-03-18 00:00:00 +0800 CST
2025-03-18 19:00:00 +0000 UTC => 2025-03-19 03:00:00 +0800 CST => 2025-03-18 00:00:00 +0800 CST
2025-03-18 20:00:00 +0000 UTC => 2025-03-19 04:00:00 +0800 CST => 2025-03-18 00:00:00 +0800 CST
2025-03-18 21:00:00 +0000 UTC => 2025-03-19 05:00:00 +0800 CST => 2025-03-18 00:00:00 +0800 CST
2025-03-18 22:00:00 +0000 UTC => 2025-03-19 06:00:00 +0800 CST => 2025-03-18 00:00:00 +0800 CST
2025-03-18 23:00:00 +0000 UTC => 2025-03-19 07:00:00 +0800 CST => 2025-03-18 00:00:00 +0800 CST
2025-03-19 00:00:00 +0000 UTC => 2025-03-19 08:00:00 +0800 CST => 2025-03-19 00:00:00 +0800 CST
2025-03-19 01:00:00 +0000 UTC => 2025-03-19 09:00:00 +0800 CST => 2025-03-19 00:00:00 +0800 CST
2025-03-19 02:00:00 +0000 UTC => 2025-03-19 10:00:00 +0800 CST => 2025-03-19 00:00:00 +0800 CST
2025-03-19 03:00:00 +0000 UTC => 2025-03-19 11:00:00 +0800 CST => 2025-03-19 00:00:00 +0800 CST
2025-03-19 04:00:00 +0000 UTC => 2025-03-19 12:00:00 +0800 CST => 2025-03-19 00:00:00 +0800 CST
2025-03-19 05:00:00 +0000 UTC => 2025-03-19 13:00:00 +0800 CST => 2025-03-19 00:00:00 +0800 CST
2025-03-19 06:00:00 +0000 UTC => 2025-03-19 14:00:00 +0800 CST => 2025-03-19 00:00:00 +0800 CST
2025-03-19 07:00:00 +0000 UTC => 2025-03-19 15:00:00 +0800 CST => 2025-03-19 00:00:00 +0800 CST
2025-03-19 08:00:00 +0000 UTC => 2025-03-19 16:00:00 +0800 CST => 2025-03-19 00:00:00 +0800 CST
2025-03-19 09:00:00 +0000 UTC => 2025-03-19 17:00:00 +0800 CST => 2025-03-19 00:00:00 +0800 CST
2025-03-19 10:00:00 +0000 UTC => 2025-03-19 18:00:00 +0800 CST => 2025-03-19 00:00:00 +0800 CST
2025-03-19 11:00:00 +0000 UTC => 2025-03-19 19:00:00 +0800 CST => 2025-03-19 00:00:00 +0800 CST
2025-03-19 12:00:00 +0000 UTC => 2025-03-19 20:00:00 +0800 CST => 2025-03-19 00:00:00 +0800 CST
2025-03-19 13:00:00 +0000 UTC => 2025-03-19 21:00:00 +0800 CST => 2025-03-19 00:00:00 +0800 CST
2025-03-19 14:00:00 +0000 UTC => 2025-03-19 22:00:00 +0800 CST => 2025-03-19 00:00:00 +0800 CST
2025-03-19 15:00:00 +0000 UTC => 2025-03-19 23:00:00 +0800 CST => 2025-03-19 00:00:00 +0800 CST
2025-03-19 16:00:00 +0000 UTC => 2025-03-20 00:00:00 +0800 CST => 2025-03-19 00:00:00 +0800 CST
2025-03-19 17:00:00 +0000 UTC => 2025-03-20 01:00:00 +0800 CST => 2025-03-19 00:00:00 +0800 CST
2025-03-19 18:00:00 +0000 UTC => 2025-03-20 02:00:00 +0800 CST => 2025-03-19 00:00:00 +0800 CST
2025-03-19 19:00:00 +0000 UTC => 2025-03-20 03:00:00 +0800 CST => 2025-03-19 00:00:00 +0800 CST
2025-03-19 20:00:00 +0000 UTC => 2025-03-20 04:00:00 +0800 CST => 2025-03-19 00:00:00 +0800 CST
2025-03-19 21:00:00 +0000 UTC => 2025-03-20 05:00:00 +0800 CST => 2025-03-19 00:00:00 +0800 CST
2025-03-19 22:00:00 +0000 UTC => 2025-03-20 06:00:00 +0800 CST => 2025-03-19 00:00:00 +0800 CST
2025-03-19 23:00:00 +0000 UTC => 2025-03-20 07:00:00 +0800 CST => 2025-03-19 00:00:00 +0800 CST
2025-03-20 00:00:00 +0000 UTC => 2025-03-20 08:00:00 +0800 CST => 2025-03-20 00:00:00 +0800 CST
2025-03-20 01:00:00 +0000 UTC => 2025-03-20 09:00:00 +0800 CST => 2025-03-20 00:00:00 +0800 CST
UTC
2025-03-18 00:00:00 +0000 UTC => 2025-03-18 00:00:00 +0000 UTC => 2025-03-18 00:00:00 +0000 UTC
2025-03-18 01:00:00 +0000 UTC => 2025-03-18 01:00:00 +0000 UTC => 2025-03-18 00:00:00 +0000 UTC
2025-03-18 02:00:00 +0000 UTC => 2025-03-18 02:00:00 +0000 UTC => 2025-03-18 00:00:00 +0000 UTC
2025-03-18 03:00:00 +0000 UTC => 2025-03-18 03:00:00 +0000 UTC => 2025-03-18 00:00:00 +0000 UTC
2025-03-18 04:00:00 +0000 UTC => 2025-03-18 04:00:00 +0000 UTC => 2025-03-18 00:00:00 +0000 UTC
2025-03-18 05:00:00 +0000 UTC => 2025-03-18 05:00:00 +0000 UTC => 2025-03-18 00:00:00 +0000 UTC
2025-03-18 06:00:00 +0000 UTC => 2025-03-18 06:00:00 +0000 UTC => 2025-03-18 00:00:00 +0000 UTC
2025-03-18 07:00:00 +0000 UTC => 2025-03-18 07:00:00 +0000 UTC => 2025-03-18 00:00:00 +0000 UTC
2025-03-18 08:00:00 +0000 UTC => 2025-03-18 08:00:00 +0000 UTC => 2025-03-18 00:00:00 +0000 UTC
2025-03-18 09:00:00 +0000 UTC => 2025-03-18 09:00:00 +0000 UTC => 2025-03-18 00:00:00 +0000 UTC
2025-03-18 10:00:00 +0000 UTC => 2025-03-18 10:00:00 +0000 UTC => 2025-03-18 00:00:00 +0000 UTC
2025-03-18 11:00:00 +0000 UTC => 2025-03-18 11:00:00 +0000 UTC => 2025-03-18 00:00:00 +0000 UTC
2025-03-18 12:00:00 +0000 UTC => 2025-03-18 12:00:00 +0000 UTC => 2025-03-18 00:00:00 +0000 UTC
2025-03-18 13:00:00 +0000 UTC => 2025-03-18 13:00:00 +0000 UTC => 2025-03-18 00:00:00 +0000 UTC
2025-03-18 14:00:00 +0000 UTC => 2025-03-18 14:00:00 +0000 UTC => 2025-03-18 00:00:00 +0000 UTC
2025-03-18 15:00:00 +0000 UTC => 2025-03-18 15:00:00 +0000 UTC => 2025-03-18 00:00:00 +0000 UTC
2025-03-18 16:00:00 +0000 UTC => 2025-03-18 16:00:00 +0000 UTC => 2025-03-18 00:00:00 +0000 UTC
2025-03-18 17:00:00 +0000 UTC => 2025-03-18 17:00:00 +0000 UTC => 2025-03-18 00:00:00 +0000 UTC
2025-03-18 18:00:00 +0000 UTC => 2025-03-18 18:00:00 +0000 UTC => 2025-03-18 00:00:00 +0000 UTC
2025-03-18 19:00:00 +0000 UTC => 2025-03-18 19:00:00 +0000 UTC => 2025-03-18 00:00:00 +0000 UTC
2025-03-18 20:00:00 +0000 UTC => 2025-03-18 20:00:00 +0000 UTC => 2025-03-18 00:00:00 +0000 UTC
2025-03-18 21:00:00 +0000 UTC => 2025-03-18 21:00:00 +0000 UTC => 2025-03-18 00:00:00 +0000 UTC
2025-03-18 22:00:00 +0000 UTC => 2025-03-18 22:00:00 +0000 UTC => 2025-03-18 00:00:00 +0000 UTC
2025-03-18 23:00:00 +0000 UTC => 2025-03-18 23:00:00 +0000 UTC => 2025-03-18 00:00:00 +0000 UTC
2025-03-19 00:00:00 +0000 UTC => 2025-03-19 00:00:00 +0000 UTC => 2025-03-19 00:00:00 +0000 UTC
2025-03-19 01:00:00 +0000 UTC => 2025-03-19 01:00:00 +0000 UTC => 2025-03-19 00:00:00 +0000 UTC
2025-03-19 02:00:00 +0000 UTC => 2025-03-19 02:00:00 +0000 UTC => 2025-03-19 00:00:00 +0000 UTC
2025-03-19 03:00:00 +0000 UTC => 2025-03-19 03:00:00 +0000 UTC => 2025-03-19 00:00:00 +0000 UTC
2025-03-19 04:00:00 +0000 UTC => 2025-03-19 04:00:00 +0000 UTC => 2025-03-19 00:00:00 +0000 UTC
2025-03-19 05:00:00 +0000 UTC => 2025-03-19 05:00:00 +0000 UTC => 2025-03-19 00:00:00 +0000 UTC
2025-03-19 06:00:00 +0000 UTC => 2025-03-19 06:00:00 +0000 UTC => 2025-03-19 00:00:00 +0000 UTC
2025-03-19 07:00:00 +0000 UTC => 2025-03-19 07:00:00 +0000 UTC => 2025-03-19 00:00:00 +0000 UTC
2025-03-19 08:00:00 +0000 UTC => 2025-03-19 08:00:00 +0000 UTC => 2025-03-19 00:00:00 +0000 UTC
2025-03-19 09:00:00 +0000 UTC => 2025-03-19 09:00:00 +0000 UTC => 2025-03-19 00:00:00 +0000 UTC
2025-03-19 10:00:00 +0000 UTC => 2025-03-19 10:00:00 +0000 UTC => 2025-03-19 00:00:00 +0000 UTC
2025-03-19 11:00:00 +0000 UTC => 2025-03-19 11:00:00 +0000 UTC => 2025-03-19 00:00:00 +0000 UTC
2025-03-19 12:00:00 +0000 UTC => 2025-03-19 12:00:00 +0000 UTC => 2025-03-19 00:00:00 +0000 UTC
2025-03-19 13:00:00 +0000 UTC => 2025-03-19 13:00:00 +0000 UTC => 2025-03-19 00:00:00 +0000 UTC
2025-03-19 14:00:00 +0000 UTC => 2025-03-19 14:00:00 +0000 UTC => 2025-03-19 00:00:00 +0000 UTC
2025-03-19 15:00:00 +0000 UTC => 2025-03-19 15:00:00 +0000 UTC => 2025-03-19 00:00:00 +0000 UTC
2025-03-19 16:00:00 +0000 UTC => 2025-03-19 16:00:00 +0000 UTC => 2025-03-19 00:00:00 +0000 UTC
2025-03-19 17:00:00 +0000 UTC => 2025-03-19 17:00:00 +0000 UTC => 2025-03-19 00:00:00 +0000 UTC
2025-03-19 18:00:00 +0000 UTC => 2025-03-19 18:00:00 +0000 UTC => 2025-03-19 00:00:00 +0000 UTC
2025-03-19 19:00:00 +0000 UTC => 2025-03-19 19:00:00 +0000 UTC => 2025-03-19 00:00:00 +0000 UTC
2025-03-19 20:00:00 +0000 UTC => 2025-03-19 20:00:00 +0000 UTC => 2025-03-19 00:00:00 +0000 UTC
2025-03-19 21:00:00 +0000 UTC => 2025-03-19 21:00:00 +0000 UTC => 2025-03-19 00:00:00 +0000 UTC
2025-03-19 22:00:00 +0000 UTC => 2025-03-19 22:00:00 +0000 UTC => 2025-03-19 00:00:00 +0000 UTC
2025-03-19 23:00:00 +0000 UTC => 2025-03-19 23:00:00 +0000 UTC => 2025-03-19 00:00:00 +0000 UTC
2025-03-20 00:00:00 +0000 UTC => 2025-03-20 00:00:00 +0000 UTC => 2025-03-20 00:00:00 +0000 UTC
2025-03-20 01:00:00 +0000 UTC => 2025-03-20 01:00:00 +0000 UTC => 2025-03-20 00:00:00 +0000 UTC
`)
}

// TestFormatDataToQueryResult_ValueParsing 覆盖 FormatDataToQueryResult 对 bkdata query_sync list 的常见形态：
//
// - 首条 _value_ 为 null：首点 value 为 0，后续点须保留真实数值（与线上 query_sync 首条 null 场景一致）。
// - 中间窗口 _value_ 为 null：该点 0，后续点不丢。
// - _value_ 为字符串数值须能 cast 成 float。
func TestFormatDataToQueryResult_ValueParsing(t *testing.T) {
	ctx := metadata.InitHashID(context.Background())

	start := time.Unix(1776758700, 0)
	end := time.Unix(1777104300, 0)

	baseQuery := func() *metadata.Query {
		return &metadata.Query{
			DataSource:  "bkdata",
			StorageType: metadata.BkSqlStorageType,
			TableID:     "100768_p4_log",
			DB:          "100768_p4_log",
			Measurement: "",
			Field:       "cmd_time",
			Aggregates: metadata.Aggregates{
				{
					Name:   "avg",
					Window: time.Minute * 5,
				},
			},
		}
	}

	for name, c := range map[string]struct {
		query    *metadata.Query
		list     []map[string]any
		expected map[int64]float64
	}{
		"区间最小值跳过空值": {
			query: &metadata.Query{
				Measurement:        "doris",
				Field:              "value",
				IsRangeAggregation: true,
				Aggregates:         metadata.Aggregates{{Name: "min"}},
			},
			list: []map[string]any{
				{"_timestamp_": int64(1776758700000), "_value_": nil},
				{"_timestamp_": int64(1776759000000), "_value_": 10.0},
			},
			expected: map[int64]float64{1776759000000: 10},
		},
		"区间最大值跳过空值": {
			query: &metadata.Query{
				Measurement:        "doris",
				Field:              "value",
				IsRangeAggregation: true,
				Aggregates:         metadata.Aggregates{{Name: "max"}},
			},
			list: []map[string]any{
				{"_timestamp_": int64(1776758700000), "_value_": nil},
				{"_timestamp_": int64(1776759000000), "_value_": 10.0},
			},
			expected: map[int64]float64{1776759000000: 10},
		},
		"区间平均值跳过空值": {
			query: &metadata.Query{
				Measurement:        "doris",
				Field:              "value",
				IsRangeAggregation: true,
				Aggregates:         metadata.Aggregates{{Name: "avg"}},
			},
			list: []map[string]any{
				{"_timestamp_": int64(1776758700000), "_value_": nil},
				{"_timestamp_": int64(1776759000000), "_value_": 10.0},
			},
			expected: map[int64]float64{1776759000000: 10},
		},
		"区间求和保留零值贡献": {
			query: &metadata.Query{
				Measurement:        "doris",
				Field:              "value",
				IsRangeAggregation: true,
				Aggregates:         metadata.Aggregates{{Name: "sum"}},
			},
			list: []map[string]any{
				{"_timestamp_": int64(1776758700000), "_value_": nil},
				{"_timestamp_": int64(1776759000000), "_value_": 10.0},
			},
			expected: map[int64]float64{1776758700000: 0, 1776759000000: 10},
		},
		"first _value_ is nil": {
			query: baseQuery(),
			list: []map[string]any{
				{"_timestamp_": int64(1776758700000), "_value_": nil},
				{"_timestamp_": int64(1776759000000), "_value_": 1.23},
				{"_timestamp_": int64(1776759300000), "_value_": 2.34},
				{"_timestamp_": int64(1776759600000), "_value_": 3.45},
			},
			expected: map[int64]float64{
				1776758700000: 0,
				1776759000000: 1.23,
				1776759300000: 2.34,
				1776759600000: 3.45,
			},
		},
		"all valid values (baseline)": {
			query: baseQuery(),
			list: []map[string]any{
				{"_timestamp_": int64(1776758700000), "_value_": 0.1},
				{"_timestamp_": int64(1776759000000), "_value_": 1.23},
				{"_timestamp_": int64(1776759300000), "_value_": 2.34},
			},
			expected: map[int64]float64{
				1776758700000: 0.1,
				1776759000000: 1.23,
				1776759300000: 2.34,
			},
		},
		"middle _value_ is nil (baseline)": {
			query: baseQuery(),
			list: []map[string]any{
				{"_timestamp_": int64(1776758700000), "_value_": 0.1},
				{"_timestamp_": int64(1776759000000), "_value_": nil},
				{"_timestamp_": int64(1776759300000), "_value_": 2.34},
			},
			expected: map[int64]float64{
				1776758700000: 0.1,
				1776759000000: 0,
				1776759300000: 2.34,
			},
		},
		"string typed _value_ (baseline)": {
			query: baseQuery(),
			list: []map[string]any{
				{"_timestamp_": int64(1776758700000), "_value_": "1.23"},
				{"_timestamp_": int64(1776759000000), "_value_": "2.34"},
			},
			expected: map[int64]float64{
				1776758700000: 1.23,
				1776759000000: 2.34,
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			fact := bksql.NewQueryFactory(ctx, c.query).WithRangeTime(start, end)

			_, err := fact.SQL()
			require.NoError(t, err)

			res, err := fact.FormatDataToQueryResult(ctx, c.list)
			require.NoError(t, err)
			require.Len(t, res.Timeseries, 1, "expected single timeseries")

			actual := make(map[int64]float64, len(res.Timeseries[0].Samples))
			for _, s := range res.Timeseries[0].Samples {
				actual[s.Timestamp] = s.Value
			}
			assert.Equal(t, c.expected, actual)
		})
	}
}

func TestFormatDataToQueryResultDynamicLabelsIncreaseSeriesRowsRatio(t *testing.T) {
	ctx := metadata.InitHashID(context.Background())
	start := time.Unix(1776758700, 0)
	end := start.Add(5 * time.Minute)

	format := func(dynamic bool) *prompb.QueryResult {
		t.Helper()
		query := &metadata.Query{
			DataSource:  "bkdata",
			StorageType: metadata.BkSqlStorageType,
			TableID:     "2_cdn_flow",
			DB:          "2_cdn_flow",
			Field:       "metric_value2",
		}
		factory := bksql.NewQueryFactory(ctx, query).WithRangeTime(start, end)
		_, err := factory.SQL()
		require.NoError(t, err)

		rows := make([]map[string]any, 0, 5)
		for i := 0; i < 5; i++ {
			labelValue := "stable"
			if dynamic {
				labelValue = fmt.Sprintf("minute-%d", i)
			}
			rows = append(rows, map[string]any{
				"_timestamp_": start.Add(time.Duration(i) * time.Minute).UnixMilli(),
				"_value_":     float64(i),
				"data_time":   labelValue,
			})
		}
		result, err := factory.FormatDataToQueryResult(ctx, rows)
		require.NoError(t, err)
		return result
	}

	stable := format(false)
	dynamic := format(true)
	require.Len(t, stable.Timeseries, 1)
	require.Len(t, dynamic.Timeseries, 5)

	countPointsAndLabelBytes := func(result *prompb.QueryResult) (int, int) {
		var points, labelBytes int
		for _, series := range result.Timeseries {
			points += len(series.Samples)
			for _, label := range series.Labels {
				labelBytes += len(label.Name) + len(label.Value)
			}
		}
		return points, labelBytes
	}
	stablePoints, stableLabelBytes := countPointsAndLabelBytes(stable)
	dynamicPoints, dynamicLabelBytes := countPointsAndLabelBytes(dynamic)
	require.Equal(t, 5, stablePoints)
	require.Equal(t, 5, dynamicPoints)
	require.Greater(t, dynamicLabelBytes, stableLabelBytes)
}

// 反斜杠紧跟单引号的值按路由区分：经计算平台时 BuildWhere 具名报错；UQ 直连 Doris（QueryBackend 为 doris）时 SQL
// 不经平台的查询引擎，照常渲染。直连的期望是 #1641 合入后的提交（a473d8350）在同一组输入上的实际输出。
func TestBuildWhereBackslashQuoteByRoute(t *testing.T) {
	ctx := metadata.InitHashID(context.Background())
	start, end := time.Unix(1741795260, 0), time.Unix(1741796260, 0)
	fieldsMap := metadata.FieldsMap{"f": {FieldType: sql_expr.DorisTypeString}, "g": {FieldType: sql_expr.DorisTypeString}}
	const timeRange = "`dtEventTimeStamp` >= 1741795260000 AND `dtEventTimeStamp` <= 1741796260000 AND "
	for name, c := range map[string]struct {
		queryString string
		conditions  metadata.AllConditions
		native      string
	}{
		"regexp": {
			conditions: metadata.AllConditions{{{DimensionName: "f", Operator: metadata.ConditionRegEqual, Value: []string{`a\'b`}}}},
			native:     "`f` REGEXP 'a\\\\''b'",
		},
		"or": {
			conditions: metadata.AllConditions{
				{{DimensionName: "f", Operator: metadata.ConditionEqual, Value: []string{`a\'b`}}},
				{{DimensionName: "g", Operator: metadata.ConditionNotEqual, Value: []string{`\'`, "w"}}},
			},
			native: "(`f` = 'a\\\\''b' OR `g` NOT IN ('\\\\''', 'w'))",
		},
		"upper bound": {
			conditions: metadata.AllConditions{{{DimensionName: "f", Operator: metadata.ConditionLte, Value: []string{`z\'`}}}},
			native:     "`f` <= 'z\\\\'''",
		},
		"query_string": {
			queryString: `f:/a\'b/ OR (g:x AND f:[a TO z\\\'])`,
			native:      "(`f` REGEXP 'a\\\\''b' OR (`g` = 'x' AND `f` >= 'a' AND `f` <= 'z\\\\'''))",
		},
	} {
		t.Run(name, func(t *testing.T) {
			build := func(backend string) (string, error) {
				query := &metadata.Query{
					DB: "db", Measurement: sql_expr.Doris, QueryBackend: backend,
					QueryString: c.queryString, AllConditions: c.conditions,
				}
				return bksql.NewQueryFactory(ctx, query).WithRangeTime(start, end).WithFieldsMap(fieldsMap).BuildWhere()
			}

			where, err := build(metadata.DorisStorageType)
			require.NoError(t, err)
			assert.Equal(t, timeRange+c.native, where)

			where, err = build("")
			require.Error(t, err)
			assert.Contains(t, err.Error(), "backslash followed by a single quote")
			assert.Empty(t, where)
		})
	}
}

func TestQueryFactorySearchAfterExplicitTraceTieBreakerAndTimeUnit(t *testing.T) {
	ctx := metadata.InitHashID(context.Background())
	start := time.Unix(1796608790, 0).UTC()
	end := time.Unix(1796608870, 0).UTC()

	// APM Trace Doris 表不含 __unique_key__ 与日志三元组，通过显式 trace_id + span_id 尾键走 keyset 分页，
	// 并按 microsecond 单位生成 end_time 范围谓词。
	fieldsMap := metadata.FieldsMap{
		"end_time": {FieldType: sql_expr.DorisTypeBigInt},
		"trace_id": {FieldType: sql_expr.DorisTypeString},
		"span_id":  {FieldType: sql_expr.DorisTypeString},
	}
	for _, tc := range []struct {
		name           string
		orders         metadata.Orders
		wantUsesOffset bool
	}{
		{
			name: "explicit trace_id and span_id uses keyset",
			orders: metadata.Orders{
				{Name: "end_time", Ast: false},
				{Name: "trace_id", Ast: false},
				{Name: "span_id", Ast: false},
			},
			wantUsesOffset: false,
		},
		{
			name: "missing span_id falls back to offset",
			orders: metadata.Orders{
				{Name: "end_time", Ast: false},
				{Name: "trace_id", Ast: false},
			},
			wantUsesOffset: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			qry := &metadata.Query{
				DB:            "100_trace_cold",
				Measurement:   sql_expr.Doris,
				IsSearchAfter: true,
				Size:          50,
				TimeField: metadata.TimeField{
					Name: "end_time",
					Type: "long",
					Unit: "microsecond",
				},
				Orders: tc.orders,
			}
			factory := bksql.NewQueryFactory(ctx, qry).
				WithRangeTime(start, end).
				WithFieldsMap(fieldsMap)
			sqlStr, err := factory.SQL()
			require.NoError(t, err)
			assert.Equal(t, tc.wantUsesOffset, factory.SearchAfterUsesOffset())
			assert.Contains(t, sqlStr, "`end_time` >= 1796608790000000 AND `end_time` <= 1796608870000000")
		})
	}
}
