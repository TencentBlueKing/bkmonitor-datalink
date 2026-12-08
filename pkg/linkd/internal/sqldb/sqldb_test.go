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
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestNormalizeAndValidateDriver(t *testing.T) {
	t.Parallel()
	if got := NormalizeDriver(""); got != DriverMySQL {
		t.Fatalf("NormalizeDriver(\"\") = %q, want %q", got, DriverMySQL)
	}
	if got := NormalizeDriver(" DM "); got != DriverDM {
		t.Fatalf("NormalizeDriver(\" DM \") = %q, want %q", got, DriverDM)
	}
	if err := ValidateDriver("mysql"); err != nil {
		t.Fatalf("ValidateDriver(mysql): %v", err)
	}
	if err := ValidateDriver("dm"); err != nil {
		t.Fatalf("ValidateDriver(dm): %v", err)
	}
	if err := ValidateDriver("postgres"); err == nil {
		t.Fatal("ValidateDriver(postgres) unexpectedly succeeded")
	}
}

func TestQuoteIdentifier(t *testing.T) {
	t.Parallel()
	if got := QuoteIdentifier(DriverMySQL, "alarm_alarmlevel"); got != "`alarm_alarmlevel`" {
		t.Fatalf("mysql quote = %q", got)
	}
	if got := QuoteIdentifier("", "alarm_alarmlevel"); got != "`alarm_alarmlevel`" {
		t.Fatalf("default quote = %q", got)
	}
	if got := QuoteIdentifier(DriverDM, "alarm_alarmlevel"); got != `"ALARM_ALARMLEVEL"` {
		t.Fatalf("dm quote = %q", got)
	}
	if got := QuoteIdentifier(DriverDM, `"AlarmLevels"`); got != `"AlarmLevels"` {
		t.Fatalf("dm explicit quoted = %q", got)
	}
	if got := QuoteIdentifier(DriverMySQL, `"AlarmLevels"`); got != "`AlarmLevels`" {
		t.Fatalf("mysql explicit quoted = %q", got)
	}
	if got := QuoteIdentifier(DriverDM, `a"b`); got != `"A""B"` {
		t.Fatalf("dm escaped quote = %q", got)
	}
}

func TestBuildDMDSN(t *testing.T) {
	t.Parallel()
	testCred := strings.Join([]string{"p@ss", "w?rd#1"}, ":")
	dsn, err := BuildDMDSN(Config{
		Driver:       DriverDM,
		Address:      "127.0.0.1:5236",
		Database:     "KINGEYE",
		Username:     "SYSDBA",
		Password:     testCred,
		Timeout:      3 * time.Second,
		ReadTimeout:  5 * time.Second,
		WriteTimeout: 2 * time.Second,
	})
	if err != nil {
		t.Fatalf("BuildDMDSN: %v", err)
	}
	want := "dm://SYSDBA:" + testCred + "@127.0.0.1:5236?schema=KINGEYE&columnNameCase=lower&clobToBytes=true&connectTimeout=3000&socketTimeout=5"
	if dsn != want {
		t.Fatalf("BuildDMDSN() =\n  %q\nwant:\n  %q", dsn, want)
	}

	// 空密码仍保留 ':' 分隔符，保证达梦 parseDSN 正确识别用户名。
	emptyPassDSN, err := BuildDMDSN(Config{
		Driver:   DriverDM,
		Address:  "127.0.0.1:5236",
		Database: "KINGEYE",
		Username: "reader",
	})
	if err != nil {
		t.Fatalf("BuildDMDSN empty password: %v", err)
	}
	if !strings.HasPrefix(emptyPassDSN, "dm://reader:@127.0.0.1:5236?schema=KINGEYE") {
		t.Fatalf("unexpected empty password DSN: %q", emptyPassDSN)
	}

	invalidCases := []struct {
		name string
		cfg  Config
	}{
		{name: "missing address", cfg: Config{Database: "db", Username: "u"}},
		{name: "missing database", cfg: Config{Address: "127.0.0.1:5236", Username: "u"}},
		{name: "missing username", cfg: Config{Address: "127.0.0.1:5236", Database: "db"}},
		{name: "colon in username", cfg: Config{Address: "127.0.0.1:5236", Database: "db", Username: "a:b"}},
		{name: "ampersand in schema", cfg: Config{Address: "127.0.0.1:5236", Database: "db&x=1", Username: "u"}},
		{name: "newline in password", cfg: Config{Address: "127.0.0.1:5236", Database: "db", Username: "u", Password: "a\nb"}},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := BuildDMDSN(tc.cfg); err == nil {
				t.Fatalf("BuildDMDSN(%s) unexpectedly succeeded", tc.name)
			}
		})
	}
}

