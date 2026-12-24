// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.

package v1beta3

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	pl "github.com/prometheus/prometheus/promql"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/cmdb"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/metadata"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/query/structured"
)

// 本文件的期望值按 017 设计手写：host 的主键与 Info 字段取自 default_config.go，合并规则是按字段取字典序
// 较大的值；不取自被测代码的输出。

const nodeInfoIP = "192.0.2.10"

// nodeInfoFixture：system 192.0.2.10 一跳到主机 101、104（全部帧）和 102（前两帧）。101 在第二帧换机架，
// 两条 info 序列在第二帧都有点：rack_id 取 rack-2、idc_unit_id 取 unit-9（混组）。102 有 info；104 没有 info；
// 103 只有 info、不在任何关系里，不会被到达。
func nodeInfoFixture(frames []int64) map[string]pl.Matrix {
	fixture := newHopFetchFixture()
	fixture.add("host_with_system_relation", map[string]string{"bk_host_id": "101", "bk_target_ip": nodeInfoIP}, frames...)
	fixture.add("host_with_system_relation", map[string]string{"bk_host_id": "102", "bk_target_ip": nodeInfoIP}, frames[:2]...)
	fixture.add("host_with_system_relation", map[string]string{"bk_host_id": "104", "bk_target_ip": nodeInfoIP}, frames...)
	fixture.add("host_info_relation", map[string]string{"bk_host_id": "101", "bk_host_name": "web-1", "rack_id": "rack-1", "idc_unit_id": "unit-9"}, frames[:2]...)
	fixture.add("host_info_relation", map[string]string{"bk_host_id": "101", "bk_host_name": "web-1", "rack_id": "rack-2", "idc_unit_id": "unit-3"}, frames[1:]...)
	fixture.add("host_info_relation", map[string]string{"bk_host_id": "102", "bk_host_name": "web-2", "rack_id": "rack-1"}, frames...)
	fixture.add("host_info_relation", map[string]string{"bk_host_id": "103", "bk_host_name": "web-3", "rack_id": "rack-1"}, frames...)
	return fixture.data
}

func nodeInfoRequest(frames []int64, types ...cmdb.Resource) cmdb.SharedTopologyQuery {
	request := topologyRangeRequest(frames, 1, cmdb.TopologySource{SourceType: "system", SourceInfo: cmdb.Matcher{"bk_target_ip": nodeInfoIP}})
	request.NodeInfoTypes = types
	return request
}

// nodeInfoProbe 记录到达后端的每次 host info 读取（身份与 count by 维度），override 可替换返回值。
type nodeInfoProbe struct {
	identities [][]string
	dimensions [][]string
	override   func(matched pl.Matrix) (pl.Matrix, bool, error)
}

func nodeInfoTestModel(t *testing.T, data map[string]pl.Matrix, noRoute bool, probe *nodeInfoProbe) (*Model, *hopFetchBackend) {
	t.Helper()
	backend := &hopFetchBackend{t: t, data: data}
	model := &Model{schemaProvider: NewStaticSchemaProvider()}
	model.timeGraphQueryReference = func(ctx context.Context, ts *structured.QueryTs) (metadata.QueryReference, error) {
		if noRoute && ts.QueryList[0].FieldName == "host_info_relation" {
			return metadata.QueryReference{}, nil
		}
		return selectorQueryReference(ctx, ts)
	}
	model.timeGraphVMQueryWithPartial = func(ctx context.Context, ts *structured.QueryTs, expr string, instant bool, start, end time.Time, step time.Duration) (pl.Matrix, bool, error) {
		matrix, partial, err := backend.query(ctx, ts, expr, instant, start, end, step)
		if probe == nil || ts.QueryList[0].FieldName != "host_info_relation" {
			return matrix, partial, err
		}
		var ids []string
		for _, field := range ts.QueryList[0].Conditions.FieldList {
			if field.DimensionName == "bk_host_id" {
				ids = append(ids, field.Value...)
			}
		}
		probe.identities = append(probe.identities, ids)
		probe.dimensions = append(probe.dimensions, append([]string(nil), ts.QueryList[0].AggregateMethodList[0].Dimensions...))
		if probe.override != nil && err == nil {
			return probe.override(matrix)
		}
		return matrix, partial, err
	}
	return model, backend
}

