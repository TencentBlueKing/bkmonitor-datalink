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
	"strconv"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/query/structured"
)

type InfoType string

const (
	TagKeys    InfoType = "tag_keys"
	TagValues  InfoType = "tag_values"
	FieldKeys  InfoType = "field_keys"
	Series     InfoType = "series"
	TimeSeries InfoType = "time_series"
	FieldMap   InfoType = "field_map"
)

// Params
type Params struct {
	// TsDBMap 仅供 field_map 在迁移期指定存储，当前及历史路由均禁止提供 physical_tables。time_series 忽略此字段，其他元数据查询接口收到此字段时返回 400。
	TsDBMap    map[string]structured.TsDBs `json:"tsdb_map,omitempty"`
	DataSource string                      `json:"data_source"`
	TableID    structured.TableID          `json:"table_id"`
	Metric     string                      `json:"metric_name"`
	// IsRegexp 指标是否使用正则查询
	IsRegexp bool `json:"is_regexp" example:"false"`

	Conditions structured.Conditions `json:"conditions"`
	// QueryString 日志查询串，用于在枚举维度值前过滤日志数据集。
	QueryString string `json:"query_string,omitempty"`
	// TableIDConditions 表标签条件；与 /query/ts 的 body.table_id_conditions 一致，
	// 仅在未指定 table_id / data_label 的全空间扫表场景下按结果表 Labels 收窄候选 RT。
	TableIDConditions structured.AllConditions `json:"table_id_conditions,omitempty"`
	Keys              []string                 `json:"keys"`

	Limit  int `json:"limit"`
	Slimit int `json:"slimit"`

	Start string `json:"start_time"`
	End   string `json:"end_time"`

	Timezone string `json:"timezone,omitempty" example:"Asia/Shanghai"`
}

func (p *Params) StartTimeUnix() (int64, error) {
	return strconv.ParseInt(p.Start, 10, 64)
}

func (p *Params) EndTimeUnix() (int64, error) {
	return strconv.ParseInt(p.End, 10, 64)
}
