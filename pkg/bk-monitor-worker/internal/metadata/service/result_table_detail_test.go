// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package service

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"testing"
	"time"

	gomonkey "github.com/agiledragon/gomonkey/v2"
	"github.com/jinzhu/gorm"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cfg "github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/config"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/internal/metadata/models"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/internal/metadata/models/resulttable"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/internal/metadata/models/storage"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/store/mysql"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/store/redis"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/utils/mocker"
)

func setupResultTableDetailMySQL(t *testing.T) *gorm.DB {
	t.Helper()
	var db *gorm.DB
	if dsn := os.Getenv("BMW_ROUTE_FIXTURE_DSN"); dsn != "" {
		var err error
		db, err = gorm.Open("mysql", dsn)
		require.NoError(t, err)
	} else {
		mocker.InitTestDBConfig("../../../bmw_test.yaml")
		session := &mysql.DBSession{}
		require.NoError(t, session.Open())
		db = session.DB
	}

	// 每个测试使用单独连接及临时表：既复用真实 MySQL 行为，又不会读写
	// bmw_test 的持久表；连接关闭后临时表和夹具会由 MySQL 自动清理。
	db.DB().SetMaxOpenConns(1)
	db.DB().SetMaxIdleConns(1)
	db.LogMode(false)
	statements := []string{
		`CREATE TEMPORARY TABLE metadata_resulttable (table_id VARCHAR(128), default_storage VARCHAR(32), data_label VARCHAR(128), labels BLOB, bk_tenant_id VARCHAR(256), schema_type VARCHAR(64), is_deleted BOOLEAN, is_enable BOOLEAN)`,
		`CREATE TEMPORARY TABLE metadata_datasource (bk_data_id BIGINT, bk_tenant_id VARCHAR(256), etl_config VARCHAR(128))`,
		`CREATE TEMPORARY TABLE apm_metricdatasource (bk_data_id BIGINT, bk_biz_id INTEGER, app_name VARCHAR(255), result_table_id VARCHAR(128), shared_datasource_id BIGINT NULL)`,
		`CREATE TEMPORARY TABLE apm_apmapplication (bk_tenant_id VARCHAR(256), bk_biz_id INTEGER, app_name VARCHAR(255), is_deleted BOOLEAN DEFAULT FALSE, is_enabled BOOLEAN DEFAULT TRUE)`,
		`CREATE TEMPORARY TABLE metadata_resulttablefield (table_id VARCHAR(128), field_name VARCHAR(128), tag VARCHAR(32), bk_tenant_id VARCHAR(256))`,
		`CREATE TEMPORARY TABLE metadata_timeseriesgroup (table_id VARCHAR(128), time_series_group_id BIGINT, bk_data_id BIGINT, bk_tenant_id VARCHAR(256))`,
		`CREATE TEMPORARY TABLE metadata_resulttableoption (table_id VARCHAR(128), bk_tenant_id VARCHAR(256), name VARCHAR(128), value TEXT, value_type VARCHAR(32))`,
		`CREATE TEMPORARY TABLE metadata_datasourceresulttable (table_id VARCHAR(128), bk_data_id BIGINT, bk_tenant_id VARCHAR(256))`,
		`CREATE TEMPORARY TABLE metadata_datasourceoption (bk_data_id BIGINT, bk_tenant_id VARCHAR(256), name VARCHAR(128), value TEXT)`,
		`CREATE TEMPORARY TABLE metadata_esfieldqueryaliasoption (table_id VARCHAR(128), bk_tenant_id VARCHAR(256), field_path VARCHAR(255), query_alias VARCHAR(255), is_deleted BOOLEAN)`,
		`CREATE TEMPORARY TABLE metadata_esstorage (table_id VARCHAR(128), bk_tenant_id VARCHAR(256), storage_cluster_id INTEGER, source_type VARCHAR(32), index_set VARCHAR(128), origin_table_id VARCHAR(128))`,
		`CREATE TEMPORARY TABLE metadata_vmresulttableconfig (bk_tenant_id VARCHAR(256), namespace VARCHAR(64), name VARCHAR(64), bkbase_table_id VARCHAR(128))`,
		`CREATE TEMPORARY TABLE metadata_dorisstoragebindingconfig (id INTEGER AUTO_INCREMENT PRIMARY KEY, table_id VARCHAR(128), bk_tenant_id VARCHAR(256), namespace VARCHAR(64), bkbase_result_table_name VARCHAR(64), status VARCHAR(32), doris_cluster_name VARCHAR(128), physical_tables JSON, analyzed_fields JSON)`,
		`CREATE TEMPORARY TABLE metadata_dorisstorage (table_id VARCHAR(128), bk_tenant_id VARCHAR(256), storage_cluster_id INTEGER, bkbase_table_id VARCHAR(128), origin_table_id VARCHAR(128), physical_tables JSON)`,
		`CREATE TEMPORARY TABLE metadata_storageclusterrecord (id INTEGER, table_id VARCHAR(128), bk_tenant_id VARCHAR(256), cluster_id BIGINT, enable_time DATETIME(6), is_deleted BOOLEAN, bkbase_table_id VARCHAR(255) DEFAULT '', physical_tables JSON)`,
		`CREATE TEMPORARY TABLE metadata_clusterinfo (cluster_id INTEGER, bk_tenant_id VARCHAR(64), cluster_name VARCHAR(128), cluster_type VARCHAR(32))`,
		`CREATE TEMPORARY TABLE metadata_bcsclusterinfo (cluster_id VARCHAR(128), bk_tenant_id VARCHAR(256), K8sMetricDataID BIGINT, CustomMetricDataID BIGINT)`,
		"CREATE TEMPORARY TABLE metadata_influxdbstorage (table_id VARCHAR(128), bk_tenant_id VARCHAR(256), influxdb_proxy_storage_id INTEGER, `database` VARCHAR(128), real_table_name VARCHAR(128), partition_tag VARCHAR(128))",
		`CREATE TEMPORARY TABLE metadata_accessvmrecord (result_table_id VARCHAR(128), bk_tenant_id VARCHAR(256), vm_cluster_id INTEGER, vm_result_table_id VARCHAR(128))`,
		`CREATE TEMPORARY TABLE metadata_recordrule (table_id VARCHAR(128), bk_tenant_id VARCHAR(256), vm_cluster_id INTEGER, dst_vm_table_id VARCHAR(128), rule_metrics TEXT)`,
	}
	for _, statement := range statements {
		require.NoError(t, db.Exec(statement).Error)
	}

	patches := gomonkey.ApplyFunc(mysql.GetDBSession, func() *mysql.DBSession {
		return &mysql.DBSession{DB: db}
	})
	t.Cleanup(func() {
		patches.Reset()
		require.NoError(t, db.Close())
	})
	return db
}

func execResultTableDetailSQL(t *testing.T, db *gorm.DB, query string, args ...any) {
	t.Helper()
	require.NoError(t, db.Exec(query, args...).Error)
}

func TestResultTableRouteMetaVirtualLabels(t *testing.T) {
	originLabel := "origin"
	origin := resulttable.ResultTable{DataLabel: &originLabel, Labels: []byte(`{"scene":"log"}`)}
	for _, raw := range []string{"", "null", "{}"} {
		dataLabel, labels := resultTableRouteMeta(resulttable.ResultTable{Labels: []byte(raw)}, origin)
		assert.Equal(t, originLabel, dataLabel)
		assert.Equal(t, map[string]any{}, labels, "labels=%q", raw)
	}
	_, labels := resultTableRouteMeta(origin, origin)
	assert.Equal(t, map[string]any{"scene": "log"}, labels)
}

