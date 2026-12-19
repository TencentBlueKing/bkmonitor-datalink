// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package rawexec

import (
	"context"
	"fmt"
	"sort"
	"sync"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/metadata"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/query/structured"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/tsdb"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/tsdb/elasticsearch"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/tsdb/prometheus"
)

// TargetIssue 记录单个物理执行目标在计划、过滤或查询阶段遇到的缺口原因。
type TargetIssue struct {
	TargetID    string
	TableID     string
	StorageType string
	StorageID   string
	Reason      string
	Err         error
}

// TargetInfo 描述经过两级选路展开后的单个物理目标身份。
type TargetInfo struct {
	TargetID    string
	TableID     string
	StorageType string
	StorageID   string
	DB          string
}

// PageResult 显式返回单页 raw 执行的数据与逐目标核销清单，不依赖请求级全局 Status 传递状态。
type PageResult struct {
	Rows                []map[string]any
	RowsByTarget        map[string][]map[string]any
	TargetOptions       metadata.ResultTableOptions
	PlannedTargets      []TargetInfo
	ExecutedTargets     []string
	ExhaustedTargets    []string
	SkippedTargets      []TargetIssue
	PartialShardTargets []string
	OffsetFallbackIDs   []string
	FailedTargets       []TargetIssue
}

// InstanceResolver 根据 metadata.Query 解析对应的 TSDB 执行实例。
type InstanceResolver func(ctx context.Context, qry *metadata.Query) tsdb.Instance

// Executor 提供隔离 metadata 上下文、支持并发配额与逐目标核销的共享 raw 分页执行器。
type Executor struct {
	ResolveInstance InstanceResolver
	AcquireSlot     func(ctx context.Context) (release func(), err error)
}

func NewExecutor() *Executor {
	return &Executor{
		ResolveInstance: prometheus.GetTsDbInstance,
	}
}

func hasPaginationCursor(opt *metadata.ResultTableOption) bool {
	if opt == nil {
		return false
	}
	return len(opt.SearchAfter) > 0 || opt.From != nil
}

