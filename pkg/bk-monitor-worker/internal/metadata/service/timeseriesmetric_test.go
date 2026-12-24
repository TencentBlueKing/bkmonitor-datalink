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
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"regexp"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	gomonkey "github.com/agiledragon/gomonkey/v2"
	"github.com/jinzhu/gorm"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/config"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/internal/metadata/models/customreport"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/store/mysql"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/utils/jsonx"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/utils/mocker"
)

const (
	testGroupID  = 100
	testTableID  = "test_is_active.__default__"
	testTenantID = "system"
)

func mockMetricUpdates(t *testing.T) sqlmock.Sqlmock {
	t.Helper()
	sqlDB, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { sqlDB.Close() })
	db, err := gorm.Open("mysql", sqlDB)
	require.NoError(t, err)
	patches := gomonkey.NewPatches()
	t.Cleanup(patches.Reset)
	patches.ApplyFuncReturn(mysql.OpenDBSession, &mysql.DBSession{DB: db}, nil)
	patches.ApplyGlobalVar(&config.GlobalTimeSeriesMetricExpiredSeconds, 30*24*3600)
	return mock
}

func TestMetricLastModifyTime(t *testing.T) {
	require.Equal(t, time.Unix(1, 0), metricLastModifyTime(int64(1)))
	require.Equal(t, time.Unix(1, 0), metricLastModifyTime(1.5))
	for _, value := range []any{nil, int64(0), int64(-1), 0.0, -1.5, 0.9, int64(1_700_000_000_000), 1_700_000_000_000.0} {
		before := time.Now().Truncate(time.Second)
		got := metricLastModifyTime(value)
		assert.WithinRange(t, got, before, time.Now().Truncate(time.Second), "value=%T(%v)", value, value)
		assert.Zero(t, got.Nanosecond())
	}
}

func TestMetricLastModifyTimeUpperBound(t *testing.T) {
	const maxUTC int64 = 253402300799
	original := time.Local
	t.Cleanup(func() { time.Local = original })
	for _, tc := range []struct {
		zone *time.Location
		max  int64
	}{
		{time.UTC, maxUTC},
		{time.FixedZone("UTC+8", 8*3600), maxUTC - 8*3600},
	} {
		time.Local = tc.zone
		for _, value := range []any{tc.max, float64(tc.max)} {
			assert.Equal(t, time.Unix(tc.max, 0), metricLastModifyTime(value))
		}
		for _, value := range []any{tc.max + 1, float64(tc.max + 1), float64(maxUTC) + 0.5} {
			before := time.Now().Truncate(time.Second)
			got := metricLastModifyTime(value)
			assert.WithinRange(t, got, before, time.Now().Truncate(time.Second), "%s %T", tc.zone, value)
			assert.Zero(t, got.Nanosecond())
		}
	}
}

func TestBulkUpdateMetricsByKeysModifyTime(t *testing.T) {
	mock := mockMetricUpdates(t)
	old := time.Unix(1700000000, 0)
	bkdataTime := old.Add(24 * time.Hour)
	redisTime := old.Add(30 * 24 * time.Hour)
	rows := sqlmock.NewRows([]string{"field_id", "field_name", "field_scope", "tag_list", "last_modify_time", "is_active"}).
		AddRow(11, "requests", "a", `["target"]`, old, true).
		AddRow(12, "requests", "b", `["target"]`, old, true).
		AddRow(13, "recent", "default", `["target"]`, old, true).
		AddRow(14, "disabled", "default", `["target"]`, time.Time{}, true).
		AddRow(15, "missing", "default", `["target"]`, old, true)
	mock.ExpectQuery("SELECT .* FROM `metadata_timeseriesmetric`").WithArgs(testGroupID).WillReturnRows(rows)
	metrics := map[string]map[string]any{
		metricKey("requests", "a"): {"last_modify_time": bkdataTime.Unix()},
		metricKey("requests", "b"): {"last_modify_time": float64(redisTime.Unix()) + 0.5},
		metricKey("recent", ""):    {"last_modify_time": bkdataTime.Unix() - 1},
		metricKey("disabled", ""):  {"last_modify_time": int64(0), "is_active": false},
		metricKey("missing", ""):   {},
	}
	// 禁用指标单独更新，显式的 Unix 零点不应被回退值替换。
	mock.ExpectBegin()
	mock.ExpectExec("UPDATE `metadata_timeseriesmetric` SET .*is_active.*last_modify_time.*tag_list.*WHERE").
		WithArgs(false, time.Unix(0, 0).UTC(), `["target"]`, 14).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	// 满 24 小时和 30 天的指标按各自上报时间写入，差一秒满 24 小时的指标跳过。
	mock.ExpectExec(regexp.QuoteMeta("UPDATE metadata_timeseriesmetric SET last_modify_time = CASE field_id "+
		"WHEN ? THEN ? WHEN ? THEN ? WHEN ? THEN ? ELSE last_modify_time END WHERE group_id = ? AND field_id IN (?,?,?)")).
		WithArgs(11, bkdataTime, 12, redisTime, 15, sqlmock.AnyArg(), testGroupID, 11, 12, 15).
		WillReturnResult(sqlmock.NewResult(0, 3))

	svc := &TimeSeriesMetricSvc{}
	keys := []string{metricKey("requests", "a"), metricKey("requests", "b"), metricKey("recent", ""),
		metricKey("disabled", ""), metricKey("missing", "")}
	updated, err := svc.BulkUpdateMetricsByKeys(context.Background(), testTenantID, metrics, keys, testGroupID, true)
	require.NoError(t, err)
	require.True(t, updated)
	require.NoError(t, mock.ExpectationsWereMet())
}

