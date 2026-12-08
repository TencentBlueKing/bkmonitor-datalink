// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package sqldb

import (
	"fmt"
	"strings"

	"gorm.io/gorm"
	"gorm.io/gorm/callbacks"
	"gorm.io/gorm/clause"
	"gorm.io/gorm/logger"
	"gorm.io/gorm/migrator"
	"gorm.io/gorm/schema"
)

// DMDialector 为 Linkd 外部只读元数据查询提供轻量的达梦 GORM v2 方言。
// Linkd 对外仅执行 SELECT 查询，不承担建表或结构迁移，因此不依赖商业 GORM 方言包。
type DMDialector struct {
	Conn gorm.ConnPool
}

// NewDMDialector 基于调用方管理的连接池创建只读达梦 GORM 方言。
func NewDMDialector(conn gorm.ConnPool) gorm.Dialector {
	return &DMDialector{Conn: conn}
}

// Name 返回方言标识。
func (d *DMDialector) Name() string {
	return DriverDM
}

// Initialize 绑定外部连接池并注册 GORM 默认查询回调。
func (d *DMDialector) Initialize(db *gorm.DB) error {
	if d.Conn == nil {
		return fmt.Errorf("dm dialector requires a non-nil connection pool")
	}
	db.ConnPool = d.Conn
	callbacks.RegisterDefaultCallbacks(db, &callbacks.Config{})
	return nil
}

// Migrator 返回基础 Migrator（Linkd 外部库严格只读，不会触发迁移）。
func (d *DMDialector) Migrator(db *gorm.DB) gorm.Migrator {
	return migrator.Migrator{
		Config: migrator.Config{
			DB:        db,
			Dialector: d,
		},
	}
}

// DataTypeOf 将基础 GORM 字段类型映射到达梦 SQL 类型名。
func (d *DMDialector) DataTypeOf(field *schema.Field) string {
	switch field.DataType {
	case schema.Bool:
		return "BIT"
	case schema.Int, schema.Uint:
		return "BIGINT"
	case schema.Float:
		return "DOUBLE"
	case schema.String:
		if field.Size > 0 && field.Size < 32768 {
			return fmt.Sprintf("VARCHAR(%d)", field.Size)
		}
		return "CLOB"
	case schema.Time:
		return "TIMESTAMP"
	case schema.Bytes:
		return "BLOB"
	default:
		return string(field.DataType)
	}
}

// DefaultValueOf 返回 ANSI NULL 占位表达式。
func (d *DMDialector) DefaultValueOf(*schema.Field) clause.Expression {
	return clause.Expr{SQL: "NULL"}
}

// BindVarTo 写入达梦位置参数占位符。
func (d *DMDialector) BindVarTo(writer clause.Writer, _ *gorm.Statement, _ any) {
	_ = writer.WriteByte('?')
}

// QuoteTo 使用 ANSI 双引号转义标识符（支持 schema.table 形式），适配达梦原生模式。
// 仅在双引号外按 '.' 切分限定名；未显式带双引号的分段按达梦默认 CASE_SENSITIVE=1 与 dmDjango 约定
// 转为大写并加双引号（兼容 CASE_SENSITIVE=0），显式带双引号的分段保留原大小写与内部 '.'。
func (d *DMDialector) QuoteTo(writer clause.Writer, str string) {
	inQuotes := false
	segStart := 0
	writeSegment := func(seg string) {
		if len(seg) >= 2 && seg[0] == '"' && seg[len(seg)-1] == '"' {
			inner := strings.ReplaceAll(seg[1:len(seg)-1], `""`, `"`)
			_, _ = writer.WriteString(`"` + strings.ReplaceAll(inner, `"`, `""`) + `"`)
			return
		}
		_ = writer.WriteByte('"')
		for i := 0; i < len(seg); i++ {
			ch := seg[i]
			if ch == '"' {
				_, _ = writer.WriteString(`""`)
				continue
			}
			if ch >= 'a' && ch <= 'z' {
				ch -= 'a' - 'A'
			}
			_ = writer.WriteByte(ch)
		}
		_ = writer.WriteByte('"')
	}

	for i := 0; i < len(str); i++ {
		switch str[i] {
		case '"':
			if inQuotes {
				if i+1 < len(str) && str[i+1] == '"' {
					i++
					continue
				}
				inQuotes = false
			} else if i == segStart {
				inQuotes = true
			}
		case '.':
			if !inQuotes {
				writeSegment(str[segStart:i])
				_ = writer.WriteByte('.')
				segStart = i + 1
			}
		}
	}
	writeSegment(str[segStart:])
}

// Explain 生成单引号字面量的调试 SQL 文本。
func (d *DMDialector) Explain(sql string, vars ...any) string {
	return logger.ExplainSQL(sql, nil, `'`, vars...)
}
