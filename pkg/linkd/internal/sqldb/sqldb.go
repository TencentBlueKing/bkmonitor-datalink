// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

// Package sqldb 封装 Linkd 外部只读关系型数据库的驱动选择、连接池装配与方言差异。
// 默认开源构建仅编入 MySQL 驱动；达梦（DM8）驱动通过 //go:build dameng 条件隔离，
// 避免在开源仓库中引入商业闭源驱动模块。
package sqldb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"
	gormmysql "gorm.io/driver/mysql"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

const (
	// DriverMySQL 使用标准 MySQL 驱动（默认）。
	DriverMySQL = "mysql"
	// DriverDM 使用达梦 DM8 驱动（需配合 -tags dameng 构建启用）。
	DriverDM = "dm"
)

// ErrDamengDriverUnavailable 表示当前构建未启用达梦驱动（缺少 -tags dameng）。
var ErrDamengDriverUnavailable = errors.New("dameng driver is not enabled in this build (rebuild with -tags dameng)")

// Config 描述外部只读 SQL 数据库的结构化连接参数。
type Config struct {
	Driver       string
	Address      string
	Database     string
	Username     string
	Password     string
	Timeout      time.Duration
	ReadTimeout  time.Duration
	WriteTimeout time.Duration
	ParseTime    bool
}

// DamengEnabled 返回当前二进制是否通过 -tags dameng 编入了达梦驱动。
func DamengEnabled() bool {
	return damengEnabled
}

// NormalizeDriver 归一化数据库驱动名，空值默认回退为 mysql。
func NormalizeDriver(driver string) string {
	normalized := strings.ToLower(strings.TrimSpace(driver))
	if normalized == "" {
		return DriverMySQL
	}
	return normalized
}

// ValidateDriver 校验数据库驱动名是否在支持范围内。
func ValidateDriver(driver string) error {
	switch NormalizeDriver(driver) {
	case DriverMySQL, DriverDM:
		return nil
	default:
		return fmt.Errorf("unsupported database driver %q (expected %q or %q)", driver, DriverMySQL, DriverDM)
	}
}

// QuoteIdentifier 按目标数据库方言为已通过白名单校验的单个标识符加引号。
// 达梦方言对普通未加引号标识符按 DM8 默认 CASE_SENSITIVE=1 与 dmDjango 约定转大写并加 ANSI 双引号
// （兼容 CASE_SENSITIVE=0）；若传入一对显式外层双引号（如 `"AlarmLevels"`），则原样保留内部大小写。
func QuoteIdentifier(driver, ident string) string {
	explicitQuoted := len(ident) >= 2 && strings.HasPrefix(ident, `"`) && strings.HasSuffix(ident, `"`)
	raw := ident
	if explicitQuoted {
		raw = ident[1 : len(ident)-1]
	}
	switch NormalizeDriver(driver) {
	case DriverDM:
		if !explicitQuoted {
			raw = strings.ToUpper(raw)
		}
		return `"` + strings.ReplaceAll(raw, `"`, `""`) + `"`
	default:
		return "`" + strings.ReplaceAll(raw, "`", "``") + "`"
	}
}

// BuildDMDSN 构造达梦官方驱动可用的连接串。
// 达梦驱动 parseDSN 不对凭据和查询参数做 URL 解码：它用最后一个 '?' 切分查询串、
// 最后一个 '@' 切分用户信息与地址、第一个 ':' 切分用户名与密码。
// 因此本函数在构造前拒绝会破坏边界的非法字符，并始终附带查询参数与 ':' 分隔符。
func BuildDMDSN(cfg Config) (string, error) {
	if cfg.Address == "" || cfg.Database == "" || cfg.Username == "" {
		return "", fmt.Errorf("database address, database, and username are required")
	}
	if strings.ContainsAny(cfg.Address, "\r\n\x00?@&=") {
		return "", fmt.Errorf("database address contains unsupported characters for dm driver")
	}
	if strings.ContainsAny(cfg.Database, "\r\n\x00?&=") {
		return "", fmt.Errorf("database schema contains unsupported characters for dm driver")
	}
	if strings.ContainsAny(cfg.Username, "\r\n\x00:@?") {
		return "", fmt.Errorf("database username contains unsupported characters for dm driver")
	}
	if strings.ContainsAny(cfg.Password, "\r\n\x00") {
		return "", fmt.Errorf("database password contains unsupported control characters")
	}

	var b strings.Builder
	b.WriteString("dm://")
	b.WriteString(cfg.Username)
	b.WriteByte(':')
	b.WriteString(cfg.Password)
	b.WriteByte('@')
	b.WriteString(cfg.Address)
	b.WriteString("?schema=")
	b.WriteString(cfg.Database)
	// 强制列名小写以匹配 GORM struct tag；CLOB 转为 []byte 兼容 JSON/字节扫描。
	b.WriteString("&columnNameCase=lower&clobToBytes=true")

	if cfg.Timeout > 0 {
		connectTimeoutMS := int(math.Ceil(float64(cfg.Timeout) / float64(time.Millisecond)))
		if connectTimeoutMS < 1 {
			connectTimeoutMS = 1
		}
		b.WriteString("&connectTimeout=")
		b.WriteString(strconv.Itoa(connectTimeoutMS))
	}
	socketTimeout := max(cfg.ReadTimeout, cfg.WriteTimeout)
	if socketTimeout > 0 {
		socketTimeoutSec := int(math.Ceil(socketTimeout.Seconds()))
		if socketTimeoutSec < 1 {
			socketTimeoutSec = 1
		}
		b.WriteString("&socketTimeout=")
		b.WriteString(strconv.Itoa(socketTimeoutSec))
	}
	return b.String(), nil
}