func mockTwoMetricBatches(mock sqlmock.Sqlmock) (map[string]map[string]any, []string) {
	old := time.Unix(1700000000, 0)
	rows := sqlmock.NewRows([]string{"field_id", "field_name", "tag_list", "last_modify_time", "is_active"})
	metrics := make(map[string]map[string]any)
	var keys []string
	for i := 0; i <= config.DefaultDBFilterSize; i++ {
		name := fmt.Sprintf("metric_%d", i)
		rows.AddRow(i+1, name, `["target"]`, old, true)
		key := metricKey(name, "")
		keys = append(keys, key)
		metrics[key] = map[string]any{"last_modify_time": old.Add(24*time.Hour).Unix() + int64(i)}
	}
	mock.ExpectQuery("SELECT .* FROM `metadata_timeseriesmetric`").WithArgs(testGroupID).WillReturnRows(rows)
	return metrics, keys
}

func TestBulkUpdateMetricsByKeysPartialBatchFailure(t *testing.T) {
	mock := mockMetricUpdates(t)
	metrics, keys := mockTwoMetricBatches(mock)
	mock.ExpectExec("UPDATE metadata_timeseriesmetric SET last_modify_time = CASE field_id").
		WillReturnResult(sqlmock.NewResult(0, int64(config.DefaultDBFilterSize)))
	mock.ExpectExec("UPDATE metadata_timeseriesmetric SET last_modify_time = CASE field_id").
		WillReturnError(gorm.ErrInvalidTransaction)

	svc := &TimeSeriesMetricSvc{}
	updated, err := svc.BulkUpdateMetricsByKeys(context.Background(), testTenantID, metrics, keys, testGroupID, true)
	require.ErrorIs(t, err, gorm.ErrInvalidTransaction)
	require.True(t, updated, "后续批次失败时仍需推送已提交的变更")
	require.NoError(t, mock.ExpectationsWereMet())
}

type cancelAfterMetricBatch struct {
	driver.Result
	cancel context.CancelFunc
}

func (r cancelAfterMetricBatch) RowsAffected() (int64, error) {
	r.cancel()
	return r.Result.RowsAffected()
}

