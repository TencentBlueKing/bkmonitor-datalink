// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.

package v1beta3

import (
	"context"
	"encoding/json"
	"sort"
	"time"

	pl "github.com/prometheus/prometheus/promql"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/metadata"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/query/structured"
)

type timeGraphMatrixSlot struct {
	key     string
	matrix  pl.Matrix
	partial bool
	// status 是这次物理读取留下的不完整原因，复用时原样写回，原因与重新读取时相同。
	status string
}

// loadPrepared 在单次请求内最多保留一个 Matrix；每条逻辑查询仍重新准备，
// 路由或权限变化就会生成不同键，不能命中过期输入。
func (loader *timeGraphMatrixLoader) loadPrepared(ctx context.Context, query *structured.QueryTs, expression string,
	params *metadata.QueryParams, fetch func() (pl.Matrix, bool, error),
) (pl.Matrix, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	key := ""
	if loader.topology && SharedTopologyReuseMatrix && timeGraphQueryStage(ctx) == "relation-edge" &&
		params != nil && params.StorageType != nil && params.IsDirectQuery() {
		key = loader.matrixReuseKey(ctx, query, expression, params)
	}
	if key != "" && loader.lastMatrix.key == key {
		loader.reusedQueryCount++
		if loader.lastMatrix.status != "" {
			metadata.SetStatus(ctx, metadata.QueryTsPartial, loader.lastMatrix.status)
		}
		return loader.lastMatrix.matrix, loader.lastMatrix.partial, nil
	}
	// 先释放旧 Matrix 的引用再取新数据，避免两份大输入同时存活。
	loader.lastMatrix = timeGraphMatrixSlot{}
	loader.physicalQueryCount++
	matrix, partial, err := fetch()
	// 覆盖原因并入后 partial 位必为真，看不出后端自己是否也报告了结果不完整；两者同时出现时先记下
	// backend_partial，消费方可以只忽略单纯的覆盖不一致，而不漏掉真实的不完整。
	if partial && len(metadata.GetStorageCoverageReasons(ctx)) > 0 {
		addTimeGraphPartialReason(ctx, "backend_partial")
	}
	// 覆盖原因须在快照前并入，复用命中时才会随 status 写回。
	addTimeGraphStorageCoverageReasons(ctx)
	// 复用槽只记后端不完整；source_info_no_route 是路由状态，由 queryWithQuality 按原因单独记录。
	status := ""
	if current := metadata.GetStatus(ctx); current != nil && current.Code == metadata.QueryTsPartial && current.Message != "source_info_no_route" {
		partial, status = true, current.Message
	}
	if err == nil && key != "" {
		loader.lastMatrix = timeGraphMatrixSlot{key: key, matrix: matrix, partial: partial, status: status}
	}
	return matrix, partial, err
}

func (loader *timeGraphMatrixLoader) matrixReuseKey(ctx context.Context, query *structured.QueryTs, expression string, params *metadata.QueryParams) string {
	user := *metadata.GetUser(ctx)
	user.HashID = ""
	var storage []string
	if params != nil && params.StorageType != nil {
		storage = params.StorageType.ToArray()
		sort.Strings(storage)
	}
	key := struct {
		Query           *structured.QueryTs
		Expression      string
		Expand          *metadata.VmExpand
		User            metadata.User
		Params          *metadata.QueryParams
		Storage         []string
		Start, End      time.Time
		Step, LookBack  time.Duration
		Exact, LeftOpen bool
		BackendBytes    int64
	}{
		Query:        query,
		Expression:   expression,
		Expand:       metadata.GetExpand(ctx),
		User:         user,
		Params:       params,
		Storage:      storage,
		Start:        loader.start,
		End:          loader.end,
		Step:         loader.step,
		LookBack:     loader.lookBack,
		Exact:        metadata.IsExactTimeGrid(ctx),
		LeftOpen:     metadata.IsLeftOpenTimeWindow(ctx),
		BackendBytes: metadata.BackendResponseLimit(ctx),
	}
	encoded, err := json.Marshal(key)
	if err != nil {
		return ""
	}
	return string(encoded)
}