// ExecutePage 在隔离的 metadata 上下文中执行单页 search_after raw 查询，返回逐目标核销结果。
func (e *Executor) ExecutePage(ctx context.Context, queryTs *structured.QueryTs) (*PageResult, error) {
	if queryTs == nil {
		return nil, fmt.Errorf("queryTs is nil")
	}
	resolver := e.ResolveInstance
	if resolver == nil {
		resolver = prometheus.GetTsDbInstance
	}

	// 隔离 QueryParams 与 Status，仅继承父上下文取消信号、User、JwtPayLoad 与 FieldFormat。
	execCtx := metadata.WithIsolatedQueryMetadata(ctx)

	queryCopy := *queryTs
	queryCopy.AllowPartialESResults = true
	queryCopy.IsSearchAfter = true

	plan, err := queryCopy.ToRawQueryPlan(execCtx)
	if err != nil {
		return nil, err
	}

	res := &PageResult{
		Rows:          make([]map[string]any, 0),
		RowsByTarget:  make(map[string][]map[string]any),
		TargetOptions: make(metadata.ResultTableOptions),
	}

	qb := metadata.GetQueryParams(execCtx)
	var readyQueries []*metadata.Query

	plan.Queries.Range("", func(qry *metadata.Query) {
		if qry == nil {
			return
		}
		targetID := qry.TableUUID()
		res.PlannedTargets = append(res.PlannedTargets, TargetInfo{
			TargetID:    targetID,
			TableID:     qry.TableID,
			StorageType: qry.StorageType,
			StorageID:   qry.StorageID,
			DB:          qry.DB,
		})

		if qry.IsElasticsearchIndexPrefixMissing() {
			res.SkippedTargets = append(res.SkippedTargets, TargetIssue{
				TargetID:    targetID,
				TableID:     qry.TableID,
				StorageType: qry.StorageType,
				StorageID:   qry.StorageID,
				Reason:      "missing_index_prefix",
			})
			return
		}

		localQry := *qry
		localQry.IsSearchAfter = true
		if queryCopy.ResultTableOptions != nil {
			if prevOpt := queryCopy.ResultTableOptions.GetOption(targetID); prevOpt != nil {
				localQry.ResultTableOption = prevOpt.Clone()
			} else if len(queryCopy.ResultTableOptions) > 0 {
				// 后续页未带游标的目标已耗尽，本页跳过执行。
				res.ExhaustedTargets = append(res.ExhaustedTargets, targetID)
				return
			}
		} else {
			localQry.ResultTableOption = qry.ResultTableOption.Clone()
		}

		if len(queryCopy.ResultTableOptions) > 0 && !hasPaginationCursor(localQry.ResultTableOption) {
			res.ExhaustedTargets = append(res.ExhaustedTargets, targetID)
			return
		}
		if localQry.ResultTableOption != nil && localQry.ResultTableOption.From != nil {
			localQry.From = *localQry.ResultTableOption.From
		}

		readyQueries = append(readyQueries, &localQry)
	})

	if len(readyQueries) == 0 {
		return res, nil
	}

	var (
		wg sync.WaitGroup
		mu sync.Mutex
	)

	for _, qry := range readyQueries {
		localQry := qry
		targetID := localQry.TableUUID()

		var release func()
		if e.AcquireSlot != nil {
			var acquireErr error
			release, acquireErr = e.AcquireSlot(execCtx)
			if acquireErr != nil {
				mu.Lock()
				res.FailedTargets = append(res.FailedTargets, TargetIssue{
					TargetID:    targetID,
					TableID:     localQry.TableID,
					StorageType: localQry.StorageType,
					StorageID:   localQry.StorageID,
					Reason:      "budget_exhausted",
					Err:         acquireErr,
				})
				mu.Unlock()
				continue
			}
		}

		wg.Add(1)
		go func(q *metadata.Query, tid string, rel func()) {
			defer wg.Done()
			if rel != nil {
				defer rel()
			}

			// 为每个物理目标单独挂载 ES 部分分片计数器，精确识别哪路目标返回了部分分片。
			targetCtx, partialCounter := elasticsearch.WithPartialShardResults(execCtx)
			instance := resolver(targetCtx, q)
			if instance == nil {
				mu.Lock()
				res.FailedTargets = append(res.FailedTargets, TargetIssue{
					TargetID:    tid,
					TableID:     q.TableID,
					StorageType: q.StorageType,
					StorageID:   q.StorageID,
					Reason:      "target_query_failed",
					Err:         fmt.Errorf("tsdb instance is nil for table %s storage %s", q.TableID, q.StorageID),
				})
				mu.Unlock()
				return
			}

			rowCh := make(chan map[string]any, max(q.Size, 16))
			var targetRows []map[string]any
			var collectWg sync.WaitGroup
			collectWg.Add(1)
			go func() {
				defer collectWg.Done()
				for row := range rowCh {
					if row == nil {
						continue
					}
					delete(row, metadata.KeyTableUUID)
					targetRows = append(targetRows, row)
				}
			}()

			_, _, opt, queryErr := instance.QueryRawData(targetCtx, q, qb.Start, qb.End, rowCh)
			close(rowCh)
			collectWg.Wait()

			mu.Lock()
			defer mu.Unlock()
			res.ExecutedTargets = append(res.ExecutedTargets, tid)
			if queryErr != nil {
				res.FailedTargets = append(res.FailedTargets, TargetIssue{
					TargetID:    tid,
					TableID:     q.TableID,
					StorageType: q.StorageType,
					StorageID:   q.StorageID,
					Reason:      "target_query_failed",
					Err:         queryErr,
				})
				return
			}

			if partialCounter != nil && partialCounter.Load() > 0 {
				res.PartialShardTargets = append(res.PartialShardTargets, tid)
			}
			if opt != nil {
				res.TargetOptions.SetOption(tid, opt)
				if opt.From != nil && len(opt.SearchAfter) == 0 && len(targetRows) > 0 {
					res.OffsetFallbackIDs = append(res.OffsetFallbackIDs, tid)
				}
			}
			if len(targetRows) == 0 {
				res.ExhaustedTargets = append(res.ExhaustedTargets, tid)
			} else {
				res.RowsByTarget[tid] = targetRows
				res.Rows = append(res.Rows, targetRows...)
			}
		}(localQry, targetID, release)
	}

	wg.Wait()

	sort.Strings(res.ExecutedTargets)
	sort.Strings(res.ExhaustedTargets)
	sort.Strings(res.PartialShardTargets)
	sort.Strings(res.OffsetFallbackIDs)
	return res, nil
}