func TestLogTableIDDetailWriteResults(t *testing.T) {
	redisValues := map[string]string{
		"changed.__default__|tenant-a": `{"storage_id":1}`,
		"unchanged.metric|tenant-a":    `{"storage_id":2}`,
	}
	var logs []string
	logTableIDDetailWriteResults(redisValues, []string{"changed.__default__|tenant-a"}, func(format string, args ...any) {
		logs = append(logs, fmt.Sprintf(format, args...))
	})

	assert.Equal(t, []string{
		`writeTableIdDetail: table_id [changed.__default__|tenant-a] changed, detail [{"storage_id":1}]`,
		`writeTableIdDetail: table_id [unchanged.metric|tenant-a] not change`,
	}, logs)
}

func insertResultTable(t *testing.T, db *gorm.DB, tableID, tenantID, defaultStorage string, dataLabel *string, labels string) {
	insertResultTableWithState(t, db, tableID, tenantID, defaultStorage, dataLabel, labels, false, true)
}

func insertResultTableWithState(
	t *testing.T,
	db *gorm.DB,
	tableID, tenantID, defaultStorage string,
	dataLabel *string,
	labels string,
	isDeleted, isEnable bool,
) {
	t.Helper()
	execResultTableDetailSQL(t, db,
		`INSERT INTO metadata_resulttable (table_id, default_storage, data_label, labels, bk_tenant_id, is_deleted, is_enable) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		tableID, defaultStorage, dataLabel, []byte(labels), tenantID, isDeleted, isEnable,
	)
}

func insertESStorage(t *testing.T, db *gorm.DB, tableID, tenantID string, clusterID uint, indexSet, sourceType, originTableID string) {
	t.Helper()
	execResultTableDetailSQL(t, db,
		`INSERT INTO metadata_esstorage (table_id, bk_tenant_id, storage_cluster_id, source_type, index_set, origin_table_id) VALUES (?, ?, ?, ?, ?, ?)`,
		tableID, tenantID, clusterID, sourceType, indexSet, originTableID,
	)
}

func insertDorisStorage(t *testing.T, db *gorm.DB, tableID, tenantID string, clusterID uint, bkbaseTableID, originTableID string) {
	t.Helper()
	execResultTableDetailSQL(t, db,
		`INSERT INTO metadata_dorisstorage (table_id, bk_tenant_id, storage_cluster_id, bkbase_table_id, origin_table_id) VALUES (?, ?, ?, ?, ?)`,
		tableID, tenantID, clusterID, bkbaseTableID, originTableID,
	)
}

func insertCluster(t *testing.T, db *gorm.DB, tenantID string, clusterID uint, clusterName, clusterType string) {
	t.Helper()
	execResultTableDetailSQL(t, db,
		`INSERT INTO metadata_clusterinfo (cluster_id, bk_tenant_id, cluster_name, cluster_type) VALUES (?, ?, ?, ?)`,
		clusterID, tenantID, clusterName, clusterType,
	)
}

func insertClusterRecord(t *testing.T, db *gorm.DB, id uint, tableID, tenantID string, clusterID int64, enableTime *time.Time, isDeleted bool) {
	t.Helper()
	execResultTableDetailSQL(t, db,
		`INSERT INTO metadata_storageclusterrecord (id, table_id, bk_tenant_id, cluster_id, enable_time, is_deleted) VALUES (?, ?, ?, ?, ?, ?)`,
		id, tableID, tenantID, clusterID, enableTime, isDeleted,
	)
}

func loadRouteClustersForTest(t *testing.T, db *gorm.DB, tenantID string) *routeDetailClusters {
	t.Helper()
	clusterMap, err := loadResultTableDetailClusterMap(db, tenantID)
	require.NoError(t, err)
	return &routeDetailClusters{values: clusterMap, all: true}
}

func seedMixedLogRoute(t *testing.T, db *gorm.DB, tenantID, tableID, defaultStorage string) {
	t.Helper()
	dataLabel := "mixed-label"
	insertResultTable(t, db, tableID, tenantID, defaultStorage, &dataLabel, `{"scene":"mixed"}`)
	insertESStorage(t, db, tableID, tenantID, 1, "mixed-es-index", "log", "")
	insertDorisStorage(t, db, tableID, tenantID, 2, "mixed_doris_table", "")
	insertCluster(t, db, tenantID, 1, "es-prod", models.StorageTypeES)
	insertCluster(t, db, tenantID, 2, "doris-prod", models.StorageTypeDoris)
	for _, option := range []struct {
		name, value, valueType string
	}{
		{name: "need_add_time", value: "true", valueType: "bool"},
		{name: "time_field", value: `{"name":"event_time","type":"date","unit":"millisecond"}`, valueType: "dict"},
		{name: models.BindingBcsClusterId, value: "BCS-K8S-00000", valueType: "string"},
		// 非查询 option 不应进入 result_table_detail。
		{name: models.OptionIsSplitMeasurement, value: "true", valueType: "bool"},
	} {
		execResultTableDetailSQL(t, db,
			`INSERT INTO metadata_resulttableoption (table_id, bk_tenant_id, name, value, value_type) VALUES (?, ?, ?, ?, ?)`,
			tableID, tenantID, option.name, option.value, option.valueType,
		)
	}
	// 同名表的查询 option 必须按租户隔离。
	execResultTableDetailSQL(t, db,
		`INSERT INTO metadata_resulttableoption (table_id, bk_tenant_id, name, value, value_type) VALUES (?, ?, ?, ?, ?)`,
		tableID, "other-tenant", "need_add_time", "false", "bool",
	)
	newer := time.Unix(200, 0)
	older := time.Unix(100, 0)
	insertClusterRecord(t, db, 11, tableID, tenantID, 1, &newer, false)
	insertClusterRecord(t, db, 10, tableID, tenantID, 2, &older, false)
	// 删除状态和其他租户记录都不能进入当前租户的历史分段。
	insertClusterRecord(t, db, 12, tableID, tenantID, 2, &newer, true)
	insertCluster(t, db, "other-tenant", 20, "other-es", models.StorageTypeES)
	// 同名 Storage 必须严格按租户隔离，不能覆盖当前租户的顶层配置。
	insertESStorage(t, db, tableID, "other-tenant", 21, "wrong-index", "wrong-source", "")
	insertDorisStorage(t, db, tableID, "other-tenant", 22, "wrong_doris_table", "")
	insertCluster(t, db, "other-tenant", 21, "wrong-es", models.StorageTypeES)
	insertCluster(t, db, "other-tenant", 22, "wrong-doris", models.StorageTypeDoris)
	insertClusterRecord(t, db, 13, tableID, tenantID, 20, &older, false)
	insertClusterRecord(t, db, 14, tableID, "other-tenant", 20, &newer, false)
}

func expectedMixedHistory() []map[string]any {
	return []map[string]any{
		{
			"storage_id": int64(1), "storage_type": models.StorageTypeES,
			"db": "mixed-es-index", "measurement": models.TSGroupDefaultMeasurement,
			"source_type": "log", "enable_time": int64(200),
		},
		{
			"storage_id": int64(2), "storage_type": models.StorageTypeBkSql,
			"storage_name": "doris-prod", "cluster_name": "doris-prod",
			"db": "mixed_doris_table", "measurement": models.DorisMeasurement,
			"enable_time": int64(100),
		},
	}
}

func expectedLogRouteOptions() map[string]any {
	return map[string]any{
		"need_add_time": true,
		"time_field": map[string]any{
			"name": "event_time", "type": "date", "unit": "millisecond",
		},
		models.BindingBcsClusterId: "BCS-K8S-00000",
	}
}

func TestSpacePusherPushTableIdDetailRequiresTenant(t *testing.T) {
	err := NewSpacePusher().PushTableIdDetail(" \t", nil, false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "bk_tenant_id is required")
	// 非空增量列表中的空值不能被清洗成“全量刷新”。此调用无需数据库即可返回。
	require.NoError(t, NewSpacePusher().PushTableIdDetail("tenant-a", []string{""}, false))
}

func TestGetTableIdCutterReusesDataIDMap(t *testing.T) {
	db := setupResultTableDetailMySQL(t)
	const tenantID = "tenant-cutter"
	execResultTableDetailSQL(t, db,
		`INSERT INTO metadata_datasourceoption (bk_data_id, bk_tenant_id, name, value) VALUES (?, ?, ?, ?)`,
		uint(1001), tenantID, models.OptionDisableMetricCutter, "true",
	)
	execResultTableDetailSQL(t, db,
		`INSERT INTO metadata_datasourceoption (bk_data_id, bk_tenant_id, name, value) VALUES (?, ?, ?, ?)`,
		uint(1002), "other-tenant", models.OptionDisableMetricCutter, "true",
	)

	queryCount := 0
	db.Callback().Query().Before("gorm:query").Register("test:count_table_id_cutter_queries", func(*gorm.Scope) {
		queryCount++
	})
	tableIDs := []string{"metric.enabled", "metric.other_tenant", "metric.without_data_id"}
	result, err := NewResultTableSvc(nil).GetTableIdCutter(tenantID, tableIDs, map[string]uint{
		"metric.enabled":      1001,
		"metric.other_tenant": 1002,
	})

	require.NoError(t, err)
	assert.Equal(t, map[string]bool{
		"metric.enabled":         true,
		"metric.other_tenant":    false,
		"metric.without_data_id": false,
	}, result)
	// 只查询 DataSourceOption；DataSourceResultTable 临时表保持为空。
	assert.Equal(t, 1, queryCount)
}

func TestGetTableIdClusterIdReusesDataIDMap(t *testing.T) {
	db := setupResultTableDetailMySQL(t)
	const tenantID = "tenant-bcs"
	execResultTableDetailSQL(t, db,
		`INSERT INTO metadata_bcsclusterinfo (cluster_id, bk_tenant_id, K8sMetricDataID, CustomMetricDataID) VALUES (?, ?, ?, ?)`,
		"BCS-K8S-00001", tenantID, uint(1001), uint(2001),
	)
	execResultTableDetailSQL(t, db,
		`INSERT INTO metadata_bcsclusterinfo (cluster_id, bk_tenant_id, K8sMetricDataID, CustomMetricDataID) VALUES (?, ?, ?, ?)`,
		"BCS-K8S-WRONG", "other-tenant", uint(1001), uint(2001),
	)
	execResultTableDetailSQL(t, db,
		`INSERT INTO metadata_resulttableoption (table_id, bk_tenant_id, name, value, value_type) VALUES (?, ?, ?, ?, ?)`,
		"metric.binding", tenantID, models.BindingBcsClusterId, "BCS-K8S-BINDING", "string",
	)

	queryCount := 0
	db.Callback().Query().Before("gorm:query").Register("test:count_table_id_cluster_queries", func(*gorm.Scope) {
		queryCount++
	})
	tableIDs := []string{"metric.k8s", "metric.custom", "metric.binding", "metric.without_data_id"}
	result, err := NewSpacePusher().getTableIdClusterId(tenantID, tableIDs, map[string]uint{
		"metric.k8s":     1001,
		"metric.custom":  2001,
		"metric.binding": 3001,
	})

	require.NoError(t, err)
	assert.Equal(t, map[string]string{
		"metric.k8s":     "BCS-K8S-00001",
		"metric.custom":  "BCS-K8S-00001",
		"metric.binding": "BCS-K8S-BINDING",
	}, result)
	// 保留两次 BCSClusterInfo 和一次 binding option 查询；DataSourceResultTable
	// 临时表保持为空，确保 helper 只消费调用方传入的映射。
	assert.Equal(t, 3, queryCount)
}

func TestListLogTableIDsOnlyKeepsActiveResultTables(t *testing.T) {
	db := setupResultTableDetailMySQL(t)
	const tenantID = "tenant-log-list"
	const otherTenantID = "other-tenant"

	insertResultTable(t, db, "active.log", tenantID, models.StorageTypeES, nil, "")
	insertESStorage(t, db, "active.log", tenantID, 1, "active-index", "log", "")
	insertResultTable(t, db, "active.doris", tenantID, models.StorageTypeDoris, nil, "")
	insertDorisStorage(t, db, "active.doris", tenantID, 2, "active_doris", "")

	insertResultTableWithState(t, db, "deleted.log", tenantID, models.StorageTypeES, nil, "", true, true)
	insertESStorage(t, db, "deleted.log", tenantID, 1, "deleted-index", "log", "")
	insertResultTableWithState(t, db, "disabled.log", tenantID, models.StorageTypeDoris, nil, "", false, false)
	insertDorisStorage(t, db, "disabled.log", tenantID, 2, "disabled_doris", "")

	insertESStorage(t, db, "orphan_es", tenantID, 1, "orphan-index", "log", "")
	insertDorisStorage(t, db, "orphan_doris", tenantID, 2, "orphan_doris", "")
	// 另一租户的 RT 和当前租户没有 RT 的 Storage 都不能进入候选集合。
	insertResultTable(t, db, "shared_orphan", otherTenantID, models.StorageTypeES, nil, "")
	insertESStorage(t, db, "shared_orphan", tenantID, 1, "shared-index", "log", "")

	queryCount := 0
	db.Callback().Query().Before("gorm:query").Register("test:count_list_log_table_ids", func(*gorm.Scope) {
		queryCount++
	})
	tableIDs, err := NewSpacePusher().listLogTableIDs(tenantID, nil)

	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"active.log", "active.doris"}, tableIDs)
	assert.Equal(t, 1, queryCount)
}

func TestComposeLogTableIdDetailMixedStoragePayloads(t *testing.T) {
	tests := []struct {
		name           string
		defaultStorage string
		expected       map[string]any
	}{
		{
			name: "ES current with Doris history", defaultStorage: models.StorageTypeES,
			expected: map[string]any{
				"storage_type": models.StorageTypeES, "storage_id": uint(1),
				"db": "mixed-es-index", "measurement": models.TSGroupDefaultMeasurement,
				"source_type": "log", "options": expectedLogRouteOptions(),
				"storage_cluster_records": expectedMixedHistory(), "data_label": "mixed-label",
				"labels": map[string]any{"scene": "mixed"}, "field_alias": map[string]string{},
			},
		},
		{
			name: "Doris current with ES history", defaultStorage: models.StorageTypeDoris,
			expected: map[string]any{
				"storage_type": models.StorageTypeBkSql, "storage_id": uint(2),
				"storage_name": "doris-prod", "cluster_name": "doris-prod",
				"db": "mixed_doris_table", "measurement": models.DorisMeasurement,
				"options":                 expectedLogRouteOptions(),
				"storage_cluster_records": expectedMixedHistory(), "data_label": "mixed-label",
				"labels": map[string]any{"scene": "mixed"}, "field_alias": map[string]string{},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db := setupResultTableDetailMySQL(t)
			const tenantID = "tenant-a"
			const tableID = "2_bklog.mixed"
			seedMixedLogRoute(t, db, tenantID, tableID, tt.defaultStorage)
			clusterMap := loadRouteClustersForTest(t, db, tenantID)

			queryCount := 0
			db.Callback().Query().Before("gorm:query").Register("test:count_result_table_detail_queries", func(*gorm.Scope) {
				queryCount++
			})
			details, claimed, err := NewSpacePusher().composeLogTableIdDetail(
				tenantID, []string{tableID}, clusterMap,
			)

			require.NoError(t, err)
			assert.Equal(t, map[string]struct{}{tableID: {}}, claimed)
			assert.Equal(t, tt.expected, details[tableID])
			// ClusterInfo 已在批次外按租户加载；实体表批次只查询 RT、两类
			// Storage、option、alias 和 Record，origin 命中当前批次时不重复查询。
			assert.Equal(t, 6, queryCount)
		})
	}
}

func TestComposeLogTableIdDetailDorisPhysicalTables(t *testing.T) {
	for _, virtual := range []bool{false, true} {
		for _, tt := range []struct {
			name string
			raw  string
			want map[string]string
		}{
			{name: "SQL null"},
			{name: "empty object", raw: `{}`},
			{name: "JSON null", raw: `null`},
			{name: "log rule", raw: `{"main":"db.logs_*"}`, want: map[string]string{"main": "db.logs_*"}},
			{name: "profiling", raw: `{"sample":"db.samples","label":"db.labels"}`, want: map[string]string{"sample": "db.samples", "label": "db.labels"}},
		} {
			t.Run(fmt.Sprintf("virtual=%t/%s", virtual, tt.name), func(t *testing.T) {
				db := setupResultTableDetailMySQL(t)
				const tenantID = "tenant-physical"
				const entityTableID = "2_bklog.physical_entity"
				tableID := entityTableID
				seedMixedLogRoute(t, db, tenantID, entityTableID, models.StorageTypeDoris)
				if tt.raw != "" {
					execResultTableDetailSQL(t, db,
						`UPDATE metadata_dorisstorage SET physical_tables = ? WHERE table_id = ? AND bk_tenant_id = ?`,
						tt.raw, entityTableID, tenantID,
					)
				}
				if virtual {
					tableID = "2_bklog.physical_virtual"
					insertResultTable(t, db, tableID, tenantID, models.StorageTypeDoris, nil, "")
					insertDorisStorage(t, db, tableID, tenantID, 2, "", entityTableID)
				}

				// 同名表的其他租户配置不能覆盖当前物理表或历史快照。
				execResultTableDetailSQL(t, db,
					`UPDATE metadata_dorisstorage SET physical_tables = ? WHERE table_id = ? AND bk_tenant_id = ?`,
					`{"main":"other_tenant.logs"}`, entityTableID, "other-tenant",
				)
				execResultTableDetailSQL(t, db,
					`UPDATE metadata_storageclusterrecord SET physical_tables = ? WHERE table_id = ?`,
					`{"main":"db.old_*"}`, entityTableID,
				)
				profileTime, emptyTime := time.Unix(300, 0), time.Unix(400, 0)
				insertClusterRecord(t, db, 30, entityTableID, tenantID, 2, &profileTime, false)
				insertClusterRecord(t, db, 31, entityTableID, tenantID, 2, &emptyTime, false)
				execResultTableDetailSQL(t, db,
					`UPDATE metadata_storageclusterrecord SET physical_tables = ?, bkbase_table_id = 'history_rt' WHERE id = 30`,
					`{"sample":"db.old_samples","label":"db.old_labels"}`,
				)

				details, _, err := NewSpacePusher().composeLogTableIdDetail(
					tenantID, []string{tableID}, loadRouteClustersForTest(t, db, tenantID),
				)
				require.NoError(t, err)
				detail := details[tableID]
				require.NotNil(t, detail)
				assert.Equal(t, "mixed_doris_table", detail["db"])
				if len(tt.want) > 0 {
					assert.Equal(t, tt.want, detail["physical_tables"])
				} else {
					assert.NotContains(t, detail, "physical_tables")
				}
				history := detail["storage_cluster_records"].([]map[string]any)
				require.Len(t, history, 4)
				assert.Equal(t, "mixed_doris_table", history[0]["db"])
				assert.NotContains(t, history[0], "bkbase_table_id")
				assert.Equal(t, "history_rt", history[1]["db"])
				assert.Equal(t, "history_rt", history[1]["bkbase_table_id"])
				assert.NotContains(t, history[0], "physical_tables")
				assert.Equal(t, map[string]string{"sample": "db.old_samples", "label": "db.old_labels"}, history[1]["physical_tables"])
				assert.NotContains(t, history[2], "physical_tables") // ES 段即使有快照字段也不输出。
				assert.Equal(t, map[string]string{"main": "db.old_*"}, history[3]["physical_tables"])
			})
		}
	}
}

func TestDorisBindingAnalyzedFields(t *testing.T) {
	oldKey := cfg.ResultTableDetailKey
	cfg.ResultTableDetailKey = "test:result_table_detail:doris"
	t.Cleanup(func() { cfg.ResultTableDetailKey = oldKey })
	db := setupResultTableDetailMySQL(t)
	const tenant, entity, virtual = "tenant", "example.logs", "example.view"
	seedMixedLogRoute(t, db, tenant, entity, models.StorageTypeDoris)
	insertResultTable(t, db, virtual, tenant, models.StorageTypeDoris, nil, "")
	insertDorisStorage(t, db, virtual, tenant, 2, "", entity)
	execResultTableDetailSQL(t, db, `UPDATE metadata_dorisstorage SET physical_tables = ? WHERE table_id = ?`, `{"main":"db.current"}`, entity)
	execResultTableDetailSQL(t, db, `UPDATE metadata_storageclusterrecord SET physical_tables = ? WHERE id = 10`, `{"main":"db.old"}`)
	execResultTableDetailSQL(t, db, `UPDATE metadata_storageclusterrecord SET bkbase_table_id = 'previous_rt' WHERE id = 10`)
	execResultTableDetailSQL(t, db, `INSERT INTO metadata_vmresulttableconfig VALUES
		('tenant','logs','current','mixed_doris_table'), ('tenant','logs','old','previous_rt'),
		('other','logs','current','mixed_doris_table')`)
	execResultTableDetailSQL(t, db, `INSERT INTO metadata_dorisstoragebindingconfig VALUES
		(NULL,'example.logs','tenant','logs','current','Ok','doris-prod','{"main":"db.current"}','["body"]'),
		(NULL,'example.logs','tenant','logs','old','Ok','doris-prod','{"main":"db.old"}','["title"]'),
		(NULL,'example.logs','other','logs','current','Ok','doris-prod','{"main":"db.current"}','["other"]'),
		(NULL,'example.logs','tenant','logs','old','Ok','other','{"main":"db.old"}','["other"]'),
		(NULL,'example.logs','tenant','logs','old','Ok','doris-prod','{"main":"db.current"}','["other"]'),
		(NULL,'example.logs','tenant','logs','current','Terminated','doris-prod','{"main":"db.current"}','["other"]')`)

	setupStorageRedisForTest(t)
	setMultiTenantModeForTest(t, true)
	client := redis.GetStorageRedisInstance()
	readDetail := func(id string) map[string]any {
		t.Helper()
		var detail map[string]any
		require.NoError(t, json.Unmarshal([]byte(client.HGet(cfg.ResultTableDetailKey, id+"|"+tenant)), &detail))
		return detail
	}
	pusher := NewSpacePusher()
	require.NoError(t, pusher.PushTableIdDetail(tenant, []string{entity, virtual}, false))
	for _, id := range []string{entity, virtual} {
		detail := readDetail(id)
		assert.Equal(t, map[string]any{
			"main": map[string]any{"database": "db", "table": "current", "analyzed_fields": []any{"body"}},
		}, detail["physical_tables"])
		history := detail["storage_cluster_records"].([]any)
		assert.NotContains(t, history[0], "physical_tables")
		assert.Equal(t, map[string]any{
			"main": map[string]any{"database": "db", "table": "old", "analyzed_fields": []any{"title"}},
		}, history[1].(map[string]any)["physical_tables"])
	}
	execResultTableDetailSQL(t, db, `INSERT INTO metadata_dorisstoragebindingconfig VALUES
		(NULL,'example.logs','tenant','logs','current','Ok','doris-prod','{"main":"db.current"}','[]')`)
	require.NoError(t, pusher.PushTableIdDetail(tenant, []string{virtual}, false))
	assert.Equal(t, map[string]any{"main": "db.current"}, readDetail(virtual)["physical_tables"])
}

func TestComposeLogTableIdDetailDorisPhysicalTablesFollowCurrentStorage(t *testing.T) {
	for _, tt := range []struct {
		name      string
		clusterID uint
		physical  string
		wantID    uint
		want      map[string]string
	}{
		{name: "virtual override", clusterID: 2, physical: `{"main":"db.virtual_*"}`, wantID: 2, want: map[string]string{"main": "db.virtual_*"}},
		{name: "missing cluster uses origin", clusterID: 999, physical: `{"main":"db.unavailable"}`, wantID: 2, want: map[string]string{"sample": "db.samples", "label": "db.labels"}},
		{name: "different cluster does not inherit physical tables", clusterID: 3, physical: `{}`, wantID: 3},
	} {
		t.Run(tt.name, func(t *testing.T) {
			db := setupResultTableDetailMySQL(t)
			const tenantID = "tenant-physical-storage"
			const entityTableID = "2_bklog.physical_entity"
			const tableID = "2_bklog.physical_virtual"
			seedMixedLogRoute(t, db, tenantID, entityTableID, models.StorageTypeDoris)
			insertResultTable(t, db, tableID, tenantID, models.StorageTypeDoris, nil, "")
			insertDorisStorage(t, db, tableID, tenantID, tt.clusterID, "", entityTableID)
			insertCluster(t, db, tenantID, 3, "other-doris", models.StorageTypeDoris)
			execResultTableDetailSQL(t, db,
				`UPDATE metadata_dorisstorage SET physical_tables = ? WHERE table_id = ? AND bk_tenant_id = ?`,
				`{"sample":"db.samples","label":"db.labels"}`, entityTableID, tenantID,
			)
			execResultTableDetailSQL(t, db,
				`UPDATE metadata_dorisstorage SET physical_tables = ? WHERE table_id = ? AND bk_tenant_id = ?`,
				tt.physical, tableID, tenantID,
			)

			details, _, err := NewSpacePusher().composeLogTableIdDetail(
				tenantID, []string{tableID}, loadRouteClustersForTest(t, db, tenantID),
			)
			require.NoError(t, err)
			require.Contains(t, details, tableID)
			assert.Equal(t, tt.wantID, details[tableID]["storage_id"])
			if len(tt.want) > 0 {
				assert.Equal(t, tt.want, details[tableID]["physical_tables"])
			} else {
				assert.NotContains(t, details[tableID], "physical_tables")
			}
		})
	}
}

func TestComposeLogTableIdDetailESCurrentWithDorisPhysicalHistory(t *testing.T) {
	db := setupResultTableDetailMySQL(t)
	const tenantID = "tenant-es-physical-history"
	const tableID = "2_bklog.es_physical_history"
	seedMixedLogRoute(t, db, tenantID, tableID, models.StorageTypeES)
	execResultTableDetailSQL(t, db,
		`DELETE FROM metadata_dorisstorage WHERE table_id = ? AND bk_tenant_id = ?`,
		tableID, tenantID,
	)
	execResultTableDetailSQL(t, db,
		`UPDATE metadata_storageclusterrecord SET physical_tables = ?, bkbase_table_id = 'old_rt' WHERE table_id = ?`,
		`{"main":"db.old_*"}`, tableID,
	)

	details, _, err := NewSpacePusher().composeLogTableIdDetail(
		tenantID, []string{tableID}, loadRouteClustersForTest(t, db, tenantID),
	)
	require.NoError(t, err)
	detail := details[tableID]
	require.NotNil(t, detail)
	assert.NotContains(t, detail, "physical_tables")
	history := detail["storage_cluster_records"].([]map[string]any)
	require.Len(t, history, 2)
	assert.NotContains(t, history[0], "physical_tables")
	assert.NotContains(t, history[0], "bkbase_table_id")
	assert.Equal(t, "old_rt", history[1]["db"])
	assert.Equal(t, map[string]string{"main": "db.old_*"}, history[1]["physical_tables"])
}

func TestAccessVMRecordAndRecordRulePayloadsRemainCompatible(t *testing.T) {
	t.Run("metric routes only use AccessVMRecord", func(t *testing.T) {
		db := setupResultTableDetailMySQL(t)
		const tenantID = "tenant-metric"
		// 没有 AccessVMRecord 的候选表不生成指标查询路由。
		execResultTableDetailSQL(t, db,
			"INSERT INTO metadata_influxdbstorage (table_id, bk_tenant_id, influxdb_proxy_storage_id, `database`, real_table_name, partition_tag) VALUES (?, ?, ?, ?, ?, ?)",
			"metric.influx_only", tenantID, 1, "metric_db", "metric_measurement", "bk_target_ip,bk_cloud_id",
		)
		// default_storage 兼容旧值时，payload 仍以 AccessVMRecord 为准。
		execResultTableDetailSQL(t, db,
			"INSERT INTO metadata_influxdbstorage (table_id, bk_tenant_id, influxdb_proxy_storage_id, `database`, real_table_name, partition_tag) VALUES (?, ?, ?, ?, ?, ?)",
			"metric.vm", tenantID, 1, "must_not_leak", "must_not_leak", "must_not_leak",
		)
		insertCluster(t, db, tenantID, 6, "vm-prod", models.StorageTypeVM)
		// ClusterInfo 现在按租户全量预加载；VM 记录引用到同租户的
		// 非 VM 集群时，不能把它的名称当作 storage_name。
		insertCluster(t, db, tenantID, 9, "not-vm", models.StorageTypeES)
		insertCluster(t, db, "other-tenant", 7, "vm-other", models.StorageTypeVM)
		execResultTableDetailSQL(t, db,
			`INSERT INTO metadata_accessvmrecord (result_table_id, bk_tenant_id, vm_cluster_id, vm_result_table_id) VALUES (?, ?, ?, ?)`,
			"metric.vm", tenantID, 6, "vm_metric_target",
		)
		execResultTableDetailSQL(t, db,
			`INSERT INTO metadata_accessvmrecord (result_table_id, bk_tenant_id, vm_cluster_id, vm_result_table_id) VALUES (?, ?, ?, ?)`,
			"metric.vm", "other-tenant", 7, "wrong_vm_target",
		)
		execResultTableDetailSQL(t, db,
			`INSERT INTO metadata_accessvmrecord (result_table_id, bk_tenant_id, vm_cluster_id, vm_result_table_id) VALUES (?, ?, ?, ?)`,
			"metric.vm_wrong_type", tenantID, 9, "vm_wrong_type_target",
		)
		execResultTableDetailSQL(t, db,
			`INSERT INTO metadata_resulttableoption (table_id, bk_tenant_id, name, value, value_type) VALUES (?, ?, ?, ?, ?)`,
			"metric.vm", tenantID, models.CmdbLevelVmrt, "vm_cmdb_level", "string",
		)
		execResultTableDetailSQL(t, db,
			`INSERT INTO metadata_resulttableoption (table_id, bk_tenant_id, name, value, value_type) VALUES (?, ?, ?, ?, ?)`,
			"metric.vm", "other-tenant", models.CmdbLevelVmrt, "wrong_cmdb_level", "string",
		)
		metricTableIDs, err := NewSpacePusher().listMetricTableIDs(tenantID, nil)
		require.NoError(t, err)
		assert.Equal(t, []string{"metric.vm", "metric.vm_wrong_type"}, metricTableIDs)

		queryCount := 0
		db.Callback().Query().Before("gorm:query").Register("test:count_metric_storage_queries", func(*gorm.Scope) {
			queryCount++
		})
		clusterMap := loadRouteClustersForTest(t, db, tenantID)
		details, err := NewSpacePusher().getTableInfoForAccessVMRecord(
			tenantID, []string{"metric.influx_only", "metric.vm", "metric.vm_wrong_type"}, clusterMap,
		)

		require.NoError(t, err)
		assert.Equal(t, map[string]map[string]any{
			"metric.vm": {
				"vm_rt": "vm_metric_target", "storage_name": "vm-prod", "storage_id": uint(6),
				"cmdb_level_vm_rt": "vm_cmdb_level", "cluster_name": "", "db": "",
				"measurement": "", "tags_key": []string{}, "storage_type": models.StorageTypeVM,
			},
			"metric.vm_wrong_type": {
				"vm_rt": "vm_wrong_type_target", "storage_name": "", "storage_id": uint(9),
				"cmdb_level_vm_rt": "", "cluster_name": "", "db": "",
				"measurement": "", "tags_key": []string{}, "storage_type": models.StorageTypeVM,
			},
		}, details)
		assert.Equal(t, 3, queryCount)
	})

	t.Run("RecordRule payload", func(t *testing.T) {
		db := setupResultTableDetailMySQL(t)
		const tenantID = "tenant-record-rule"
		insertCluster(t, db, tenantID, 8, "record-vm", models.StorageTypeVM)
		execResultTableDetailSQL(t, db,
			`INSERT INTO metadata_recordrule (table_id, bk_tenant_id, vm_cluster_id, dst_vm_table_id, rule_metrics) VALUES (?, ?, ?, ?, ?)`,
			"record.rule", tenantID, 8, "vm_record_target", `{"first":"metric_one","second":"metric_two"}`,
		)
		execResultTableDetailSQL(t, db,
			`INSERT INTO metadata_recordrule (table_id, bk_tenant_id, vm_cluster_id, dst_vm_table_id, rule_metrics) VALUES (?, ?, ?, ?, ?)`,
			"record.other", "other-tenant", 8, "wrong_target", `{"wrong":"wrong_metric"}`,
		)

		clusterMap := loadRouteClustersForTest(t, db, tenantID)
		details, err := NewSpacePusher().composeRecordRuleTableIdDetail(tenantID, clusterMap, nil)

		require.NoError(t, err)
		assert.Equal(t, map[string]map[string]any{
			"record.rule": {
				"vm_rt": "vm_record_target", "storage_id": 8, "cluster_name": "",
				"storage_name": "record-vm", "db": "", "measurement": "", "tags_key": []string{},
				"fields":           []string{"metric_one", "metric_two"},
				"measurement_type": models.MeasurementTypeBkSplit, "bcs_cluster_id": "",
				"data_label": "", "labels": map[string]any{}, "storage_type": models.StorageTypeVM,
				"bk_data_id": nil,
			},
		}, details)
	})
}

func TestComposeLogTableIdDetailRequiresResultTableAndKeepsClaimedFallback(t *testing.T) {
	t.Run("virtual route uses origin history and keeps virtual metadata", func(t *testing.T) {
		db := setupResultTableDetailMySQL(t)
		const tenantID = "tenant-virtual"
		const virtualTableID = "2_bklog.virtual"
		const originTableID = "2_bklog.entity"
		virtualLabel := "virtual-label"
		insertResultTable(t, db, virtualTableID, tenantID, models.StorageTypeES, &virtualLabel, `{"kind":"virtual"}`)
		insertESStorage(t, db, virtualTableID, tenantID, 1, "", "", originTableID)
		insertESStorage(t, db, originTableID, tenantID, 1, "entity-index", "entity-source", "")
		insertDorisStorage(t, db, originTableID, tenantID, 2, "entity_doris", "")
		insertCluster(t, db, tenantID, 1, "virtual-es", models.StorageTypeES)
		insertCluster(t, db, tenantID, 2, "virtual-doris", models.StorageTypeDoris)
		esTime := time.Unix(100, 0)
		dorisTime := time.Unix(200, 0)
		insertClusterRecord(t, db, 1, originTableID, tenantID, 1, &esTime, false)
		insertClusterRecord(t, db, 2, originTableID, tenantID, 2, &dorisTime, false)
		execResultTableDetailSQL(t, db,
			`INSERT INTO metadata_resulttableoption (table_id, bk_tenant_id, name, value, value_type) VALUES (?, ?, ?, ?, ?)`,
			virtualTableID, tenantID, "need_add_time", "true", "bool",
		)
		execResultTableDetailSQL(t, db,
			`INSERT INTO metadata_esfieldqueryaliasoption (table_id, bk_tenant_id, field_path, query_alias, is_deleted) VALUES (?, ?, ?, ?, ?)`,
			virtualTableID, tenantID, "__ext.pod", "pod", false,
		)

		clusterMap := loadRouteClustersForTest(t, db, tenantID)
		details, claimed, err := NewSpacePusher().composeLogTableIdDetail(
			tenantID, []string{virtualTableID}, clusterMap,
		)
		require.NoError(t, err)
		assert.Contains(t, claimed, virtualTableID)
		detail := details[virtualTableID]
		assert.Equal(t, uint(1), detail["storage_id"])
		assert.Equal(t, "entity-index", detail["db"])
		assert.Equal(t, "entity-source", detail["source_type"])
		assert.Equal(t, "virtual-label", detail["data_label"])
		assert.Equal(t, map[string]any{"kind": "virtual"}, detail["labels"])
		assert.Equal(t, map[string]any{"need_add_time": true}, detail["options"])
		assert.Equal(t, map[string]string{"pod": "__ext.pod"}, detail["field_alias"])
		assert.Len(t, detail["storage_cluster_records"], 2)
	})

	t.Run("storage without ResultTable is ignored", func(t *testing.T) {
		db := setupResultTableDetailMySQL(t)
		const tenantID = "tenant-orphan"
		const tableID = "legacy_orphan"
		insertESStorage(t, db, tableID, tenantID, 1, "legacy-index", "legacy-source", "")
		queryCount := 0
		db.Callback().Query().Before("gorm:query").Register("test:count_storage_without_result_table_queries", func(*gorm.Scope) {
			queryCount++
		})

		details, claimed, err := NewSpacePusher().composeLogTableIdDetail(
			tenantID, []string{tableID}, &routeDetailClusters{all: true},
		)
		require.NoError(t, err)
		assert.Empty(t, claimed)
		assert.Empty(t, details)
		// ResultTable 未命中后立即结束，不再查询 ES/Doris Storage。
		assert.Equal(t, 1, queryCount)
	})

	t.Run("incomplete claimed log route cannot fall back to metrics", func(t *testing.T) {
		db := setupResultTableDetailMySQL(t)
		const tenantID = "tenant-incomplete"
		const tableID = "2_bklog.incomplete"
		insertResultTable(t, db, tableID, tenantID, models.StorageTypeES, nil, "")

		clusterMap := loadRouteClustersForTest(t, db, tenantID)
		details, claimed, err := NewSpacePusher().composeLogTableIdDetail(
			tenantID, []string{tableID}, clusterMap,
		)
		require.NoError(t, err)
		assert.Empty(t, details)
		assert.Contains(t, claimed, tableID)
	})

	for _, tt := range []struct {
		name      string
		tableID   string
		isDeleted bool
		isEnable  bool
	}{
		{name: "deleted RT", tableID: "2_bklog.deleted", isDeleted: true, isEnable: true},
		{name: "disabled RT", tableID: "2_bklog.disabled", isDeleted: false, isEnable: false},
	} {
		t.Run(tt.name+" is not composed", func(t *testing.T) {
			db := setupResultTableDetailMySQL(t)
			const tenantID = "tenant-inactive"
			insertResultTableWithState(
				t, db, tt.tableID, tenantID, models.StorageTypeES, nil, "", tt.isDeleted, tt.isEnable,
			)
			insertESStorage(t, db, tt.tableID, tenantID, 1, "inactive-index", "log", "")

			details, claimed, err := NewSpacePusher().composeLogTableIdDetail(
				tenantID, []string{tt.tableID}, &routeDetailClusters{all: true},
			)

			require.NoError(t, err)
			assert.Empty(t, details)
			// 生命周期失效的日志 RT 仍由日志侧拦截，避免增量刷新时回退到指标路由。
			assert.Contains(t, claimed, tt.tableID)
		})
	}
}

func TestClearRtDetailRemovesInactiveAndOrphanRoutes(t *testing.T) {
	db := setupResultTableDetailMySQL(t)
	setupStorageRedisForTest(t)
	setMultiTenantModeForTest(t, true)

	oldKey := cfg.ResultTableDetailKey
	cfg.ResultTableDetailKey = "test:result_table_detail:clear_orphan"
	t.Cleanup(func() { cfg.ResultTableDetailKey = oldKey })

	const tenantID = "tenant-orphan-clear"
	const esOrphanField = "legacy_es_orphan.__default__|tenant-orphan-clear"
	const dorisOrphanField = "legacy_doris_orphan.__default__|tenant-orphan-clear"
	const activeField = "active.log|tenant-orphan-clear"
	const deletedField = "deleted.log|tenant-orphan-clear"
	const disabledField = "disabled.log|tenant-orphan-clear"
	const staleField = "stale.__default__|tenant-orphan-clear"
	insertESStorage(t, db, "legacy_es_orphan", tenantID, 1, "legacy-index", "legacy-source", "")
	insertDorisStorage(t, db, "legacy_doris_orphan", tenantID, 2, "legacy_doris_table", "")
	insertResultTable(t, db, "active.log", tenantID, models.StorageTypeES, nil, "")
	insertResultTableWithState(t, db, "deleted.log", tenantID, models.StorageTypeES, nil, "", true, true)
	insertESStorage(t, db, "deleted.log", tenantID, 1, "deleted-index", "log", "")
	insertResultTableWithState(t, db, "disabled.log", tenantID, models.StorageTypeDoris, nil, "", false, false)
	insertDorisStorage(t, db, "disabled.log", tenantID, 2, "disabled_doris", "")

	client := redis.GetStorageRedisInstance()
	require.NoError(t, client.Delete(cfg.ResultTableDetailKey))
	require.NoError(t, client.HSet(cfg.ResultTableDetailKey, esOrphanField, `{"storage_type":"elasticsearch"}`))
	require.NoError(t, client.HSet(cfg.ResultTableDetailKey, dorisOrphanField, `{"storage_type":"bk_sql"}`))
	require.NoError(t, client.HSet(cfg.ResultTableDetailKey, activeField, `{"storage_type":"elasticsearch"}`))
	require.NoError(t, client.HSet(cfg.ResultTableDetailKey, deletedField, `{"storage_type":"elasticsearch"}`))
	require.NoError(t, client.HSet(cfg.ResultTableDetailKey, disabledField, `{"storage_type":"bk_sql"}`))
	require.NoError(t, client.HSet(cfg.ResultTableDetailKey, staleField, `{"storage_type":"elasticsearch"}`))

	(&SpaceRedisClearer{redisClient: client, dbClient: db}).ClearRtDetail()

	assert.Empty(t, client.HGet(cfg.ResultTableDetailKey, esOrphanField))
	assert.Empty(t, client.HGet(cfg.ResultTableDetailKey, dorisOrphanField))
	assert.NotEmpty(t, client.HGet(cfg.ResultTableDetailKey, activeField))
	assert.Empty(t, client.HGet(cfg.ResultTableDetailKey, deletedField))
	assert.Empty(t, client.HGet(cfg.ResultTableDetailKey, disabledField))
	assert.Empty(t, client.HGet(cfg.ResultTableDetailKey, staleField))
}

func TestPushTableIdDetailWith501LogRoutesUsesTwoFixedQueryBatches(t *testing.T) {
	db := setupResultTableDetailMySQL(t)
	setupStorageRedisForTest(t)
	setMultiTenantModeForTest(t, true)

	oldKey := cfg.ResultTableDetailKey
	cfg.ResultTableDetailKey = "test:result_table_detail:501"
	t.Cleanup(func() { cfg.ResultTableDetailKey = oldKey })

	const tenantID = "tenant-501"
	insertCluster(t, db, tenantID, 1, "batch-es", models.StorageTypeES)
	tableIDs := make([]string, resultTableDetailBatchSize+1)
	tx := db.Begin()
	require.NoError(t, tx.Error)
	for index := range tableIDs {
		tableID := fmt.Sprintf("batch_%03d.log", index)
		tableIDs[index] = tableID
		require.NoError(t, tx.Exec(
			`INSERT INTO metadata_resulttable (table_id, default_storage, data_label, labels, bk_tenant_id, is_deleted, is_enable) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			tableID, models.StorageTypeES, nil, []byte(""), tenantID, false, true,
		).Error)
		require.NoError(t, tx.Exec(
			`INSERT INTO metadata_esstorage (table_id, bk_tenant_id, storage_cluster_id, source_type, index_set, origin_table_id) VALUES (?, ?, ?, ?, ?, ?)`,
			tableID, tenantID, 1, "log", fmt.Sprintf("index_%03d", index), "",
		).Error)
	}
	require.NoError(t, tx.Commit().Error)

	queryCount := 0
	clusterQueryCount := 0
	db.Callback().Query().Before("gorm:query").Register("test:count_501_route_queries", func(scope *gorm.Scope) {
		queryCount++
		if scope.TableName() == (storage.ClusterInfo{}).TableName() {
			clusterQueryCount++
		}
	})
	client := redis.GetStorageRedisInstance()
	require.NoError(t, client.Delete(cfg.ResultTableDetailKey))

	require.NoError(t, NewSpacePusher().PushTableIdDetail(tenantID, tableIDs, false))

	// ClusterInfo 在租户入口只查询一次；每个日志批次固定查询 RT、ES、Doris、
	// option、alias、Record 共 6 次。claimed 表不再进入指标组装。
	assert.Equal(t, 13, queryCount)
	assert.Equal(t, 1, clusterQueryCount)
	assert.Len(t, client.HGetAll(cfg.ResultTableDetailKey), resultTableDetailBatchSize+1)
}

