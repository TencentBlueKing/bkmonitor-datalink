// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package structured

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/metadata"
	uqQuery "github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/query"
)

func directTables(name string) map[string]metadata.PhysicalTable {
	return map[string]metadata.PhysicalTable{"main": {Database: "logs", Table: name, AnalyzedFields: []string{"log"}}}
}

func TestBKBasePaginationCompatibility(t *testing.T) {
	for _, mode := range []string{"merged", "merged_enable", "merged_disable", "legacy_merged_enable", "legacy_search_after", "legacy_offset"} {
		t.Run(mode, func(t *testing.T) {
			ctx, req, table := rawPlanFixture()
			enabled := mode == "merged_disable"
			ctx = metadata.WithQueryFlags(ctx, metadata.QueryFlags{DorisDirectQuery: &enabled})
			table.StorageType = metadata.BkSqlStorageType
			table.Measurement = metadata.DorisStorageType
			table.TableID, table.DB = "a", "1001_a"
			table.PhysicalTables = directTables("a")
			table.StorageClusterRecords = nil
			req.IsSearchAfter = true
			option := &metadata.ResultTableOption{SearchAfter: []any{42}}
			if mode == "merged" || mode == "merged_enable" || mode == "merged_disable" || mode == "legacy_merged_enable" {
				second := *table
				second.TableID, second.DB = "b", "1001_b"
				second.PhysicalTables = directTables("b")
				req.TsDBMap["A"] = TsDBs{&second, table}
				req.IsMergeDB = true
				if mode != "legacy_merged_enable" {
					option.QueryBackend = metadata.BkSqlStorageType
				}
			} else if mode == "legacy_offset" {
				from := 20
				option = &metadata.ResultTableOption{From: &from}
			}
			plan, err := req.ToRawQueryPlan(ctx)
			require.NoError(t, err)
			require.Equal(t, 1, plan.Queries.Count())
			req.ResultTableOptions = metadata.ResultTableOptions{}
			plan.Queries.Range("", func(q *metadata.Query) {
				if mode == "merged_disable" {
					option.QueryBackend = metadata.DorisStorageType
					option.DirectTables = q.DirectTables
				}
				req.ResultTableOptions[q.TableUUID()] = option
			})
			enabled = mode != "merged" && mode != "merged_disable"
			ctx = metadata.WithQueryFlags(ctx, metadata.QueryFlags{DorisDirectQuery: &enabled})
			plan, err = req.ToRawQueryPlan(ctx)
			require.NoError(t, err)
			require.Equal(t, 1, plan.Queries.Count())
			plan.Routes.Range("", func(q *metadata.Query) {
				require.Equal(t, option, q.ResultTableOption)
			})
			plan.Queries.Range("", func(q *metadata.Query) {
				if mode == "merged_disable" {
					require.Equal(t, metadata.DorisStorageType, q.QueryBackend)
					require.Len(t, q.DirectTables, 2)
				} else {
					require.Equal(t, metadata.BkSqlStorageType, q.QueryBackend)
					require.Empty(t, q.DirectTables)
				}
				require.Equal(t, option, q.ResultTableOption)
				if mode == "merged" || mode == "merged_enable" || mode == "merged_disable" || mode == "legacy_merged_enable" {
					require.Equal(t, []string{"1001_a", "1001_b"}, q.DBs)
				}
			})
		})
	}
}

func TestDorisPhysicalRouteSelection(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		ctx, req, table := rawPlanFixture()
		ctx = metadata.WithQueryFlags(ctx, metadata.QueryFlags{DorisDirectQuery: &enabled})
		table.StorageType = metadata.BkSqlStorageType
		table.Measurement = metadata.DorisStorageType
		table.DB = "1001_logical"
		table.PhysicalTables = directTables("current")
		table.StorageClusterRecords = nil
		plan, err := req.ToRawQueryPlan(ctx)
		require.NoError(t, err)
		require.Equal(t, 1, plan.Queries.Count())
		plan.Queries.Range("", func(q *metadata.Query) {
			require.Equal(t, "1001_logical", q.DB)
			if enabled {
				require.Equal(t, "doris", q.QueryBackend)
				require.Equal(t, "current", q.DirectTables[0].Table)
			} else {
				require.Empty(t, q.QueryBackend)
			}
		})
	}
}

