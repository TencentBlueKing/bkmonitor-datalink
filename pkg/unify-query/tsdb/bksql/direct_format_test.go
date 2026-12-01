// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package bksql

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/metadata"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/mock"
)

func TestNativeDorisSQLUsesPhysicalTables(t *testing.T) {
	mock.Init()
	for _, userSQL := range []string{"", "SELECT minute1, COUNT(*) AS total GROUP BY minute1 ORDER BY minute1"} {
		ctx := metadata.InitHashID(context.Background())
		q := &metadata.Query{DB: "1001_logical", Measurement: "doris", QueryBackend: "doris", SQL: userSQL, Size: 10, DirectTables: []metadata.PhysicalTable{{Database: "logs", Table: "old"}, {Database: "logs", Table: "new"}}}
		fields := metadata.FieldsMap{"dtEventTimeStamp": {FieldType: "BIGINT"}, "log": {FieldType: "TEXT", IsAnalyzed: true}}
		f := NewQueryFactory(ctx, q).WithRangeTime(time.Unix(1700000000, 0), time.Unix(1700000060, 0)).WithFieldsMap(fields).WithTableFieldsMap(TableFieldsMap{"`logs`.`old`": fields, "`logs`.`new`": fields})
		if userSQL == "" {
			q.Aggregates = metadata.Aggregates{{Name: "count"}}
		}
		sql, err := f.SQL()
		require.NoError(t, err)
		require.Contains(t, sql, "`logs`.`old`")
		require.Contains(t, sql, "`logs`.`new`")
		require.Contains(t, sql, "UNION ALL")
		require.NotContains(t, sql, "1001_logical")
		require.NotContains(t, sql, "`thedate`")
		require.NotContains(t, sql, "`dtEventTime`")
		if userSQL != "" {
			require.Contains(t, strings.ToUpper(sql), "FROM_UNIXTIME")
		}
	}
}

func TestNativeDorisSQLRejectsExpressionSubquery(t *testing.T) {
	mock.Init()
	const (
		scalar  = "SELECT (SELECT secret FROM other_db.other_table LIMIT 1) AS leaked, COUNT(*) AS total"
		nested  = "SELECT COUNT(*) AS total FROM (SELECT (SELECT secret FROM other_db.other_table LIMIT 1) AS leaked FROM t) s"
		fromSub = "SELECT COUNT(*) AS total FROM (SELECT log FROM other_db.other_table) s"
	)
	fields := metadata.FieldsMap{"dtEventTimeStamp": {FieldType: "BIGINT"}, "log": {FieldType: "TEXT", IsAnalyzed: true}, "secret": {FieldType: "TEXT"}}
	build := func(userSQL string, direct bool) (string, error) {
		q := &metadata.Query{DB: "1001_logical", Measurement: "doris", SQL: userSQL, Size: 10}
		tableFields := TableFieldsMap{"`1001_logical`": fields}
		if direct {
			q.QueryBackend = "doris"
			q.DirectTables = []metadata.PhysicalTable{{Database: "logs", Table: "events"}}
			tableFields = TableFieldsMap{"`logs`.`events`": fields}
		}
		ctx := metadata.InitHashID(context.Background())
		return NewQueryFactory(ctx, q).WithRangeTime(time.Unix(1700000000, 0), time.Unix(1700000060, 0)).WithFieldsMap(fields).WithTableFieldsMap(tableFields).SQL()
	}

	for name, userSQL := range map[string]string{"select list": scalar, "inside FROM subquery": nested} {
		t.Run("direct rejects "+name, func(t *testing.T) {
			sql, err := build(userSQL, true)
			require.ErrorContains(t, err, "unsupported Doris SQL: SubqueryExpression: (SELECT secret FROM other_db.other_table")
			require.Empty(t, sql)
		})
	}
	t.Run("direct keeps FROM subquery on the authorized table", func(t *testing.T) {
		sql, err := build(fromSub, true)
		require.NoError(t, err)
		require.Contains(t, sql, "`logs`.`events`")
		require.NotContains(t, sql, "other_db")
	})
	t.Run("BKBase leaves authorization to BKBase", func(t *testing.T) {
		sql, err := build(scalar, false)
		require.NoError(t, err)
		require.Contains(t, sql, "other_db.other_table")
	})
}
