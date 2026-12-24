// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package cmdbcache

import (
	"context"
	"errors"
	"testing"

	gomonkey "github.com/agiledragon/gomonkey/v2"
	miniredis "github.com/alicebob/miniredis/v2"
	"github.com/stretchr/testify/assert"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/config"
)

var testRedisAddr string

func TestMain(m *testing.M) {
	config.FilePath = "../../../bmw_test.yaml"
	config.InitConfig()

	run, err := miniredis.Run()
	if err != nil {
		panic(err)
	}
	testRedisAddr = run.Addr()

	m.Run()
}

func TestRefreshByBizSkipList(t *testing.T) {
	// 在获取客户端时停止，确认命中跳过列表的业务不会查询 CMDB。
	errQuery := errors.New("CMDB query started")
	patches := gomonkey.ApplyFuncReturn(getCmdbApi, nil, errQuery)
	defer patches.Reset()
	oldMode, oldSkip := config.EnableMultiTenantMode, config.CmdbCacheSkipBizIDs
	t.Cleanup(func() {
		config.EnableMultiTenantMode, config.CmdbCacheSkipBizIDs = oldMode, oldSkip
	})

	ctx := context.Background()
	base := &BaseCacheManager{}
	for _, manager := range []Manager{
		&HostAndTopoCacheManager{BaseCacheManager: base},
		&ModuleCacheManager{BaseCacheManager: base},
		&SetCacheManager{BaseCacheManager: base},
	} {
		t.Run(manager.Type(), func(t *testing.T) {
			config.EnableMultiTenantMode, config.CmdbCacheSkipBizIDs = false, nil
			assert.ErrorIs(t, manager.RefreshByBiz(ctx, 1), errQuery)
			config.CmdbCacheSkipBizIDs = []int{1}
			assert.NoError(t, manager.RefreshByBiz(ctx, 1))
			assert.ErrorIs(t, manager.RefreshByBiz(ctx, 2), errQuery)

			config.EnableMultiTenantMode, config.CmdbCacheSkipBizIDs = true, []int{}
			assert.ErrorIs(t, manager.RefreshByBiz(ctx, 2), errQuery)

			config.CmdbCacheSkipBizIDs = []int{2, 7}
			assert.NoError(t, manager.RefreshByBiz(ctx, 2))
			assert.NoError(t, manager.RefreshByBiz(ctx, 7))
			assert.ErrorIs(t, manager.RefreshByBiz(ctx, 1), errQuery)
		})
	}
}
