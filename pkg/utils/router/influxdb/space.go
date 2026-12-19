// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package influxdb

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

type SpaceInfo map[string]Space

type FieldToResultTable map[string]ResultTableList

type DataLabelToResultTable map[string]ResultTableList

type ResultTableDetailInfo map[string]*ResultTableDetail

//go:generate msgp -tests=false
type BkAppSpace map[string]*SpaceUIDList

type SpaceUIDList []string

func (z *SpaceUIDList) Marshal(b []byte) (o []byte, err error) {
	return z.MarshalMsg(b)
}

func (z *SpaceUIDList) Unmarshal(bts []byte) (o []byte, err error) {
	return z.UnmarshalMsg(bts)
}

func (z *SpaceUIDList) Print() string {
	return fmt.Sprintf("%+v", *z)
}

func (z *SpaceUIDList) Length() int {
	return len(*z)
}

func (z *SpaceUIDList) Fill(key string) {
}

//go:generate msgp -tests=false
type Space map[string]*SpaceResultTable

//go:generate msgp -tests=false
type StableSpace []*SpaceResultTable

type SpaceResultTable struct {
	TableId string              `json:"table_id"`
	Filters []map[string]string `json:"filters"`
}

//go:generate msgp -tests=false
type ResultTableList []string

type TimeField struct {
	Name string `json:"name"`
	Type string `json:"type"`
	Unit string `json:"unit"`
}

// PhysicalTable 是历史时点的 Doris 真实库表，不能从当前 Binding 推导历史值。
type PhysicalTable struct {
	Database       string   `json:"database"`
	Table          string   `json:"table"`
	AnalyzedFields []string `json:"analyzed_fields,omitempty"`
}

// UnmarshalJSON 同时接受路由下发的 "database.table" 和包含字段信息的对象。
func (t *PhysicalTable) UnmarshalJSON(data []byte) error {
	if len(data) > 0 && data[0] == '"' {
		var name string
		if err := json.Unmarshal(data, &name); err != nil {
			return err
		}
		database, table, ok := strings.Cut(name, ".")
		if !ok || database == "" || table == "" {
			return fmt.Errorf("expected physical table in database.table format, got %q", name)
		}
		*t = PhysicalTable{Database: database, Table: table}
		return nil
	}
	type tableObject PhysicalTable
	return json.Unmarshal(data, (*tableObject)(t))
}

// Record 是 Redis 中 result_table_detail.storage_cluster_records 的单条时间分段路由。
// 字段需要和 UQ query.Record 保持一致，供 msgp 缓存和路由反序列化使用。
type Record struct {
	PhysicalTables map[string]PhysicalTable `json:"physical_tables,omitempty"`
	// StorageID 是该时间段命中的存储集群 ID。
	StorageID int64 `json:"storage_id,omitempty"`
	// StorageType 是该时间段应查询的存储类型；Doris 在查询侧统一表达为 bk_sql。
	StorageType string `json:"storage_type,omitempty"`
	// StorageName / ClusterName 表示存储集群名，Doris 查询 BKBase 时会透传为 properties.cluster_name。
	StorageName string `json:"storage_name,omitempty"`
	ClusterName string `json:"cluster_name,omitempty"`
	// DB / Measurement 是该时间段的物理查询目标。ES 使用 index_set + __default__，Doris 使用 bkbase_table_id + doris。
	DB          string `json:"db,omitempty"`
	Measurement string `json:"measurement,omitempty"`
	// SourceType 是 ES 查询入口选择依据；BKData ES 分段需要保留为 bkdata。
	SourceType string `json:"source_type,omitempty"`
	// EnableTime 是该路由开始生效的 Unix 秒级时间戳。
	EnableTime int64 `json:"enable_time,omitempty"`
}

type TraceHistoryLink struct {
	TableID     string `json:"table_id"`
	RouteTenant string `json:"route_tenant"`
	IsShared    bool   `json:"is_shared"`
	SwitchedAt  int64  `json:"switched_at"`
	Retention   int    `json:"retention"`
}

type TraceSource struct {
	BkTenantID      string             `json:"bk_tenant_id"`
	BkBizID         int                `json:"bk_biz_id"`
	AppName         string             `json:"app_name"`
	IsActive        bool               `json:"is_active"`
	Retention       int                `json:"retention"`
	UpdatedAt       int64              `json:"updated_at"`
	HistoryLinkInfo []TraceHistoryLink `json:"history_link_info"`
}

// SaltSwitchover 是 result_table_detail.salt_switchovers 的一条：一次开盐（enable）、关盐（disable）或换盐值键（rekey）
// 的切换区间，由 metadata 按表记录并随路由下发。From、To 是 Unix 秒；To 在这次切换收尾前为 nil。Applied 表示这次切换
// 是否已生效；没生效的尝试也可能已经写了一部分带盐的数据，查询侧照样算。
type SaltSwitchover struct {
	Kind    string `json:"kind"`
	From    int64  `json:"from"`
	To      *int64 `json:"to"`
	Applied bool   `json:"applied"`
}