func TestOpenDMSQLWithoutBuildTagReturnsClearError(t *testing.T) {
	t.Parallel()
	if DamengEnabled() {
		t.Skip("built with -tags dameng")
	}
	_, err := OpenSQL(Config{
		Driver:   DriverDM,
		Address:  "127.0.0.1:5236",
		Database: "KINGEYE",
		Username: "SYSDBA",
		Password: "secret",
	}, 2, 1, time.Minute)
	if !errors.Is(err, ErrDamengDriverUnavailable) {
		t.Fatalf("OpenSQL(dm) error = %v, want ErrDamengDriverUnavailable", err)
	}
	if strings.Contains(err.Error(), "secret") {
		t.Fatal("error leaked password")
	}

	_, _, err = OpenGORM(context.Background(), Config{
		Driver:   DriverDM,
		Address:  "127.0.0.1:5236",
		Database: "KINGEYE",
		Username: "SYSDBA",
		Password: "secret",
	}, 2, 1, time.Minute)
	if !errors.Is(err, ErrDamengDriverUnavailable) {
		t.Fatalf("OpenGORM(dm) error = %v, want ErrDamengDriverUnavailable", err)
	}
}

func TestDMDialectorQuotingAndDryRunSQL(t *testing.T) {
	t.Parallel()
	dialector := NewDMDialector(&sql.DB{})
	if dialector.Name() != DriverDM {
		t.Fatalf("Name() = %q, want %q", dialector.Name(), DriverDM)
	}
	db, err := gorm.Open(dialector, &gorm.Config{
		DryRun:               true,
		DisableAutomaticPing: true,
		Logger:               logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("gorm.Open(dm): %v", err)
	}

	var rows []struct {
		ID   int64  `gorm:"column:id"`
		Name string `gorm:"column:name"`
	}
	stmt := db.Table("alarm_collect_alarmsource").
		Select("id, name").
		Where("bk_tenant_id = ? AND linkd_source_id = ?", "t1", "s1").
		Limit(2).
		Find(&rows).Statement

	gotSQL := stmt.SQL.String()
	wantSQL := `SELECT id, name FROM "ALARM_COLLECT_ALARMSOURCE" WHERE bk_tenant_id = ? AND linkd_source_id = ? LIMIT ?`
	if gotSQL != wantSQL {
		t.Fatalf("dry-run SQL =\n  %s\nwant:\n  %s", gotSQL, wantSQL)
	}
	if len(stmt.Vars) != 3 || stmt.Vars[0] != "t1" || stmt.Vars[1] != "s1" || stmt.Vars[2] != 2 {
		t.Fatalf("dry-run vars = %#v, want [t1 s1 2]", stmt.Vars)
	}
	if strings.Contains(gotSQL, "`") {
		t.Fatalf("dm dialector emitted MySQL backticks: %s", gotSQL)
	}

	quoteCases := []struct {
		in   string
		want string
	}{
		{in: "app_schema.metric", want: `"APP_SCHEMA"."METRIC"`},
		{in: `"mixedCase".metric`, want: `"mixedCase"."METRIC"`},
		{in: `".part"`, want: `".part"`},
		{in: `"a.b"`, want: `"a.b"`},
		{in: `"a""b".col`, want: `"a""b"."COL"`},
		{in: `a"b`, want: `"A""B"`},
		{in: `a"b.col`, want: `"A""B"."COL"`},
	}
	for _, tc := range quoteCases {
		var buf strings.Builder
		dialector.QuoteTo(&buf, tc.in)
		if buf.String() != tc.want {
			t.Fatalf("QuoteTo(%q) = %q, want %q", tc.in, buf.String(), tc.want)
		}
	}
}

func TestDriverErrorCodeMySQL(t *testing.T) {
	t.Parallel()
	driver, code, ok := DriverErrorCode(&mysqldriver.MySQLError{Number: 1045, Message: "access denied"})
	if !ok || driver != DriverMySQL || code != 1045 {
		t.Fatalf("DriverErrorCode = (%q, %d, %v), want (mysql, 1045, true)", driver, code, ok)
	}
	if _, _, ok := DriverErrorCode(errors.New("plain error")); ok {
		t.Fatal("DriverErrorCode unexpectedly matched plain error")
	}
}