type nodeInfoRun struct {
	snapshots, compact              []cmdb.SharedTopologySnapshot
	statuses, compactStatuses       map[string]cmdb.TopologyNodeInfoStatus
	snapshotsReads, compactReads    int64
	compactNodeVersions, compactOcc int
}

// runNodeInfoTopology 依次取快照和紧凑格式，返回两种结果、各自的 node_info_status 与 trace 的 node-info-reads
// （没有该属性时为 -1）。
func runNodeInfoTopology(t *testing.T, model *Model, request cmdb.SharedTopologyQuery) nodeInfoRun {
	t.Helper()
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	previous := otel.GetTracerProvider()
	otel.SetTracerProvider(provider)
	defer func() { otel.SetTracerProvider(previous); require.NoError(t, provider.Shutdown(context.Background())) }()
	var run nodeInfoRun
	request.ResponseFormat = ""
	result, err := model.QuerySharedTopology(initTimeGraphQueryTestEnvironment(), request)
	require.NoError(t, err)
	run.snapshots, run.statuses = result.Snapshots, result.NodeInfoStatus
	request.ResponseFormat = cmdb.CompactTopologyFormat
	compact, err := model.QuerySharedTopology(initTimeGraphQueryTestEnvironment(), request)
	require.NoError(t, err)
	require.NotNil(t, compact.Compact)
	run.compact, run.compactStatuses = decodeCompactForTest(t, compact.Compact), compact.NodeInfoStatus
	run.compactNodeVersions, run.compactOcc = len(compact.Compact.Nodes), compact.Compact.NodeOccurrences
	var reads []int64
	for _, span := range recorder.Ended() {
		if span.Name() != "timegraph-query-shared-topology" {
			continue
		}
		value := int64(-1)
		for _, kv := range span.Attributes() {
			if kv.Key == attribute.Key("node-info-reads") {
				value = kv.Value.AsInt64()
			}
		}
		reads = append(reads, value)
	}
	require.Len(t, reads, 2)
	run.snapshotsReads, run.compactReads = reads[0], reads[1]
	return run
}

// nodeInfoSkeleton 只保留各节点的主键后按身份规范化：可达节点、边和 partial 与是否带 node_info_types 无关。
func nodeInfoSkeleton(t *testing.T, snapshots []cmdb.SharedTopologySnapshot) []string {
	t.Helper()
	provider := NewStaticSchemaProvider()
	stripped := make([]cmdb.SharedTopologySnapshot, len(snapshots))
	for i, snapshot := range snapshots {
		nodes := make([]cmdb.SharedTopologyNode, len(snapshot.Nodes))
		for j, node := range snapshot.Nodes {
			primary := cmdb.Matcher{}
			for _, key := range provider.GetResourcePrimaryKeys("space", ResourceType(node.ResourceType)) {
				primary[key] = node.Dimensions[key]
			}
			node.Dimensions = primary
			nodes[j] = node
		}
		snapshot.Nodes = nodes
		stripped[i] = snapshot
	}
	return canonicalTopologyForTest(t, stripped)
}

func frameKeys(keys ...string) map[string]bool {
	result := make(map[string]bool, len(keys))
	for _, key := range keys {
		result[key] = true
	}
	return result
}

// 手写的帧：不带参数时主机只有主键；102 只在前两帧可达，103 不出现。
func nodeInfoBaselineFrames() []map[string]bool {
	system := "system{bk_target_ip=" + nodeInfoIP + "}"
	early := frameKeys(system, "host{bk_host_id=101}", "host{bk_host_id=102}", "host{bk_host_id=104}")
	late := frameKeys(system, "host{bk_host_id=101}", "host{bk_host_id=104}")
	return []map[string]bool{early, maps.Clone(early), late, maps.Clone(late)}
}

