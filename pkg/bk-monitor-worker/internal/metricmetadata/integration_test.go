// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT

package metricmetadata

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	mysqlDriver "github.com/go-sql-driver/mysql"
)

func setupTestMySQL(tb testing.TB) (*MetricMetaSvc, *sql.DB) {
	tb.Helper()
	rawDSN := os.Getenv("METRICMETADATA_TEST_DSN")
	if rawDSN == "" {
		tb.Skip("METRICMETADATA_TEST_DSN is not set")
	}
	cfg, err := mysqlDriver.ParseDSN(rawDSN)
	if err != nil {
		tb.Fatalf("parse METRICMETADATA_TEST_DSN: %v", err)
	}
	dbName := fmt.Sprintf("mm_test_%d", time.Now().UnixNano())
	adminCfg := *cfg
	adminCfg.DBName = ""
	adminCfg.ParseTime = true
	adminDB, err := sql.Open("mysql", adminCfg.FormatDSN())
	if err != nil {
		tb.Fatalf("open admin mysql: %v", err)
	}
	if _, err := adminDB.Exec("CREATE DATABASE " + dbName); err != nil {
		_ = adminDB.Close()
		tb.Fatalf("create test db: %v", err)
	}

	testCfg := *cfg
	testCfg.DBName = dbName
	testCfg.ParseTime = true
	db, err := sql.Open("mysql", testCfg.FormatDSN())
	if err != nil {
		_, _ = adminDB.Exec("DROP DATABASE IF EXISTS " + dbName)
		_ = adminDB.Close()
		tb.Fatalf("open test db: %v", err)
	}
	db.SetMaxOpenConns(32)
	db.SetMaxIdleConns(16)

	tb.Cleanup(func() {
		_ = db.Close()
		_, _ = adminDB.Exec("DROP DATABASE IF EXISTS " + dbName)
		_ = adminDB.Close()
	})

	ddls := []string{
		`CREATE TABLE metadata_timeseriesgroup (
			time_series_group_id INT PRIMARY KEY,
			bk_data_id INT NOT NULL,
			bk_biz_id INT NOT NULL,
			bk_tenant_id VARCHAR(64) NOT NULL,
			table_id VARCHAR(128) NOT NULL,
			is_enable TINYINT(1) NOT NULL,
			is_delete TINYINT(1) NOT NULL
		)`,
		`CREATE TABLE metadata_resulttableoption (
			id BIGINT AUTO_INCREMENT PRIMARY KEY,
			table_id VARCHAR(128) NOT NULL,
			bk_tenant_id VARCHAR(64) NOT NULL,
			name VARCHAR(128) NOT NULL,
			value VARCHAR(128) NOT NULL
		)`,
		`CREATE TABLE metadata_timeseriesreportvalue (
			id BIGINT AUTO_INCREMENT PRIMARY KEY,
			group_id INT NOT NULL,
			field_name VARCHAR(255) CHARACTER SET utf8 COLLATE utf8_bin NOT NULL,
			fingerprint VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			original_name VARCHAR(255) CHARACTER SET utf8 COLLATE utf8_bin NOT NULL,
			original_type VARCHAR(16) NOT NULL,
			metric_type VARCHAR(16) NOT NULL,
			meta JSON NULL,
			scope_count INT NOT NULL DEFAULT 0,
			UNIQUE KEY tsrv_group_field_fp_uniq (group_id, field_name, fingerprint),
			KEY tsrv_group_original_idx (group_id, original_name),
			KEY tsrv_group_count_idx (group_id, scope_count)
		) ENGINE=InnoDB`,
		`CREATE TABLE metadata_timeseriesreportscope (
			id BIGINT AUTO_INCREMENT PRIMARY KEY,
			group_id INT NOT NULL,
			scope_hash VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
			scope_type VARCHAR(32) NOT NULL,
			labels JSON NULL,
			raw_scope VARCHAR(512) NOT NULL,
			report_value_ids MEDIUMBLOB NOT NULL,
			value_count INT NOT NULL DEFAULT 0,
			last_seen DATETIME(6) NOT NULL,
			version INT NOT NULL DEFAULT 0,
			UNIQUE KEY tsrs_group_hash_uniq (group_id, scope_hash),
			KEY tsrs_group_seen_idx (group_id, last_seen)
		) ENGINE=InnoDB`,
	}
	for _, ddl := range ddls {
		if _, err := db.Exec(ddl); err != nil {
			tb.Fatalf("exec ddl: %v", err)
		}
	}
	if _, err := db.Exec(`INSERT INTO metadata_timeseriesgroup VALUES (9,1002,2,'tenant-a','t.a',1,0),(10,1003,3,'tenant-b','t.b',1,0)`); err != nil {
		tb.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO metadata_resulttableoption (table_id,bk_tenant_id,name,value) VALUES ('t.a','tenant-a','enable_metric_metadata','true')`); err != nil {
		tb.Fatal(err)
	}
	return NewMetricMetaSvc(db, DefaultOptions()), db
}

func makeRecord(tb testing.TB, scope, metric, unit string) ReportRecord {
	tb.Helper()
	payload := fmt.Sprintf(`[{"dataid":1002,"__scope_type":"APM","__scope":%q,"__name":%q,"__metric":%q,"__original_type":"gauge","__type":"gauge","__unit":%q}]`,
		scope, metric, metric, unit)
	recs, _, _, err := DecodeMessage([]byte(payload))
	if err != nil || len(recs) != 1 {
		tb.Fatalf("decode failed: recs=%d err=%v", len(recs), err)
	}
	recs[0].GroupID = 9
	return recs[0]
}

func assertRefCountsExact(tb testing.TB, db *sql.DB) {
	tb.Helper()
	rows, err := db.Query(`SELECT report_value_ids,value_count FROM metadata_timeseriesreportscope`)
	if err != nil {
		tb.Fatal(err)
	}
	actual := make(map[int64]int)
	for rows.Next() {
		var blob []byte
		var cnt int
		if err := rows.Scan(&blob, &cnt); err != nil {
			tb.Fatal(err)
		}
		ids, err := decodeIDs(blob, cnt)
		if err != nil {
			tb.Fatal(err)
		}
		for _, id := range ids {
			actual[int64(id)]++
		}
	}
	_ = rows.Close()

	rows, err = db.Query(`SELECT id,scope_count FROM metadata_timeseriesreportvalue`)
	if err != nil {
		tb.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var cnt int
		if err := rows.Scan(&id, &cnt); err != nil {
			tb.Fatal(err)
		}
		if actual[id] != cnt {
			tb.Fatalf("value id=%d scope_count=%d actual=%d", id, cnt, actual[id])
		}
		delete(actual, id)
	}
	if len(actual) != 0 {
		tb.Fatalf("dangling references in scopes: %v", actual)
	}
}

func TestMySQLEndToEndLifecycle(t *testing.T) {
	svc, db := setupTestMySQL(t)
	ctx := context.Background()
	now := time.Now().Truncate(time.Microsecond)

	if err := svc.CheckSchema(ctx); err != nil {
		t.Fatalf("CheckSchema: %v", err)
	}
	routes, err := svc.LoadMetricRoutes(ctx)
	if err != nil || len(routes) != 2 || !routes[1002].Enabled || routes[1003].Enabled {
		t.Fatalf("LoadMetricRoutes: routes=%+v err=%v", routes, err)
	}

	// 1. Cold bulk insert: 250 scopes x 4 metrics = 1000 records.
	var batch []ReportRecord
	for s := 0; s < 250; s++ {
		for m := 0; m < 4; m++ {
			batch = append(batch, makeRecord(t, fmt.Sprintf("svc%d-http", s), fmt.Sprintf("metric_%d", m), "s"))
		}
	}
	st, err := svc.Apply(ctx, 9, batch, now)
	if err != nil {
		t.Fatalf("cold Apply: %v", err)
	}
	if st.Applied != 1000 || st.Cached != 0 {
		t.Fatalf("cold stats=%+v", st)
	}
	assertRefCountsExact(t, db)

	// 2. Hot cache hit: 0 DB writes, all 1000 cached.
	st, err = svc.Apply(ctx, 9, batch, now.Add(time.Hour))
	if err != nil {
		t.Fatalf("hot Apply: %v", err)
	}
	if st.Applied != 0 || st.Cached != 1000 {
		t.Fatalf("hot stats=%+v, want all cached", st)
	}

	// 3. Replace metric_0 unit s -> ms on svc0-http.
	st, err = svc.Apply(ctx, 9, []ReportRecord{makeRecord(t, "svc0-http", "metric_0", "ms")}, now.Add(2*time.Hour))
	if err != nil {
		t.Fatalf("replace Apply: %v", err)
	}
	if st.Applied != 1 {
		t.Fatalf("replace stats=%+v", st)
	}
	assertRefCountsExact(t, db)

	// 4. Touch last_seen after 25h.
	st, err = svc.Apply(ctx, 9, []ReportRecord{makeRecord(t, "svc1-http", "metric_0", "s")}, now.Add(25*time.Hour))
	if err != nil {
		t.Fatalf("touch Apply: %v", err)
	}
	if st.Applied != 1 || st.Cached != 0 {
		t.Fatalf("touch stats=%+v", st)
	}

	// 5. Purge metric_1 across all scopes.
	if err := svc.Purge(ctx, 9, []string{"metric_1"}); err != nil {
		t.Fatalf("Purge: %v", err)
	}
	assertRefCountsExact(t, db)

	// 6. Concurrent Apply + ExpireGroup.
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := 0; i < 6; i++ {
		r := makeRecord(t, fmt.Sprintf("race%d-http", i), "metric_2", "s")
		wg.Add(1)
		go func() {
			defer wg.Done()
			other := NewMetricMetaSvc(db, DefaultOptions())
			_, err := other.Apply(ctx, 9, []ReportRecord{r}, now.Add(30*time.Hour))
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent Apply: %v", err)
		}
	}
	assertRefCountsExact(t, db)

	// Expire everything older than now+26h (should keep svc1-http touched at +25h? No, +25h < +26h, keeps race0..5 at +30h).
	removed, err := svc.ExpireGroup(ctx, 9, now.Add(26*time.Hour), 500)
	if err != nil {
		t.Fatalf("ExpireGroup: %v", err)
	}
	if removed != 250 {
		t.Fatalf("ExpireGroup removed=%d, want 250", removed)
	}
	assertRefCountsExact(t, db)
}

func BenchmarkDecodeMessage1000(b *testing.B) {
	var buf []byte
	buf = append(buf, '[')
	for i := 0; i < 1000; i++ {
		if i > 0 {
			buf = append(buf, ',')
		}
		buf = append(buf, fmt.Sprintf(`{"dataid":1002,"__scope_type":"APM","__scope":"svc%d-http","__name":"req_duration","__metric":"req_duration_sum_%d","__original_type":"histogram","__type":"counter","__unit":"s","__temporality":"cumulative","__usage":"sum"}`, i%50, i)...)
	}
	buf = append(buf, ']')
	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		recs, _, _, err := DecodeMessage(buf)
		if err != nil || len(recs) != 1000 {
			b.Fatalf("decode failed: len=%d err=%v", len(recs), err)
		}
	}
}

func TestMySQLThroughputSmoke(t *testing.T) {
	svc, db := setupTestMySQL(t)
	ctx := context.Background()
	now := time.Now().Truncate(time.Microsecond)

	// 1,000 scopes x 200 metrics = 200,000 records (4 batches of 50,000 or 7 batches of 30,000).
	const (
		numScopes  = 1000
		numMetrics = 200
	)
	all := make([]ReportRecord, 0, numScopes*numMetrics)
	for s := 0; s < numScopes; s++ {
		scope := fmt.Sprintf("svc%04d-http", s)
		for m := 0; m < numMetrics; m++ {
			all = append(all, makeRecord(t, scope, fmt.Sprintf("metric_%04d", m), "s"))
		}
	}

	coldStart := time.Now()
	for start := 0; start < len(all); start += 30000 {
		end := min(start+30000, len(all))
		if _, err := svc.Apply(ctx, 9, all[start:end], now); err != nil {
			t.Fatalf("cold apply [%d:%d]: %v", start, end, err)
		}
	}
	coldDur := time.Since(coldStart)

	hotStart := time.Now()
	for start := 0; start < len(all); start += 30000 {
		end := min(start+30000, len(all))
		st, err := svc.Apply(ctx, 9, all[start:end], now.Add(time.Hour))
		if err != nil {
			t.Fatalf("hot apply [%d:%d]: %v", start, end, err)
		}
		if st.Cached != end-start {
			t.Fatalf("expected all cached, got %+v", st)
		}
	}
	hotDur := time.Since(hotStart)

	assertRefCountsExact(t, db)
	t.Logf("200,000 records (1000 scopes x 200 metrics): cold=%s (%.0f rec/s), hot_cache=%s (%.0f rec/s)",
		coldDur, float64(len(all))/coldDur.Seconds(),
		hotDur, float64(len(all))/hotDur.Seconds())
}

func TestMySQLCapacityLimits(t *testing.T) {
	_, db := setupTestMySQL(t)
	opts := DefaultOptions()
	opts.MaxReportScopesPerGroup = 2
	opts.MaxReportValuesPerGroup = 2
	svc := NewMetricMetaSvc(db, opts)
	ctx := context.Background()
	now := time.Now().Truncate(time.Microsecond)

	batch := []ReportRecord{
		makeRecord(t, "s1-http", "m1", "1"),
		makeRecord(t, "s2-http", "m2", "1"),
		makeRecord(t, "s3-http", "m1", "1"), // hits scope_limit
		makeRecord(t, "s1-http", "m3", "1"), // hits value_limit
	}
	st, err := svc.Apply(ctx, 9, batch, now)
	if err != nil {
		t.Fatalf("Apply with limits: %v", err)
	}
	if st.Applied != 2 || st.Dropped["scope_limit"] != 1 || st.Dropped["value_limit"] != 1 {
		t.Fatalf("unexpected limit stats: %+v", st)
	}
	assertRefCountsExact(t, db)
}

func TestMySQLCorruptionAndIDOverflow(t *testing.T) {
	svc, db := setupTestMySQL(t)
	ctx := context.Background()
	now := time.Now().Truncate(time.Microsecond)
	r := makeRecord(t, "checkout-http", "cpu", "1")
	if _, err := svc.Apply(ctx, 9, []ReportRecord{r}, now); err != nil {
		t.Fatal(err)
	}

	// Corrupt persisted blob; a fresh store must refuse to overwrite it.
	if _, err := db.Exec(`UPDATE metadata_timeseriesreportscope SET report_value_ids=?`, []byte{1}); err != nil {
		t.Fatal(err)
	}
	fresh := NewMetricMetaSvc(db, DefaultOptions())
	if _, err := fresh.Apply(ctx, 9, []ReportRecord{r}, now.Add(time.Second)); err == nil {
		t.Fatal("corrupt report_value_ids blob was overwritten")
	}

	// Simulate uint32 value ID overflow (AUTO_INCREMENT = 2^32): record must be dropped as value_id_overflow and no scope created.
	if _, err := db.Exec(`DELETE FROM metadata_timeseriesreportscope`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`DELETE FROM metadata_timeseriesreportvalue`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`ALTER TABLE metadata_timeseriesreportvalue AUTO_INCREMENT=4294967296`); err != nil {
		t.Fatal(err)
	}
	overflowSvc := NewMetricMetaSvc(db, DefaultOptions())
	st, err := overflowSvc.Apply(ctx, 9, []ReportRecord{r}, now)
	if err != nil {
		t.Fatalf("overflow Apply unexpected err: %v", err)
	}
	if st.Dropped["value_id_overflow"] != 1 {
		t.Fatalf("expected value_id_overflow=1, got %+v", st)
	}
	var scopeCount int
	if err := db.QueryRow(`SELECT COUNT(*) FROM metadata_timeseriesreportscope`).Scan(&scopeCount); err != nil || scopeCount != 0 {
		t.Fatalf("overflow created scope rows=%d err=%v", scopeCount, err)
	}
}

func TestMySQLApplyRacingWithExpire(t *testing.T) {
	svc, db := setupTestMySQL(t)
	ctx := context.Background()
	now := time.Now().Truncate(time.Microsecond)

	var records []ReportRecord
	for i := 0; i < 8; i++ {
		records = append(records, makeRecord(t, fmt.Sprintf("race%d-http", i), "cpu", "1"))
	}
	if _, err := svc.Apply(ctx, 9, records, now.Add(-31*24*time.Hour)); err != nil {
		t.Fatal(err)
	}

	errs := make(chan error, 2)
	go func() {
		_, err := svc.Apply(ctx, 9, records, now)
		errs <- err
	}()
	go func() {
		other := NewMetricMetaSvc(db, DefaultOptions())
		_, err := other.ExpireGroup(ctx, 9, now.Add(-30*24*time.Hour), 500)
		errs <- err
	}()
	for i := 0; i < 2; i++ {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	var scopes, refCount int
	if err := db.QueryRow(`SELECT COUNT(*) FROM metadata_timeseriesreportscope`).Scan(&scopes); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT scope_count FROM metadata_timeseriesreportvalue`).Scan(&refCount); err != nil {
		t.Fatal(err)
	}
	if scopes != 8 || refCount != 8 {
		t.Fatalf("expiration lost concurrent report: scopes=%d refCount=%d", scopes, refCount)
	}
	assertRefCountsExact(t, db)
}

func TestMySQLMultiStoreReloadsValues(t *testing.T) {
	first, db := setupTestMySQL(t)
	second := NewMetricMetaSvc(db, DefaultOptions())
	ctx := context.Background()
	now := time.Now().Truncate(time.Microsecond)

	if _, err := first.Apply(ctx, 9, []ReportRecord{makeRecord(t, "checkout-http", "cpu", "s")}, now); err != nil {
		t.Fatal(err)
	}
	if _, err := second.Apply(ctx, 9, []ReportRecord{makeRecord(t, "checkout-http", "cpu", "ms")}, now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	assertRefCountsExact(t, db)
}
