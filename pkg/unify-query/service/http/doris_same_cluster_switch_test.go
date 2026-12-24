// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package http

import (
	"context"
	stdjson "encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	goRedis "github.com/go-redis/redis/v8"
	"github.com/jarcoal/httpmock"
	"github.com/stretchr/testify/require"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/internal/json"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/metadata"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/mock"
	queryPkg "github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/query"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/query/structured"
	redisUtil "github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/redis"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/tsdb"
)

type mockDorisLogRow struct {
	ts   int64
	gse  int64
	iter int64
	msg  string
}

func dorisSwitchCreateTableResp() string {
	return `{"result":true,"message":"success","code":"00","data":{"list":[` +
		`{"Field":"thedate","Type":"int","Null":"NO","Key":"YES","Default":null,"Extra":""},` +
		`{"Field":"dtEventTimeStamp","Type":"bigint","Null":"NO","Key":"YES","Default":null,"Extra":""},` +
		`{"Field":"dtEventTime","Type":"varchar(32)","Null":"NO","Key":"NO","Default":null,"Extra":""},` +
		`{"Field":"gseIndex","Type":"bigint","Null":"NO","Key":"YES","Default":null,"Extra":""},` +
		`{"Field":"iterationIndex","Type":"bigint","Null":"NO","Key":"YES","Default":null,"Extra":""},` +
		`{"Field":"message","Type":"text","Null":"YES","Key":"NO","Default":null,"Extra":""}` +
		`]}}`
}

func formatMockDorisRowsResponse(rows []mockDorisLogRow, total int) string {
	list := make([]map[string]any, 0, len(rows))
	for _, r := range rows {
		list = append(list, map[string]any{
			"dtEventTimeStamp": r.ts,
			"gseIndex":         r.gse,
			"iterationIndex":   r.iter,
			"message":          r.msg,
			"_timestamp_":      r.ts,
			"_value_":          r.ts,
			"__search_after_0": r.ts,
			"__search_after_1": r.gse,
			"__search_after_2": r.iter,
		})
	}
	payload, _ := stdjson.Marshal(map[string]any{
		"result":  true,
		"message": "success",
		"code":    "00",
		"data": map[string]any{
			"totalRecords": total,
			"list":         list,
		},
	})
	return string(payload)
}

func sameClusterDorisSwitchTsDB(storageID, dbV1, dbV2 string, switchTime int64) *queryPkg.TsDBV2 {
	return &queryPkg.TsDBV2{
		TableID:     "demo.switched_doris",
		DataLabel:   "demo_switched_doris",
		StorageType: metadata.BkSqlStorageType,
		StorageID:   storageID,
		ClusterName: "doris_demo",
		DB:          dbV2,
		Measurement: metadata.DorisStorageType,
		TimeField:   metadata.TimeField{Name: "dtEventTimeStamp", Type: "long", Unit: "millisecond"},
		PhysicalTables: map[string]metadata.PhysicalTable{
			"main": {Database: "logs", Table: "demo_v2"},
		},
		StorageClusterRecords: queryPkg.StorageClusterRecords{
			{
				StorageID:   storageID,
				StorageType: metadata.BkSqlStorageType,
				ClusterName: "doris_demo",
				DB:          dbV1,
				Measurement: metadata.DorisStorageType,
				PhysicalTables: map[string]metadata.PhysicalTable{
					"main": {Database: "logs", Table: "demo_v1"},
				},
				EnableTime: switchTime - 3600,
			},
			{
				StorageID:   storageID,
				StorageType: metadata.BkSqlStorageType,
				ClusterName: "doris_demo",
				DB:          dbV2,
				Measurement: metadata.DorisStorageType,
				PhysicalTables: map[string]metadata.PhysicalTable{
					"main": {Database: "logs", Table: "demo_v2"},
				},
				EnableTime: switchTime,
			},
		},
	}
}

