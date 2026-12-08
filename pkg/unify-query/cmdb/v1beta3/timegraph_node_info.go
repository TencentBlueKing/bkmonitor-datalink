// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.

package v1beta3

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/pkg/errors"
	pl "github.com/prometheus/prometheus/promql"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/cmdb"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/metadata"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/trace"
)

// timeGraphNodeInfoStage 是 node_info_types 读取 <类型>_info_relation 的取数阶段。
const timeGraphNodeInfoStage = "node-info"

// nodeInfoNoRouteError 表示 <类型>_info_relation 在本空间没有物理路由。节点属性是可选的附加信息，
// 缺路由不进入 partial，由 node_info_status 报 no_route。
type nodeInfoNoRouteError struct{ metric string }

func (e *nodeInfoNoRouteError) Error() string {
	return fmt.Sprintf("node info has no physical query route: %s", e.metric)
}

// normalizeNodeInfoTypes 按请求顺序去重 node_info_types；不在本空间 schema 里的类型按无效请求拒绝。
func normalizeNodeInfoTypes(space string, provider SchemaProvider, requested []cmdb.Resource) ([]cmdb.Resource, error) {
	if len(requested) == 0 {
		return nil, nil
	}
	known := make(map[cmdb.Resource]struct{})
	for _, resource := range provider.ListResourceTypes(space) {
		known[cmdb.Resource(resource)] = struct{}{}
	}
	result := make([]cmdb.Resource, 0, len(requested))
	seen := make(map[cmdb.Resource]struct{}, len(requested))
	for _, resource := range requested {
		if _, ok := known[resource]; !ok {
			return nil, fmt.Errorf("unknown node_info_types resource type %q", resource)
		}
		if _, ok := seen[resource]; ok {
			continue
		}
		seen[resource] = struct{}{}
		result = append(result, resource)
	}
	return result, nil
}

// sharedTopologyReachable 在图读锁下求一次最终可达集合。带回节点属性之前调用，两种输出都直接用这份
// 集合（SharedTopologyQuery.Reachable），带回的属性不参与根匹配和遍历。
func (q *TimeGraph) sharedTopologyReachable(ctx context.Context, grid TopologyGrid, query SharedTopologyQuery) (map[uint64]timeBitmap, error) {
	q.lock.RLock()
	defer q.lock.RUnlock()
	nodeBits, edges, err := q.sharedTopologyState(ctx, grid, query)
	if err != nil {
		return nil, err
	}
	reachable, _, err := q.propagateSharedTopology(ctx, grid, query, nodeBits, edges)
	if err != nil {
		return nil, err
	}
	if reachable == nil {
		reachable = make(map[uint64]timeBitmap)
	}
	return reachable, nil
}

// nodeInfoTarget 是一个待读属性的已到达节点：完整主键身份、身份键和节点 ID。
type nodeInfoTarget struct {
	id       uint64
	key      string
	identity cmdb.Matcher
}

// nodeInfoTargets 返回某类资源在可达集合里的节点，按身份键排序；缺主键的节点读不到 info，跳过。
func (q *TimeGraph) nodeInfoTargets(resource cmdb.Resource, reachable map[uint64]timeBitmap) []nodeInfoTarget {
	targets := make([]nodeInfoTarget, 0)
	for id, bits := range reachable {
		if bits.empty() || q.nodeBuilder.resourceName(id) != resource {
			continue
		}
		_, info := q.nodeBuilder.Info(id)
		if !q.completeFrontierIdentity(resource, info) {
			continue
		}
		identity := q.primaryMatcher(resource, info)
		key := q.primaryMatcherKey(resource, identity)
		if identity == nil || key == "" {
			continue
		}
		targets = append(targets, nodeInfoTarget{id: id, key: key, identity: identity})
	}
	sort.Slice(targets, func(i, j int) bool { return targets[i].key < targets[j].key })
	return targets
}

// nodeInfoOutcome 汇总一类资源各批读取的结果。
type nodeInfoOutcome struct {
	noRoute, errored, truncated bool
	failedBatches, failedNodes  int
}

func (o *nodeInfoOutcome) fail(nodes int) {
	o.errored = true
	o.failedBatches++
	o.failedNodes += nodes
}

func (o *nodeInfoOutcome) truncate(nodes int) {
	o.truncated = true
	o.failedBatches++
	o.failedNodes += nodes
}

func (o *nodeInfoOutcome) add(other nodeInfoOutcome) {
	o.noRoute = o.noRoute || other.noRoute
	o.errored = o.errored || other.errored
	o.truncated = o.truncated || other.truncated
	o.failedBatches += other.failedBatches
	o.failedNodes += other.failedNodes
}

