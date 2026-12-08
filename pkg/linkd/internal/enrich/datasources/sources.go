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
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"time"

	"gorm.io/gorm"
	"linkd/internal/enrich"
	"linkd/internal/sqldb"
)

const (
	databaseMaxLifetime = 30 * time.Minute
	// DM8 Go 驱动底层 TCP 拨号不透传 ctx，为 Enrich 的达梦连接配置有界默认超时避免不可达时长时间阻塞。
	dmConnectTimeout = 5 * time.Second
	dmSocketTimeout  = 10 * time.Second
)

func buildSQLConfig(dbCfg DatabaseConfig) sqldb.Config {
	cfg := sqldb.Config{
		Driver:    dbCfg.Driver,
		Address:   dbCfg.Address,
		Database:  dbCfg.Database,
		Username:  dbCfg.Username,
		Password:  dbCfg.Password,
		ParseTime: true,
	}
	if sqldb.NormalizeDriver(dbCfg.Driver) == sqldb.DriverDM {
		cfg.Timeout = dmConnectTimeout
		cfg.ReadTimeout = dmSocketTimeout
		cfg.WriteTimeout = dmSocketTimeout
	}
	return cfg
}

// DatabaseConfig 定义单个策略数据源的外部只读关系型数据库连接参数（支持 mysql / dm）。
type DatabaseConfig struct {
	Driver   string
	Address  string
	Database string
	Username string
	Password string
}

// MySQLConfig 定义单个策略数据源的 MySQL 连接参数（向后兼容）。
type MySQLConfig struct {
	Address  string
	Database string
	Username string
	Password string
}

// Config 定义 Enrich 范围内可复用的物理数据源连接。
type Config struct {
	Database *DatabaseConfig
	MySQL    *MySQLConfig
}

func (c Config) effectiveDatabase() (*DatabaseConfig, error) {
	if c.Database != nil && c.MySQL != nil {
		return nil, fmt.Errorf("open enrich datasources: database and mysql cannot both be configured")
	}
	if c.Database != nil {
		value := *c.Database
		value.Driver = sqldb.NormalizeDriver(value.Driver)
		return &value, nil
	}
	if c.MySQL != nil {
		return &DatabaseConfig{
			Driver:   sqldb.DriverMySQL,
			Address:  c.MySQL.Address,
			Database: c.MySQL.Database,
			Username: c.MySQL.Username,
			Password: c.MySQL.Password,
		}, nil
	}
	return nil, fmt.Errorf("open enrich datasources: database datasource is required")
}

// Runtime 持有已完成连接检查的策略数据源及其连接池。
type Runtime struct {
	sources   enrich.Sources
	database  *sql.DB
	closeOnce sync.Once
	closeErr  error
}

// Open 创建一个外部只读数据库连接池，并让各逻辑 Reader 共享该连接。
// Runtime 不迁移 schema，只检查连接并组装只读 Client。
func Open(ctx context.Context, config Config, maxConnections int) (_ *Runtime, err error) {
	if ctx == nil {
		return nil, fmt.Errorf("open enrich datasources: context must not be nil")
	}
	dbCfg, err := config.effectiveDatabase()
	if err != nil {
		return nil, err
	}
	if maxConnections < 1 {
		return nil, fmt.Errorf("open enrich datasources: max connections must be positive")
	}
	database, sqlDatabase, err := sqldb.OpenGORM(ctx, buildSQLConfig(*dbCfg), max(maxConnections, 8), max(maxConnections/2, 2), databaseMaxLifetime)
	if err != nil {
		return nil, fmt.Errorf("open enrich database datasource: %w", err)
	}
	runtime := &Runtime{database: sqlDatabase}
	defer func() {
		if err != nil {
			err = errors.Join(err, runtime.Close())
		}
	}()
	runtime.sources, err = newDatabaseSources(database)
	if err != nil {
		return nil, err
	}
	return runtime, nil
}

func newDatabaseSources(database *gorm.DB) (enrich.Sources, error) {
	var sources enrich.Sources
	var err error
	if sources.CWStrategy, err = NewCWStrategyClient(CWStrategyClientConfig{DB: database}); err != nil {
		return enrich.Sources{}, fmt.Errorf("initialize cw strategy datasource: %w", err)
	}
	if sources.DescriptionConfiguration, err = NewDescriptionConfigurationClient(database); err != nil {
		return enrich.Sources{}, fmt.Errorf("initialize description configuration datasource: %w", err)
	}
	if sources.Business, err = NewBusinessClient(BusinessClientConfig{DB: database}); err != nil {
		return enrich.Sources{}, fmt.Errorf("initialize business datasource: %w", err)
	}
	if sources.AlarmSource, err = NewAlarmSourceClient(AlarmSourceClientConfig{DB: database}); err != nil {
		return enrich.Sources{}, fmt.Errorf("initialize alarm source datasource: %w", err)
	}
	if sources.LogTheme, err = NewLogThemeClient(LogThemeClientConfig{DB: database}); err != nil {
		return enrich.Sources{}, fmt.Errorf("initialize log theme datasource: %w", err)
	}
	if sources.CloudResource, err = NewCloudResourceClient(CloudResourceClientConfig{DB: database}); err != nil {
		return enrich.Sources{}, fmt.Errorf("initialize cloud resource datasource: %w", err)
	}
	if sources.Metric, err = NewMetricClient(MetricClientConfig{DB: database}); err != nil {
		return enrich.Sources{}, fmt.Errorf("initialize metric datasource: %w", err)
	}
	if sources.Model, err = NewModelClient(ModelClientConfig{DB: database}); err != nil {
		return enrich.Sources{}, fmt.Errorf("initialize object model datasource: %w", err)
	}
	if sources.CollectConfig, err = NewCollectConfigClient(CollectConfigClientConfig{DB: database}); err != nil {
		return enrich.Sources{}, fmt.Errorf("initialize collect config datasource: %w", err)
	}
	uptime, err := NewUptimeClient(UptimeClientConfig{DB: database})
	if err != nil {
		return enrich.Sources{}, fmt.Errorf("initialize uptime datasource: %w", err)
	}
	sources.Uptime = uptime
	sources.UptimeNode = uptime
	return sources, nil
}

// Sources 返回已组装的真实策略数据源。
func (r *Runtime) Sources() enrich.Sources {
	if r == nil {
		return enrich.Sources{}
	}
	return r.sources
}

// Close 关闭所有数据源连接池；重复调用安全。
func (r *Runtime) Close() error {
	if r == nil {
		return nil
	}
	r.closeOnce.Do(func() {
		if r.database != nil {
			if err := r.database.Close(); err != nil {
				r.closeErr = fmt.Errorf("close enrich database: %w", err)
			}
		}
	})
	return r.closeErr
}