// 带 node_info_types=["host"] 时的帧：101 第一帧 rack-1/unit-9，第二帧（切换时刻）rack-2/unit-9 混组，后两帧
// rack-2/unit-3；102 带 web-2/rack-1；104 没有 info，只有主键。
func nodeInfoAttachedFrames() []map[string]bool {
	system := "system{bk_target_ip=" + nodeInfoIP + "}"
	host102 := "host{bk_host_id=102,bk_host_name=web-2,rack_id=rack-1}"
	return []map[string]bool{
		frameKeys(system, "host{bk_host_id=101,bk_host_name=web-1,idc_unit_id=unit-9,rack_id=rack-1}", host102, "host{bk_host_id=104}"),
		frameKeys(system, "host{bk_host_id=101,bk_host_name=web-1,idc_unit_id=unit-9,rack_id=rack-2}", host102, "host{bk_host_id=104}"),
		frameKeys(system, "host{bk_host_id=101,bk_host_name=web-1,idc_unit_id=unit-3,rack_id=rack-2}", "host{bk_host_id=104}"),
		frameKeys(system, "host{bk_host_id=101,bk_host_name=web-1,idc_unit_id=unit-3,rack_id=rack-2}", "host{bk_host_id=104}"),
	}
}

func nodeInfoQualityCounter(t *testing.T, reason string) float64 {
	t.Helper()
	return gatheredCounter(t, "unify_query_cmdb_relation_quality_total", map[string]string{"entry": "topology", "query_mode": "range", "quality": "node_info", "reason": reason})
}

// gatheredCounter 返回 family 中标签包含 want 的全部样本之和。
func gatheredCounter(t *testing.T, family string, want map[string]string) float64 {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	require.NoError(t, err)
	total := 0.0
	for _, item := range families {
		if item.GetName() != family {
			continue
		}
		for _, sample := range item.GetMetric() {
			labels := map[string]string{}
			for _, label := range sample.GetLabel() {
				labels[label.GetName()] = label.GetValue()
			}
			matched := true
			for key, value := range want {
				matched = matched && labels[key] == value
			}
			if matched {
				total += sample.GetCounter().GetValue()
			}
		}
	}
	return total
}

func hostInfoBackendCalls(backend *hopFetchBackend) int {
	count := 0
	for _, call := range backend.calls {
		if call.metric == "host_info_relation" {
			count++
		}
	}
	return count
}

// 带 node_info_types=["host"]：到达的主机按帧带回 Info 字段（换机架的帧不同、切换帧按字段取较大值）；
// 没有 info 的主机只有主键；未到达的主机不出现；可达节点、边和 partial 与不带参数时相同。两种格式、
// 两种取数模式答案相同，一批读取按完整身份收窄并 count by 主键与全部 Info 字段。
func TestTopologyNodeInfoAttachesReachedHostInfoPerFrame(t *testing.T) {
	oldPlan := SharedTopologyPlanCandidates
	t.Cleanup(func() { SharedTopologyPlanCandidates = oldPlan })
	frames := hopFetchFrames()
	hostDimensions := []string{
		"bk_host_id", "bk_host_name", "clb_vip", "env_name", "env_type", "idc_city_id", "idc_city_name", "idc_id", "idc_unit_id",
		"idc_unit_name", "rack_id", "rack_name", "service_type", "service_version", "sub_zone_id", "sub_zone_name", "version",
	}
	for _, planned := range []bool{false, true} {
		t.Run(fmt.Sprintf("planned=%v", planned), func(t *testing.T) {
			SharedTopologyPlanCandidates = planned
			baselineModel, _ := nodeInfoTestModel(t, nodeInfoFixture(frames), false, nil)
			baseline := runNodeInfoTopology(t, baselineModel, nodeInfoRequest(frames))
			require.Equal(t, nodeInfoBaselineFrames(), nodeKeysByFrame(baseline.snapshots))
			require.Equal(t, nodeInfoBaselineFrames(), nodeKeysByFrame(baseline.compact))
			require.Nil(t, baseline.statuses, "without node_info_types the result has no status")
			require.Nil(t, baseline.compactStatuses)
			require.Equal(t, int64(-1), baseline.snapshotsReads, "without node_info_types no node-info-reads attribute")

			probe := &nodeInfoProbe{}
			model, _ := nodeInfoTestModel(t, nodeInfoFixture(frames), false, probe)
			run := runNodeInfoTopology(t, model, nodeInfoRequest(frames, "host"))
			require.Equal(t, nodeInfoAttachedFrames(), nodeKeysByFrame(run.snapshots))
			require.Equal(t, nodeInfoAttachedFrames(), nodeKeysByFrame(run.compact))
			require.Equal(t, nodeInfoSkeleton(t, baseline.snapshots), nodeInfoSkeleton(t, run.snapshots))
			require.Equal(t, nodeInfoSkeleton(t, baseline.compact), nodeInfoSkeleton(t, run.compact))
			for _, snapshot := range run.snapshots {
				require.False(t, snapshot.Partial)
			}
			want := map[string]cmdb.TopologyNodeInfoStatus{"host": {Status: cmdb.TopologyNodeInfoOK}}
			require.Equal(t, want, run.statuses)
			require.Equal(t, want, run.compactStatuses)
			require.Equal(t, int64(1), run.snapshotsReads)
			require.Equal(t, int64(1), run.compactReads)
			// 每种格式一次读取：只含到达的 101、102、104，按身份排序；103 不在条件里。
			require.Equal(t, [][]string{{"101", "102", "104"}, {"101", "102", "104"}}, probe.identities)
			require.Equal(t, [][]string{hostDimensions, hostDimensions}, probe.dimensions)
			// 紧凑格式：system 1 个版本，101 三个版本（rack-1、混组、rack-2），102、104 各 1 个。
			require.Equal(t, 6, run.compactNodeVersions)
			require.Equal(t, 4+4+2+4, run.compactOcc)
		})
	}
}

