// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package config

import (
	"fmt"
	"strings"
)

const maxDynamicGroupTenants = 32

// ResourcesConfig 定义部署内共享的第三方资源和凭据；不进入 EventSource Release。
type ResourcesConfig struct {
	// Alarmd 为指定渠道的无数据主动关闭提供内部接口；未配置地址时不参与关闭。
	Alarmd *AlarmdResource `yaml:"alarmd,omitempty" json:"alarmd,omitempty"`
	// CMDB 直连蓝鲸，只读服务实例及主机拓扑回源，不进入任何来源或策略发布。
	CMDB *CMDBResource `yaml:"cmdb,omitempty" json:"cmdb,omitempty"`
	// KingeyeDisplay 提供展示转换与 APM 应用查询共用的 Kingeye Redis 连接。
	KingeyeDisplay *DisplayResource `yaml:"kingeye_display,omitempty" json:"kingeye_display,omitempty"`
	// DynamicGroup 将 Kingeye 无租户后缀的投影 keyspace 显式绑定到租户。
	DynamicGroup *DynamicGroupResource `yaml:"dynamic_group,omitempty" json:"dynamic_group,omitempty"`
	// Database 指向 Kingeye 外部只读关系型数据库（支持 mysql / dm），供元数据 Reader 共用；与 MySQL 互斥。
	Database *DatabaseResource `yaml:"database,omitempty" json:"database,omitempty"`
	// MySQL 指向 Kingeye schema，供元数据 Reader 共用（向后兼容旧配置，推荐改用 Database）。
	MySQL *MySQLResource `yaml:"mysql,omitempty" json:"mysql,omitempty"`
	// OneModel 指向统一实例、关系和业务拓扑存储，独立于 Linkd Repository。
	OneModel *OneModelResource `yaml:"onemodel,omitempty" json:"onemodel,omitempty"`
}

// DisplayResource 只读取 Kingeye 已有展示缓存；KeyPrefix 与该环境缓存前缀一致。
type DisplayResource struct {
	Redis     RedisConfig `yaml:"redis" json:"redis"`
	KeyPrefix string      `yaml:"key_prefix,omitempty" json:"key_prefix,omitempty"`
}

// DynamicGroupResource 为每个租户配置其动态分组物化缓存所在的 Redis keyspace。
type DynamicGroupResource struct {
	Tenants map[string]DynamicGroupTenantResource `yaml:"tenants" json:"tenants"`
}

// DynamicGroupTenantResource 描述当前 Kingeye 写入端使用的 Redis 与 key 前缀。
type DynamicGroupTenantResource struct {
	Redis     RedisConfig `yaml:"redis" json:"redis"`
	KeyPrefix string      `yaml:"key_prefix" json:"key_prefix"`
}

// DatabaseResource 定义公共资源使用的外部只读关系型数据库连接（支持 mysql / dm）。
type DatabaseResource struct {
	Driver   string `yaml:"driver,omitempty" json:"driver,omitempty"`
	Address  string `yaml:"address" json:"address"`
	Database string `yaml:"database" json:"database"`
	Username string `yaml:"username" json:"username"`
	Password string `yaml:"password" json:"password"`
}

// EffectiveDriver 返回归一化后的数据库驱动名，空值默认回退为 mysql。
func (c DatabaseResource) EffectiveDriver() string {
	return DatabaseConfig(c).EffectiveDriver()
}

// MySQLResource 定义公共资源使用的 MySQL 只读连接（向后兼容）。
type MySQLResource struct {
	Address  string `yaml:"address" json:"address"`
	Database string `yaml:"database" json:"database"`
	Username string `yaml:"username" json:"username"`
	Password string `yaml:"password" json:"password"`
}

// EffectiveDatabase 返回统一后的外部只读数据库连接（优先使用 Database，兼容旧配置 MySQL）。
func (c ResourcesConfig) EffectiveDatabase() *DatabaseResource {
	if c.Database != nil {
		value := *c.Database
		value.Driver = value.EffectiveDriver()
		return &value
	}
	if c.MySQL != nil {
		return &DatabaseResource{
			Driver:   DatabaseDriverMySQL,
			Address:  c.MySQL.Address,
			Database: c.MySQL.Database,
			Username: c.MySQL.Username,
			Password: c.MySQL.Password,
		}
	}
	return nil
}