func TestClaimedLogRouteDoesNotTriggerMetricSideEffects(t *testing.T) {
	db := setupResultTableDetailMySQL(t)
	setupStorageRedisForTest(t)
	setMultiTenantModeForTest(t, true)

	oldKey := cfg.ResultTableDetailKey
	cfg.ResultTableDetailKey = "test:result_table_detail:claimed_metric"
	t.Cleanup(func() { cfg.ResultTableDetailKey = oldKey })

	const tenantID = "tenant-claimed-metric"
	const claimedTableID = "2_bklog.claimed"
	const claimedRedisField = claimedTableID + "|" + tenantID
	const recordRuleTableID = "record.side_effect"
	const recordRuleRedisField = recordRuleTableID + "|" + tenantID
	insertResultTable(t, db, claimedTableID, tenantID, models.StorageTypeES, nil, "")
	// 即使异常残留了 AccessVMRecord，claimed 日志表也会直接从指标候选中排除，
	// 不再触发指标组装或附带刷新 RecordRule。
	execResultTableDetailSQL(t, db,
		`INSERT INTO metadata_accessvmrecord (result_table_id, bk_tenant_id, vm_cluster_id, vm_result_table_id) VALUES (?, ?, ?, ?)`,
		claimedTableID, tenantID, 8, "stale_vm_target",
	)
	insertCluster(t, db, tenantID, 8, "record-vm", models.StorageTypeVM)
	execResultTableDetailSQL(t, db,
		`INSERT INTO metadata_recordrule (table_id, bk_tenant_id, vm_cluster_id, dst_vm_table_id, rule_metrics) VALUES (?, ?, ?, ?, ?)`,
		recordRuleTableID, tenantID, 8, "vm_record_target", `{"metric":"metric_name"}`,
	)

	client := redis.GetStorageRedisInstance()
	require.NoError(t, client.Delete(cfg.ResultTableDetailKey))
	const oldLogRoute = `{"storage_type":"elasticsearch","old":true}`
	require.NoError(t, client.HSet(cfg.ResultTableDetailKey, claimedRedisField, oldLogRoute))

	require.NoError(t, NewSpacePusher().PushTableIdDetail(tenantID, []string{claimedTableID}, false))

	assert.Equal(t, oldLogRoute, client.HGet(cfg.ResultTableDetailKey, claimedRedisField))
	assert.Empty(t, client.HGet(cfg.ResultTableDetailKey, recordRuleRedisField))
}

