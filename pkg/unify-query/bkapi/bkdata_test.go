// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package bkapi

import (
	"sync"
	"testing"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/config"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/metadata"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/mock"
)

func TestGetDataAuth(t *testing.T) {
	mock.Init()

	headers := GetBkDataAPI().Headers(map[string]string{
		"Content-Type": "application/json",
	})

	assert.Equal(t, "application/json", headers["Content-Type"])
	assert.JSONEq(t, `{"bk_app_code":"bk_code","bk_app_secret":"bk_secret","bk_username":"admin"}`, headers["X-Bkapi-Authorization"])
	assert.JSONEq(t, `{"bk_username":"admin","bkdata_data_token":"123456","bkdata_authentication_method":"token","bk_app_code":"bk_code"}`, headers["X-Bkbase-Authorization"])
}

func TestGetDataUrl(t *testing.T) {
	mock.Init()

	testCase := map[string]struct {
		spaceUid string
		url      string
	}{
		"test-1": {
			spaceUid: "default",
			url:      `http://127.0.0.1:12001/bk_data/query_sync/`,
		},
		"test-2": {
			spaceUid: "bkcc__test",
			url:      `http://127.0.0.1:12001/bk_data/test/query_sync/`,
		},
		"test-3": {
			spaceUid: "bkci__test",
			url:      `http://127.0.0.1:12001/bk_data/query_sync/`,
		},
	}

	for name, c := range testCase {
		t.Run(name, func(t *testing.T) {
			url := GetBkDataAPI().QueryUrl(c.spaceUid)

			clusterSpaceUid := viper.GetStringMapStringSlice(BkDataClusterSpaceUidConfigPath)
			assert.Equal(t, []string{"bkcc__test"}, clusterSpaceUid["test"])

			assert.Equal(t, c.url, url)
		})
	}
}

// TestBkDataDirectAddress 测试直接使用 bk_data.address 配置
func TestBkDataDirectAddress(t *testing.T) {
	mock.Init()

	// 设置 bk_data.address 配置
	originalAddress := viper.GetString(BkDataAddressConfigPath)
	defer func() {
		// 恢复原始配置
		if originalAddress != "" {
			viper.Set(BkDataAddressConfigPath, originalAddress)
		} else {
			viper.Set(BkDataAddressConfigPath, "")
		}
		LoadConfig()
		// 重置单例，以便重新读取配置
		onceBkDataAPI = sync.Once{}
		defaultBkDataAPI = nil
	}()

	// 情景一：测试直接使用 bk_data.address 的场景
	directAddress := "http://120.1.1.1:8000/v3/queryengine"
	viper.Set(BkDataAddressConfigPath, directAddress)
	LoadConfig()

	// 重置单例以重新读取配置
	onceBkDataAPI = sync.Once{}
	defaultBkDataAPI = nil

	bkDataAPI := GetBkDataAPI()

	// 验证 QueryUrl 使用直接地址
	url := bkDataAPI.QueryUrl("")
	expected := "http://120.1.1.1:8000/v3/queryengine/query_sync/"
	assert.Equal(t, expected, url, "应该直接使用 bk_data.address，不再通过 bk_api.address 组装")

	// 情景二：测试不使用 bk_data.address 的场景
	viper.Set(BkDataAddressConfigPath, "")
	LoadConfig()

	// 重置单例以重新读取配置
	onceBkDataAPI = sync.Once{}
	defaultBkDataAPI = nil

	bkDataAPI = GetBkDataAPI()

	// 验证 QueryUrl 使用 bk_api.address + bk_data.uri_path 组装
	url = bkDataAPI.QueryUrl("")
	expected = "http://127.0.0.1:12001/bk_data/query_sync/"
	assert.Equal(t, expected, url, "应该使用 bk_api.address + bk_data.uri_path 组装")
}

func TestQueryHeadersForUser(t *testing.T) {
	mock.Init()

	oldMode := viper.GetBool(config.MultiTenantModeConfigPath)
	t.Cleanup(func() {
		viper.Set(config.MultiTenantModeConfigPath, oldMode)
		LoadConfig()
	})

	baseHeaders := map[string]string{"Content-Type": "application/json"}
	cases := []struct {
		name        string
		multiTenant bool
		tenantID    string
		wantTenant  string
	}{
		{name: "single-tenant normalizes system to default", multiTenant: false, tenantID: "system", wantTenant: "default"},
		{name: "single-tenant keeps default", multiTenant: false, tenantID: "default", wantTenant: "default"},
		{name: "single-tenant keeps empty", multiTenant: false, tenantID: "", wantTenant: ""},
		{name: "single-tenant preserves non-system tenant", multiTenant: false, tenantID: "custom-tenant", wantTenant: "custom-tenant"},
		{name: "multi-tenant preserves system", multiTenant: true, tenantID: "system", wantTenant: "system"},
		{name: "multi-tenant preserves custom tenant", multiTenant: true, tenantID: "tenant-a", wantTenant: "tenant-a"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			viper.Set(config.MultiTenantModeConfigPath, tc.multiTenant)
			LoadConfig()

			user := metadata.User{
				Key:      "alarmd:trigger",
				TenantID: tc.tenantID,
				SpaceUID: "bkcc__2",
			}
			got := QueryHeadersForUser(user, baseHeaders)
			assert.Equal(t, tc.wantTenant, got[metadata.TenantIDHeader])
			assert.Equal(t, "alarmd:trigger", got[metadata.BkQuerySourceHeader])
			assert.Equal(t, "bkcc__2", got[metadata.SpaceUIDHeader])
			assert.Equal(t, "application/json", got["Content-Type"])
			assert.Len(t, baseHeaders, 1, "input headers must not be mutated")
		})
	}
}