// 根冻结：第二个选择器用 source_info 写 Info 字段（bk_host_name），这样的根条件在遍历时匹配不到节点。
// 带 node_info_types 后 101 的帧上有了 bk_host_name，但根和可达集合仍与不带参数时相同：模块 7 离 system
// 两跳，H=1 时不出现。对照：用 source_expand_info 按属性选根时 101 是根，模块 7 出现，说明这个场景对根敏感。
func TestTopologyNodeInfoDoesNotChangeRoots(t *testing.T) {
	oldPlan := SharedTopologyPlanCandidates
	t.Cleanup(func() { SharedTopologyPlanCandidates = oldPlan })
	frames := hopFetchFrames()
	data := func() map[string]pl.Matrix {
		fixture := newHopFetchFixture()
		fixture.add("host_with_system_relation", map[string]string{"bk_host_id": "101", "bk_target_ip": nodeInfoIP}, frames...)
		fixture.add("host_with_module_relation", map[string]string{"bk_host_id": "101", "bk_module_id": "7"}, frames...)
		fixture.add("host_info_relation", map[string]string{"bk_host_id": "101", "bk_host_name": "web-1"}, frames...)
		return fixture.data
	}
	request := func(second cmdb.TopologySource, types ...cmdb.Resource) cmdb.SharedTopologyQuery {
		result := topologyRangeRequest(frames, 1, cmdb.TopologySource{SourceType: "system", SourceInfo: cmdb.Matcher{"bk_target_ip": nodeInfoIP}}, second)
		result.NodeInfoTypes = types
		return result
	}
	byInfo := cmdb.TopologySource{SourceType: "host", SourceInfo: cmdb.Matcher{"bk_host_name": "web-1"}}
	byExpand := cmdb.TopologySource{SourceType: "host", SourceExpandInfo: cmdb.Matcher{"bk_host_name": "web-1"}}
	system := "system{bk_target_ip=" + nodeInfoIP + "}"
	repeat := func(keys ...string) []map[string]bool {
		result := make([]map[string]bool, len(frames))
		for i := range result {
			result[i] = frameKeys(keys...)
		}
		return result
	}
	for _, planned := range []bool{false, true} {
		t.Run(fmt.Sprintf("planned=%v", planned), func(t *testing.T) {
			SharedTopologyPlanCandidates = planned
			baselineModel, _ := nodeInfoTestModel(t, data(), false, nil)
			baseline := runNodeInfoTopology(t, baselineModel, request(byInfo))
			require.Equal(t, repeat(system, "host{bk_host_id=101}"), nodeKeysByFrame(baseline.snapshots))

			model, _ := nodeInfoTestModel(t, data(), false, nil)
			run := runNodeInfoTopology(t, model, request(byInfo, "host"))
			require.Equal(t, repeat(system, "host{bk_host_id=101,bk_host_name=web-1}"), nodeKeysByFrame(run.snapshots))
			require.Equal(t, repeat(system, "host{bk_host_id=101,bk_host_name=web-1}"), nodeKeysByFrame(run.compact))
			require.Equal(t, nodeInfoSkeleton(t, baseline.snapshots), nodeInfoSkeleton(t, run.snapshots))
			require.Equal(t, nodeInfoSkeleton(t, baseline.compact), nodeInfoSkeleton(t, run.compact))

			contrastModel, _ := nodeInfoTestModel(t, data(), false, nil)
			contrast := runNodeInfoTopology(t, contrastModel, request(byExpand))
			require.Equal(t, repeat(system, "host{bk_host_id=101,bk_host_name=web-1}", "module{bk_module_id=7}"), nodeKeysByFrame(contrast.snapshots))
		})
	}
}

