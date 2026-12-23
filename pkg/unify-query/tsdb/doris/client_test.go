// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package doris

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/metadata"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/mock"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/tsdb/bksql"
)

func TestDirectRowsPreserveTypesAndSchema(t *testing.T) {
	db, m, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	c := &Client{db: db}
	tm := time.Date(2026, 1, 2, 3, 4, 5, 0, time.FixedZone("CST", 8*3600))
	columns := []*sqlmock.Column{
		sqlmock.NewColumn("id").OfType("BIGINT", int64(0)),
		sqlmock.NewColumn("value").OfType("DECIMAL", ""),
		sqlmock.NewColumn("ts").OfType("DATETIME", tm),
		sqlmock.NewColumn("obj").OfType("JSON", ""),
		sqlmock.NewColumn("missing").OfType("TEXT", "").Nullable(true),
	}
	m.ExpectQuery("SELECT").WillReturnRows(sqlmock.NewRowsWithColumnDefinition(columns...).AddRow("9007199254740993", "1.25", tm, `{"a":1}`, nil))
	d, err := c.query(context.Background(), "SELECT id,value,ts,obj,missing FROM t")
	require.NoError(t, err)
	require.Equal(t, 1, d.TotalRecords)
	require.Equal(t, int64(9007199254740993), d.List[0]["id"])
	require.Equal(t, 1.25, d.List[0]["value"])
	require.Equal(t, tm.UnixMilli(), d.List[0]["ts"])
	require.Equal(t, `{"a":1}`, d.List[0]["obj"])
	require.Nil(t, d.List[0]["missing"])
	require.Equal(t, []string{"id", "value", "ts", "obj", "missing"}, d.SelectFieldsOrder)
	require.Equal(t, "long", d.ResultSchema[0]["field_type"])
	m.ExpectQuery("SELECT").WillReturnRows(sqlmock.NewRowsWithColumnDefinition(columns...))
	d, err = c.query(context.Background(), "SELECT id FROM t WHERE false")
	require.NoError(t, err)
	require.Empty(t, d.List)
	require.Len(t, d.ResultSchema, 5)
	require.NoError(t, m.ExpectationsWereMet())
}

func TestDirectRawReusesBKSQL(t *testing.T) {
	mock.Init()
	db, m, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	target := metadata.PhysicalTable{Database: "logs", Table: "history", AnalyzedFields: []string{"log"}}
	c := &Client{db: db, tables: map[string]metadata.PhysicalTable{metadata.PhysicalTableSQL(target): target}}
	m.ExpectExec("SET describe_extend_variant_column = true").WillReturnResult(sqlmock.NewResult(0, 0))
	m.ExpectQuery("DESC `logs`.`history`").WillReturnRows(sqlmock.NewRows([]string{"Field", "Type"}).AddRow("dtEventTimeStamp", "BIGINT").AddRow("thedate", "INT").AddRow("dtEventTime", "VARCHAR(32)").AddRow("log", "TEXT"))
	m.ExpectQuery("SHOW INDEX FROM `logs`.`history`").WillReturnError(errors.New("permission denied"))
	m.ExpectQuery("SELECT .* FROM `logs`.`history` WHERE .* LIMIT 10").WillReturnRows(sqlmock.NewRowsWithColumnDefinition(sqlmock.NewColumn("log").OfType("TEXT", "")).AddRow("hello"))
	ctx := metadata.InitHashID(context.Background())
	i, err := bksql.NewInstance(ctx, &bksql.Options{Client: c, Timeout: time.Second, MaxLimit: 10})
	require.NoError(t, err)
	q := &metadata.Query{StorageType: metadata.BkSqlStorageType, Measurement: metadata.DorisStorageType, QueryBackend: metadata.DorisStorageType, DB: "1001_logical", TableID: "logical", DirectTables: []metadata.PhysicalTable{target}, Size: 10}
	ch := make(chan map[string]any, 1)
	size, total, _, err := i.QueryRawData(ctx, q, time.Unix(1700000000, 0), time.Unix(1700000060, 0), ch)
	require.NoError(t, err)
	require.EqualValues(t, 1, size)
	require.EqualValues(t, 1, total)
	require.Equal(t, "hello", (<-ch)["log"])
	require.NoError(t, m.ExpectationsWereMet())
}