// OneModelResource 定义通用实例读取后端及可选的 CMDB 主线拓扑 ES 连接。
type OneModelResource struct {
	// Backend 只选择通用实例和关系边存储；CMDB 主线拓扑仍使用下方 ES 连接。
	Backend     string                 `yaml:"backend,omitempty" json:"backend,omitempty"`
	Doris       *OneModelDorisResource `yaml:"doris,omitempty" json:"doris,omitempty"`
	Addresses   []string               `yaml:"addresses" json:"addresses"`
	IndexPrefix string                 `yaml:"index_prefix,omitempty" json:"index_prefix,omitempty"`
	APIKey      string                 `yaml:"api_key,omitempty" json:"api_key,omitempty"`
	BasicAuth   *ResourceBasicAuth     `yaml:"basic_auth,omitempty" json:"basic_auth,omitempty"`
}

// ResourceBasicAuth 定义 OneModel Elasticsearch 的 Basic Auth 凭据。
type ResourceBasicAuth struct {
	Username string `yaml:"username" json:"username"`
	Password string `yaml:"password" json:"password"`
}

// Clone 返回不共享可变字段的资源配置副本。
func (c ResourcesConfig) Clone() ResourcesConfig {
	cloned := c
	if c.Alarmd != nil {
		value := *c.Alarmd
		cloned.Alarmd = &value
	}
	if c.CMDB != nil {
		value := *c.CMDB
		cloned.CMDB = &value
	}
	if c.KingeyeDisplay != nil {
		value := *c.KingeyeDisplay
		value.Redis = value.Redis.clone()
		cloned.KingeyeDisplay = &value
	}
	if c.DynamicGroup != nil {
		value := DynamicGroupResource{Tenants: make(map[string]DynamicGroupTenantResource, len(c.DynamicGroup.Tenants))}
		for tenant, resource := range c.DynamicGroup.Tenants {
			resource.Redis = resource.Redis.clone()
			value.Tenants[tenant] = resource
		}
		cloned.DynamicGroup = &value
	}
	if c.Database != nil {
		value := *c.Database
		cloned.Database = &value
	}
	if c.MySQL != nil {
		value := *c.MySQL
		cloned.MySQL = &value
	}
	if c.OneModel != nil {
		value := *c.OneModel
		if c.OneModel.Doris != nil {
			d := *c.OneModel.Doris
			value.Doris = &d
		}
		value.Addresses = append([]string(nil), c.OneModel.Addresses...)
		if c.OneModel.BasicAuth != nil {
			basicAuth := *c.OneModel.BasicAuth
			value.BasicAuth = &basicAuth
		}
		cloned.OneModel = &value
	}
	return cloned
}

// Redacted 返回可公开展示的资源副本，隐藏所有认证凭据。
func (c ResourcesConfig) Redacted() ResourcesConfig {
	redacted := c.Clone()

	if redacted.KingeyeDisplay != nil {
		redacted.KingeyeDisplay.Redis = *(StorageConfig{Redis: &redacted.KingeyeDisplay.Redis}).Redacted().Redis
	}
	if redacted.DynamicGroup != nil {
		for tenant, resource := range redacted.DynamicGroup.Tenants {
			resource.Redis = *(StorageConfig{Redis: &resource.Redis}).Redacted().Redis
			redacted.DynamicGroup.Tenants[tenant] = resource
		}
	}
	if redacted.Database != nil && redacted.Database.Password != "" {
		redacted.Database.Password = redactedSecret
	}
	if redacted.MySQL != nil && redacted.MySQL.Password != "" {
		redacted.MySQL.Password = redactedSecret
	}
	if redacted.OneModel != nil {
		if redacted.OneModel.Doris != nil && redacted.OneModel.Doris.Password != "" {
			redacted.OneModel.Doris.Password = redactedSecret
		}
		if redacted.OneModel.APIKey != "" {
			redacted.OneModel.APIKey = redactedSecret
		}
		if redacted.OneModel.BasicAuth != nil && redacted.OneModel.BasicAuth.Password != "" {
			redacted.OneModel.BasicAuth.Password = redactedSecret
		}
	}
	return redacted
}

func (c DatabaseResource) validate() error {
	return DatabaseConfig(c).Validate()
}