// 读不到不改拓扑：缺路由、后端失败、后端报告不完整、单个身份仍超过响应边界时，可达节点、边和 partial 都与
// 不带参数时相同，只在 node_info_status 和计数器上报原因；按身份对半拆分能读通时状态为 ok。
func TestTopologyNodeInfoStatuses(t *testing.T) {
	oldPlan := SharedTopologyPlanCandidates
	t.Cleanup(func() { SharedTopologyPlanCandidates = oldPlan })
	SharedTopologyPlanCandidates = true
	frames := hopFetchFrames()
	hasHost := func(matched pl.Matrix, id string) bool {
		for _, series := range matched {
			if series.Metric.Get("bk_host_id") == id {
				return true
			}
		}
		return false
	}
	baselineModel, _ := nodeInfoTestModel(t, nodeInfoFixture(frames), false, nil)
	baseline := runNodeInfoTopology(t, baselineModel, nodeInfoRequest(frames))
	baselineCanonical := canonicalTopologyForTest(t, baseline.snapshots)
	host101Only := nodeInfoBaselineFrames()
	host101Only[0]["host{bk_host_id=101,bk_host_name=web-1,idc_unit_id=unit-9,rack_id=rack-1}"], host101Only[1]["host{bk_host_id=101,bk_host_name=web-1,idc_unit_id=unit-9,rack_id=rack-2}"] = true, true
	host101Only[2]["host{bk_host_id=101,bk_host_name=web-1,idc_unit_id=unit-3,rack_id=rack-2}"], host101Only[3]["host{bk_host_id=101,bk_host_name=web-1,idc_unit_id=unit-3,rack_id=rack-2}"] = true, true
	for _, frame := range host101Only {
		delete(frame, "host{bk_host_id=101}")
	}
	for _, tc := range []struct {
		name      string
		noRoute   bool
		override  func(pl.Matrix) (pl.Matrix, bool, error)
		status    cmdb.TopologyNodeInfoStatus
		reads     int64
		backend   [][]string // 到达后端的 host info 读取，每种格式一遍
		frames    []map[string]bool
		reason    string
		unchanged bool // 节点维度与不带参数时完全相同
	}{
		{
			name: "no_route", noRoute: true, status: cmdb.TopologyNodeInfoStatus{Status: cmdb.TopologyNodeInfoNoRoute},
			reads: 1, frames: nodeInfoBaselineFrames(), reason: "node_info_no_route", unchanged: true,
		},
		{
			name: "error", override: func(pl.Matrix) (pl.Matrix, bool, error) { return nil, false, errors.New("fixture backend unavailable") },
			status: cmdb.TopologyNodeInfoStatus{Status: cmdb.TopologyNodeInfoError, FailedBatches: 1, FailedNodes: 3},
			reads:  1, backend: [][]string{{"101", "102", "104"}, {"101", "102", "104"}}, frames: nodeInfoBaselineFrames(), reason: "node_info_error", unchanged: true,
		},
		{
			// 后端报告不完整：已返回的序列照常写入，状态记 error，partial 不变。
			name: "backend_partial", override: func(matched pl.Matrix) (pl.Matrix, bool, error) { return matched, true, nil },
			status: cmdb.TopologyNodeInfoStatus{Status: cmdb.TopologyNodeInfoError, FailedBatches: 1, FailedNodes: 3},
			reads:  1, backend: [][]string{{"101", "102", "104"}, {"101", "102", "104"}}, frames: nodeInfoAttachedFrames(), reason: "node_info_error",
		},
		{
			// 102 的序列单独也超过边界：[101,102,104] → [101] 读通、[102,104] → [102] 截断、[104] 读通。
			name: "truncated", override: func(matched pl.Matrix) (pl.Matrix, bool, error) {
				if hasHost(matched, "102") {
					return nil, false, metadata.ErrBackendResponseTooLarge
				}
				return matched, false, nil
			},
			status: cmdb.TopologyNodeInfoStatus{Status: cmdb.TopologyNodeInfoTruncated, FailedBatches: 1, FailedNodes: 1},
			reads:  5, backend: repeatIdentities([][]string{{"101", "102", "104"}, {"101"}, {"102", "104"}, {"102"}, {"104"}}),
			frames: host101Only, reason: "node_info_truncated",
		},
		{
			// 超过两条序列的响应超过边界：[101,102,104] 拆成 [101]（两条）和 [102,104]（一条）后都读通。
			name: "split", override: func(matched pl.Matrix) (pl.Matrix, bool, error) {
				if len(matched) > 2 {
					return nil, false, metadata.ErrBackendResponseTooLarge
				}
				return matched, false, nil
			},
			status: cmdb.TopologyNodeInfoStatus{Status: cmdb.TopologyNodeInfoOK},
			reads:  3, backend: repeatIdentities([][]string{{"101", "102", "104"}, {"101"}, {"102", "104"}}),
			frames: nodeInfoAttachedFrames(),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := map[string]float64{}
			for _, reason := range []string{"node_info_no_route", "node_info_error", "node_info_truncated"} {
				before[reason] = nodeInfoQualityCounter(t, reason)
			}
			partialBefore := gatheredCounter(t, "unify_query_cmdb_relation_quality_total", map[string]string{"entry": "topology", "query_mode": "range", "quality": "partial"})
			probe := &nodeInfoProbe{override: tc.override}
			model, backend := nodeInfoTestModel(t, nodeInfoFixture(frames), tc.noRoute, probe)
			run := runNodeInfoTopology(t, model, nodeInfoRequest(frames, "host"))
			want := map[string]cmdb.TopologyNodeInfoStatus{"host": tc.status}
			require.Equal(t, want, run.statuses)
			require.Equal(t, want, run.compactStatuses)
			require.Equal(t, tc.reads, run.snapshotsReads)
			require.Equal(t, tc.reads, run.compactReads)
			require.Equal(t, tc.backend, probe.identities)
			if tc.noRoute {
				require.Zero(t, hostInfoBackendCalls(backend), "an unrouted info metric never reaches the backend")
			}
			require.Equal(t, tc.frames, nodeKeysByFrame(run.snapshots))
			require.Equal(t, tc.frames, nodeKeysByFrame(run.compact))
			require.Equal(t, nodeInfoSkeleton(t, baseline.snapshots), nodeInfoSkeleton(t, run.snapshots))
			require.Equal(t, nodeInfoSkeleton(t, baseline.compact), nodeInfoSkeleton(t, run.compact))
			if tc.unchanged {
				require.Equal(t, baselineCanonical, canonicalTopologyForTest(t, run.snapshots))
			}
			for i, snapshot := range run.snapshots {
				require.False(t, snapshot.Partial, "frame %d", i)
				require.Empty(t, snapshot.PartialReason)
				require.False(t, run.compact[i].Partial)
			}
			for reason, value := range before {
				increase := 0.0
				if reason == tc.reason {
					increase = 2 // 两种格式各一次
				}
				require.Equal(t, value+increase, nodeInfoQualityCounter(t, reason), reason)
			}
			require.Equal(t, partialBefore, gatheredCounter(t, "unify_query_cmdb_relation_quality_total", map[string]string{"entry": "topology", "query_mode": "range", "quality": "partial"}))
		})
	}
}