func TestDorisHistoricalPhysicalTargetsRemainDistinct(t *testing.T) {
	ctx, req, table := rawPlanFixture()
	enabled := true
	ctx = metadata.WithQueryFlags(ctx, metadata.QueryFlags{DorisDirectQuery: &enabled})
	table.StorageType = metadata.BkSqlStorageType
	table.Measurement = metadata.DorisStorageType
	table.DB = "1001_logical"
	table.PhysicalTables = directTables("must_not_inherit")
	table.StorageClusterRecords = rawPlanRecords(table, "16", "16")
	table.StorageClusterRecords[0].PhysicalTables = directTables("old")
	table.StorageClusterRecords[1].PhysicalTables = directTables("new")
	plan, err := req.ToRawQueryPlan(ctx)
	require.NoError(t, err)
	require.Equal(t, 2, plan.Queries.Count())
	found := map[string]bool{}
	plan.Queries.Range("", func(q *metadata.Query) { found[q.DirectTables[0].Table] = true })
	require.Equal(t, map[string]bool{"old": true, "new": true}, found)
	req.IsMergeDB = true
	plan, err = req.ToRawQueryPlan(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, plan.Queries.Count())
	plan.Queries.Range("", func(q *metadata.Query) { require.Len(t, q.DirectTables, 2) })
	// 历史记录没有物理配置时只查其 BKBase ID，不能继承当前表。
	req.IsMergeDB = false
	table.StorageClusterRecords[0].PhysicalTables = nil
	plan, err = req.ToRawQueryPlan(ctx)
	require.NoError(t, err)
	backends := map[string]int{}
	plan.Queries.Range("", func(q *metadata.Query) { backends[q.QueryBackend]++ })
	require.Equal(t, map[string]int{"": 1, "doris": 1}, backends)
}

func TestDorisPhysicalOnlyHistoricalRoute(t *testing.T) {
	ctx, req, table := rawPlanFixture()
	enabled := false
	ctx = metadata.WithQueryFlags(ctx, metadata.QueryFlags{DorisDirectQuery: &enabled})
	table.StorageType = metadata.BkSqlStorageType
	table.Measurement = metadata.DorisStorageType
	table.StorageClusterRecords = uqQuery.StorageClusterRecords{{StorageID: "16", StorageType: "bk_sql", ClusterName: "doris", Measurement: "doris", PhysicalTables: directTables("physical_only"), EnableTime: rawPlanStart - 1}}
	plan, err := req.ToRawQueryPlan(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, plan.Queries.Count())
	plan.Queries.Range("", func(q *metadata.Query) { require.Empty(t, q.DB); require.Equal(t, "doris", q.QueryBackend) })
}

func TestDorisPhysicalOnlyUnionPlan(t *testing.T) {
	ctx, req, table := rawPlanFixture()
	enabled := true
	ctx = metadata.WithQueryFlags(ctx, metadata.QueryFlags{DorisDirectQuery: &enabled})
	table.StorageType = "bk_sql"
	table.Measurement = "doris"
	table.DB = ""
	table.StorageClusterRecords = rawPlanRecords(table, "16", "16")
	table.StorageClusterRecords[0].PhysicalTables = directTables("old")
	table.StorageClusterRecords[1].PhysicalTables = directTables("new")
	req.IsMergeDB = true
	plan, err := req.ToRawQueryPlan(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, plan.Queries.Count())
	plan.Queries.Range("", func(q *metadata.Query) { require.Len(t, q.DirectTables, 2); require.Equal(t, "doris", q.QueryBackend) })
}

func TestDorisPaginationKeepsSelectedBackend(t *testing.T) {
	ctx, req, table := rawPlanFixture()
	enabled := true
	ctx = metadata.WithQueryFlags(ctx, metadata.QueryFlags{DorisDirectQuery: &enabled})
	table.StorageType = metadata.BkSqlStorageType
	table.Measurement = "doris"
	table.DB = "1001_rt"
	table.PhysicalTables = directTables("main")
	table.StorageClusterRecords = nil
	plan, err := req.ToRawQueryPlan(ctx)
	require.NoError(t, err)
	options := metadata.ResultTableOptions{}
	plan.Queries.Range("", func(q *metadata.Query) {
		options[q.TableUUID()] = &metadata.ResultTableOption{QueryBackend: "doris", SearchAfter: []any{1}}
	})
	req.ResultTableOptions = options
	enabled = false
	ctx = metadata.WithQueryFlags(ctx, metadata.QueryFlags{DorisDirectQuery: &enabled})
	plan, err = req.ToRawQueryPlan(ctx)
	require.NoError(t, err)
	plan.Queries.Range("", func(q *metadata.Query) {
		require.Equal(t, "doris", q.QueryBackend)
		require.Equal(t, []any{1}, q.ResultTableOption.SearchAfter)
	})
}