//go:generate msgp -tests=false
type ResultTableDetail struct {
	PhysicalTables        map[string]PhysicalTable `json:"physical_tables,omitempty"`
	StorageId             int64                    `json:"storage_id"`
	StorageName           string                   `json:"storage_name"`
	StorageType           string                   `json:"storage_type"`
	StorageClusterRecords []Record                 `json:"storage_cluster_records"`
	ClusterName           string                   `json:"cluster_name"`
	DB                    string                   `json:"db"`
	TableId               string                   `json:"table_id"`
	Measurement           string                   `json:"measurement"`
	VmRt                  string                   `json:"vm_rt"`
	CmdbLevelVmRt         string                   `json:"cmdb_level_vm_rt"`
	Fields                []string                 `json:"fields"`
	FieldAlias            map[string]string        `json:"field_alias"` // 字段别名，key 为新字段，value 为老字段
	MeasurementType       string                   `json:"measurement_type"`
	BcsClusterID          string                   `json:"bcs_cluster_id"`
	DataLabel             string                   `json:"data_label"`
	TagsKey               []string                 `json:"tags_key"`
	DataId                int64                    `json:"bk_data_id"`
	SourceType            string                   `json:"source_type"`
	Labels                map[string]string        `json:"labels"` // 表标签，用于 __bk_query_label_selector_* / table_id_conditions 路由过滤
	// SaltSwitchovers 是这张表的全部盐值切换区间，按 From 升序；只有开过盐的 VM 指标表才带，其余表没有这个字段。
	SaltSwitchovers []SaltSwitchover `json:"salt_switchovers,omitempty"`
	Options         struct {
		// 自定义时间聚合字段
		TimeField TimeField `json:"time_field"`
		// db 是否拼接时间格式
		NeedAddTime bool `json:"need_add_time"`
	} `json:"options"`
	IsShared        bool          `json:"is_shared,omitempty"`
	HasTraceSources bool          `json:"-"`
	TraceSources    []TraceSource `json:"trace_sources,omitempty"`
}

func (rt *ResultTableDetail) UnmarshalJSON(data []byte) error {
	if bytes.Equal(bytes.TrimSpace(data), []byte("null")) {
		return nil
	}
	type resultTableDetailAlias ResultTableDetail
	var alias resultTableDetailAlias
	if err := json.Unmarshal(data, &alias); err != nil {
		return err
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	if traceSourcesRaw, ok := raw["trace_sources"]; ok && !bytes.Equal(bytes.TrimSpace(traceSourcesRaw), []byte("null")) {
		alias.HasTraceSources = true
	}
	*rt = ResultTableDetail(alias)
	return nil
}

func (ss StableSpace) Len() int {
	return len(ss)
}

func (ss StableSpace) Less(i, j int) bool {
	return ss[i].TableId < ss[j].TableId
}

func (ss StableSpace) Swap(i, j int) {
	ss[i], ss[j] = ss[j], ss[i]
}

func (s *Space) Print() string {
	res := make([]string, 0)
	res = append(res, fmt.Sprint("--------------------------------"))
	for tableId, table := range *s {
		res = append(res, fmt.Sprintf("\t%-40s: %+v", tableId, table))
	}
	return strings.Join(res, "\n")
}

func (s *Space) Length() int {
	return len(*s)
}

// Marshal 由于 Space 是无序字典，无法保证每一次的序列化的内容是稳定的，需要在序列化过程中，将其转换为有序的切片对象
func (s *Space) Marshal(b []byte) (o []byte, err error) {
	ss := StableSpace{}
	for _, table := range *s {
		ss = append(ss, table)
	}
	// 排序保证结构稳定
	sort.Sort(ss)
	return (&ss).MarshalMsg(b)
}

// Unmarshal 由于 Space 是无序字典，内部存的是切片对象 StableSpace，反序列化过程需要做对象转换
func (s *Space) Unmarshal(bts []byte) (o []byte, err error) {
	ss := StableSpace{}
	o, err = (&ss).UnmarshalMsg(bts)
	if err != nil {
		return
	}
	for _, table := range ss {
		(*s)[table.TableId] = table
	}
	return
}

func (s *Space) Fill(key string) {
	for tableId, table := range *s {
		table.TableId = tableId
	}
}

func (rt *ResultTableDetail) Print() string {
	return fmt.Sprintf("%+v", *rt)
}

func (rt *ResultTableDetail) Length() int {
	return 1
}

func (rt *ResultTableDetail) Marshal(b []byte) (o []byte, err error) {
	return rt.MarshalMsg(b)
}

func (rt *ResultTableDetail) Unmarshal(bts []byte) (o []byte, err error) {
	return rt.UnmarshalMsg(bts)
}

func (rt *ResultTableDetail) Fill(key string) {
	rt.TableId = key
}

func (rtList *ResultTableList) Print() string {
	return fmt.Sprintf("%+v", *rtList)
}

func (rtList *ResultTableList) Length() int {
	return len(*rtList)
}

func (rtList *ResultTableList) Marshal(b []byte) (o []byte, err error) {
	return rtList.MarshalMsg(b)
}

func (rtList *ResultTableList) Unmarshal(bts []byte) (o []byte, err error) {
	return rtList.UnmarshalMsg(bts)
}

func (rtList *ResultTableList) Fill(key string) {}

type GenericValue interface {
	Marshal(b []byte) (o []byte, err error)
	Unmarshal(bts []byte) (o []byte, err error)
	Print() string
	Length() int
	Fill(key string)
}