func TestDirectQueryFailureIsNotEmptySuccess(t *testing.T) {
	for _, failure := range []error{errors.New("permission denied"), context.DeadlineExceeded} {
		db, m, err := sqlmock.New()
		require.NoError(t, err)
		m.ExpectQuery("SELECT").WillReturnError(failure)
		res := (&Client{db: db}).QuerySync(context.Background(), bksql.QuerySyncRequest{SQL: "SELECT * FROM t"}, nil)
		require.False(t, res.Result)
		require.ErrorIs(t, res.Err, failure)
		require.NoError(t, m.ExpectationsWereMet())
		db.Close()
	}
	db, m, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	m.ExpectExec("SET").WillReturnError(sql.ErrConnDone)
	_, err = (&Client{db: db}).query(context.Background(), "DESC t")
	require.ErrorIs(t, err, sql.ErrConnDone)
	require.NoError(t, m.ExpectationsWereMet())
}

func TestDirectQueryCancellation(t *testing.T) {
	db, m, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	m.ExpectQuery("SELECT").WillDelayFor(time.Second).WillReturnRows(sqlmock.NewRows([]string{"n"}).AddRow(1))
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	res := (&Client{db: db}).QuerySync(ctx, bksql.QuerySyncRequest{SQL: "SELECT 1"}, nil)
	require.False(t, res.Result)
	require.Error(t, res.Err)
	require.Nil(t, res.Data)
	require.NoError(t, m.ExpectationsWereMet())
}

func TestPublishedURLAndTCPAddressShareDorisPool(t *testing.T) {
	id := t.Name()
	first, err := NewClient(id, "http://doris.example:9030", "", "", time.Second, nil)
	require.NoError(t, err)
	t.Cleanup(func() {
		pools.Lock()
		delete(pools.entries, id)
		pools.Unlock()
		first.db.Close()
	})
	second, err := NewClient(id, "doris.example:9030", "", "", time.Second, nil)
	require.NoError(t, err)
	require.Same(t, first.db, second.db)
}

func TestDirectFieldMapUsesPhysicalIndexes(t *testing.T) {
	mock.Init()
	db, m, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
	require.NoError(t, err)
	defer db.Close()
	db.SetMaxOpenConns(1)
	ctx := metadata.InitHashID(context.Background())
	current := metadata.PhysicalTable{Database: "sample", Table: "current"}
	previous := metadata.PhysicalTable{Database: "sample", Table: "previous", AnalyzedFields: []string{"CODE"}}
	c := &Client{db: db, tables: map[string]metadata.PhysicalTable{
		metadata.PhysicalTableSQL(current): current, metadata.PhysicalTableSQL(previous): previous,
	}}
	i, err := bksql.NewInstance(ctx, &bksql.Options{Client: c, Timeout: time.Second, MaxLimit: 10})
	require.NoError(t, err)

	query := func(table metadata.PhysicalTable, indexes *sqlmock.Rows, indexErr error) metadata.FieldsMap {
		t.Helper()
		name := metadata.PhysicalTableSQL(table)
		m.ExpectExec("SET describe_extend_variant_column = true").WillReturnResult(sqlmock.NewResult(0, 0))
		m.ExpectQuery("DESC " + name).WillReturnRows(sqlmock.NewRows([]string{"Field", "Type"}).
			AddRow("body", "TEXT").AddRow("code", "TEXT").AddRow("tag", "TEXT").
			AddRow("count", "BIGINT").AddRow("attrs", "VARIANT").AddRow("attrs.title", "TEXT"))
		show := m.ExpectQuery("SHOW INDEX FROM " + name)
		if indexErr != nil {
			show.WillReturnError(indexErr)
		} else {
			show.WillReturnRows(indexes)
		}
		q := &metadata.Query{
			StorageType: metadata.BkSqlStorageType, Measurement: metadata.DorisStorageType,
			QueryBackend: metadata.DorisStorageType, DirectTables: []metadata.PhysicalTable{table},
		}
		fields, err := i.QueryFieldMap(ctx, q, time.Time{}, time.Time{})
		require.NoError(t, err)
		require.Len(t, fields, 6)
		require.NoError(t, m.ExpectationsWereMet())
		return fields
	}
	columns := []string{"Column_name", "Index_type", "Properties"}
	fields := query(current, sqlmock.NewRows(columns).
		AddRow("body", "INVERTED", `("char_filter_pattern" = ",.", "parser" = "english")`).
		AddRow("code", "INVERTED", `("parser"="none")`).
		AddRow("tag", "INVERTED", "").
		AddRow("tag", "NGRAM_BF", `("parser"="english")`), nil)
	require.True(t, fields["body"].IsAnalyzed)
	require.False(t, fields["code"].IsAnalyzed)
	require.False(t, fields["tag"].IsAnalyzed)

	fields = query(current, sqlmock.NewRows(columns).
		AddRow("body", "INVERTED", nil).
		AddRow("Body", "INVERTED", `("parser"="english")`).
		AddRow("code", "INVERTED", `("PARSER"=" NONE ")`).
		AddRow("tag", "INVERTED", `("parser"="  ")`).
		AddRow("count", "INVERTED", nil).
		AddRow("attrs", "inverted", `("parser"="unicode")`), nil)
	require.True(t, fields["body"].IsAnalyzed)
	require.False(t, fields["code"].IsAnalyzed)
	require.False(t, fields["tag"].IsAnalyzed)
	require.False(t, fields["count"].IsAnalyzed)
	require.True(t, fields["attrs"].IsAnalyzed)
	require.False(t, fields["attrs.title"].IsAnalyzed)

	// 物理表已移除分词，旧路由不能覆盖空索引结果。
	require.False(t, query(previous, sqlmock.NewRows(columns), nil)["code"].IsAnalyzed)
	require.True(t, query(previous, nil, errors.New("permission denied"))["code"].IsAnalyzed)
	require.True(t, query(previous, sqlmock.NewRows([]string{"Column_name"}), nil)["code"].IsAnalyzed)
	require.False(t, query(current, nil, errors.New("permission denied"))["code"].IsAnalyzed)
}