func TestMergedDorisPaginationKeepsAllPhysicalTargets(t *testing.T) {
	ctx, req, table := rawPlanFixture()
	enabled := true
	ctx = metadata.WithQueryFlags(ctx, metadata.QueryFlags{DorisDirectQuery: &enabled})
	table.StorageType = "bk_sql"
	table.Measurement = "doris"
	table.DB = "1001_rt"
	table.StorageClusterRecords = rawPlanRecords(table, "16", "16")
	table.StorageClusterRecords[0].PhysicalTables = directTables("old")
	table.StorageClusterRecords[1].PhysicalTables = directTables("new")
	req.IsMergeDB = true
	plan, err := req.ToRawQueryPlan(ctx)
	require.NoError(t, err)
	options := metadata.ResultTableOptions{}
	plan.Queries.Range("", func(q *metadata.Query) {
		options[q.TableUUID()] = &metadata.ResultTableOption{QueryBackend: "doris", DirectTables: q.DirectTables, SearchAfter: []any{1}}
	})
	req.ResultTableOptions = options
	enabled = false
	ctx = metadata.WithQueryFlags(ctx, metadata.QueryFlags{DorisDirectQuery: &enabled})
	plan, err = req.ToRawQueryPlan(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, plan.Queries.Count())
	plan.Queries.Range("", func(q *metadata.Query) {
		require.Equal(t, "doris", q.QueryBackend)
		require.Len(t, q.DirectTables, 2)
		require.Equal(t, []any{1}, q.ResultTableOption.SearchAfter)
	})
}

func TestMergedPaginationDoesNotPinOtherClusters(t *testing.T) {
	for _, firstDirect := range []bool{false, true} {
		ctx, req, table := rawPlanFixture()
		ctx = metadata.WithQueryFlags(ctx, metadata.QueryFlags{DorisDirectQuery: &firstDirect})
		table.StorageType, table.Measurement = metadata.BkSqlStorageType, metadata.DorisStorageType
		table.DB = "1001_a"
		table.PhysicalTables = directTables("a")
		table.StorageClusterRecords = nil
		req.IsMergeDB, req.IsSearchAfter = true, true
		plan, err := req.ToRawQueryPlan(ctx)
		require.NoError(t, err)
		req.ResultTableOptions = metadata.ResultTableOptions{}
		plan.Queries.Range("", func(q *metadata.Query) {
			backend := metadata.BkSqlStorageType
			if firstDirect {
				backend = metadata.DorisStorageType
			}
			req.ResultTableOptions[q.TableUUID()] = &metadata.ResultTableOption{QueryBackend: backend, DirectTables: q.DirectTables, SearchAfter: []any{42}}
		})
		other := *table
		other.TableID, other.StorageID = "other", "99"
		req.TsDBMap["A"] = append(req.TsDBMap["A"], &other)
		nextDirect := !firstDirect
		ctx = metadata.WithQueryFlags(ctx, metadata.QueryFlags{DorisDirectQuery: &nextDirect})
		plan, err = req.ToRawQueryPlan(ctx)
		require.NoError(t, err)
		require.Equal(t, 2, plan.Queries.Count())
		plan.Queries.Range("", func(q *metadata.Query) {
			if q.StorageID == "99" {
				require.Nil(t, q.ResultTableOption)
				require.Equal(t, nextDirect, q.QueryBackend == metadata.DorisStorageType)
			}
		})
	}
}

func TestMixedBackendPaginationIndependentOfRTOrder(t *testing.T) {
	for _, order := range []string{"abc", "acb", "bac", "bca", "cab", "cba"} {
		for _, nextDirect := range []bool{true, false} {
			t.Run(order+map[bool]string{true: "_enabled", false: "_disabled"}[nextDirect], func(t *testing.T) {
				ctx, req, table := rawPlanFixture()
				enabled := true
				ctx = metadata.WithQueryFlags(ctx, metadata.QueryFlags{DorisDirectQuery: &enabled})
				table.StorageType, table.Measurement = metadata.BkSqlStorageType, metadata.DorisStorageType
				table.StorageClusterRecords = nil
				tables := make(map[rune]*uqQuery.TsDBV2)
				for _, name := range "abc" {
					member := *table
					member.TableID, member.DB = string(name), "1001_"+string(name)
					if name != 'c' {
						member.PhysicalTables = directTables(string(name))
					}
					tables[name] = &member
				}
				req.TsDBMap["A"] = TsDBs{tables['a'], tables['b'], tables['c']}
				req.IsMergeDB, req.IsSearchAfter = true, true
				plan, err := req.ToRawQueryPlan(ctx)
				require.NoError(t, err)
				require.Equal(t, 2, plan.Queries.Count())
				req.ResultTableOptions = metadata.ResultTableOptions{}
				plan.Queries.Range("", func(q *metadata.Query) {
					// C 未配置物理表，沿用执行器返回的无后端标记旧格式游标。
					option := &metadata.ResultTableOption{SearchAfter: []any{300}}
					if q.QueryBackend == metadata.DorisStorageType {
						require.Equal(t, []string{"1001_a", "1001_b"}, q.DBs)
						option.QueryBackend = metadata.DorisStorageType
						option.DirectTables = q.DirectTables
						option.SearchAfter = []any{100}
					} else {
						require.Equal(t, []string{"1001_c"}, q.DBs)
					}
					req.ResultTableOptions[q.TableUUID()] = option
				})
				req.TsDBMap["A"] = nil
				for _, name := range order {
					req.TsDBMap["A"] = append(req.TsDBMap["A"], tables[name])
				}
				ctx = metadata.WithQueryFlags(ctx, metadata.QueryFlags{DorisDirectQuery: &nextDirect})
				plan, err = req.ToRawQueryPlan(ctx)
				require.NoError(t, err)
				require.Equal(t, 2, plan.Queries.Count())
				plan.Queries.Range("", func(q *metadata.Query) {
					require.NotNil(t, q.ResultTableOption)
					if q.QueryBackend == metadata.DorisStorageType {
						require.Equal(t, []string{"1001_a", "1001_b"}, q.DBs)
						require.ElementsMatch(t, []metadata.PhysicalTable{tables['a'].PhysicalTables["main"], tables['b'].PhysicalTables["main"]}, q.DirectTables)
						require.Equal(t, []any{100}, q.ResultTableOption.SearchAfter)
					} else {
						require.Equal(t, []string{"1001_c"}, q.DBs)
						require.Empty(t, q.DirectTables)
						require.Equal(t, []any{300}, q.ResultTableOption.SearchAfter)
					}
				})
			})
		}
	}
}