func (c MySQLResource) validate() error {
	return MySQLConfig(c).Validate()
}

func (c OneModelResource) validate() error {
	switch c.Backend {
	case "", "elasticsearch":
		if c.Doris != nil {
			return fmt.Errorf("doris requires backend=doris")
		}
	case "doris":
		if c.Doris == nil {
			return fmt.Errorf("doris connection is required")
		}
		if err := c.Doris.Validate(); err != nil {
			return err
		}
		if len(c.Addresses) == 0 {
			if c.APIKey != "" || c.BasicAuth != nil {
				return fmt.Errorf("topology ES credentials require addresses")
			}
			return nil
		}
	default:
		return fmt.Errorf("unsupported onemodel backend")
	}

	var basicAuth *BasicAuthConfig
	if c.BasicAuth != nil {
		basicAuth = &BasicAuthConfig{Username: c.BasicAuth.Username, Password: c.BasicAuth.Password}
	}
	if c.IndexPrefix == "" {
		c.IndexPrefix = "bk_monitor_base_"
	}
	return (ElasticsearchConfig{
		Addresses: c.Addresses, IndexPrefix: c.IndexPrefix,
		APIKey: c.APIKey, BasicAuth: basicAuth,
	}).Validate()
}

// Validate 校验已声明的资源结构，不探测连接；未声明资源由使用方按实际依赖检查。
func (c ResourcesConfig) Validate() error {
	if c.Alarmd != nil {
		if err := c.Alarmd.Validate(); err != nil {
			return fmt.Errorf("resources.alarmd: %w", err)
		}
	}
	if c.CMDB != nil {
		if err := c.CMDB.Validate(); err != nil {
			return fmt.Errorf("resources.cmdb: %w", err)
		}
	}
	if c.Database != nil && c.MySQL != nil {
		return fmt.Errorf("resources.database and resources.mysql cannot both be configured")
	}
	if c.Database != nil {
		if err := c.Database.validate(); err != nil {
			return fmt.Errorf("resources.database: %w", err)
		}
	}
	if c.MySQL != nil {
		if err := c.MySQL.validate(); err != nil {
			return fmt.Errorf("resources.mysql: %w", err)
		}
	}
	if c.OneModel != nil {
		if err := c.OneModel.validate(); err != nil {
			return fmt.Errorf("resources.onemodel: %w", err)
		}
	}
	if c.KingeyeDisplay != nil {
		if err := c.KingeyeDisplay.Redis.Validate(); err != nil {
			return fmt.Errorf("invalid resources.kingeye_display redis configuration")
		}
		if len(c.KingeyeDisplay.KeyPrefix) > 128 {
			return fmt.Errorf("resources.kingeye_display key prefix too long")
		}
	}
	if c.DynamicGroup != nil {
		if len(c.DynamicGroup.Tenants) == 0 || len(c.DynamicGroup.Tenants) > maxDynamicGroupTenants {
			return fmt.Errorf("resources.dynamic_group requires 1 to %d tenant caches", maxDynamicGroupTenants)
		}
		keyspaces := map[string]string{}
		for tenant, resource := range c.DynamicGroup.Tenants {
			if strings.TrimSpace(tenant) != tenant || tenant == "" || strings.ContainsAny(tenant, "\r\n") {
				return fmt.Errorf("resources.dynamic_group contains invalid tenant")
			}
			if resource.KeyPrefix == "" || len(resource.KeyPrefix) > 128 {
				return fmt.Errorf("resources.dynamic_group tenant %q requires a valid key_prefix", tenant)
			}
			if err := resource.Redis.Validate(); err != nil {
				return fmt.Errorf("resources.dynamic_group tenant %q has invalid redis configuration: %w", tenant, err)
			}
			connection := resource.Redis.WithDefaults()
			keyspace := fmt.Sprintf("%s|%s|%d|%s", connection.Mode, connection.Address, connection.Database, resource.KeyPrefix)
			if connection.Sentinel != nil {
				keyspace += "|" + connection.Sentinel.MasterName
			}
			if previous, exists := keyspaces[keyspace]; exists {
				return fmt.Errorf("resources.dynamic_group tenants %q and %q share a keyspace", previous, tenant)
			}
			keyspaces[keyspace] = tenant
		}
	}
	return nil
}