func TestPushTableIdDetailNormalizesTenantKeyAndHonorsPublishSwitch(t *testing.T) {
	db := setupResultTableDetailMySQL(t)
	setupStorageRedisForTest(t)
	setMultiTenantModeForTest(t, true)

	oldKey := cfg.ResultTableDetailKey
	oldChannel := cfg.ResultTableDetailChannel
	cfg.ResultTableDetailKey = "test:result_table_detail:push"
	cfg.ResultTableDetailChannel = "test:result_table_detail:push:channel"
	t.Cleanup(func() {
		cfg.ResultTableDetailKey = oldKey
		cfg.ResultTableDetailChannel = oldChannel
	})

	const tenantID = "tenant-publish"
	const tableID = "legacy_publish"
	const redisField = "legacy_publish.__default__|tenant-publish"
	insertResultTable(t, db, tableID, tenantID, models.StorageTypeES, nil, "")
	insertESStorage(t, db, tableID, tenantID, 1, "publish-index-v1", "log", "")
	insertCluster(t, db, tenantID, 1, "publish-es", models.StorageTypeES)

	client := redis.GetStorageRedisInstance()
	require.NoError(t, client.Delete(cfg.ResultTableDetailKey))
	pubsub := client.Client.Subscribe(context.Background(), cfg.ResultTableDetailChannel)
	t.Cleanup(func() { _ = pubsub.Close() })
	_, err := pubsub.Receive(context.Background())
	require.NoError(t, err)

	require.NoError(t, NewSpacePusher().PushTableIdDetail(tenantID, []string{tableID}, false))
	assert.NotEmpty(t, client.HGet(cfg.ResultTableDetailKey, redisField))
	noPublishContext, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	_, receiveErr := pubsub.ReceiveMessage(noPublishContext)
	cancel()
	assert.Error(t, receiveErr)
	require.NoError(t, pubsub.Close())

	execResultTableDetailSQL(t, db,
		`UPDATE metadata_esstorage SET index_set = ? WHERE table_id = ? AND bk_tenant_id = ?`,
		"publish-index-v2", tableID, tenantID,
	)
	pubsub = client.Client.Subscribe(context.Background(), cfg.ResultTableDetailChannel)
	_, err = pubsub.Receive(context.Background())
	require.NoError(t, err)
	require.NoError(t, NewSpacePusher().PushTableIdDetail(tenantID, []string{tableID}, true))
	publishContext, publishCancel := context.WithTimeout(context.Background(), time.Second)
	message, receiveErr := pubsub.ReceiveMessage(publishContext)
	publishCancel()
	require.NoError(t, receiveErr)
	assert.Equal(t, redisField, message.Payload)
}