// OpenSQL 创建带连接池参数的 *sql.DB，不主动 Ping，由调用方按需探活。
func OpenSQL(cfg Config, maxOpen, maxIdle int, maxLifetime time.Duration) (*sql.DB, error) {
	if cfg.Address == "" || cfg.Database == "" || cfg.Username == "" {
		return nil, fmt.Errorf("database address, database, and username are required")
	}
	driverName := NormalizeDriver(cfg.Driver)
	var (
		db  *sql.DB
		err error
	)
	switch driverName {
	case DriverMySQL:
		db, err = openMySQL(cfg)
	case DriverDM:
		db, err = openDMSQL(cfg)
	default:
		return nil, fmt.Errorf("unsupported database driver %q", cfg.Driver)
	}
	if err != nil {
		return nil, err
	}
	if maxOpen > 0 {
		db.SetMaxOpenConns(maxOpen)
	}
	if maxIdle > 0 {
		db.SetMaxIdleConns(maxIdle)
	}
	if maxLifetime > 0 {
		db.SetConnMaxLifetime(maxLifetime)
	}
	return db, nil
}

// OpenGORM 创建并探活 *sql.DB，然后装配对应方言的只读 *gorm.DB。
func OpenGORM(ctx context.Context, cfg Config, maxOpen, maxIdle int, maxLifetime time.Duration) (*gorm.DB, *sql.DB, error) {
	if ctx == nil {
		return nil, nil, fmt.Errorf("context must not be nil")
	}
	driverName := NormalizeDriver(cfg.Driver)
	sqlDB, err := OpenSQL(cfg, maxOpen, maxIdle, maxLifetime)
	if err != nil {
		return nil, nil, fmt.Errorf("open %s database: %w", driverName, err)
	}
	if err := sqlDB.PingContext(ctx); err != nil {
		_ = sqlDB.Close()
		return nil, nil, fmt.Errorf("connect %s database: %w", driverName, err)
	}

	var dialector gorm.Dialector
	switch driverName {
	case DriverMySQL:
		dialector = gormmysql.New(gormmysql.Config{Conn: sqlDB})
	case DriverDM:
		dialector = NewDMDialector(sqlDB)
	default:
		_ = sqlDB.Close()
		return nil, nil, fmt.Errorf("unsupported database driver %q", cfg.Driver)
	}

	gormDB, err := gorm.Open(
		dialector,
		&gorm.Config{DisableAutomaticPing: true, Logger: logger.Default.LogMode(logger.Silent)},
	)
	if err != nil {
		_ = sqlDB.Close()
		return nil, nil, fmt.Errorf("initialize gorm (%s): %w", driverName, err)
	}
	return gormDB, sqlDB, nil
}

// DriverErrorCode 识别底层数据库驱动错误并返回归一化驱动名与错误码。
func DriverErrorCode(err error) (string, int64, bool) {
	var mysqlErr *mysqldriver.MySQLError
	if errors.As(err, &mysqlErr) {
		return DriverMySQL, int64(mysqlErr.Number), true
	}
	if code, ok := dmErrorCode(err); ok {
		return DriverDM, code, true
	}
	return "", 0, false
}

func openMySQL(cfg Config) (*sql.DB, error) {
	dsn := mysqldriver.NewConfig()
	dsn.Net = "tcp"
	dsn.Addr = cfg.Address
	dsn.DBName = cfg.Database
	dsn.User = cfg.Username
	dsn.Passwd = cfg.Password
	dsn.Timeout = cfg.Timeout
	dsn.ReadTimeout = cfg.ReadTimeout
	dsn.WriteTimeout = cfg.WriteTimeout
	if cfg.ParseTime {
		dsn.ParseTime = true
		dsn.Loc = time.UTC
	}
	return sql.Open("mysql", dsn.FormatDSN())
}