func TestDirectIndexQueryTrace(t *testing.T) {
	for _, scenario := range []string{"success", "fallback", "cancellation"} {
		t.Run(scenario, func(t *testing.T) {
			db, m, err := sqlmock.New()
			require.NoError(t, err)
			defer db.Close()
			m.ExpectExec("SET").WillReturnResult(sqlmock.NewResult(0, 0))
			m.ExpectQuery("DESC").WillReturnRows(sqlmock.NewRows([]string{"Field", "Type"}).AddRow("body", "TEXT"))
			show := m.ExpectQuery("SHOW INDEX")
			if scenario == "fallback" {
				show.WillReturnError(errors.New("permission denied"))
			} else {
				show.WillReturnRows(sqlmock.NewRows([]string{"Properties"}))
			}

			recorder := tracetest.NewSpanRecorder()
			provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
			defer func() { require.NoError(t, provider.Shutdown(context.Background())) }()
			ctx, span := provider.Tracer("test").Start(context.Background(), "describe")
			if scenario == "cancellation" {
				show.WillDelayFor(time.Second)
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, 50*time.Millisecond)
				defer cancel()
			}
			_, err = (&Client{db: db}).query(ctx, "DESC t")
			span.End()
			require.Len(t, recorder.Ended(), 1)
			attrs := make(map[string]any)
			for _, attr := range recorder.Ended()[0].Attributes() {
				attrs[string(attr.Key)] = attr.Value.AsInterface()
			}
			require.Contains(t, attrs, "doris-index-duration-ms")
			if scenario == "cancellation" {
				require.ErrorIs(t, err, context.DeadlineExceeded)
				require.NotContains(t, attrs, "doris-index-fallback")
			} else {
				require.NoError(t, err)
				require.Equal(t, scenario == "fallback", attrs["doris-index-fallback"])
			}
			require.NoError(t, m.ExpectationsWereMet())
		})
	}
}

func TestIndexAnalyzedFieldsIgnoresEmptyColumnNames(t *testing.T) {
	db, m, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	require.NoError(t, err)
	defer conn.Close()

	const parser = `("parser"="english")`
	m.ExpectQuery("SHOW INDEX FROM sample").WillReturnRows(
		sqlmock.NewRows([]string{"Column_name", "Index_type", "Properties"}).
			AddRow("", "INVERTED", parser).
			AddRow(nil, "INVERTED", parser).
			AddRow("Body", " InVeRtEd ", parser))
	fields, err := indexAnalyzedFields(ctx, conn, "sample")
	require.NoError(t, err)
	require.Equal(t, []string{"Body"}, fields)
	require.NoError(t, m.ExpectationsWereMet())
}