// TestQueryRawSearchAfterSameClusterDorisSwitchBkSql 验证同集群 Doris 换表后，
// 未开启 doris_direct_query（走 bk_sql）且 is_merge_db=false 时，
// search_after 升序/降序翻页及其中一张表提前读完后另一张表游标稳定，全量数据 0 重复、0 漏数。
func TestQueryRawSearchAfterSameClusterDorisSwitchBkSql(t *testing.T) {
	const (
		storageID = "16"
		dbV1      = "1001_demo_v1"
		dbV2      = "1001_demo_v2"
		keyV1     = "demo.switched_doris|16|bk_sql|" + dbV1
		keyV2     = "demo.switched_doris|16|bk_sql|" + dbV2
	)

	switchTime := int64(1760000000)
	startMs := (switchTime - 120) * 1000
	endMs := (switchTime + 120) * 1000

	// v1 仅 2 条（第 2 页提前读完），v2 有 5 条（跨 3 页继续推进）。
	tablesData := map[string][]mockDorisLogRow{
		dbV1: {
			{ts: startMs + 1000, gse: 1, iter: 1, msg: "v1-1"},
			{ts: startMs + 2000, gse: 2, iter: 1, msg: "v1-2"},
		},
		dbV2: {
			{ts: switchTime*1000 + 1000, gse: 11, iter: 1, msg: "v2-1"},
			{ts: switchTime*1000 + 2000, gse: 12, iter: 1, msg: "v2-2"},
			{ts: switchTime*1000 + 3000, gse: 13, iter: 1, msg: "v2-3"},
			{ts: switchTime*1000 + 4000, gse: 14, iter: 1, msg: "v2-4"},
			{ts: switchTime*1000 + 5000, gse: 15, iter: 1, msg: "v2-5"},
		},
	}

	limitRe := regexp.MustCompile(`LIMIT\s+(\d+)`)
	searchAfterDescRe := regexp.MustCompile("`dtEventTimeStamp`\\s*<\\s*(\\d+)")
	searchAfterAscRe := regexp.MustCompile("`dtEventTimeStamp`\\s*>\\s*(\\d+)")

	for _, desc := range []bool{true, false} {
		name := "asc"
		orderField := "dtEventTimeStamp"
		if desc {
			name = "desc"
			orderField = "-dtEventTimeStamp"
		}
		t.Run(name, func(t *testing.T) {
			mock.Init()
			ctx := metadata.InitHashID(context.Background())
			metadata.SetUser(ctx, &metadata.User{SpaceUID: "bkcc__2"})
			direct := false
			ctx = metadata.WithQueryFlags(ctx, metadata.QueryFlags{DorisDirectQuery: &direct})
			tsdb.SetStorage(storageID, &tsdb.Storage{Type: metadata.BkSqlStorageType, Address: mock.BkBaseUrl})

			var (
				callsLock  sync.Mutex
				queryCalls = map[string]int{}
			)

			matcher := httpmock.NewMatcher("same-cluster-doris-switch-search-after-"+name, func(req *http.Request) bool {
				return req.URL.String() == mock.BkBaseUrl
			})
			httpmock.RegisterMatcherResponder(http.MethodPost, mock.BkBaseUrl, matcher, func(req *http.Request) (*http.Response, error) {
				var body struct {
					SQL string `json:"sql"`
				}
				if err := stdjson.NewDecoder(req.Body).Decode(&body); err != nil {
					return nil, err
				}
				if strings.HasPrefix(body.SQL, "SHOW CREATE TABLE") {
					return httpmock.NewStringResponse(http.StatusOK, dorisSwitchCreateTableResp()), nil
				}

				var db string
				switch {
				case strings.Contains(body.SQL, dbV1):
					db = dbV1
				case strings.Contains(body.SQL, dbV2):
					db = dbV2
				default:
					return nil, fmt.Errorf("unexpected SQL target: %s", body.SQL)
				}

				callsLock.Lock()
				queryCalls[db]++
				callsLock.Unlock()

				rows := append([]mockDorisLogRow(nil), tablesData[db]...)
				sort.Slice(rows, func(i, j int) bool {
					if desc {
						return rows[i].ts > rows[j].ts
					}
					return rows[i].ts < rows[j].ts
				})

				var filtered []mockDorisLogRow
				if desc {
					if m := searchAfterDescRe.FindStringSubmatch(body.SQL); len(m) == 2 {
						cursorTS, _ := strconv.ParseInt(m[1], 10, 64)
						for _, r := range rows {
							if r.ts < cursorTS {
								filtered = append(filtered, r)
							}
						}
					} else {
						filtered = rows
					}
				} else {
					if m := searchAfterAscRe.FindStringSubmatch(body.SQL); len(m) == 2 {
						cursorTS, _ := strconv.ParseInt(m[1], 10, 64)
						for _, r := range rows {
							if r.ts > cursorTS {
								filtered = append(filtered, r)
							}
						}
					} else {
						filtered = rows
					}
				}

				limit := len(filtered)
				if m := limitRe.FindStringSubmatch(body.SQL); len(m) == 2 {
					if parsed, err := strconv.Atoi(m[1]); err == nil && parsed < limit {
						limit = parsed
					}
				}
				return httpmock.NewStringResponse(http.StatusOK, formatMockDorisRowsResponse(filtered[:limit], len(rows))), nil
			})
			t.Cleanup(func() {
				httpmock.RegisterMatcherResponder(http.MethodPost, mock.BkBaseUrl, httpmock.NewMatcher("same-cluster-doris-switch-search-after-"+name, nil), nil)
			})

			var (
				allMsgs []string
				seen    = make(map[string]int)
				options metadata.ResultTableOptions
			)
			for page := 0; page < 10; page++ {
				queryTs := &structured.QueryTs{
					SpaceUid:      "bkcc__2",
					Start:         strconv.FormatInt(startMs, 10),
					End:           strconv.FormatInt(endMs, 10),
					Step:          "1m",
					Limit:         2,
					IsSearchAfter: true,
					IsMergeDB:     false,
					OrderBy:       structured.OrderBy{orderField, "gseIndex", "iterationIndex"},
					QueryList: []*structured.Query{
						{
							ReferenceName: "a",
							DataSource:    structured.BkLog,
							TableID:       "demo.switched_doris",
							FieldName:     "dtEventTimeStamp",
							KeepColumns:   []string{"message", "dtEventTimeStamp", "gseIndex", "iterationIndex"},
						},
					},
					TsDBMap: map[string]structured.TsDBs{
						"a": {sameClusterDorisSwitchTsDB(storageID, dbV1, dbV2, switchTime)},
					},
					ResultTableOptions: options,
				}
				_, list, nextOpts, _, err := queryRawWithInstance(ctx, queryTs)
				require.NoError(t, err)
				if page == 0 {
					require.Contains(t, nextOpts, keyV1)
					require.Contains(t, nextOpts, keyV2)
					require.NotEqual(t, nextOpts[keyV1].SearchAfter, nextOpts[keyV2].SearchAfter)
				}
				if page >= 2 && len(list) > 0 {
					// v1 提前读完后，v2 仍使用隔离键推进，不退回基础键。
					require.Contains(t, nextOpts, keyV2)
					require.NotContains(t, nextOpts, "demo.switched_doris|16")
				}
				if len(list) == 0 {
					break
				}
				for _, row := range list {
					msg := row["message"].(string)
					allMsgs = append(allMsgs, msg)
					seen[msg]++
				}
				options = nextOpts
			}

			require.Len(t, allMsgs, 7, "expected all 7 unique rows across v1 (2) and v2 (5) without duplicates or drops")
			require.Len(t, seen, 7)
			for msg, count := range seen {
				require.Equal(t, 1, count, "row %s appeared %d times", msg, count)
			}
			// v1 只有 2 条，第 1 页读完、第 2 页返回空即终止，后续页被跳过。
			require.Equal(t, 2, queryCalls[dbV1])
			require.Equal(t, 4, queryCalls[dbV2])
		})
	}
}