func repeatIdentities(once [][]string) [][]string {
	return append(append([][]string{}, once...), once...)
}

// 参数校验：schema 里没有的类型在读数前按无效请求拒绝；重复类型只读一次；没有 Info 字段的类型、没有到达
// 节点的类型、被 target_types 过滤掉的类型都是 ok 且不读。
func TestTopologyNodeInfoTypesValidation(t *testing.T) {
	frames := hopFetchFrames()
	t.Run("unknown type", func(t *testing.T) {
		rejectedBefore := gatheredCounter(t, "unify_query_cmdb_topology_rejections_total", map[string]string{"query_mode": "range", "reason": "invalid_request"})
		model, backend := nodeInfoTestModel(t, nodeInfoFixture(frames), false, nil)
		_, err := model.QuerySharedTopology(initTimeGraphQueryTestEnvironment(), nodeInfoRequest(frames, "host", "rack"))
		require.ErrorContains(t, err, `unknown node_info_types resource type "rack"`)
		require.Empty(t, backend.calls, "rejected before any read")
		require.Equal(t, rejectedBefore+1, gatheredCounter(t, "unify_query_cmdb_topology_rejections_total", map[string]string{"query_mode": "range", "reason": "invalid_request"}))
	})
	baselineModel, _ := nodeInfoTestModel(t, nodeInfoFixture(frames), false, nil)
	baseline := runNodeInfoTopology(t, baselineModel, nodeInfoRequest(frames))
	for _, tc := range []struct {
		name    string
		types   []cmdb.Resource
		targets []cmdb.Resource
		want    map[string]cmdb.TopologyNodeInfoStatus
		reads   int64
		frames  []map[string]bool
	}{
		{name: "duplicates", types: []cmdb.Resource{"host", "host"}, want: map[string]cmdb.TopologyNodeInfoStatus{"host": {Status: cmdb.TopologyNodeInfoOK}}, reads: 1, frames: nodeInfoAttachedFrames()},
		{name: "no info fields", types: []cmdb.Resource{"system"}, want: map[string]cmdb.TopologyNodeInfoStatus{"system": {Status: cmdb.TopologyNodeInfoOK}}, reads: 0, frames: nodeInfoBaselineFrames()},
		{name: "no reached nodes", types: []cmdb.Resource{"container"}, want: map[string]cmdb.TopologyNodeInfoStatus{"container": {Status: cmdb.TopologyNodeInfoOK}}, reads: 0, frames: nodeInfoBaselineFrames()},
		{
			name: "filtered by target_types", types: []cmdb.Resource{"host"}, targets: []cmdb.Resource{"module"},
			want: map[string]cmdb.TopologyNodeInfoStatus{"host": {Status: cmdb.TopologyNodeInfoOK}}, reads: 0,
			frames: []map[string]bool{
				frameKeys("system{bk_target_ip=" + nodeInfoIP + "}"), frameKeys("system{bk_target_ip=" + nodeInfoIP + "}"),
				frameKeys("system{bk_target_ip=" + nodeInfoIP + "}"), frameKeys("system{bk_target_ip=" + nodeInfoIP + "}"),
			},
		},
		{
			name: "mixed", types: []cmdb.Resource{"system", "host", "container"},
			want:  map[string]cmdb.TopologyNodeInfoStatus{"system": {Status: cmdb.TopologyNodeInfoOK}, "host": {Status: cmdb.TopologyNodeInfoOK}, "container": {Status: cmdb.TopologyNodeInfoOK}},
			reads: 1, frames: nodeInfoAttachedFrames(),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			probe := &nodeInfoProbe{}
			model, backend := nodeInfoTestModel(t, nodeInfoFixture(frames), false, probe)
			request := nodeInfoRequest(frames, tc.types...)
			request.TargetTypes = tc.targets
			run := runNodeInfoTopology(t, model, request)
			require.Equal(t, tc.want, run.statuses)
			require.Equal(t, tc.want, run.compactStatuses)
			require.Equal(t, tc.reads, run.snapshotsReads)
			require.Equal(t, tc.reads, run.compactReads)
			require.Equal(t, int(2*tc.reads), hostInfoBackendCalls(backend))
			for _, call := range backend.calls {
				require.NotEqual(t, "system_info_relation", call.metric)
				require.NotEqual(t, "container_info_relation", call.metric)
			}
			require.Equal(t, tc.frames, nodeKeysByFrame(run.snapshots))
			require.Equal(t, tc.frames, nodeKeysByFrame(run.compact))
			if tc.targets == nil {
				require.Equal(t, nodeInfoSkeleton(t, baseline.snapshots), nodeInfoSkeleton(t, run.snapshots))
			}
		})
	}
}

