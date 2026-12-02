// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package assembly

import (
	"context"
	"os"
	"testing"
	"time"

	driver "github.com/go-sql-driver/mysql"
	"linkd/internal/config"
)

// TestRuntimeAPMApplicationCacheIntegration 验证实际运行时按照来源发布配置装配 APM Reader。
// MySQL 仅用于打开数据源。Redis 和 OneModel 只创建客户端，本用例不发起业务查询。
func TestRuntimeAPMApplicationCacheIntegration(t *testing.T) {
	dsn := os.Getenv("LINKD_TEST_MYSQL_DSN")
	if dsn == "" {
		t.Skip("set LINKD_TEST_MYSQL_DSN")
	}
	mysql, err := driver.ParseDSN(dsn)
	if err != nil {
		t.Fatal("invalid LINKD_TEST_MYSQL_DSN")
	}
	if mysql.Net != "tcp" || mysql.DBName == "" {
		t.Fatal("LINKD_TEST_MYSQL_DSN must specify a TCP address and database")
	}

	resources := config.ResourcesConfig{
		MySQL: &config.MySQLResource{
			Address: mysql.Addr, Database: mysql.DBName, Username: mysql.User, Password: mysql.Passwd,
		},
		OneModel: &config.OneModelResource{Addresses: []string{"http://127.0.0.1:1"}},
		KingeyeDisplay: &config.DisplayResource{
			Redis: config.RedisConfig{Address: "127.0.0.1:1"},
		},
	}
	for _, tc := range []struct {
		name       string
		sourceID   string
		wantReader bool
	}{
		{name: "frozen monitor resource", sourceID: "built_in_bk", wantReader: true},
		{name: "ordinary REST resource", sourceID: "built_in_rest", wantReader: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := config.EventSource{
				EventSourceID: tc.sourceID,
				Version:       3,
				Enrich: config.EnrichConfig{
					Processors: []config.EnrichProcessorConfig{{Type: "strategy"}, {Type: "resource"}},
				},
			}
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			runtime, err := Open(ctx, source, resources, 4, time.Second, nil)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := runtime.Close(); err != nil {
					t.Error(err)
				}
			})
			if got := runtime.sources.APMApplication != nil; got != tc.wantReader {
				t.Errorf("APM application reader configured=%t, want %t", got, tc.wantReader)
			}
			if got := runtime.kingeyeCache != nil; got != tc.wantReader {
				t.Errorf("Kingeye Redis client created=%t, want %t", got, tc.wantReader)
			}
		})
	}
}