// status 按 no_route、error、truncated、ok 的顺序取状态；部分批次失败记 error，不另设部分成功。
func (o nodeInfoOutcome) status() cmdb.TopologyNodeInfoStatus {
	switch {
	case o.noRoute:
		return cmdb.TopologyNodeInfoStatus{Status: cmdb.TopologyNodeInfoNoRoute}
	case o.errored:
		return cmdb.TopologyNodeInfoStatus{Status: cmdb.TopologyNodeInfoError, FailedBatches: o.failedBatches, FailedNodes: o.failedNodes}
	case o.truncated:
		return cmdb.TopologyNodeInfoStatus{Status: cmdb.TopologyNodeInfoTruncated, FailedBatches: o.failedBatches, FailedNodes: o.failedNodes}
	}
	return cmdb.TopologyNodeInfoStatus{Status: cmdb.TopologyNodeInfoOK}
}

// nodeInfoMetricReasons 返回各类型非 ok 状态的计数原因，按字典序以 ";" 连接。
func nodeInfoMetricReasons(statuses map[string]cmdb.TopologyNodeInfoStatus) string {
	seen := map[string]struct{}{}
	for _, status := range statuses {
		if status.Status != cmdb.TopologyNodeInfoOK {
			seen["node_info_"+status.Status] = struct{}{}
		}
	}
	reasons := make([]string, 0, len(seen))
	for reason := range seen {
		reasons = append(reasons, reason)
	}
	sort.Strings(reasons)
	return strings.Join(reasons, ";")
}

// attachTopologyNodeInfo 在遍历结束后为 node_info_types 中每类资源按到达节点的主键分批读
// <类型>_info_relation，把 Info 字段按帧写到这些节点上，返回各类型的读取状态；reads 累计发出的查询数
// （成功和失败都计）。reachable 是冻结的最终可达集合：只写「可达 ∩ 该帧」，不创建节点，不改节点与关系的
// 时间位。output 非空时只读会出现在输出里的类型（target_types 过滤掉的类型读了也看不到）。读不到只记状态，
// 不改变 partial；只有请求被取消或到期时返回错误。
func (m *Model) attachTopologyNodeInfo(ctx context.Context, graph *TimeGraph, space string, types []cmdb.Resource, reachable map[uint64]timeBitmap, output map[cmdb.Resource]struct{}, start, end time.Time, step, lookBack time.Duration, reads *int) (statuses map[string]cmdb.TopologyNodeInfoStatus, err error) {
	ctx, span := trace.NewSpan(ctx, "timegraph-attach-node-info")
	defer span.End(&err)
	ctx = metadata.WithQueryMetadata(ctx)
	loader := &timeGraphMatrixLoader{model: m, graph: graph, start: start, end: end, step: step, lookBack: lookBack, topology: true}
	statuses = make(map[string]cmdb.TopologyNodeInfoStatus, len(types))
	targetCount, readsBefore := 0, *reads
	defer func() {
		summary := make([]string, 0, len(types))
		for _, resource := range types {
			if status, ok := statuses[string(resource)]; ok {
				summary = append(summary, string(resource)+"="+status.Status)
			}
		}
		span.Set("node-info-statuses", summary)
		span.Set("node-info-node-count", targetCount)
		span.Set("node-info-reads", *reads-readsBefore)
	}()
	for _, resource := range types {
		if err := ctx.Err(); err != nil {
			return statuses, err
		}
		var targets []nodeInfoTarget
		if _, visible := output[resource]; (output == nil || visible) && len(graph.nodeBuilder.resourceInfoFields(resource)) > 0 {
			targets = graph.nodeInfoTargets(resource, reachable)
		}
		targetCount += len(targets)
		byKey := make(map[string]uint64, len(targets))
		for _, target := range targets {
			byKey[target.key] = target.id
		}
		apply := func(applyCtx context.Context, matrix pl.Matrix) error {
			return graph.applyNodeInfoMatrix(applyCtx, matrix, resource, byKey, reachable)
		}
		var outcome nodeInfoOutcome
		// 沿用身份分批边界：每批最多 timeGraphFrontierBatchSize 个完整身份，按身份键排序后切分。
		for offset := 0; offset < len(targets) && !outcome.noRoute; offset += timeGraphFrontierBatchSize {
			batch := targets[offset:min(offset+timeGraphFrontierBatchSize, len(targets))]
			identities := make([]cmdb.Matcher, len(batch))
			for i, target := range batch {
				identities[i] = target.identity
			}
			part, batchErr := loader.loadNodeInfoBatch(ctx, space, resource, identities, apply, reads)
			if batchErr != nil {
				return statuses, batchErr
			}
			outcome.add(part)
		}
		statuses[string(resource)] = outcome.status()
	}
	return statuses, nil
}

