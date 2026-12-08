// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.

package api

import (
	"bytes"
	"context"
	stdjson "encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/cmdb"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/cmdb/v1beta3"
)

// 改动前两种单项的字段形状，按原字段顺序手写；不带 node_info_types 时编码必须与它们逐字节相同。
type legacyTopologySnapshotsItem struct {
	Code       int                           `json:"code"`
	StartTime  int64                         `json:"start_time"`
	EndTime    int64                         `json:"end_time"`
	Step       string                        `json:"step"`
	PointCount int                           `json:"point_count"`
	Snapshots  []cmdb.SharedTopologySnapshot `json:"snapshots"`
	Message    string                        `json:"message,omitempty"`
}

type legacyTopologyCompactItem struct {
	Code           int                   `json:"code"`
	StartTime      int64                 `json:"start_time"`
	EndTime        int64                 `json:"end_time"`
	Step           string                `json:"step"`
	PointCount     int                   `json:"point_count"`
	ResponseFormat string                `json:"response_format"`
	Compact        *cmdb.CompactTopology `json:"compact"`
	Message        string                `json:"message,omitempty"`
}

// 不带 node_info_types 时两种格式的单项与改动前逐字节相同；带上时 node_info_status 在单项这一层（与 code
// 同级，不在帧或 compact 里），快照逐帧编码、compact 整项与分块编码都与 json.Marshal 相同。
func TestTopologyItemNodeInfoStatusPlacement(t *testing.T) {
	ctx := context.Background()
	const at = int64(1700000000000)
	snapshots := []cmdb.SharedTopologySnapshot{{
		Timestamp: at, Nodes: []cmdb.SharedTopologyNode{{ID: 7, ResourceType: "host", Dimensions: cmdb.Matcher{"bk_host_id": "101", "rack_id": "rack-1"}}},
		Edges: []cmdb.SharedTopologyEdge{},
	}}
	compact := &cmdb.CompactTopology{
		Version: 1, Timestamps: []int64{at}, Edges: []cmdb.CompactTopologyEdge{}, Partial: []cmdb.CompactTopologyPartial{}, NodeOccurrences: 1,
		Nodes: []cmdb.CompactTopologyNode{{ID: "7", ResourceType: "host", Dimensions: cmdb.Matcher{"bk_host_id": "101"}, Mask: []string{"0000000000000001"}}},
	}
	frames := v1beta3.TopologyFrames(func(yield func(cmdb.SharedTopologySnapshot) error) error {
		for _, snapshot := range snapshots {
			if err := yield(snapshot); err != nil {
				return err
			}
		}
		return nil
	})
	statuses := map[string]cmdb.TopologyNodeInfoStatus{
		"host":   {Status: cmdb.TopologyNodeInfoError, FailedBatches: 1, FailedNodes: 2},
		"module": {Status: cmdb.TopologyNodeInfoOK},
	}
	marshal := func(value any) []byte {
		encoded, err := stdjson.Marshal(value)
		require.NoError(t, err)
		return encoded
	}
	for _, chunked := range []bool{false, true} {
		previous := topologyCompactWholeItemBytes
		if chunked {
			topologyCompactWholeItemBytes = 0
		}
		header := cmdb.SharedTopologyResult{StartTime: at, EndTime: at, Step: "0s", PointCount: 1, Compact: compact}

		item := encodeTopologyItem(ctx, "", header, frames, "")
		require.NoError(t, item.err)
		require.Equal(t, marshal(legacyTopologySnapshotsItem{Code: 200, StartTime: at, EndTime: at, Step: "0s", PointCount: 1, Snapshots: snapshots}), bytes.Join(item.parts, nil))
		item = encodeTopologyItem(ctx, cmdb.CompactTopologyFormat, header, nil, "")
		require.NoError(t, item.err)
		require.Equal(t, marshal(legacyTopologyCompactItem{Code: 200, StartTime: at, EndTime: at, Step: "0s", PointCount: 1, ResponseFormat: cmdb.CompactTopologyFormat, Compact: compact}), bytes.Join(item.parts, nil))

		header.NodeInfoStatus = statuses
		snapshotItem := encodeTopologyItem(ctx, "", header, frames, "")
		require.NoError(t, snapshotItem.err)
		require.Equal(t, marshal(cmdb.SharedTopologyResponseData{Code: 200, StartTime: at, EndTime: at, Step: "0s", PointCount: 1, NodeInfoStatus: statuses, Snapshots: snapshots}), bytes.Join(snapshotItem.parts, nil))
		compactItem := encodeTopologyItem(ctx, cmdb.CompactTopologyFormat, header, nil, "")
		require.NoError(t, compactItem.err)
		require.Equal(t, marshal(cmdb.CompactTopologyResponseData{Code: 200, StartTime: at, EndTime: at, Step: "0s", PointCount: 1, ResponseFormat: cmdb.CompactTopologyFormat, NodeInfoStatus: statuses, Compact: compact}), bytes.Join(compactItem.parts, nil))
		for _, parts := range [][][]byte{snapshotItem.parts, compactItem.parts} {
			var decoded map[string]stdjson.RawMessage
			require.NoError(t, stdjson.Unmarshal(bytes.Join(parts, nil), &decoded))
			require.JSONEq(t, `{"host":{"status":"error","failed_batches":1,"failed_nodes":2},"module":{"status":"ok"}}`, string(decoded["node_info_status"]))
			require.Contains(t, decoded, "code")
		}
		topologyCompactWholeItemBytes = previous
	}

	// 失败项不带状态，与改动前相同。
	failed := encodeTopologyItem(ctx, cmdb.CompactTopologyFormat, cmdb.SharedTopologyResult{NodeInfoStatus: statuses}, nil, "invalid request")
	require.NoError(t, failed.err)
	require.NotContains(t, string(bytes.Join(failed.parts, nil)), "node_info_status")
}
