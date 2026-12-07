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
// 对未显式带双引号的标识符统一转为大写，与达梦默认 CASE_SENSITIVE=1 大小写折叠规则
// 以及 dmDjango 建表约定一致（同时兼容 CASE_SENSITIVE=0）；显式带双引号的标识符保留原大小写。
func (d *DMDialector) QuoteTo(writer clause.Writer, str string) {
	var (
		underQuoted, selfQuoted bool
		continuousQuote         int8
		shiftDelimiter          int8
	)

	for _, ch := range []byte(str) {
		switch ch {
		case '"':
			continuousQuote++
			if continuousQuote == 2 {
				_, _ = writer.WriteString(`""`)
				continuousQuote = 0
			}
		case '.':
			if continuousQuote > 0 || !selfQuoted {
				shiftDelimiter = 0
				underQuoted = false
				selfQuoted = false
				continuousQuote = 0
				_ = writer.WriteByte('"')
			}
			_ = writer.WriteByte(ch)
			continue
		default:
			if shiftDelimiter-continuousQuote <= 0 && !underQuoted {
				_ = writer.WriteByte('"')
				underQuoted = true
				if selfQuoted = continuousQuote > 0; selfQuoted {
					continuousQuote--
				}
			}
			for ; continuousQuote > 0; continuousQuote-- {
				_, _ = writer.WriteString(`""`)
			}
			if !selfQuoted && ch >= 'a' && ch <= 'z' {
				ch -= 'a' - 'A'
			}
			_ = writer.WriteByte(ch)
		}
		shiftDelimiter++
	}

	if continuousQuote > 0 && !selfQuoted {
		_, _ = writer.WriteString(`""`)
	}
	_ = writer.WriteByte('"')
}

// Explain 生成单引号字面量的调试 SQL 文本。
func (d *DMDialector) Explain(sql string, vars ...any) string {
	return logger.ExplainSQL(sql, nil, `'`, vars...)
}