func TestDorisHistoricalBKBaseClusterWithoutHeader(t *testing.T) {
	ctx, req, table := rawPlanFixture()
	table.StorageType, table.Measurement = metadata.BkSqlStorageType, metadata.DorisStorageType
	table.StorageClusterRecords = rawPlanRecords(table, "16")
	route := &table.StorageClusterRecords[0]
	route.StorageName, route.ClusterName = "", "historical"
	route.PhysicalTables = directTables("old")
	plan, err := req.ToRawQueryPlan(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, plan.Queries.Count())
	plan.Queries.Range("", func(q *metadata.Query) {
		require.Empty(t, q.QueryBackend)
		require.Equal(t, "historical", q.StorageName)
		require.Equal(t, route.DB, q.DB)
	})
}

func TestESMeasurementNamedDorisKeepsPaginationBackend(t *testing.T) {
	ctx, req, table := rawPlanFixture()
	table.Measurement = "doris"
	table.StorageClusterRecords = nil
	req.IsSearchAfter = true
	plan, err := req.ToRawQueryPlan(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, plan.Queries.Count())
	option := &metadata.ResultTableOption{SearchAfter: []any{42}}
	req.ResultTableOptions = metadata.ResultTableOptions{}
	plan.Queries.Range("", func(q *metadata.Query) { req.ResultTableOptions[q.TableUUID()] = option })
	plan, err = req.ToRawQueryPlan(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, plan.Queries.Count())
	plan.Queries.Range("", func(q *metadata.Query) {
		require.Equal(t, metadata.ElasticsearchStorageType, q.StorageType)
		require.Empty(t, q.QueryBackend)
		require.Equal(t, option, q.ResultTableOption)
	})
}

func TestBKBaseSameClusterSwitchIsolatesTableUUIDAndCursors(t *testing.T) {
	for _, nextDirect := range []bool{false, true} {
		t.Run(map[bool]string{false: "keep_bksql", true: "toggle_doris_on"}[nextDirect], func(t *testing.T) {
			ctx, req, table := rawPlanFixture()
			enabled := false
			ctx = metadata.WithQueryFlags(ctx, metadata.QueryFlags{DorisDirectQuery: &enabled})
			table.TableID = "demo.switched_doris"
			table.StorageType = metadata.BkSqlStorageType
			table.Measurement = metadata.DorisStorageType
			table.StorageID = "16"
			table.DB = "1001_demo_v2"
			table.PhysicalTables = directTables("demo_v2")
			table.StorageClusterRecords = rawPlanRecords(table, "16", "16")
			table.StorageClusterRecords[0].DB = "1001_demo_v1"
			table.StorageClusterRecords[0].PhysicalTables = directTables("demo_v1")
			table.StorageClusterRecords[1].DB = "1001_demo_v2"
			table.StorageClusterRecords[1].PhysicalTables = directTables("demo_v2")
			req.IsSearchAfter = true
			req.IsMergeDB = false

			plan, err := req.ToRawQueryPlan(ctx)
			require.NoError(t, err)
			require.Equal(t, 2, plan.Queries.Count())

			uuidsByDB := make(map[string]string)
			options := metadata.ResultTableOptions{}
			plan.Queries.Range("", func(q *metadata.Query) {
				require.Empty(t, q.QueryBackend)
				require.Equal(t, "demo.switched_doris|16", q.BaseTableUUID())
				uuidsByDB[q.DB] = q.TableUUID()
				options[q.TableUUID()] = &metadata.ResultTableOption{
					QueryBackend: metadata.BkSqlStorageType,
					SearchAfter:  []any{q.DB + "_cursor"},
				}
			})
			require.Equal(t, "demo.switched_doris|16|bk_sql|1001_demo_v1", uuidsByDB["1001_demo_v1"])
			require.Equal(t, "demo.switched_doris|16|bk_sql|1001_demo_v2", uuidsByDB["1001_demo_v2"])
			require.Len(t, options, 2)

			req.ResultTableOptions = options
			ctx = metadata.WithQueryFlags(ctx, metadata.QueryFlags{DorisDirectQuery: &nextDirect})
			plan, err = req.ToRawQueryPlan(ctx)
			require.NoError(t, err)
			require.Equal(t, 2, plan.Queries.Count())
			plan.Queries.Range("", func(q *metadata.Query) {
				require.Equal(t, metadata.BkSqlStorageType, q.QueryBackend)
				require.Empty(t, q.DirectTables)
				require.NotNil(t, q.ResultTableOption)
				require.Equal(t, []any{q.DB + "_cursor"}, q.ResultTableOption.SearchAfter)
			})
		})
	}
}