func TestNormalizeLogTableID(t *testing.T) {
	tests := []struct {
		name    string
		tableID string
		want    string
		valid   bool
	}{
		{name: "empty", tableID: "", want: "", valid: false},
		{name: "single part", tableID: "bklog_index", want: "bklog_index.__default__", valid: true},
		{name: "two parts", tableID: "bklog.index", want: "bklog.index", valid: true},
		{name: "too many parts", tableID: "bklog.index.__default__", want: "", valid: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, valid := normalizeLogTableID(tt.tableID)
			assert.Equal(t, tt.valid, valid)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestStorageRecordEnableTimestamp(t *testing.T) {
	enableTime := time.Unix(1_720_000_000, 987_654_321)

	assert.Equal(t, int64(0), storageRecordEnableTimestamp(storage.ClusterRecord{}))
	assert.Equal(t, enableTime.Unix(), storageRecordEnableTimestamp(storage.ClusterRecord{EnableTime: &enableTime}))
}

func TestSortStorageClusterRecordsKeepsRepeatedSegmentsAndUsesIDAsTieBreaker(t *testing.T) {
	older := time.Unix(100, 0)
	newerLowPrecision := time.Unix(200, 100)
	newerHighPrecision := time.Unix(200, 200)
	sameHighPrecision := time.Unix(200, 200)
	records := []storage.ClusterRecord{
		{ID: 10, ClusterID: 10, EnableTime: &older},
		{ID: 99, ClusterID: 20, EnableTime: &newerLowPrecision},
		{ID: 1, ClusterID: 10, EnableTime: &newerHighPrecision},
		{ID: 2, ClusterID: 40, EnableTime: &sameHighPrecision},
		{ID: 100, ClusterID: 30, EnableTime: nil},
	}

	sortStorageClusterRecords(records)

	// 完整时间精度优先；时间完全相同时才按 ID DESC。ID=1 虽小于 99，
	// 但 enable_time 晚 100ns，仍应排在其前面。
	assert.Equal(t, []uint{2, 1, 99, 10, 100}, []uint{records[0].ID, records[1].ID, records[2].ID, records[3].ID, records[4].ID})
	assert.Equal(t, []int64{40, 10, 20, 10, 30}, []int64{records[0].ClusterID, records[1].ClusterID, records[2].ClusterID, records[3].ClusterID, records[4].ClusterID})
}

func TestChunkTableIDDetailsWith501Records(t *testing.T) {
	details := make(map[string]map[string]any, resultTableDetailBatchSize+1)
	for index := 0; index <= resultTableDetailBatchSize; index++ {
		tableID := fmt.Sprintf("table_%03d.__default__", index)
		details[tableID] = map[string]any{"index": index}
	}

	batches := chunkTableIDDetails(details, resultTableDetailBatchSize)
	require.Len(t, batches, 2)
	assert.Len(t, batches[0], resultTableDetailBatchSize)
	assert.Len(t, batches[1], 1)
	assert.Contains(t, batches[0], "table_000.__default__")
	assert.Contains(t, batches[1], fmt.Sprintf("table_%03d.__default__", resultTableDetailBatchSize))
}

func TestChunkResultTableIDsWith501Records(t *testing.T) {
	tableIDs := make([]string, resultTableDetailBatchSize+1)
	for index := range tableIDs {
		tableIDs[index] = fmt.Sprintf("table_%03d.__default__", index)
	}

	batches := chunkResultTableIDs(tableIDs)
	require.Len(t, batches, 2)
	assert.Len(t, batches[0], resultTableDetailBatchSize)
	assert.Equal(t, []string{fmt.Sprintf("table_%03d.__default__", resultTableDetailBatchSize)}, batches[1])
}

func TestUniqueSortedTableIDs(t *testing.T) {
	assert.Equal(
		t,
		[]string{"a.__default__", "b.__default__"},
		uniqueSortedTableIDs([]string{"b.__default__", "", "a.__default__", "b.__default__"}),
	)
}