// 写图只写到达节点的可达帧：102 在图里四帧都有（时间位来自关系），但只在前两帧可达，后两帧的属性不变；
// 不在 targets 里的 103 不会被创建；节点、关系端点和边的时间位都不变。
func TestApplyNodeInfoMatrixWritesOnlyReachableFrames(t *testing.T) {
	ctx := context.Background()
	frames := hopFetchFrames()
	grid, err := NewTopologyGrid(frames)
	require.NoError(t, err)
	q := newSharedTimeGraph(buildTimeGraphConfig(NewStaticSchemaProvider(), "space"), grid)
	relation := cmdb.Relation{V: []cmdb.Resource{"host", "system"}, RelationType: "host_with_system", MetricName: "host_with_system_relation", Category: string(RelationCategoryStatic), Direction: string(DirectionOutbound)}
	for _, host := range []string{"101", "102"} {
		require.NoError(t, q.AddTimeRelationWithRelation(ctx, relation, cmdb.Matcher{"bk_host_id": host, "bk_target_ip": nodeInfoIP}, frames...))
	}
	id := func(resource cmdb.Resource, info cmdb.Matcher) uint64 {
		value, err := q.nodeBuilder.GetID(resource, info)
		require.NoError(t, err)
		return value
	}
	host101, host102, system := id("host", cmdb.Matcher{"bk_host_id": "101"}), id("host", cmdb.Matcher{"bk_host_id": "102"}), id("system", cmdb.Matcher{"bk_target_ip": nodeInfoIP})
	nodes := q.nodeBuilder.Length()
	var all, early timeBitmap
	for index := range frames {
		all.set(index)
		if index < 2 {
			early.set(index)
		}
	}
	reachable := map[uint64]timeBitmap{system: all, host101: all, host102: early}
	targets := map[string]uint64{
		q.primaryMatcherKey("host", cmdb.Matcher{"bk_host_id": "101"}): host101,
		q.primaryMatcherKey("host", cmdb.Matcher{"bk_host_id": "102"}): host102,
	}
	nodeBits, relationBits, edgeBits, pairBits := maps.Clone(q.shared.nodeBits), maps.Clone(q.shared.relationNodeBits), maps.Clone(q.shared.edgeBits), maps.Clone(q.shared.edgePairBits)
	require.Equal(t, all, nodeBits[host102], "102 is in the graph on every frame")
	nodeInfoCount := q.nodeInfoCount
	var matrix pl.Matrix
	for _, host := range []string{"101", "102", "103"} {
		matrix = append(matrix, contractMatrix(map[string]string{"bk_host_id": host, "rack_id": "rack-" + host, "not_a_field": "x"}, frames...)...)
	}
	require.NoError(t, q.applyNodeInfoMatrix(ctx, matrix, "host", targets, reachable))

	require.Equal(t, nodes, q.nodeBuilder.Length(), "no node is created")
	require.Equal(t, nodeBits, q.shared.nodeBits)
	require.Equal(t, relationBits, q.shared.relationNodeBits)
	require.Equal(t, edgeBits, q.shared.edgeBits)
	require.Equal(t, pairBits, q.shared.edgePairBits)
	require.Equal(t, nodeInfoCount, q.nodeInfoCount)
	_, stable := q.nodeBuilder.Info(host101)
	require.Equal(t, cmdb.Matcher{"bk_host_id": "101"}, stable, "the stable identity is not widened")
	for index, timestamp := range frames {
		info, ok := q.storedNodeInfoAt(timestamp, host101)
		require.True(t, ok)
		require.Equal(t, cmdb.Matcher{"bk_host_id": "101", "rack_id": "rack-101"}, info, "frame %d", index)
		info, ok = q.storedNodeInfoAt(timestamp, host102)
		require.True(t, ok)
		want := cmdb.Matcher{"bk_host_id": "102"}
		if index < 2 {
			want["rack_id"] = "rack-102"
		}
		require.Equal(t, want, info, "frame %d", index)
	}
}
