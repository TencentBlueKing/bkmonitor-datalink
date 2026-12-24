// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package metadata

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestQueryStorageUUIDKeepsSameStorageIDRollbackWindowsIndependent(t *testing.T) {
	base := Query{
		StorageType:     BkSqlStorageType,
		StorageID:       "s1",
		StorageName:     "cluster",
		MeasurementType: "doris",
	}

	firstS1Window := base
	firstS1Window.RouteStart = time.Unix(100, 0)
	firstS1Window.RouteEnd = time.Unix(200, 0)
	firstS1Window.RouteQueryStart = time.Unix(40, 0)
	firstS1Window.RouteQueryEnd = time.Unix(260, 0)

	secondS1Window := base
	secondS1Window.RouteStart = time.Unix(300, 0)
	secondS1Window.RouteEnd = time.Unix(400, 0)
	secondS1Window.RouteQueryStart = time.Unix(240, 0)
	secondS1Window.RouteQueryEnd = time.Unix(460, 0)

	// 场景：storage 路由发生 A -> B -> A 回切。
	//
	// 时间轴：
	// storage s1: [100s-------------200s)
	// storage s2:                  [200s-------------300s)
	// storage s1:                                    [300s-------------400s)
	//
	// 同一个 storage_id=s1 在两个不连续时间段内真实生效，这是合法路由状态，不能简单按 storage_id 去重。
	// StorageUUID 必须携带 RouteStart/RouteEnd/RouteQueryStart/RouteQueryEnd，
	// 否则 is_merge_db 会把两个 s1 route window 折叠成同一路查询，导致其中一个生效窗口被覆盖或丢失。
	assert.NotEqual(t, firstS1Window.StorageUUID(), secondS1Window.StorageUUID())
}

func TestQueryStorageUUIDSkipsZeroRouteRange(t *testing.T) {
	q := Query{
		StorageType:     BkSqlStorageType,
		StorageID:       "s1",
		StorageName:     "cluster",
		MeasurementType: "doris",
	}

	assert.NotContains(t, q.StorageUUID(), fmt.Sprintf("%d", time.Time{}.UnixNano()))
}

func TestQueryStorageUUIDIncludesRouteEndSemantics(t *testing.T) {
	halfOpen := Query{
		StorageType: BkSqlStorageType,
		StorageID:   "s1",
		RouteStart:  time.Unix(100, 0),
		RouteEnd:    time.Unix(200, 0),
	}
	inclusive := halfOpen
	inclusive.RouteEndInclusive = true

	assert.NotEqual(t, halfOpen.StorageUUID(), inclusive.StorageUUID())
}

func TestQueryTableUUID(t *testing.T) {
	t.Run("ordinary bk_sql keeps legacy base key", func(t *testing.T) {
		q := Query{
			TableID:     "demo.log_table",
			StorageID:   "16",
			StorageType: BkSqlStorageType,
			Measurement: DorisStorageType,
			DB:          "1001_demo_v1",
		}
		assert.Equal(t, "demo.log_table|16", q.BaseTableUUID())
		assert.Equal(t, "demo.log_table|16", q.TableUUID())
	})

	t.Run("isolated bk_sql uses PaginationDB for search_after and scroll", func(t *testing.T) {
		v1 := Query{
			TableID:      "demo.log_table",
			StorageID:    "16",
			StorageType:  BkSqlStorageType,
			Measurement:  DorisStorageType,
			DB:           "1001_demo_v1",
			PaginationDB: "1001_demo_v1",
		}
		v2 := v1
		v2.DB = "1001_demo_v2"
		v2.PaginationDB = "1001_demo_v2"

		assert.Equal(t, "demo.log_table|16", v1.BaseTableUUID())
		assert.Equal(t, v1.BaseTableUUID(), v2.BaseTableUUID())
		assert.Equal(t, "demo.log_table|16|bk_sql|1001_demo_v1", v1.TableUUID())
		assert.Equal(t, "demo.log_table|16|bk_sql|1001_demo_v2", v2.TableUUID())
		assert.NotEqual(t, v1.TableUUID(), v2.TableUUID())

		v1Slice := v1
		v1Slice.SliceID = "0"
		v2Slice := v2
		v2Slice.SliceID = "0"
		assert.Equal(t, "demo.log_table|16|0|bk_sql|1001_demo_v1", v1Slice.TableUUID())
		assert.Equal(t, "demo.log_table|16|0|bk_sql|1001_demo_v2", v2Slice.TableUUID())
	})

	t.Run("doris direct and elasticsearch paths remain unchanged", func(t *testing.T) {
		dorisQ := Query{
			TableID:      "demo.log_table",
			StorageID:    "16",
			StorageType:  BkSqlStorageType,
			QueryBackend: DorisStorageType,
			DB:           "1001_demo_v1",
			PaginationDB: "1001_demo_v1",
			DirectTables: []PhysicalTable{{Database: "logs", Table: "demo_v1"}},
		}
		assert.Equal(t, "demo.log_table|16|doris|`logs`.`demo_v1`", dorisQ.TableUUID())

		esQ := Query{
			TableID:     "demo.es_table",
			StorageID:   "3",
			StorageType: ElasticsearchStorageType,
			DB:          "1001_es_index",
		}
		assert.Equal(t, "demo.es_table|3", esQ.TableUUID())
	})
}
