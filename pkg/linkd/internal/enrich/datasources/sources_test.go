// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package datasources

import (
	"strings"
	"testing"

	"gorm.io/gorm"
	"linkd/internal/sqldb"
)

func TestDatabaseReadersShareOneDatabase(t *testing.T) {
	t.Parallel()
	database := &gorm.DB{}
	sources, err := newDatabaseSources(database)
	if err != nil {
		t.Fatal(err)
	}
	cwStrategy := sources.CWStrategy.(*CWStrategyClient)
	business := sources.Business.(*BusinessClient)
	alarmSource := sources.AlarmSource.(*AlarmSourceClient)
	metric := sources.Metric.(*MetricClient)
	model := sources.Model.(*ModelClient)
	if cwStrategy.db != database || business.db != database || alarmSource.db != database || metric.db != database || model.db != database {
		t.Fatal("database readers do not share the enrich database")
	}
	if sources.APMApplication != nil {
		t.Fatal("database sources must not provide an APM application reader")
	}
}

func TestConfigEffectiveDatabase(t *testing.T) {
	t.Parallel()
	dmCfg, err := (Config{Database: &DatabaseConfig{Driver: "DM", Address: "127.0.0.1:5236", Database: "KINGEYE", Username: "SYSDBA"}}).effectiveDatabase()
	if err != nil || dmCfg.Driver != "dm" {
		t.Fatalf("effectiveDatabase(dm) = (%#v, %v)", dmCfg, err)
	}
	legacyCfg, err := (Config{MySQL: &MySQLConfig{Address: "127.0.0.1:3306", Database: "kingeye", Username: "reader"}}).effectiveDatabase()
	if err != nil || legacyCfg.Driver != "mysql" || legacyCfg.Database != "kingeye" {
		t.Fatalf("effectiveDatabase(mysql) = (%#v, %v)", legacyCfg, err)
	}
	if _, err := (Config{
		Database: &DatabaseConfig{Address: "127.0.0.1:5236", Database: "KINGEYE", Username: "SYSDBA"},
		MySQL:    &MySQLConfig{Address: "127.0.0.1:3306", Database: "kingeye", Username: "reader"},
	}).effectiveDatabase(); err == nil {
		t.Fatal("both database and mysql unexpectedly accepted")
	}
	if _, err := (Config{}).effectiveDatabase(); err == nil {
		t.Fatal("empty config unexpectedly accepted")
	}
}

func TestBuildSQLConfigSetsDamengTimeouts(t *testing.T) {
	t.Parallel()
	dmSQL := buildSQLConfig(DatabaseConfig{
		Driver:   sqldb.DriverDM,
		Address:  "127.0.0.1:5236",
		Database: "APP_SCHEMA",
		Username: "SYSDBA",
	})
	if dmSQL.Timeout != dmConnectTimeout || dmSQL.ReadTimeout != dmSocketTimeout || dmSQL.WriteTimeout != dmSocketTimeout {
		t.Fatalf("dm timeouts = (%v, %v, %v), want (%v, %v, %v)",
			dmSQL.Timeout, dmSQL.ReadTimeout, dmSQL.WriteTimeout, dmConnectTimeout, dmSocketTimeout, dmSocketTimeout)
	}
	dsn, err := sqldb.BuildDMDSN(dmSQL)
	if err != nil {
		t.Fatalf("BuildDMDSN: %v", err)
	}
	if !strings.Contains(dsn, "connectTimeout=5000") || !strings.Contains(dsn, "socketTimeout=10") {
		t.Fatalf("dm DSN missing default timeouts: %q", dsn)
	}

	mysqlSQL := buildSQLConfig(DatabaseConfig{
		Driver:   sqldb.DriverMySQL,
		Address:  "127.0.0.1:3306",
		Database: "app_schema",
		Username: "reader",
	})
	if mysqlSQL.Timeout != 0 || mysqlSQL.ReadTimeout != 0 || mysqlSQL.WriteTimeout != 0 {
		t.Fatalf("mysql default timeouts unexpectedly changed: (%v, %v, %v)",
			mysqlSQL.Timeout, mysqlSQL.ReadTimeout, mysqlSQL.WriteTimeout)
	}
}