func TestBulkUpdateMetricsByKeysCancelBetweenRows(t *testing.T) {
	mock := mockMetricUpdates(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rows := sqlmock.NewRows([]string{"field_id", "field_name", "tag_list", "is_active"}).
		AddRow(1, "a", `["target"]`, false).
		AddRow(2, "b", `["target"]`, false)
	mock.ExpectQuery("SELECT .* FROM `metadata_timeseriesmetric`").WithArgs(testGroupID).WillReturnRows(rows)
	mock.ExpectBegin()
	mock.ExpectExec("UPDATE `metadata_timeseriesmetric` SET .*is_active").
		WillReturnResult(cancelAfterMetricBatch{sqlmock.NewResult(0, 1), cancel})
	mock.ExpectCommit()

	keys := []string{metricKey("a", ""), metricKey("b", "")}
	metrics := map[string]map[string]any{keys[0]: {"is_active": true}, keys[1]: {"is_active": true}}
	svc := &TimeSeriesMetricSvc{}
	updated, err := svc.BulkUpdateMetricsByKeys(ctx, testTenantID, metrics, keys, testGroupID, true)
	require.ErrorIs(t, err, context.Canceled)
	require.True(t, updated)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestBulkUpdateMetricsByKeysCancelBetweenBatches(t *testing.T) {
	mock := mockMetricUpdates(t)
	metrics, keys := mockTwoMetricBatches(mock)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	mock.ExpectExec("UPDATE metadata_timeseriesmetric SET last_modify_time = CASE field_id").
		WillReturnResult(cancelAfterMetricBatch{sqlmock.NewResult(0, config.DefaultDBFilterSize), cancel})

	svc := &TimeSeriesMetricSvc{}
	updated, err := svc.BulkUpdateMetricsByKeys(ctx, testTenantID, metrics, keys, testGroupID, true)
	require.ErrorIs(t, err, context.Canceled)
	require.True(t, updated)
	require.NoError(t, mock.ExpectationsWereMet())
}

// setupTestData 设置测试数据，返回清理函数
func setupTestData(t *testing.T, groupID uint, metrics []customreport.TimeSeriesMetric) func() {
	mocker.InitTestDBConfig("../../../bmw_test.yaml")
	db := mysql.GetDBSession().DB

	// 清理旧数据
	db.Delete(&customreport.TimeSeriesMetric{}, "group_id = ?", groupID)

	// 创建测试数据
	for _, metric := range metrics {
		// 确保所有必需字段都有默认值
		if metric.Label == "" {
			metric.Label = ""
		}
		if metric.LastIndex == 0 {
			metric.LastIndex = 0
		}
		if metric.LastModifyTime.IsZero() {
			metric.LastModifyTime = time.Now()
		}
		if metric.FieldConfig == "" {
			metric.FieldConfig = "{}"
		}
		if metric.FieldScope == "" {
			metric.FieldScope = "default"
		}

		// 记录原始的 IsActive 值
		originalIsActive := metric.IsActive

		// 使用原生 SQL 插入，避免 GORM 的默认值干扰
		// 直接插入所有字段，包括 is_active
		err := db.Exec(`
			INSERT INTO metadata_timeseriesmetric 
			(group_id, scope_id, table_id, field_name, tag_list, last_modify_time, last_index, label, is_active, field_config, field_scope)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		`, metric.GroupID, metric.ScopeID, metric.TableID, metric.FieldName, metric.TagList,
			metric.LastModifyTime, metric.LastIndex, metric.Label, originalIsActive, metric.FieldConfig, metric.FieldScope).Error
		require.NoError(t, err)

		// 验证插入是否成功
		var checkMetric customreport.TimeSeriesMetric
		err = db.Where("group_id = ? AND field_name = ?", metric.GroupID, metric.FieldName).First(&checkMetric).Error
		require.NoError(t, err)
		if !originalIsActive {
			require.False(t, checkMetric.IsActive, fmt.Sprintf("Failed to set is_active=false for metric %s", metric.FieldName))
		}
	}

	// 返回清理函数
	return func() {
		db.Delete(&customreport.TimeSeriesMetric{}, "group_id = ?", groupID)
	}
}

// createMetricInfo 创建测试用的 metricInfo
func createMetricInfo(fieldName string, currTime int64) map[string]any {
	return map[string]any{
		"field_name":       fieldName,
		"last_modify_time": float64(currTime),
		"tag_value_list": map[string]any{
			"endpoint": map[string]any{
				"last_update_time": currTime,
				"values":           []any{},
			},
			"target": map[string]any{
				"last_update_time": currTime,
				"values":           []any{},
			},
		},
		"is_active": true, // 从 Redis/BkData 获取的指标都是活跃的
	}
}

// TestCreateMetricWithIsActiveTrue 测试新创建的指标，is_active 字段应该设置为 True
func TestCreateMetricWithIsActiveTrue(t *testing.T) {
	cleanup := setupTestData(t, testGroupID, []customreport.TimeSeriesMetric{})
	defer cleanup()

	currTime := time.Now().Unix()
	metricInfoList := []map[string]any{
		createMetricInfo("new_metric1", currTime),
	}

	svc := &TimeSeriesMetricSvc{}
	_, err := svc.BulkRefreshTSMetrics(testTenantID, testGroupID, testTableID, metricInfoList, true)
	require.NoError(t, err)

	// 验证新创建的指标存在且 is_active=True
	db := mysql.GetDBSession().DB
	var newMetric customreport.TimeSeriesMetric
	err = customreport.NewTimeSeriesMetricQuerySet(db).GroupIDEq(testGroupID).FieldNameEq("new_metric1").One(&newMetric)
	require.NoError(t, err)
	assert.True(t, newMetric.IsActive, "newly created metric should have is_active=true")

	// 验证总数
	var count int64
	db.Model(&customreport.TimeSeriesMetric{}).Where("group_id = ?", testGroupID).Count(&count)
	assert.Equal(t, int64(1), count)
}

// TestUpdateExistingMetricToActive 测试更新已存在的指标，如果指标在返回列表中，is_active 应该更新为 True
func TestUpdateExistingMetricToActive(t *testing.T) {
	tagListStr, _ := jsonx.MarshalString([]string{"tag1", "tag2"})
	cleanup := setupTestData(t, testGroupID, []customreport.TimeSeriesMetric{
		{
			GroupID:   testGroupID,
			TableID:   "test_is_active.metric3",
			FieldName: "metric3",
			TagList:   tagListStr,
			IsActive:  false, // 原本是非活跃状态
		},
	})
	defer cleanup()

	currTime := time.Now().Unix()
	// metric3 原本是 is_active=False，现在在返回列表中，应该更新为 True
	metricInfoList := []map[string]any{
		createMetricInfo("metric3", currTime),
	}

	// 验证更新前 metric3 是 False
	db := mysql.GetDBSession().DB
	var metric3Before customreport.TimeSeriesMetric
	err := customreport.NewTimeSeriesMetricQuerySet(db).GroupIDEq(testGroupID).FieldNameEq("metric3").One(&metric3Before)
	require.NoError(t, err)
	assert.False(t, metric3Before.IsActive, "metric3 should be false before update")

	svc := &TimeSeriesMetricSvc{}
	_, err = svc.BulkRefreshTSMetrics(testTenantID, testGroupID, testTableID, metricInfoList, true)
	require.NoError(t, err)

	// 验证更新后 metric3 是 True
	var metric3After customreport.TimeSeriesMetric
	err = customreport.NewTimeSeriesMetricQuerySet(db).GroupIDEq(testGroupID).FieldNameEq("metric3").One(&metric3After)
	require.NoError(t, err)
	assert.True(t, metric3After.IsActive, "metric3 should be true after update")
}

// TestRestoreDisabledMetric 测试被用户禁用的指标再次被发现后恢复 scope 并清空禁用配置
func TestRestoreDisabledMetric(t *testing.T) {
	tagListStr, _ := jsonx.MarshalString([]string{"tag1", "tag2"})
	cleanup := setupTestData(t, testGroupID, []customreport.TimeSeriesMetric{
		{
			GroupID:     testGroupID,
			ScopeID:     DISABLE_SCOPE_ID,
			TableID:     "test_is_active.metric_disabled",
			FieldName:   "metric_disabled",
			TagList:     tagListStr,
			FieldConfig: `{"disabled":true}`,
			IsActive:    true,
		},
	})
	defer cleanup()

	const restoredScopeID = uint(123)
	metricInfo := createMetricInfo("metric_disabled", time.Now().Unix())
	metricInfo["scope_id"] = restoredScopeID

	svc := &TimeSeriesMetricSvc{}
	needPush, err := svc.BulkRefreshTSMetrics(
		testTenantID,
		testGroupID,
		testTableID,
		[]map[string]any{metricInfo},
		true,
	)
	require.NoError(t, err)
	assert.True(t, needPush)

	db := mysql.GetDBSession().DB
	var restoredMetric customreport.TimeSeriesMetric
	err = customreport.NewTimeSeriesMetricQuerySet(db).
		GroupIDEq(testGroupID).
		FieldNameEq("metric_disabled").
		One(&restoredMetric)
	require.NoError(t, err)
	assert.Equal(t, restoredScopeID, restoredMetric.ScopeID)
	assert.JSONEq(t, "{}", restoredMetric.FieldConfig)
	assert.True(t, restoredMetric.IsActive)
}

// TestSetMetricToInactiveWhenNotInList 测试不在返回列表中的已存在指标，is_active 应该设置为 False
func TestSetMetricToInactiveWhenNotInList(t *testing.T) {
	tagListStr, _ := jsonx.MarshalString([]string{"tag1", "tag2"})
	cleanup := setupTestData(t, testGroupID, []customreport.TimeSeriesMetric{
		{
			GroupID:   testGroupID,
			TableID:   "test_is_active.metric1",
			FieldName: "metric1",
			TagList:   tagListStr,
			IsActive:  true,
		},
		{
			GroupID:   testGroupID,
			TableID:   "test_is_active.metric2",
			FieldName: "metric2",
			TagList:   tagListStr,
			IsActive:  true,
		},
		{
			GroupID:   testGroupID,
			TableID:   "test_is_active.metric3",
			FieldName: "metric3",
			TagList:   tagListStr,
			IsActive:  false,
		},
	})
	defer cleanup()

	currTime := time.Now().Unix()
	// 只返回 metric1，metric2 和 metric3 不在列表中
	metricInfoList := []map[string]any{
		createMetricInfo("metric1", currTime),
	}

	// 验证更新前 metric2 是 True
	db := mysql.GetDBSession().DB
	var metric2Before customreport.TimeSeriesMetric
	err := customreport.NewTimeSeriesMetricQuerySet(db).GroupIDEq(testGroupID).FieldNameEq("metric2").One(&metric2Before)
	require.NoError(t, err)
	assert.True(t, metric2Before.IsActive, "metric2 should be true before update")

	svc := &TimeSeriesMetricSvc{}
	_, err = svc.BulkRefreshTSMetrics(testTenantID, testGroupID, testTableID, metricInfoList, true)
	require.NoError(t, err)

	// 验证 metric1 仍然是 True（在列表中）
	var metric1 customreport.TimeSeriesMetric
	err = customreport.NewTimeSeriesMetricQuerySet(db).GroupIDEq(testGroupID).FieldNameEq("metric1").One(&metric1)
	require.NoError(t, err)
	assert.True(t, metric1.IsActive, "metric1 should be true (in the list)")

	// 验证 metric2 更新为 False（不在列表中）
	var metric2After customreport.TimeSeriesMetric
	err = customreport.NewTimeSeriesMetricQuerySet(db).GroupIDEq(testGroupID).FieldNameEq("metric2").One(&metric2After)
	require.NoError(t, err)
	assert.False(t, metric2After.IsActive, "metric2 should be false (not in the list)")

	// 验证 metric3 仍然是 False（不在列表中，且原本就是 False）
	var metric3 customreport.TimeSeriesMetric
	err = customreport.NewTimeSeriesMetricQuerySet(db).GroupIDEq(testGroupID).FieldNameEq("metric3").One(&metric3)
	require.NoError(t, err)
	assert.False(t, metric3.IsActive, "metric3 should be false (not in the list)")
}

// TestMixedScenarioActiveAndInactive 测试混合场景：部分指标在返回列表中，部分不在
func TestMixedScenarioActiveAndInactive(t *testing.T) {
	tagListStr, _ := jsonx.MarshalString([]string{"tag1", "tag2"})
	cleanup := setupTestData(t, testGroupID, []customreport.TimeSeriesMetric{
		{
			GroupID:   testGroupID,
			TableID:   "test_is_active.metric1",
			FieldName: "metric1",
			TagList:   tagListStr,
			IsActive:  true,
		},
		{
			GroupID:   testGroupID,
			TableID:   "test_is_active.metric2",
			FieldName: "metric2",
			TagList:   tagListStr,
			IsActive:  true,
		},
		{
			GroupID:   testGroupID,
			TableID:   "test_is_active.metric3",
			FieldName: "metric3",
			TagList:   tagListStr,
			IsActive:  false,
		},
	})
	defer cleanup()

	currTime := time.Now().Unix()
	// 返回 metric1 和 metric2，不返回 metric3
	metricInfoList := []map[string]any{
		createMetricInfo("metric1", currTime),
		createMetricInfo("metric2", currTime),
	}

	svc := &TimeSeriesMetricSvc{}
	_, err := svc.BulkRefreshTSMetrics(testTenantID, testGroupID, testTableID, metricInfoList, true)
	require.NoError(t, err)

	// 验证在列表中的指标是 True
	db := mysql.GetDBSession().DB
	var metric1 customreport.TimeSeriesMetric
	err = customreport.NewTimeSeriesMetricQuerySet(db).GroupIDEq(testGroupID).FieldNameEq("metric1").One(&metric1)
	require.NoError(t, err)
	assert.True(t, metric1.IsActive, "metric1 should be true (in the list)")

	var metric2 customreport.TimeSeriesMetric
	err = customreport.NewTimeSeriesMetricQuerySet(db).GroupIDEq(testGroupID).FieldNameEq("metric2").One(&metric2)
	require.NoError(t, err)
	assert.True(t, metric2.IsActive, "metric2 should be true (in the list)")

	// 验证不在列表中的指标是 False
	var metric3 customreport.TimeSeriesMetric
	err = customreport.NewTimeSeriesMetricQuerySet(db).GroupIDEq(testGroupID).FieldNameEq("metric3").One(&metric3)
	require.NoError(t, err)
	assert.False(t, metric3.IsActive, "metric3 should be false (not in the list)")
}

// TestCreateAndUpdateMetricsTogether 测试同时创建新指标和更新已存在指标的场景
func TestCreateAndUpdateMetricsTogether(t *testing.T) {
	tagListStr, _ := jsonx.MarshalString([]string{"tag1", "tag2"})
	cleanup := setupTestData(t, testGroupID, []customreport.TimeSeriesMetric{
		{
			GroupID:   testGroupID,
			TableID:   "test_is_active.metric1",
			FieldName: "metric1",
			TagList:   tagListStr,
			IsActive:  true,
		},
		{
			GroupID:   testGroupID,
			TableID:   "test_is_active.metric2",
			FieldName: "metric2",
			TagList:   tagListStr,
			IsActive:  true,
		},
		{
			GroupID:   testGroupID,
			TableID:   "test_is_active.metric3",
			FieldName: "metric3",
			TagList:   tagListStr,
			IsActive:  false,
		},
	})
	defer cleanup()

	currTime := time.Now().Unix()
	// 包含新指标和已存在的指标
	metricInfoList := []map[string]any{
		createMetricInfo("metric1", currTime),     // 已存在，在列表中
		createMetricInfo("new_metric2", currTime), // 新指标
	}

	db := mysql.GetDBSession().DB
	initialCount := int64(0)
	db.Model(&customreport.TimeSeriesMetric{}).Where("group_id = ?", testGroupID).Count(&initialCount)
	assert.Equal(t, int64(3), initialCount)

	svc := &TimeSeriesMetricSvc{}
	_, err := svc.BulkRefreshTSMetrics(testTenantID, testGroupID, testTableID, metricInfoList, true)
	require.NoError(t, err)

	// 验证新指标创建成功且 is_active=True
	var newMetric customreport.TimeSeriesMetric
	err = customreport.NewTimeSeriesMetricQuerySet(db).GroupIDEq(testGroupID).FieldNameEq("new_metric2").One(&newMetric)
	require.NoError(t, err)
	assert.True(t, newMetric.IsActive, "new metric should have is_active=true")

	// 验证已存在的指标仍然是 True
	var metric1 customreport.TimeSeriesMetric
	err = customreport.NewTimeSeriesMetricQuerySet(db).GroupIDEq(testGroupID).FieldNameEq("metric1").One(&metric1)
	require.NoError(t, err)
	assert.True(t, metric1.IsActive, "metric1 should be true (in the list)")

	// 验证不在列表中的指标更新为 False
	var metric2 customreport.TimeSeriesMetric
	err = customreport.NewTimeSeriesMetricQuerySet(db).GroupIDEq(testGroupID).FieldNameEq("metric2").One(&metric2)
	require.NoError(t, err)
	assert.False(t, metric2.IsActive, "metric2 should be false (not in the list)")

	var metric3 customreport.TimeSeriesMetric
	err = customreport.NewTimeSeriesMetricQuerySet(db).GroupIDEq(testGroupID).FieldNameEq("metric3").One(&metric3)
	require.NoError(t, err)
	assert.False(t, metric3.IsActive, "metric3 should be false (not in the list)")

	// 验证总数增加了
	finalCount := int64(0)
	db.Model(&customreport.TimeSeriesMetric{}).Where("group_id = ?", testGroupID).Count(&finalCount)
	assert.Equal(t, int64(4), finalCount)
}

// TestEmptyMetricListSkipsUpdate 测试当返回的指标列表为空时，应该跳过更新以避免误操作
// 这是为了防止上游异常、限流或拉取失败时，误将所有指标标记为不活跃
func TestEmptyMetricListSkipsUpdate(t *testing.T) {
	tagListStr, _ := jsonx.MarshalString([]string{"tag1", "tag2"})
	cleanup := setupTestData(t, testGroupID, []customreport.TimeSeriesMetric{
		{
			GroupID:   testGroupID,
			TableID:   "test_is_active.metric1",
			FieldName: "metric1",
			TagList:   tagListStr,
			IsActive:  true,
		},
		{
			GroupID:   testGroupID,
			TableID:   "test_is_active.metric2",
			FieldName: "metric2",
			TagList:   tagListStr,
			IsActive:  true,
		},
		{
			GroupID:   testGroupID,
			TableID:   "test_is_active.metric3",
			FieldName: "metric3",
			TagList:   tagListStr,
			IsActive:  false,
		},
	})
	defer cleanup()

	// 返回空列表（模拟上游异常）
	metricInfoList := []map[string]any{}

	// 验证更新前所有指标的状态
	db := mysql.GetDBSession().DB
	var metric1Before customreport.TimeSeriesMetric
	err := customreport.NewTimeSeriesMetricQuerySet(db).GroupIDEq(testGroupID).FieldNameEq("metric1").One(&metric1Before)
	require.NoError(t, err)
	assert.True(t, metric1Before.IsActive, "metric1 should be true before update")

	var metric2Before customreport.TimeSeriesMetric
	err = customreport.NewTimeSeriesMetricQuerySet(db).GroupIDEq(testGroupID).FieldNameEq("metric2").One(&metric2Before)
	require.NoError(t, err)
	assert.True(t, metric2Before.IsActive, "metric2 should be true before update")

	svc := &TimeSeriesMetricSvc{}
	needPush, err := svc.BulkRefreshTSMetrics(testTenantID, testGroupID, testTableID, metricInfoList, true)
	require.NoError(t, err)
	assert.False(t, needPush, "should not need to push when skipping update")

	// 验证所有指标状态保持不变（没有被误标记为 inactive）
	var metric1After customreport.TimeSeriesMetric
	err = customreport.NewTimeSeriesMetricQuerySet(db).GroupIDEq(testGroupID).FieldNameEq("metric1").One(&metric1After)
	require.NoError(t, err)
	assert.True(t, metric1After.IsActive, "metric1 should remain true (not updated)")

	var metric2After customreport.TimeSeriesMetric
	err = customreport.NewTimeSeriesMetricQuerySet(db).GroupIDEq(testGroupID).FieldNameEq("metric2").One(&metric2After)
	require.NoError(t, err)
	assert.True(t, metric2After.IsActive, "metric2 should remain true (not updated)")

	var metric3 customreport.TimeSeriesMetric
	err = customreport.NewTimeSeriesMetricQuerySet(db).GroupIDEq(testGroupID).FieldNameEq("metric3").One(&metric3)
	require.NoError(t, err)
	assert.False(t, metric3.IsActive, "metric3 should remain false (not updated)")
}

// TestBulkRefreshTSMetricsWhitelistModeSkipsManagement 测试白名单模式下不管理 TimeSeriesMetric
func TestBulkRefreshTSMetricsWhitelistModeSkipsManagement(t *testing.T) {
	tagListStr, _ := jsonx.MarshalString([]string{"tag1", "tag2"})
	cleanup := setupTestData(t, testGroupID, []customreport.TimeSeriesMetric{
		{
			GroupID:        testGroupID,
			TableID:        "test_is_active.metric1",
			FieldName:      "metric1",
			TagList:        tagListStr,
			LastModifyTime: time.Unix(1700000000, 0),
			IsActive:       true,
		},
		{
			GroupID:        testGroupID,
			TableID:        "test_is_active.metric2",
			FieldName:      "metric2",
			TagList:        tagListStr,
			LastModifyTime: time.Unix(1700000000, 0),
			IsActive:       true,
		},
	})
	defer cleanup()

	currTime := time.Now().Unix()
	metricInfoList := []map[string]any{
		createMetricInfo("metric1", currTime),
		createMetricInfo("new_metric", currTime),
	}

	svc := &TimeSeriesMetricSvc{}
	needPush, err := svc.BulkRefreshTSMetrics(testTenantID, testGroupID, testTableID, metricInfoList, false)
	require.NoError(t, err)
	assert.False(t, needPush)

	db := mysql.GetDBSession().DB
	var metric1 customreport.TimeSeriesMetric
	err = customreport.NewTimeSeriesMetricQuerySet(db).GroupIDEq(testGroupID).FieldNameEq("metric1").One(&metric1)
	require.NoError(t, err)
	assert.Equal(t, tagListStr, metric1.TagList)
	assert.Equal(t, time.Unix(1700000000, 0).Unix(), metric1.LastModifyTime.Unix())
	assert.True(t, metric1.IsActive)

	var metric2 customreport.TimeSeriesMetric
	err = customreport.NewTimeSeriesMetricQuerySet(db).GroupIDEq(testGroupID).FieldNameEq("metric2").One(&metric2)
	require.NoError(t, err)
	assert.True(t, metric2.IsActive)

	var count int64
	db.Model(&customreport.TimeSeriesMetric{}).Where("group_id = ?", testGroupID).Count(&count)
	assert.Equal(t, int64(2), count)
}

// TestBulkRefreshTSMetrics_UpdateScenario 原有的测试用例，保留用于兼容性
func TestBulkRefreshTSMetrics_UpdateScenario(t *testing.T) {
	// 初始化数据库连接
	mocker.InitTestDBConfig("../../../bmw_test.yaml")
	db := mysql.GetDBSession().DB

	// 准备已有的数据
	existingMetrics := []customreport.TimeSeriesMetric{
		{
			GroupID:        100376,
			FieldName:      "active_tasks",
			TagList:        `["target", "module"]`,
			LastModifyTime: time.Unix(1722970800, 0), // 2024-08-06 19:00:00 UTC
			IsActive:       true,
		},
		{
			GroupID:        100376,
			FieldName:      "backup_tasks_count",
			TagList:        `["target", "module", "location"]`,
			LastModifyTime: time.Unix(1726587420, 0), // 2024-09-17 15:37:00 UTC
			IsActive:       true,
		},
	}

	for _, metric := range existingMetrics {
		db.Delete(&metric, "group_id = ? AND field_name = ?", metric.GroupID, metric.FieldName)
		err := metric.Create(db)
		require.NoError(t, err)
	}

	var insertedMetrics []customreport.TimeSeriesMetric
	err2 := db.Where("group_id = ?", 100376).Find(&insertedMetrics).Error
	require.NoError(t, err2)
	for _, metric := range insertedMetrics {
		fmt.Printf("Inserted metric: %+v\n", metric)
	}

	// 准备测试输入
	metricInfoList := []map[string]any{
		{
			"field_name":       "active_tasks",
			"last_modify_time": int64(1726728019),
			"tag_value_list": map[string]any{
				"location": map[string]any{
					"last_update_time": 1726728019.0,
					"values":           []any{},
				},
				"module": map[string]any{
					"last_update_time": 1726728019.0,
					"values":           []any{},
				},
				"target": map[string]any{
					"last_update_time": 1726728019.0,
					"values":           []any{},
				},
			},
			"is_active": true,
		},
		{
			"field_name":       "backup_tasks_count",
			"last_modify_time": 1726728019.0, // 2024-09-19 14:40:19 UTC
			"tag_value_list": map[string]any{
				"location": map[string]any{
					"last_update_time": 1726728019.0,
					"values":           []any{},
				},
				"module": map[string]any{
					"last_update_time": 1726728019.0,
					"values":           []any{},
				},
				"target": map[string]any{
					"last_update_time": 1726728019.0,
					"values":           []any{},
				},
			},
			"is_active": true,
		},
	}

	svc := &TimeSeriesMetricSvc{}

	// 调用 BulkRefreshTSMetrics
	needPush, err := svc.BulkRefreshTSMetrics("system", 100376, "test_table", metricInfoList, true)
	assert.NoError(t, err)
	assert.True(t, needPush)

	// 验证数据库中的记录
	var updatedMetrics []customreport.TimeSeriesMetric
	err = customreport.NewTimeSeriesMetricQuerySet(db).GroupIDEq(100376).All(&updatedMetrics)
	require.NoError(t, err)
	require.Len(t, updatedMetrics, 2)

	// 验证每条记录的更新情况
	for _, metric := range updatedMetrics {
		switch metric.FieldName {
		case "active_tasks":
			// 标签和时间同时变更。
			assert.Equal(t, int64(1726728019), metric.LastModifyTime.Unix())

			// 确保 TagList 被正确反序列化为字符串数组
			var tagList []string
			err := json.Unmarshal([]byte(metric.TagList), &tagList)
			require.NoError(t, err)
			assert.ElementsMatch(t, []string{"target", "module", "location"}, tagList)
			// 验证 is_active 字段
			assert.True(t, metric.IsActive, "active_tasks should be active")
		case "backup_tasks_count":
			// 仅时间变更。
			assert.Equal(t, int64(1726728019), metric.LastModifyTime.Unix())

			// 确保 TagList 被正确反序列化为字符串数组
			var tagList []string
			err := json.Unmarshal([]byte(metric.TagList), &tagList)
			require.NoError(t, err)
			assert.ElementsMatch(t, []string{"target", "module", "location"}, tagList)
			// 验证 is_active 字段
			assert.True(t, metric.IsActive, "backup_tasks_count should be active")
		}
	}
}