func TestBKBasePaginationPlanBasedIsolationAndAmbiguityGuard(t *testing.T) {
	t.Run("single table keeps legacy key unchanged", func(t *testing.T) {
		ctx, req, table := rawPlanFixture()
		enabled := true
		ctx = metadata.WithQueryFlags(ctx, metadata.QueryFlags{DorisDirectQuery: &enabled})
		table.TableID = "demo.single_doris"
		table.StorageType = metadata.BkSqlStorageType
		table.Measurement = metadata.DorisStorageType
		table.StorageID = "16"
		table.DB = "1001_single_v1"
		table.PhysicalTables = directTables("single_v1")
		table.StorageClusterRecords = nil
		req.IsSearchAfter = true
		legacyOpt := &metadata.ResultTableOption{SearchAfter: []any{101}}
		req.ResultTableOptions = metadata.ResultTableOptions{
			"demo.single_doris|16": legacyOpt,
		}

		plan, err := req.ToRawQueryPlan(ctx)
		require.NoError(t, err)
		require.Equal(t, 1, plan.Queries.Count())
		plan.Queries.Range("", func(q *metadata.Query) {
			require.Equal(t, metadata.BkSqlStorageType, q.QueryBackend)
			require.Equal(t, legacyOpt, q.ResultTableOption)
			require.Equal(t, "demo.single_doris|16", q.TableUUID())
			require.Empty(t, q.PaginationDB)
		})
	})

	t.Run("same cluster merged into one query keeps legacy key", func(t *testing.T) {
		ctx, req, table := rawPlanFixture()
		enabled := true
		ctx = metadata.WithQueryFlags(ctx, metadata.QueryFlags{DorisDirectQuery: &enabled})
		table.TableID = "demo.merged_doris"
		table.StorageType = metadata.BkSqlStorageType
		table.Measurement = metadata.DorisStorageType
		table.StorageID = "16"
		table.DB = "1001_demo_v2"
		table.PhysicalTables = directTables("demo_v2")
		table.StorageClusterRecords = rawPlanRecords(table, "16", "16")
		table.StorageClusterRecords[0].DB = "1001_demo_v1"
		table.StorageClusterRecords[0].PhysicalTables = directTables("demo_v1")
		table.StorageClusterRecords[1].DB = "1001_demo_v2"
		table.StorageClusterRecords[1].PhysicalTables = directTables("demo_v2")
		req.IsSearchAfter = true
		req.IsMergeDB = true
		legacyOpt := &metadata.ResultTableOption{SearchAfter: []any{303}}
		req.ResultTableOptions = metadata.ResultTableOptions{
			"demo.merged_doris|16": legacyOpt,
		}

		plan, err := req.ToRawQueryPlan(ctx)
		require.NoError(t, err)
		require.Equal(t, 1, plan.Queries.Count())
		plan.Queries.Range("", func(q *metadata.Query) {
			require.Equal(t, metadata.BkSqlStorageType, q.QueryBackend)
			require.Equal(t, []string{"1001_demo_v1", "1001_demo_v2"}, q.DBs)
			require.Equal(t, legacyOpt, q.ResultTableOption)
			require.Equal(t, "demo.merged_doris|16", q.TableUUID())
			require.Empty(t, q.PaginationDB)
		})
	})

	t.Run("is_merge_db enabled but unmergeable due to different StorageName isolates by DB and rejects ambiguous legacy key", func(t *testing.T) {
		ctx, req, table := rawPlanFixture()
		enabled := false
		ctx = metadata.WithQueryFlags(ctx, metadata.QueryFlags{DorisDirectQuery: &enabled})
		table.TableID = "demo.unmergeable_doris"
		table.StorageType = metadata.BkSqlStorageType
		table.Measurement = metadata.DorisStorageType
		table.StorageID = "16"
		table.DB = "1001_demo_v2"
		table.StorageClusterRecords = rawPlanRecords(table, "16", "16")
		table.StorageClusterRecords[0].DB = "1001_demo_v1"
		table.StorageClusterRecords[0].StorageName = "storage-alpha"
		table.StorageClusterRecords[0].PhysicalTables = directTables("demo_v1")
		table.StorageClusterRecords[1].DB = "1001_demo_v2"
		table.StorageClusterRecords[1].StorageName = "storage-beta"
		table.StorageClusterRecords[1].PhysicalTables = directTables("demo_v2")
		req.IsSearchAfter = true
		req.IsMergeDB = true

		// 首页：因为 StorageName 不同，mergeTarget 产出 2 个独立目标，自动按 DB 隔离。
		plan, err := req.ToRawQueryPlan(ctx)
		require.NoError(t, err)
		require.Equal(t, 2, plan.Queries.Count())
		options := metadata.ResultTableOptions{}
		plan.Queries.Range("", func(q *metadata.Query) {
			require.Equal(t, "demo.unmergeable_doris|16|bk_sql|"+q.DB, q.TableUUID())
			options[q.TableUUID()] = &metadata.ResultTableOption{
				QueryBackend: metadata.BkSqlStorageType,
				SearchAfter:  []any{q.DB + "_page1"},
			}
		})

		// 续页切开 doris_direct_query：仍沿用 bk_sql 并各自绑定独立游标。
		req.ResultTableOptions = options
		enabled = true
		ctx = metadata.WithQueryFlags(ctx, metadata.QueryFlags{DorisDirectQuery: &enabled})
		plan, err = req.ToRawQueryPlan(ctx)
		require.NoError(t, err)
		require.Equal(t, 2, plan.Queries.Count())
		plan.Queries.Range("", func(q *metadata.Query) {
			require.Equal(t, metadata.BkSqlStorageType, q.QueryBackend)
			require.NotNil(t, q.ResultTableOption)
			require.Equal(t, []any{q.DB + "_page1"}, q.ResultTableOption.SearchAfter)
		})

		// 传入有歧义的旧格式 key：明确报错，不静默复用。
		req.ResultTableOptions = metadata.ResultTableOptions{
			"demo.unmergeable_doris|16": {SearchAfter: []any{999}},
		}
		_, err = req.ToRawQueryPlan(ctx)
		require.Error(t, err)
		require.Contains(t, err.Error(), "ambiguous legacy pagination cursor")
	})

	t.Run("same cluster multi-db unmerged rejects ambiguous legacy key", func(t *testing.T) {
		for _, nextDirect := range []bool{false, true} {
			ctx, req, table := rawPlanFixture()
			ctx = metadata.WithQueryFlags(ctx, metadata.QueryFlags{DorisDirectQuery: &nextDirect})
			table.TableID = "demo.switched_doris"
			table.StorageType = metadata.BkSqlStorageType
			table.Measurement = metadata.DorisStorageType
			table.StorageID = "16"
			table.DB = "1001_demo_v2"
			table.StorageClusterRecords = rawPlanRecords(table, "16", "16")
			table.StorageClusterRecords[0].DB = "1001_demo_v1"
			table.StorageClusterRecords[0].PhysicalTables = directTables("demo_v1")
			table.StorageClusterRecords[1].DB = "1001_demo_v2"
			table.StorageClusterRecords[1].PhysicalTables = directTables("demo_v2")
			req.IsSearchAfter = true
			req.IsMergeDB = false
			req.ResultTableOptions = metadata.ResultTableOptions{
				"demo.switched_doris|16": {SearchAfter: []any{999}},
			}

			_, err := req.ToRawQueryPlan(ctx)
			require.Error(t, err)
			require.Contains(t, err.Error(), "ambiguous legacy pagination cursor")
		}
	})

	t.Run("is_merge_db enabled with merged group and unmergeable group keeps bk_sql backend on header toggle", func(t *testing.T) {
		ctx, req, table := rawPlanFixture()
		enabled := false
		ctx = metadata.WithQueryFlags(ctx, metadata.QueryFlags{DorisDirectQuery: &enabled})
		table.TableID = "demo.mixed_merge"
		table.StorageType = metadata.BkSqlStorageType
		table.Measurement = metadata.DorisStorageType
		table.StorageID = "16"
		table.DB = "1001_v3"
		records := rawPlanRecords(table, "16", "16", "16")
		records[0].DB, records[0].StorageName, records[0].PhysicalTables = "1001_v1", "storage-alpha", directTables("t1")
		records[1].DB, records[1].StorageName, records[1].PhysicalTables = "1001_v2", "storage-alpha", directTables("t2")
		records[2].DB, records[2].StorageName, records[2].PhysicalTables = "1001_v3", "storage-beta", directTables("t3")
		table.StorageClusterRecords = records
		req.IsSearchAfter = true
		req.IsMergeDB = true

		// 首页：v1+v2 同 StorageName 合并为一路，v3 因 StorageName 不同保持独立；两路均按 DBs 隔离。
		plan, err := req.ToRawQueryPlan(ctx)
		require.NoError(t, err)
		require.Equal(t, 2, plan.Queries.Count())
		options := metadata.ResultTableOptions{}
		plan.Queries.Range("", func(q *metadata.Query) {
			options[q.TableUUID()] = &metadata.ResultTableOption{
				QueryBackend: metadata.BkSqlStorageType,
				SearchAfter:  []any{q.TableUUID() + "_page1"},
			}
		})
		require.Contains(t, options, "demo.mixed_merge|16|bk_sql|1001_v1|1001_v2")
		require.Contains(t, options, "demo.mixed_merge|16|bk_sql|1001_v3")

		// 续页切开 doris_direct_query：合并组成员也必须按隔离前缀恢复 bk_sql 后端并绑定原游标。
		req.ResultTableOptions = options
		enabled = true
		ctx = metadata.WithQueryFlags(ctx, metadata.QueryFlags{DorisDirectQuery: &enabled})
		plan, err = req.ToRawQueryPlan(ctx)
		require.NoError(t, err)
		require.Equal(t, 2, plan.Queries.Count())
		plan.Queries.Range("", func(q *metadata.Query) {
			require.Equal(t, metadata.BkSqlStorageType, q.QueryBackend)
			require.NotNil(t, q.ResultTableOption)
			require.Equal(t, []any{q.TableUUID() + "_page1"}, q.ResultTableOption.SearchAfter)
		})

		// 若同一 DB 同时命中多个合并隔离键，明确报错而非依赖 map 遍历顺序。
		req.ResultTableOptions = metadata.ResultTableOptions{
			"demo.mixed_merge|16|bk_sql|1001_v1|1001_v2": {QueryBackend: metadata.BkSqlStorageType, SearchAfter: []any{1}},
			"demo.mixed_merge|16|bk_sql|1001_v1|1001_v3": {QueryBackend: metadata.BkSqlStorageType, SearchAfter: []any{2}},
		}
		_, err = req.ToRawQueryPlan(ctx)
		require.Error(t, err)
		require.Contains(t, err.Error(), "ambiguous BKBase pagination cursor")
	})

	t.Run("single table alternates between legacy and explicit bk_sql backend cursor", func(t *testing.T) {
		ctx, req, table := rawPlanFixture()
		table.TableID = "demo.single_doris"
		table.StorageType = metadata.BkSqlStorageType
		table.Measurement = metadata.DorisStorageType
		table.StorageID = "16"
		table.DB = "1001_single_v1"
		table.PhysicalTables = directTables("single_v1")
		table.StorageClusterRecords = nil
		req.IsSearchAfter = true

		cases := []struct {
			name   string
			direct bool
			opt    *metadata.ResultTableOption
		}{
			{
				name:   "legacy cursor without backend continues on new instance with direct flag",
				direct: true,
				opt:    &metadata.ResultTableOption{SearchAfter: []any{101}},
			},
			{
				name:   "explicit bk_sql cursor keeps base key for old instance",
				direct: false,
				opt:    &metadata.ResultTableOption{QueryBackend: metadata.BkSqlStorageType, SearchAfter: []any{202}},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				direct := tc.direct
				ctx := metadata.WithQueryFlags(ctx, metadata.QueryFlags{DorisDirectQuery: &direct})
				req.ResultTableOptions = metadata.ResultTableOptions{
					"demo.single_doris|16": tc.opt,
				}
				plan, err := req.ToRawQueryPlan(ctx)
				require.NoError(t, err)
				require.Equal(t, 1, plan.Queries.Count())
				plan.Queries.Range("", func(q *metadata.Query) {
					require.Equal(t, "demo.single_doris|16", q.TableUUID())
					require.Empty(t, q.PaginationDB)
					require.Equal(t, metadata.BkSqlStorageType, q.QueryBackend)
					require.Equal(t, tc.opt, q.ResultTableOption)
				})
			})
		}
	})

	t.Run("remaining single target preserves isolated key and fails if active target disappears", func(t *testing.T) {
		ctx, req, table := rawPlanFixture()
		enabled := true
		ctx = metadata.WithQueryFlags(ctx, metadata.QueryFlags{DorisDirectQuery: &enabled})
		table.TableID = "demo.switched_doris"
		table.StorageType = metadata.BkSqlStorageType
		table.Measurement = metadata.DorisStorageType
		table.StorageID = "16"
		table.DB = "1001_demo_v2"
		table.PhysicalTables = directTables("demo_v2")
		table.StorageClusterRecords = nil
		req.IsSearchAfter = true

		// v1 已完成（无活跃游标），当前路由只剩 v2：v2 必须继续保留隔离键而非退回基础键。
		v2Opt := &metadata.ResultTableOption{QueryBackend: metadata.BkSqlStorageType, SearchAfter: []any{200}}
		req.ResultTableOptions = metadata.ResultTableOptions{
			"demo.switched_doris|16|bk_sql|1001_demo_v1": {QueryBackend: metadata.BkSqlStorageType},
			"demo.switched_doris|16|bk_sql|1001_demo_v2": v2Opt,
		}
		plan, err := req.ToRawQueryPlan(ctx)
		require.NoError(t, err)
		require.Equal(t, 1, plan.Queries.Count())
		plan.Queries.Range("", func(q *metadata.Query) {
			require.Equal(t, metadata.BkSqlStorageType, q.QueryBackend)
			require.Equal(t, "demo.switched_doris|16|bk_sql|1001_demo_v2", q.TableUUID())
			require.Equal(t, v2Opt, q.ResultTableOption)
		})

		// v1 以 From=0（与 hasRawPaginationCursor 一致视为已完成）退出路由时，不视为活跃游标。
		zero := 0
		req.ResultTableOptions = metadata.ResultTableOptions{
			"demo.switched_doris|16|bk_sql|1001_demo_v1": {QueryBackend: metadata.BkSqlStorageType, From: &zero},
			"demo.switched_doris|16|bk_sql|1001_demo_v2": v2Opt,
		}
		plan, err = req.ToRawQueryPlan(ctx)
		require.NoError(t, err)
		require.Equal(t, 1, plan.Queries.Count())
		plan.Queries.Range("", func(q *metadata.Query) {
			require.Equal(t, "demo.switched_doris|16|bk_sql|1001_demo_v2", q.TableUUID())
			require.Equal(t, v2Opt, q.ResultTableOption)
		})

		// 若 v1 仍有活跃游标但已从授权路由中消失，明确报错。
		req.ResultTableOptions = metadata.ResultTableOptions{
			"demo.switched_doris|16|bk_sql|1001_demo_v1": {QueryBackend: metadata.BkSqlStorageType, SearchAfter: []any{100}},
			"demo.switched_doris|16|bk_sql|1001_demo_v2": v2Opt,
		}
		_, err = req.ToRawQueryPlan(ctx)
		require.Error(t, err)
		require.Contains(t, err.Error(), "is no longer configured")
	})
}