// TestQueryRawWithScrollSameClusterDorisSwitchBkSql 验证同集群 Doris 换表后，
// 未开启 doris_direct_query（走 bk_sql）且 is_merge_db=false 时，
// queryRawWithScroll 对新旧两张表分配独立 sliceKey 与游标，全量导出 0 重复、0 漏数。
func TestQueryRawWithScrollSameClusterDorisSwitchBkSql(t *testing.T) {
	const helperEnv = "UQ_DORIS_SWITCH_SCROLL_HELPER"
	if os.Getenv(helperEnv) != "1" {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		command := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestQueryRawWithScrollSameClusterDorisSwitchBkSql$", "-test.count=1", "-test.v")
		command.Env = append(os.Environ(), helperEnv+"=1")
		output, err := command.CombinedOutput()
		require.NoError(t, err, "isolated doris switch scroll test failed:\n%s", output)
		return
	}

	const (
		storageID = "16"
		dbV1      = "1001_demo_v1"
		dbV2      = "1001_demo_v2"
		sliceKey1 = "demo.switched_doris|16|0|bk_sql|" + dbV1
		sliceKey2 = "demo.switched_doris|16|0|bk_sql|" + dbV2
	)

	mock.Init()
	miniRedis := miniredis.RunT(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	ctx = metadata.InitHashID(ctx)
	metadata.SetUser(ctx, &metadata.User{Name: "tester", SpaceUID: "bkcc__2"})
	direct := false
	ctx = metadata.WithQueryFlags(ctx, metadata.QueryFlags{DorisDirectQuery: &direct})
	require.NoError(t, redisUtil.SetInstance(ctx, "doris-switch-scroll", "doris-switch-scroll", &goRedis.UniversalOptions{
		Addrs: []string{miniRedis.Addr()},
	}))
	t.Cleanup(redisUtil.Close)

	tsdb.SetStorage(storageID, &tsdb.Storage{Type: metadata.BkSqlStorageType, Address: mock.BkBaseUrl})

	switchTime := int64(1760000000)
	startMs := (switchTime - 120) * 1000
	endMs := (switchTime + 120) * 1000

	tablesData := map[string][]mockDorisLogRow{
		dbV1: {
			{ts: startMs + 5000, gse: 5, iter: 1, msg: "v1-5"},
			{ts: startMs + 4000, gse: 4, iter: 1, msg: "v1-4"},
			{ts: startMs + 3000, gse: 3, iter: 1, msg: "v1-3"},
			{ts: startMs + 2000, gse: 2, iter: 1, msg: "v1-2"},
			{ts: startMs + 1000, gse: 1, iter: 1, msg: "v1-1"},
		},
		dbV2: {
			{ts: switchTime*1000 + 3000, gse: 13, iter: 1, msg: "v2-3"},
			{ts: switchTime*1000 + 2000, gse: 12, iter: 1, msg: "v2-2"},
			{ts: switchTime*1000 + 1000, gse: 11, iter: 1, msg: "v2-1"},
		},
	}

	limitRe := regexp.MustCompile(`LIMIT\s+(\d+)`)
	offsetRe := regexp.MustCompile(`OFFSET\s+(\d+)`)

	matcher := httpmock.NewMatcher("same-cluster-doris-switch-scroll", func(req *http.Request) bool {
		return req.URL.String() == mock.BkBaseUrl
	})
	httpmock.RegisterMatcherResponder(http.MethodPost, mock.BkBaseUrl, matcher, func(req *http.Request) (*http.Response, error) {
		var body struct {
			SQL string `json:"sql"`
		}
		if err := stdjson.NewDecoder(req.Body).Decode(&body); err != nil {
			return nil, err
		}
		if strings.HasPrefix(body.SQL, "SHOW CREATE TABLE") {
			return httpmock.NewStringResponse(http.StatusOK, dorisSwitchCreateTableResp()), nil
		}

		var db string
		switch {
		case strings.Contains(body.SQL, dbV1):
			db = dbV1
		case strings.Contains(body.SQL, dbV2):
			db = dbV2
		default:
			return nil, fmt.Errorf("unexpected SQL target: %s", body.SQL)
		}

		rows := tablesData[db]
		offset := 0
		if m := offsetRe.FindStringSubmatch(body.SQL); len(m) == 2 {
			offset, _ = strconv.Atoi(m[1])
		}
		limit := len(rows)
		if m := limitRe.FindStringSubmatch(body.SQL); len(m) == 2 {
			limit, _ = strconv.Atoi(m[1])
		}
		if offset >= len(rows) {
			return httpmock.NewStringResponse(http.StatusOK, formatMockDorisRowsResponse(nil, len(rows))), nil
		}
		endIdx := offset + limit
		if endIdx > len(rows) {
			endIdx = len(rows)
		}
		return httpmock.NewStringResponse(http.StatusOK, formatMockDorisRowsResponse(rows[offset:endIdx], len(rows))), nil
	})
	t.Cleanup(func() {
		httpmock.RegisterMatcherResponder(http.MethodPost, mock.BkBaseUrl, httpmock.NewMatcher("same-cluster-doris-switch-scroll", nil), nil)
	})

	queryTs := &structured.QueryTs{
		SpaceUid:  "bkcc__2",
		Start:     strconv.FormatInt(startMs, 10),
		End:       strconv.FormatInt(endMs, 10),
		Step:      "1m",
		Limit:     2,
		Scroll:    "1m",
		SliceMax:  1,
		IsMergeDB: false,
		OrderBy:   structured.OrderBy{"-dtEventTimeStamp", "gseIndex", "iterationIndex"},
		QueryList: []*structured.Query{
			{
				ReferenceName: "a",
				DataSource:    structured.BkLog,
				TableID:       "demo.switched_doris",
				FieldName:     "dtEventTimeStamp",
				KeepColumns:   []string{"message", "dtEventTimeStamp", "gseIndex", "iterationIndex"},
			},
		},
		TsDBMap: map[string]structured.TsDBs{
			"a": {sameClusterDorisSwitchTsDB(storageID, dbV1, dbV2, switchTime)},
		},
	}

	queryBytes, err := json.Marshal(queryTs)
	require.NoError(t, err)
	session, err := redisUtil.GetOrCreateScrollSession(ctx, string(queryBytes), "1m", "10s", queryTs.SliceMax, queryTs.Limit)
	require.NoError(t, err)
	defer func() {
		_ = session.Clear(ctx)
	}()

	var (
		allMsgs   []string
		seen      = make(map[string]int)
		finalDone bool
	)
	for page := 0; page < 10; page++ {
		_, list, opts, _, done, scrollErr := queryRawWithScroll(ctx, queryTs, session)
		require.NoError(t, scrollErr)
		if page == 0 {
			require.Contains(t, opts, sliceKey1)
			require.Contains(t, opts, sliceKey2)
		}
		for _, row := range list {
			msg := row["message"].(string)
			allMsgs = append(allMsgs, msg)
			seen[msg]++
		}
		if done {
			finalDone = true
			break
		}
	}

	// v1 有 5 条、v2 有 3 条，长度不同，若 sliceKey 冲突会导致 v2 完成后提前把 v1 标为 Completed 或偏移错乱。
	require.True(t, finalDone, "expected new scroll session to finish with done=true")
	require.Len(t, allMsgs, 8, "expected all 8 unique rows across v1 (5) and v2 (3) without duplicates or drops")
	require.Len(t, seen, 8)
	for msg, count := range seen {
		require.Equal(t, 1, count, "row %s appeared %d times", msg, count)
	}

	// 模拟旧版本跨表导出已写入基础键 pending 分片：续读必须在执行查询和返回数据前明确报错并提示 clear_cache，
	// 防止按新隔离键从零重读且旧分片永远阻止 done=true。
	legacyCtx := metadata.InitHashID(ctx)
	metadata.SetUser(legacyCtx, &metadata.User{Name: "tester-legacy", SpaceUID: "bkcc__2"})
	legacyCtx = metadata.WithQueryFlags(legacyCtx, metadata.QueryFlags{DorisDirectQuery: &direct})
	legacySession, err := redisUtil.GetOrCreateScrollSession(legacyCtx, string(queryBytes), "1m", "10s", queryTs.SliceMax, queryTs.Limit)
	require.NoError(t, err)
	defer func() {
		_ = legacySession.Clear(legacyCtx)
	}()
	const legacySliceKey = "demo.switched_doris|16|0"
	legacySlice := legacySession.Slice(legacySliceKey)
	legacySlice.Offset = 2
	legacySlice.Status = redisUtil.StatusPending
	legacySession.UpdateSliceStatus(legacySliceKey, legacySlice)
	require.NoError(t, legacySession.Update(legacyCtx))

	_, legacyList, _, _, legacyDone, legacyErr := queryRawWithScroll(legacyCtx, queryTs, legacySession)
	require.Error(t, legacyErr)
	require.Contains(t, legacyErr.Error(), "ambiguous legacy scroll slice")
	require.Contains(t, legacyErr.Error(), "clear_cache")
	require.Empty(t, legacyList)
	require.True(t, legacyDone)
	require.False(t, legacySession.HasSlice(sliceKey1))
	require.False(t, legacySession.HasSlice(sliceKey2))
}
