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
	"bytes"
	"context"
	stdjson "encoding/json"
	"errors"
	"fmt"

	"github.com/gin-gonic/gin"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/internal/json"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/metadata"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/query/structured"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/service/http/proxy"
)

type tsDBMapPolicy string

const (
	rejectTsDBMap tsDBMapPolicy = "rejected"
	allowTsDBMap  tsDBMapPolicy = "allowed"
	ignoreTsDBMap tsDBMapPolicy = "ignored"
)

// 请求的其余字段照常解码。RawMessage 保留显式 null，只有遗留存储路由需要单独解析。
func readQueryTs(ctx context.Context, c *gin.Context, policy tsDBMapPolicy, decoder json.Decoder) (*structured.QueryTs, error) {
	var body struct {
		structured.QueryTs
		RequestMap stdjson.RawMessage `json:"tsdb_map"`
	}
	if err := decoder.Decode(&body); err != nil {
		return nil, err
	}
	err := applyRequestTsDBMap(ctx, c, policy, body.RequestMap, &body.QueryTs.TsDBMap)
	return &body.QueryTs, err
}

func readInfoParams(ctx context.Context, c *gin.Context, policy tsDBMapPolicy) (*Params, error) {
	raw, err := readBoundedRequestBody(ctx, c)
	if err != nil {
		return nil, err
	}
	var body struct {
		Params
		RequestMap stdjson.RawMessage `json:"tsdb_map"`
	}
	if err := json.NewDecoder(bytes.NewReader(raw)).Decode(&body); err != nil {
		return nil, err
	}
	err = applyRequestTsDBMap(ctx, c, policy, body.RequestMap, &body.Params.TsDBMap)
	return &body.Params, err
}

func applyRequestTsDBMap(ctx context.Context, c *gin.Context, policy tsDBMapPolicy, raw stdjson.RawMessage, dst *map[string]structured.TsDBs) error {
	if raw == nil {
		return nil
	}
	path := c.GetString(proxy.ContextKeyProxiedPath)
	if path == "" {
		path = c.FullPath()
	}
	if path == "" {
		// 内部直接调用处理函数时没有注册路由，保留内部存储数据。
		return json.Unmarshal(raw, dst)
	}

	var err error
	switch policy {
	case allowTsDBMap:
		err = decodeFieldMapStorage(raw, dst)
	case ignoreTsDBMap:
		// 这些接口仍按原字段类型解码，后续处理不会使用它选择存储。
		err = json.Unmarshal(raw, dst)
	default:
		err = fmt.Errorf("tsdb_map 已不再支持: %s", path)
	}
	if err != nil {
		policy = rejectTsDBMap
	}
	metadata.NewMessage(metadata.MsgQueryRouter,
		"请求体携带 tsdb_map, path: %s, decision: %s, source: %s, space_uid: %s",
		path, policy, c.GetHeader(metadata.BkQuerySourceHeader), c.GetHeader(metadata.SpaceUIDHeader),
	).Warn(ctx)
	return err
}

func decodeFieldMapStorage(raw stdjson.RawMessage, dst *map[string]structured.TsDBs) error {
	var routes map[string][]*struct {
		PhysicalTables        stdjson.RawMessage `json:"physical_tables"`
		StorageClusterRecords []struct {
			PhysicalTables stdjson.RawMessage `json:"physical_tables"`
		} `json:"storage_cluster_records"`
	}
	if err := json.Unmarshal(raw, &routes); err != nil {
		return err
	}
	for _, entries := range routes {
		for _, entry := range entries {
			if entry == nil {
				return errors.New("tsdb_map 存储条目不能为空")
			}
			if entry.PhysicalTables != nil {
				return errors.New("tsdb_map 不支持 physical_tables")
			}
			for _, record := range entry.StorageClusterRecords {
				if record.PhysicalTables != nil {
					return errors.New("tsdb_map 不支持 physical_tables")
				}
			}
		}
	}
	return json.Unmarshal(raw, dst)
}