func TestMergedDorisPaginationMatchesBasePrefixWithBkSqlStorageType(t *testing.T) {
	ctx, req, table := rawPlanFixture()
	enabled := true
	ctx = metadata.WithQueryFlags(ctx, metadata.QueryFlags{DorisDirectQuery: &enabled})
	table.TableID = "demo.switched_doris"
	table.StorageType = metadata.BkSqlStorageType
	table.Measurement = metadata.DorisStorageType
	table.StorageID = "16"
	table.DB = "1001_demo_v2"
	table.StorageClusterRecords = rawPlanRecords(table, "16", "16")
	table.StorageClusterRecords[0].DB = "1001_demo_v1"
	table.StorageClusterRecords[0].PhysicalTables = directTables("demo_v1")
	table.StorageClusterRecords[1].DB = "1001_demo_v2"
	table.StorageClusterRecords[1].PhysicalTables = directTables("demo_v2")
	req.IsMergeDB = true
	req.IsSearchAfter = true

	plan, err := req.ToRawQueryPlan(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, plan.Queries.Count())
	options := metadata.ResultTableOptions{}
	plan.Queries.Range("", func(q *metadata.Query) {
		require.Equal(t, metadata.DorisStorageType, q.QueryBackend)
		require.Equal(t, "demo.switched_doris|16|doris|`logs`.`demo_v2`|`logs`.`demo_v1`", q.TableUUID())
		options[q.TableUUID()] = &metadata.ResultTableOption{
			QueryBackend: metadata.DorisStorageType,
			DirectTables: q.DirectTables,
			SearchAfter:  []any{777},
		}
	})

	req.ResultTableOptions = options
	enabled = false
	ctx = metadata.WithQueryFlags(ctx, metadata.QueryFlags{DorisDirectQuery: &enabled})
	plan, err = req.ToRawQueryPlan(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, plan.Queries.Count())
	plan.Queries.Range("", func(q *metadata.Query) {
		require.Equal(t, metadata.DorisStorageType, q.QueryBackend)
		require.Len(t, q.DirectTables, 2)
		require.NotNil(t, q.ResultTableOption)
		require.Equal(t, []any{777}, q.ResultTableOption.SearchAfter)
	})
}
