// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package dameng_test

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"linkd/internal/config"
	"linkd/internal/dynamicconfig"
	"linkd/internal/enrich/datasources"
	"linkd/internal/enrich/description"
	"linkd/internal/enrich/models"
	"linkd/internal/onemodel/metadatastore"
	policyruntime "linkd/internal/policy/runtime"
	"linkd/internal/sqldb"
)

// TestDamengExternalReadOnlyTables 面向真实达梦 DM8 实例端到端验证 Linkd 全部 15 张外部只读表、
// 3 个数据库连接入口（Enrich / Policy Target Metadata / DynamicConfig）以及达梦错误码识别。
//
// 运行方式：
//
//	LINKD_TEST_DM_ADDRESS=127.0.0.1:5236 LINKD_TEST_DM_USER=SYSDBA LINKD_TEST_DM_PASSWORD=SYSDBA \
//	  go test -tags dameng -v ./tests/dameng/...
func TestDamengExternalReadOnlyTables(t *testing.T) {
	address := strings.TrimSpace(os.Getenv("LINKD_TEST_DM_ADDRESS"))
	if address == "" {
		t.Skip("LINKD_TEST_DM_ADDRESS is not set; skipping live Dameng DM8 integration test")
	}
	if !sqldb.DamengEnabled() {
		t.Fatal("LINKD_TEST_DM_ADDRESS is set, but binary was built without -tags dameng")
	}
	username := strings.TrimSpace(os.Getenv("LINKD_TEST_DM_USER"))
	if username == "" {
		username = "SYSDBA"
	}
	password := os.Getenv("LINKD_TEST_DM_PASSWORD")
	if password == "" {
		password = "SYSDBA"
	}
	adminSchema := strings.TrimSpace(os.Getenv("LINKD_TEST_DM_ADMIN_SCHEMA"))
	if adminSchema == "" {
		adminSchema = username
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	// 1. 使用管理员连接创建临时隔离 schema，测试结束后自动清理。
	adminDB, err := sqldb.OpenSQL(sqldb.Config{
		Driver:       sqldb.DriverDM,
		Address:      address,
		Database:     adminSchema,
		Username:     username,
		Password:     password,
		Timeout:      5 * time.Second,
		ReadTimeout:  10 * time.Second,
		WriteTimeout: 10 * time.Second,
	}, 2, 1, time.Minute)
	if err != nil {
		t.Fatalf("open admin dm connection: %v", err)
	}
	t.Cleanup(func() { _ = adminDB.Close() })
	if err := adminDB.PingContext(ctx); err != nil {
		t.Fatalf("ping dm: %v", err)
	}

	schemaName := fmt.Sprintf("LINKD_DM_TEST_%d", time.Now().UnixNano()%1_000_000_000)
	if _, err := adminDB.ExecContext(ctx, "CREATE SCHEMA "+schemaName); err != nil {
		t.Fatalf("create test schema %s: %v", schemaName, err)
	}
	t.Cleanup(func() {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cleanCancel()
		if _, err := adminDB.ExecContext(cleanCtx, "DROP SCHEMA IF EXISTS "+schemaName+" CASCADE"); err != nil {
			t.Errorf("drop test schema %s: %v", schemaName, err)
		}
	})

	// 2. 在测试 schema 中创建全部 15 张 Kingeye 外部表并灌入真实样例数据。
	setupDB, err := sqldb.OpenSQL(sqldb.Config{
		Driver:       sqldb.DriverDM,
		Address:      address,
		Database:     schemaName,
		Username:     username,
		Password:     password,
		Timeout:      5 * time.Second,
		ReadTimeout:  10 * time.Second,
		WriteTimeout: 10 * time.Second,
	}, 2, 1, time.Minute)
	if err != nil {
		t.Fatalf("open setup dm connection: %v", err)
	}
	t.Cleanup(func() { _ = setupDB.Close() })

	seedAllKingeyeTables(t, ctx, setupDB)

	// 3. 验证 Enrich 数据源入口（13 张表 / 10 个 Reader；APM 应用已于 #1644 改读 Redis 缓存）。
	t.Run("enrich_datasources", func(t *testing.T) {
		rt, err := datasources.Open(ctx, datasources.Config{
			Database: &datasources.DatabaseConfig{
				Driver:   sqldb.DriverDM,
				Address:  address,
				Database: schemaName,
				Username: username,
				Password: password,
			},
		}, 4)
		if err != nil {
			t.Fatalf("datasources.Open(dm): %v", err)
		}
		defer func() {
			if err := rt.Close(); err != nil {
				t.Errorf("close enrich datasources: %v", err)
			}
		}()

		sources := rt.Sources()

		// 3.1 alarm_strategy_execution_revision + home_application_monitortemplate
		strategy, found, err := sources.CWStrategy.GetByStrategyID(ctx, models.StrategyRevisionQuery{
			TenantID: "tenant-dm", ID: 101, Version: 7,
		})
		if err != nil || !found || strategy.MonitorTemplateName != "主机 CPU 模板" || strategy.Spec.Name != "CPU 使用率告警" || strategy.Spec.MonitorItemAlias != "应用 CPU" {
			t.Fatalf("CWStrategy = (%+v, found=%v, err=%v)", strategy, found, err)
		}

		// 3.2 description configuration (alarm_strategy_execution_revision)
		descCfg, err := sources.DescriptionConfiguration.ReadConfiguration(ctx, description.ConfigurationQuery{
			TenantID: "tenant-dm", StrategyID: 101, StrategyVersion: 7, BusinessID: 2,
		})
		if err != nil || len(descCfg.Queries) != 1 || descCfg.Queries[0].MetricID != "bk_monitor.system.cpu.usage" {
			t.Fatalf("DescriptionConfiguration = (%+v, err=%v)", descCfg, err)
		}

		// 3.3 metadata_space (BusinessClient)
		isGlobal, found, err := sources.Business.IsGlobalBusiness(ctx, "tenant-dm", 2)
		if err != nil || !found || !isGlobal {
			t.Fatalf("Business.IsGlobalBusiness = (global=%v, found=%v, err=%v)", isGlobal, found, err)
		}

		// 3.4 alarm_collect_alarmsource (datatypes.JSON)
		alarmSrc, found, err := sources.AlarmSource.GetAlarmSource(ctx, "tenant-dm", "src-dm-1")
		if err != nil || !found || alarmSrc.Name != "达梦告警源" || alarmSrc.LinkdChannel.Type != "kafka" {
			t.Fatalf("AlarmSource = (%+v, found=%v, err=%v)", alarmSrc, found, err)
		}

		// 3.5 log_theme_logtheme
		theme, found, err := sources.LogTheme.GetLogTheme(ctx, "tenant-dm", 88)
		if err != nil || !found || theme.Name != "核心交易日志" {
			t.Fatalf("LogTheme = (%+v, found=%v, err=%v)", theme, found, err)
		}

		// 3.6 cloud_application_cloudresource JOIN cloud_application_cloud (AS resource / AS cloud)
		cloudRes, found, err := sources.CloudResource.GetCloudResource(ctx, "tenant-dm", "cloud-1", "cvm", "ins-001")
		if err != nil || !found || cloudRes.Name != "生产节点-1" || cloudRes.CloudName != "腾讯云" {
			t.Fatalf("CloudResource = (%+v, found=%v, err=%v)", cloudRes, found, err)
		}

		// 3.7 APM 应用丰富已改读 Redis 缓存（#1644），数据库数据源不应装配 APMApplication Reader
		if sources.APMApplication != nil {
			t.Fatal("database datasources must not provide APMApplication reader")
		}

		// 3.8 metric + metric_object (OCTET_LENGTH, []byte JSON, space_uid IN ?, EXISTS subquery)
		metric, found, err := sources.Metric.FindMetric(ctx, models.MetricQuery{
			TenantID:        "tenant-dm",
			SpaceUID:        "bkcc__2",
			ObjectModelCode: "cw-Host",
			TableID:         "system.cpu",
			FieldName:       "usage",
		})
		if err != nil || !found || metric.FieldCNName != "CPU 使用率" || len(metric.ValueMapping) != 1 || len(metric.Dimensions) != 1 {
			t.Fatalf("Metric.FindMetric = (%+v, found=%v, err=%v)", metric, found, err)
		}

		// 3.9 object_model_v2 (ModelClient)
		model, found, err := sources.Model.GetModelByCode(ctx, "tenant-dm", "cw-Host")
		if err != nil || !found || model.Fields["object_model_name"] != "主机" {
			t.Fatalf("Model.GetModelByCode = (%+v, found=%v, err=%v)", model, found, err)
		}

		// 3.10 core_v1alpha1_collect (JSON_EXTRACT, JSON_UNQUOTE, JSON_TYPE, active=true, delete_status)
		collectInt, found, err := sources.CollectConfig.GetCollectConfig(ctx, "tenant-dm", "12345")
		if err != nil || !found || !collectInt.IsRemoteCollect || collectInt.BKObjectCode != "cw-Host" {
			t.Fatalf("CollectConfig(int task_id) = (%+v, found=%v, err=%v)", collectInt, found, err)
		}
		collectStr, found, err := sources.CollectConfig.GetCollectConfig(ctx, "tenant-dm", "00678")
		if err != nil || !found || collectStr.IsRemoteCollect || collectStr.UID != "col-str" {
			t.Fatalf("CollectConfig(str task_id) = (%+v, found=%v, err=%v)", collectStr, found, err)
		}
		_, foundDeleted, err := sources.CollectConfig.GetCollectConfig(ctx, "tenant-dm", "99999")
		if err != nil || foundDeleted {
			t.Fatalf("CollectConfig(deleting) = (found=%v, err=%v), want not found", foundDeleted, err)
		}

		// 3.11 home_application_uptimechecktask + home_application_uptimechecknode
		uptimeTask, found, err := sources.Uptime.GetUptimeTask(ctx, "tenant-dm", "7001")
		if err != nil || !found || uptimeTask.Name != "首页拨测" || uptimeTask.Protocol != models.UptimeProtocolHTTP {
			t.Fatalf("Uptime.GetUptimeTask = (%+v, found=%v, err=%v)", uptimeTask, found, err)
		}
		uptimeNode, found, err := sources.UptimeNode.GetUptimeNode(ctx, "tenant-dm", "0:10.0.0.8")
		if err != nil || !found || uptimeNode.Name != "深圳节点" {
			t.Fatalf("Uptime.GetUptimeNode = (%+v, found=%v, err=%v)", uptimeNode, found, err)
		}
	})

	// 4. 验证 Policy Runtime / OneModel MetadataStore 入口（object_model_v2, metadata_space, dynamic_group_v2）。
	t.Run("policy_runtime_and_metadatastore", func(t *testing.T) {
		pr, err := policyruntime.Open(config.ResourcesConfig{
			Database: &config.DatabaseResource{
				Driver:   config.DatabaseDriverDM,
				Address:  address,
				Database: schemaName,
				Username: username,
				Password: password,
			},
		}, config.BluekingConfig{})
		if err != nil {
			t.Fatalf("policyruntime.Open(dm): %v", err)
		}
		defer func() { _ = pr.Close() }()

		// 4.1 通过 Policy Runtime 自身延迟建连与目录装配路径验证 DM 连接链路。
		scope, err := pr.Targets.ResolvePolicyScope(ctx, "tenant-dm", "bkcc__2")
		if err != nil || scope.TenantID != "tenant-dm" || scope.SpaceCode != "bkcc__2" || !scope.Global {
			t.Fatalf("pr.Targets.ResolvePolicyScope = (%+v, err=%v)", scope, err)
		}

		// 4.2 逐项验证 MetadataStore 全部四组目录查询（含空串及 NULL bk_cmdb_obj_id 过滤）。
		dir, err := metadatastore.New(setupDB)
		if err != nil {
			t.Fatalf("metadatastore.New: %v", err)
		}
		modelDef, found, err := dir.Model(ctx, "tenant-dm", "cw-Host")
		if err != nil || !found || modelDef.CMDBObjectID != "host" || len(modelDef.AttributeTypes) != 2 {
			t.Fatalf("Directory.Model = (%+v, found=%v, err=%v)", modelDef, found, err)
		}
		nullModel, found, err := dir.Model(ctx, "tenant-dm", "custom-NullCMDB")
		if err != nil || !found || nullModel.CMDBObjectID != "" || len(nullModel.AttributeTypes) != 1 {
			t.Fatalf("Directory.Model(custom-NullCMDB) = (%+v, found=%v, err=%v)", nullModel, found, err)
		}
		cmdbModels, err := dir.CMDBModels(ctx, "tenant-dm")
		if err != nil || len(cmdbModels) != 1 || cmdbModels[0].ModelID != "cw-Host" {
			t.Fatalf("Directory.CMDBModels = (%+v, err=%v)", cmdbModels, err)
		}
		space, found, err := dir.Space(ctx, "tenant-dm", "bkcc__2")
		if err != nil || !found || space.BusinessID != 2 || !space.Global {
			t.Fatalf("Directory.Space = (%+v, found=%v, err=%v)", space, found, err)
		}
		dynGroup, found, err := dir.DynamicGroup(ctx, "tenant-dm", "301")
		if err != nil || !found || dynGroup.ModelID != "cw-Host" || dynGroup.SpaceCode != "bkcc__2" {
			t.Fatalf("Directory.DynamicGroup = (%+v, found=%v, err=%v)", dynGroup, found, err)
		}
	})

	// 5. 验证 DynamicConfig 告警等级来源入口（普通默认表、大小写租户精确隔离及显式混合大小写表）。
	t.Run("dynamic_config_alarmlevel", func(t *testing.T) {
		dmDBCfg := &config.DatabaseConfig{
			Driver:   config.DatabaseDriverDM,
			Address:  address,
			Database: schemaName,
			Username: username,
			Password: password,
		}
		src, err := dynamicconfig.OpenSource(config.DynamicSourceConfig{
			Type:       config.DynamicSourceAlarmLevel,
			BKTenantID: "tenant-dm",
			Table:      "alarm_alarmlevel",
			Database:   dmDBCfg,
		}, config.DynamicBinding{Source: "levels"})
		if err != nil {
			t.Fatalf("dynamicconfig.OpenSource(dm): %v", err)
		}
		defer func() { _ = src.Close() }()

		raw, err := src.Read(ctx)
		if err != nil {
			t.Fatalf("alarmLevelSource.Read(dm): %v", err)
		}
		var levels []config.SeverityLevel
		if err := json.Unmarshal(raw, &levels); err != nil {
			t.Fatalf("unmarshal levels: %v (raw=%s)", err, string(raw))
		}
		if len(levels) != 2 || levels[0].Name != "fatal" || levels[0].Priority != 0 || levels[1].Name != "warning" {
			t.Fatalf("unexpected levels: %+v", levels)
		}

		// 5.1 大小写不同租户（TenantA vs tenanta）双向隔离：在 CASE_SENSITIVE=0 与 CASE_SENSITIVE=1 下均不得串租户。
		var caseSensitive int
		if err := setupDB.QueryRowContext(ctx, "SELECT SF_GET_CASE_SENSITIVE_FLAG()").Scan(&caseSensitive); err != nil {
			t.Fatalf("query SF_GET_CASE_SENSITIVE_FLAG: %v", err)
		}
		var plainCount int
		if err := setupDB.QueryRowContext(ctx, "SELECT COUNT(*) FROM alarm_alarmlevel WHERE bk_tenant_id = ?", "TenantA").Scan(&plainCount); err != nil {
			t.Fatalf("query plain tenant match count: %v", err)
		}
		t.Logf("dm instance SF_GET_CASE_SENSITIVE_FLAG=%d, plain WHERE count('TenantA')=%d", caseSensitive, plainCount)
		if caseSensitive == 0 && plainCount < 2 {
			t.Fatalf("CASE_SENSITIVE=0 control check expected plain WHERE to match both case variants, got %d", plainCount)
		}

		for _, tc := range []struct {
			tenant       string
			wantName     string
			wantPriority int
		}{
			{tenant: "TenantA", wantName: "tenant_upper_fatal", wantPriority: 0},
			{tenant: "tenanta", wantName: "tenant_lower_leaked", wantPriority: 1},
		} {
			srcCaseTenant, err := dynamicconfig.OpenSource(config.DynamicSourceConfig{
				Type:       config.DynamicSourceAlarmLevel,
				BKTenantID: tc.tenant,
				Table:      "alarm_alarmlevel",
				Database:   dmDBCfg,
			}, config.DynamicBinding{Source: "levels_case"})
			if err != nil {
				t.Fatalf("dynamicconfig.OpenSource(dm case tenant %s): %v", tc.tenant, err)
			}
			rawCase, readErr := srcCaseTenant.Read(ctx)
			_ = srcCaseTenant.Close()
			if readErr != nil {
				t.Fatalf("alarmLevelSource.Read(%s): %v", tc.tenant, readErr)
			}
			var caseLevels []config.SeverityLevel
			if err := json.Unmarshal(rawCase, &caseLevels); err != nil {
				t.Fatalf("unmarshal %s levels: %v (raw=%s)", tc.tenant, err, string(rawCase))
			}
			if len(caseLevels) != 1 || caseLevels[0].Name != tc.wantName || caseLevels[0].Priority != tc.wantPriority {
				t.Fatalf("tenant %s levels leaked other case-variant tenant: %+v", tc.tenant, caseLevels)
			}
		}

		// 5.2 显式外层双引号指向混合大小写表（"AlarmLevels"），兼容 CASE_SENSITIVE=1 与 CASE_SENSITIVE=0。
		srcMixedTable, err := dynamicconfig.OpenSource(config.DynamicSourceConfig{
			Type:       config.DynamicSourceAlarmLevel,
			BKTenantID: "tenant-dm",
			Table:      `"AlarmLevels"`,
			Database:   dmDBCfg,
		}, config.DynamicBinding{Source: "levels_mixed"})
		if err != nil {
			t.Fatalf("dynamicconfig.OpenSource(dm mixed table): %v", err)
		}
		defer func() { _ = srcMixedTable.Close() }()

		rawMixed, err := srcMixedTable.Read(ctx)
		if err != nil {
			t.Fatalf("alarmLevelSource.Read(\"AlarmLevels\"): %v", err)
		}
		var mixedLevels []config.SeverityLevel
		if err := json.Unmarshal(rawMixed, &mixedLevels); err != nil {
			t.Fatalf("unmarshal mixed table levels: %v (raw=%s)", err, string(rawMixed))
		}
		if len(mixedLevels) != 1 || mixedLevels[0].Name != "mixed_critical" || mixedLevels[0].Priority != 0 {
			t.Fatalf("unexpected mixed-case table levels: %+v", mixedLevels)
		}
	})

	// 6. 验证真实达梦 *dm.DmError 错误码识别。
	t.Run("dm_error_classification", func(t *testing.T) {
		_, err := setupDB.QueryContext(ctx, `SELECT 1 FROM "nonexistent_linkd_dm_table"`)
		if err == nil {
			t.Fatal("expected error querying non-existent table")
		}
		driver, code, ok := sqldb.DriverErrorCode(err)
		if !ok || driver != sqldb.DriverDM || code == 0 {
			t.Fatalf("DriverErrorCode(dm) = (%q, %d, %v), err=%v", driver, code, ok, err)
		}
	})
}

func seedAllKingeyeTables(t *testing.T, ctx context.Context, db *sql.DB) {
	t.Helper()

	ddls := []string{
		`CREATE TABLE alarm_strategy_execution_revision (
			id BIGINT PRIMARY KEY,
			bk_tenant_id VARCHAR(64) NOT NULL,
			strategy_bk_biz_id BIGINT NOT NULL,
			strategy_id BIGINT NOT NULL,
			strategy_revision BIGINT NOT NULL,
			snapshot_schema_version BIGINT NOT NULL,
			snapshot_digest VARCHAR(64) NOT NULL,
			snapshot_bytes BIGINT NOT NULL,
			snapshot_json CLOB NOT NULL
		)`,
		`CREATE TABLE home_application_monitortemplate (
			id BIGINT PRIMARY KEY,
			bk_tenant_id VARCHAR(64) NOT NULL,
			name VARCHAR(255) NOT NULL
		)`,
		`CREATE TABLE metadata_space (
			id BIGINT PRIMARY KEY,
			bk_tenant_id VARCHAR(64) NOT NULL,
			space_type_id VARCHAR(64) NOT NULL,
			space_id VARCHAR(64) NOT NULL,
			is_global BIT NOT NULL
		)`,
		`CREATE TABLE alarm_collect_alarmsource (
			id VARCHAR(64) PRIMARY KEY,
			bk_tenant_id VARCHAR(64) NOT NULL,
			name VARCHAR(255) NOT NULL,
			linkd_source_id VARCHAR(128) NOT NULL,
			linkd_channel TEXT NOT NULL
		)`,
		`CREATE TABLE log_theme_logtheme (
			log_theme_id BIGINT PRIMARY KEY,
			bk_tenant_id VARCHAR(64) NOT NULL,
			log_theme_name VARCHAR(255) NOT NULL
		)`,
		`CREATE TABLE cloud_application_cloud (
			id VARCHAR(64) PRIMARY KEY,
			bk_tenant_id VARCHAR(64) NOT NULL,
			name VARCHAR(255) NOT NULL
		)`,
		`CREATE TABLE cloud_application_cloudresource (
			id VARCHAR(64) PRIMARY KEY,
			bk_tenant_id VARCHAR(64) NOT NULL,
			cloud_id VARCHAR(64) NOT NULL,
			instanceid VARCHAR(128) NOT NULL,
			type VARCHAR(64) NOT NULL,
			name VARCHAR(255) NOT NULL,
			object_model_code VARCHAR(64) NOT NULL
		)`,
		`CREATE TABLE metric (
			id BIGINT PRIMARY KEY,
			bk_tenant_id VARCHAR(64) NOT NULL,
			space_uid VARCHAR(128) NOT NULL,
			metricset_code VARCHAR(128) NOT NULL,
			model_id VARCHAR(128) NOT NULL,
			metric_name VARCHAR(128) NOT NULL,
			display_name VARCHAR(255) NOT NULL,
			description VARCHAR(512) NOT NULL,
			unit VARCHAR(64) NOT NULL,
			kind VARCHAR(32) NOT NULL,
			result_table_id VARCHAR(128) NOT NULL,
			data_label VARCHAR(128) NOT NULL,
			physical_field VARCHAR(128) NOT NULL,
			value_mapping CLOB NOT NULL,
			dimensions TEXT NOT NULL,
			ref_metricset_code VARCHAR(128) NOT NULL
		)`,
		`CREATE TABLE metric_object (
			id BIGINT PRIMARY KEY,
			bk_tenant_id VARCHAR(64) NOT NULL,
			metric_id BIGINT NOT NULL,
			model_id VARCHAR(128) NOT NULL
		)`,
		`CREATE TABLE object_model_v2 (
			object_model_id BIGINT PRIMARY KEY,
			bk_tenant_id VARCHAR(64) NOT NULL,
			model_id VARCHAR(128) NOT NULL,
			model_name VARCHAR(255) NOT NULL,
			datasource VARCHAR(64) NOT NULL,
			bk_cmdb_obj_id VARCHAR(128),
			display_fields TEXT NOT NULL,
			inst_display_name VARCHAR(128) NOT NULL,
			host_related_field VARCHAR(128) NOT NULL,
			attribute_config CLOB NOT NULL
		)`,
		`CREATE TABLE core_v1alpha1_collect (
			uid VARCHAR(64) PRIMARY KEY,
			bk_tenant_id VARCHAR(64) NOT NULL,
			bk_object_code VARCHAR(64) NOT NULL,
			bk_inst_id BIGINT NOT NULL,
			final_biz_id BIGINT,
			active TINYINT NOT NULL,
			spec TEXT NOT NULL,
			status CLOB NOT NULL
		)`,
		`CREATE TABLE home_application_uptimechecktask (
			id BIGINT PRIMARY KEY,
			bk_tenant_id VARCHAR(64) NOT NULL,
			task_id BIGINT NOT NULL,
			name VARCHAR(255) NOT NULL,
			protocol VARCHAR(32) NOT NULL,
			bk_biz_id BIGINT NOT NULL,
			is_deleted BIT NOT NULL
		)`,
		`CREATE TABLE home_application_uptimechecknode (
			id BIGINT PRIMARY KEY,
			bk_tenant_id VARCHAR(64) NOT NULL,
			name VARCHAR(255) NOT NULL,
			plat_id BIGINT NOT NULL,
			ip VARCHAR(64) NOT NULL,
			is_deleted BIT NOT NULL
		)`,
		`CREATE TABLE dynamic_group_v2 (
			dynamic_group_id BIGINT PRIMARY KEY,
			bk_tenant_id VARCHAR(64) NOT NULL,
			object_model_code VARCHAR(128) NOT NULL,
			space_code VARCHAR(128) NOT NULL,
			condition_list CLOB NOT NULL
		)`,
		`CREATE TABLE alarm_alarmlevel (
			id BIGINT PRIMARY KEY,
			bk_tenant_id VARCHAR(64) NOT NULL,
			name VARCHAR(64) NOT NULL,
			priority INT NOT NULL
		)`,
		`CREATE TABLE "AlarmLevels" (
			id BIGINT PRIMARY KEY,
			bk_tenant_id VARCHAR(64) NOT NULL,
			name VARCHAR(64) NOT NULL,
			priority INT NOT NULL
		)`,
	}

	for _, ddl := range ddls {
		if _, err := db.ExecContext(ctx, ddl); err != nil {
			t.Fatalf("exec ddl failed: %v\nsql:\n%s", err, ddl)
		}
	}

	// 1. alarm_strategy_execution_revision + home_application_monitortemplate
	snapshotPayload := map[string]any{
		"id": int64(101), "bk_biz_id": int64(2), "bk_tenant_id": "tenant-dm", "strategy_revision": int64(7),
		"runtime_config": map[string]any{
			"metadata": map[string]any{
				"uid": "00112233-4455-6677-8899-aabbccddeeff", "name": "7|config|2", "namespace": "default",
				"labels": map[string]any{
					"bk_tenant_id": "tenant-dm", "bk_biz_id": int64(2), "monitor_template_id": int64(7),
					"config_id": "d98eb9bc9c704d9a820d2c7cb8c51eab", "is_default": true, "object_model_code": "cw-Host",
				},
			},
			"status": map[string]any{"bk_strategy_id": int64(101)},
			"spec": map[string]any{
				"enable": true, "name": "CPU 使用率告警", "monitor_item_alias": "应用 CPU", "config_type": "data",
				"strategy_item": map[string]any{
					"agg_method": "AVG",
					"query_configs": []any{map[string]any{
						"unit": "percent", "metric_field": "usage", "result_table_id": "system.cpu", "agg_interval": 60,
					}},
				},
			},
		},
		"items": []any{map[string]any{
			"query_configs": []any{map[string]any{
				"unit": "percent", "metric_id": "bk_monitor.system.cpu.usage", "metric_field": "usage", "result_table_id": "system.cpu",
			}},
			"algorithms": []any{map[string]any{
				"type": "Threshold", "level": 2, "unit_prefix": "%",
				"config": []any{[]any{map[string]any{"method": "gt", "threshold": 80}}},
			}},
		}},
	}
	snapshotBytes, err := json.Marshal(snapshotPayload)
	if err != nil {
		t.Fatalf("marshal strategy snapshot: %v", err)
	}
	digest := sha256.Sum256(snapshotBytes)
	mustExec(t, ctx, db,
		`INSERT INTO alarm_strategy_execution_revision (id, bk_tenant_id, strategy_bk_biz_id, strategy_id, strategy_revision, snapshot_schema_version, snapshot_digest, snapshot_bytes, snapshot_json) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		1, "tenant-dm", 2, 101, 7, 1, hex.EncodeToString(digest[:]), len(snapshotBytes), string(snapshotBytes),
	)
	mustExec(t, ctx, db,
		`INSERT INTO home_application_monitortemplate (id, bk_tenant_id, name) VALUES (?, ?, ?)`,
		7, "tenant-dm", "主机 CPU 模板",
	)

	// 2. metadata_space
	mustExec(t, ctx, db,
		`INSERT INTO metadata_space (id, bk_tenant_id, space_type_id, space_id, is_global) VALUES (?, ?, ?, ?, ?)`,
		10, "tenant-dm", "bkcc", "2", 1,
	)

	// 3. alarm_collect_alarmsource
	mustExec(t, ctx, db,
		`INSERT INTO alarm_collect_alarmsource (id, bk_tenant_id, name, linkd_source_id, linkd_channel) VALUES (?, ?, ?, ?, ?)`,
		"as-1", "tenant-dm", "达梦告警源", "src-dm-1", `{"type":"kafka","config":{"topic":"raw-alerts"}}`,
	)

	// 4. log_theme_logtheme
	mustExec(t, ctx, db,
		`INSERT INTO log_theme_logtheme (log_theme_id, bk_tenant_id, log_theme_name) VALUES (?, ?, ?)`,
		88, "tenant-dm", "核心交易日志",
	)

	// 5. cloud_application_cloud & cloud_application_cloudresource
	mustExec(t, ctx, db,
		`INSERT INTO cloud_application_cloud (id, bk_tenant_id, name) VALUES (?, ?, ?)`,
		"cloud-1", "tenant-dm", "腾讯云",
	)
	mustExec(t, ctx, db,
		`INSERT INTO cloud_application_cloudresource (id, bk_tenant_id, cloud_id, instanceid, type, name, object_model_code) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		"cr-1", "tenant-dm", "cloud-1", "ins-001", "cvm", "生产节点-1", "cw-CVM",
	)

	// 6. metric & metric_object
	mustExec(t, ctx, db,
		`INSERT INTO metric (id, bk_tenant_id, space_uid, metricset_code, model_id, metric_name, display_name, description, unit, kind, result_table_id, data_label, physical_field, value_mapping, dimensions, ref_metricset_code) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		42, "tenant-dm", "*", "plugin.cpu", "cw-Host", "usage", "CPU 使用率", "CPU usage", "percent", "native", "system.cpu", "cpu", "usage",
		`[{"original_value":"1","mapped_value":"正常"}]`,
		`[{"id":"bk_target_ip","name":"目标IP","src_name":"IP","detect":true}]`,
		"plugin.cpu",
	)
	mustExec(t, ctx, db,
		`INSERT INTO metric_object (id, bk_tenant_id, metric_id, model_id) VALUES (?, ?, ?, ?)`,
		1, "tenant-dm", 42, "cw-Host",
	)

	// 8. object_model_v2
	mustExec(t, ctx, db,
		`INSERT INTO object_model_v2 (object_model_id, bk_tenant_id, model_id, model_name, datasource, bk_cmdb_obj_id, display_fields, inst_display_name, host_related_field, attribute_config) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		1001, "tenant-dm", "cw-Host", "主机", "cmdb", "host",
		`[{"key":"bk_host_innerip","name":"内网IP"}]`, "bk_host_name", "bk_host_id",
		`{"config":[{"bk_property_id":"cpu","bk_property_type":"int"},{"bk_property_id":"env","bk_property_type":"string"}]}`,
	)
	mustExec(t, ctx, db,
		`INSERT INTO object_model_v2 (object_model_id, bk_tenant_id, model_id, model_name, datasource, bk_cmdb_obj_id, display_fields, inst_display_name, host_related_field, attribute_config) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		1002, "tenant-dm", "custom-App", "自定义应用", "cmdb", "",
		`[]`, "name", "bk_host_id", `{"config":[]}`,
	)
	mustExec(t, ctx, db,
		`INSERT INTO object_model_v2 (object_model_id, bk_tenant_id, model_id, model_name, datasource, bk_cmdb_obj_id, display_fields, inst_display_name, host_related_field, attribute_config) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		1003, "tenant-dm", "custom-NullCMDB", "空映射模型", "cmdb", nil,
		`[]`, "name", "bk_host_id", `{"config":[{"bk_property_id":"env","bk_property_type":"string"}]}`,
	)

	// 9. core_v1alpha1_collect
	mustExec(t, ctx, db,
		`INSERT INTO core_v1alpha1_collect (uid, bk_tenant_id, bk_object_code, bk_inst_id, final_biz_id, active, spec, status) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		"col-int", "tenant-dm", "cw-Host", 10001, 2, 1,
		`{"remote_collect_info":{"is_remote_collect":true}}`,
		`{"bk_collect_task_id":12345}`,
	)
	mustExec(t, ctx, db,
		`INSERT INTO core_v1alpha1_collect (uid, bk_tenant_id, bk_object_code, bk_inst_id, final_biz_id, active, spec, status) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		"col-str", "tenant-dm", "cw-Host", 10002, 2, 1,
		`{"remote_collect_info":{"is_remote_collect":false}}`,
		`{"bk_collect_task_id":"00678"}`,
	)
	mustExec(t, ctx, db,
		`INSERT INTO core_v1alpha1_collect (uid, bk_tenant_id, bk_object_code, bk_inst_id, final_biz_id, active, spec, status) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		"col-del", "tenant-dm", "cw-Host", 10003, 2, 1,
		`{}`,
		`{"bk_collect_task_id":99999,"delete_status":"deleting"}`,
	)

	// 10. home_application_uptimechecktask & home_application_uptimechecknode
	mustExec(t, ctx, db,
		`INSERT INTO home_application_uptimechecktask (id, bk_tenant_id, task_id, name, protocol, bk_biz_id, is_deleted) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		901, "tenant-dm", 7001, "首页拨测", "HTTP", 2, 0,
	)
	mustExec(t, ctx, db,
		`INSERT INTO home_application_uptimechecknode (id, bk_tenant_id, name, plat_id, ip, is_deleted) VALUES (?, ?, ?, ?, ?, ?)`,
		951, "tenant-dm", "深圳节点", 0, "10.0.0.8", 0,
	)

	// 11. dynamic_group_v2
	mustExec(t, ctx, db,
		`INSERT INTO dynamic_group_v2 (dynamic_group_id, bk_tenant_id, object_model_code, space_code, condition_list) VALUES (?, ?, ?, ?, ?)`,
		301, "tenant-dm", "cw-Host", "bkcc__2", `[{"field":"env","operator":"eq","value":"prod"}]`,
	)

	// 12. alarm_alarmlevel（含仅大小写不同的两个租户，用于校验 CASE_SENSITIVE=0 租户精确隔离）与显式混合大小写表 "AlarmLevels"
	mustExec(t, ctx, db,
		`INSERT INTO alarm_alarmlevel (id, bk_tenant_id, name, priority) VALUES (?, ?, ?, ?)`,
		1, "tenant-dm", "fatal", 0,
	)
	mustExec(t, ctx, db,
		`INSERT INTO alarm_alarmlevel (id, bk_tenant_id, name, priority) VALUES (?, ?, ?, ?)`,
		2, "tenant-dm", "warning", 1,
	)
	mustExec(t, ctx, db,
		`INSERT INTO alarm_alarmlevel (id, bk_tenant_id, name, priority) VALUES (?, ?, ?, ?)`,
		3, "TenantA", "tenant_upper_fatal", 0,
	)
	mustExec(t, ctx, db,
		`INSERT INTO alarm_alarmlevel (id, bk_tenant_id, name, priority) VALUES (?, ?, ?, ?)`,
		4, "tenanta", "tenant_lower_leaked", 1,
	)
	mustExec(t, ctx, db,
		`INSERT INTO "AlarmLevels" (id, bk_tenant_id, name, priority) VALUES (?, ?, ?, ?)`,
		1, "tenant-dm", "mixed_critical", 0,
	)
}

func mustExec(t *testing.T, ctx context.Context, db *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := db.ExecContext(ctx, query, args...); err != nil {
		t.Fatalf("exec failed: %v\nsql: %s", err, query)
	}
}
