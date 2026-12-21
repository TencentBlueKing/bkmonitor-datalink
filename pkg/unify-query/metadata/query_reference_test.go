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
	t.Run("bk_sql single db isolates same-cluster switched tables", func(t *testing.T) {
		v1 := Query{
			TableID:     "space_51_bklog.test_doris",
			StorageID:   "43",
			StorageType: BkSqlStorageType,
			Measurement: DorisStorageType,
			DB:          "2_bklog_space_51_87vi043ycnr7sqdq",
		}
		v2 := v1
		v2.DB = "2_bkm_space_51_bklog_test_r79q6j5voh_v2"

		assert.Equal(t, "space_51_bklog.test_doris|43", v1.BaseTableUUID())
		assert.Equal(t, v1.BaseTableUUID(), v2.BaseTableUUID())
		assert.Equal(t, "space_51_bklog.test_doris|43|bk_sql|2_bklog_space_51_87vi043ycnr7sqdq", v1.TableUUID())
		assert.Equal(t, "space_51_bklog.test_doris|43|bk_sql|2_bkm_space_51_bklog_test_r79q6j5voh_v2", v2.TableUUID())
		assert.NotEqual(t, v1.TableUUID(), v2.TableUUID())

		// 续页恢复 QueryBackend=bk_sql 后 TableUUID 保持一致
		v1Next := v1
		v1Next.QueryBackend = BkSqlStorageType
		assert.Equal(t, v1.TableUUID(), v1Next.TableUUID())
	})

	t.Run("bk_sql merged dbs are sorted and single-element matches db", func(t *testing.T) {
		single := Query{
			TableID:     "a",
			StorageID:   "16",
			StorageType: BkSqlStorageType,
			DB:          "1001_a",
		}
		singleMerged := single
		singleMerged.DBs = []string{"1001_a"}
		assert.Equal(t, single.TableUUID(), singleMerged.TableUUID())

		mergedAB := Query{
			TableID:     "a",
			StorageID:   "16",
			StorageType: BkSqlStorageType,
			DB:          "1001_a",
			DBs:         []string{"1001_b", "1001_a"},
		}
		assert.Equal(t, "a|16|bk_sql|1001_a|1001_b", mergedAB.TableUUID())
		// 不应原地修改调用方的 DBs 切片顺序
		assert.Equal(t, []string{"1001_b", "1001_a"}, mergedAB.DBs)
	})

	t.Run("bk_sql scroll slice keeps slice_id and db distinct", func(t *testing.T) {
		v1 := Query{
			TableID:     "space_51_bklog.test_doris",
			StorageID:   "43",
			SliceID:     "0",
			StorageType: BkSqlStorageType,
			DB:          "db_v1",
		}
		v2 := v1
		v2.DB = "db_v2"
		assert.Equal(t, "space_51_bklog.test_doris|43|0|bk_sql|db_v1", v1.TableUUID())
		assert.Equal(t, "space_51_bklog.test_doris|43|0|bk_sql|db_v2", v2.TableUUID())
	})

	t.Run("bk_sql empty db falls back to base uuid", func(t *testing.T) {
		q := Query{
			TableID:     "same-table",
			StorageID:   "same-storage",
			SliceID:     "0",
			StorageType: BkSqlStorageType,
		}
		assert.Equal(t, "same-table|same-storage|0", q.TableUUID())
	})

	t.Run("doris direct and elasticsearch paths remain unchanged", func(t *testing.T) {
		dorisQ := Query{
			TableID:      "space_51_bklog.test_doris",
			StorageID:    "43",
			StorageType:  BkSqlStorageType,
			QueryBackend: DorisStorageType,
			DB:           "db_v1",
			DirectTables: []PhysicalTable{{Database: "mapleleaf_2", Table: "tbl_v1"}},
		}
		assert.Equal(t, "space_51_bklog.test_doris|43|doris|`mapleleaf_2`.`tbl_v1`", dorisQ.TableUUID())

		esQ := Query{
			TableID:     "result_table.es",
			StorageID:   "3",
			StorageType: ElasticsearchStorageType,
			DB:          "v2_2_bklog_index",
		}
		assert.Equal(t, "result_table.es|3", esQ.TableUUID())
	})
}