// loadNodeInfoBatch 读一批身份的 info 并写图。单次响应超过分批边界时按身份对半拆分，拆到单个身份仍超过时
// 这一批记 truncated；缺路由记 no_route；其他失败或后端报告不完整记 error（已返回的序列照常写入）。
// 读取不写质量状态，不改变 partial。只有请求被取消或到期时返回错误。
func (loader *timeGraphMatrixLoader) loadNodeInfoBatch(ctx context.Context, space string, resource cmdb.Resource, identities []cmdb.Matcher, apply func(context.Context, pl.Matrix) error, reads *int) (outcome nodeInfoOutcome, err error) {
	if err := ctx.Err(); err != nil {
		return outcome, err
	}
	queryTs, err := loader.graph.MakeResourceInfoQueryTsWithWindow(space, resource, nil, nil, identities, loader.start, loader.end, loader.step, loader.lookBack)
	if err != nil || queryTs == nil {
		outcome.fail(len(identities))
		return outcome, nil
	}
	*reads++
	readCtx := newTimeGraphSubqueryContext(ctx)
	metadata.GetQueryParams(readCtx).SetIsSkipK8s(true)
	readCtx = withTimeGraphQueryStage(readCtx, timeGraphNodeInfoStage)
	matrix, partial, err := loader.queryWithQuality(readCtx, queryTs, false)
	if err == nil {
		if err = apply(readCtx, matrix); err == nil {
			if partial {
				outcome.fail(len(identities))
			}
			return outcome, nil
		}
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return outcome, ctxErr
	}
	var noRoute *nodeInfoNoRouteError
	switch {
	case errors.As(err, &noRoute):
		outcome.noRoute = true
	case isBackendResponseTooLarge(err) && len(identities) > 1:
		middle := len(identities) / 2
		for _, half := range [][]cmdb.Matcher{identities[:middle], identities[middle:]} {
			part, halfErr := loader.loadNodeInfoBatch(ctx, space, resource, half, apply, reads)
			if halfErr != nil {
				return outcome, halfErr
			}
			outcome.add(part)
			if part.noRoute {
				break
			}
		}
	case isBackendResponseTooLarge(err):
		outcome.truncate(len(identities))
	default:
		outcome.fail(len(identities))
	}
	return outcome, nil
}

// applyNodeInfoMatrix 把 info 序列的 Info 字段按帧写到已到达的节点上：只写 targets 里的节点（按主键身份键
// 查找，不创建节点），只写该节点可达的帧。同一节点同一帧有多条序列时按字段取字典序较大的值
// （setSharedNodeInfo/mergeMatcher），与读取顺序无关。可达帧都在节点时间位内，写入不改变节点和关系的时间位。
func (q *TimeGraph) applyNodeInfoMatrix(ctx context.Context, matrix pl.Matrix, resource cmdb.Resource, targets map[string]uint64, reachable map[uint64]timeBitmap) (err error) {
	ctx, span := trace.NewSpan(ctx, "timegraph-apply-node-info-matrix")
	defer finishTimeGraphStage(ctx, span, "apply-node-info", time.Now(), &err)
	span.Set("matrix-series-count", len(matrix))
	fields := q.nodeBuilder.resourceInfoFields(resource)
	labels := make(cmdb.Matcher)
	timestamps := make([]int64, 0)
	applied := 0
	defer func() { span.Set("applied-series-count", applied) }()
	q.lock.Lock()
	defer q.lock.Unlock()
	if q.shared == nil {
		return errors.New("node info requires shared topology storage")
	}
	for _, series := range matrix {
		if err := ctx.Err(); err != nil {
			return err
		}
		clear(labels)
		for _, label := range series.Metric {
			labels[label.Name] = label.Value
		}
		node, ok := targets[q.primaryMatcherKey(resource, labels)]
		if !ok {
			continue
		}
		timestamps = timestamps[:0]
		for _, point := range series.Points {
			timestamps = append(timestamps, point.T)
		}
		bits, bitsErr := q.shared.timeBits(timestamps)
		if bitsErr != nil {
			return bitsErr
		}
		// 可达帧来自节点时间位；再与节点时间位相交，写入不会扩大节点的时间位。
		active := bits.intersect(reachable[node]).intersect(q.shared.nodeBits[node])
		if active.empty() {
			continue
		}
		info := make(cmdb.Matcher, len(fields))
		for _, field := range fields {
			if value := labels[field]; value != "" {
				info[field] = value
			}
		}
		if len(info) == 0 {
			continue
		}
		q.setSharedNodeInfo(node, info, active)
		applied++
	}
	return nil
}
