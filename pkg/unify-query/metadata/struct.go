// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package metadata

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/VictoriaMetrics/metricsql"
	"github.com/prometheus/prometheus/model/labels"
)

const (
	StaticField = "value"

	UUID = "query_uuid"
)

const (
	ConditionEqual       = "eq"
	ConditionNotEqual    = "ne"
	ConditionRegEqual    = "req"
	ConditionNotRegEqual = "nreq"
	ConditionContains    = "contains"
	ConditionNotContains = "ncontains"

	ConditionExisted    = "existed"
	ConditionNotExisted = "nexisted"

	ConditionExact = "exact"
	ConditionGt    = "gt"
	ConditionGte   = "gte"
	ConditionLt    = "lt"
	ConditionLte   = "lte"
)

const (
	DefaultReferenceName = "a"
)

const (
	TypeDate      = "date"
	TypeDateNanos = "date_nanos"
)

const (
	Null = "NULL"
)

type FieldsMap map[string]FieldOption

// WildcardCase 指定词条的大小写处理方式，也可以是 ES 内置分析器名称。
type WildcardCase string

const (
	WildcardCaseFromField        WildcardCase = "" // 兼容只提供字段类型及大小写标记的调用方
	WildcardOriginal             WildcardCase = "original"
	WildcardLowercase            WildcardCase = "lowercase"
	WildcardUppercase            WildcardCase = "uppercase"
	WildcardOriginalAndLowercase WildcardCase = "original_and_lowercase"
	WildcardFieldNormalization   WildcardCase = "field_normalization"
	WildcardSearchNormalization  WildcardCase = "search_normalization"
	WildcardTurkish              WildcardCase = "turkish"
	WildcardGreek                WildcardCase = "greek"
	WildcardIrish                WildcardCase = "irish"
)

func (f FieldsMap) Field(k string) FieldOption {
	// 获取字段时，忽略字段大小写
	for fk, fv := range f {
		if strings.EqualFold(fk, k) {
			return fv
		}
	}

	return FieldOption{}
}

type FieldOption struct {
	AliasName       string `json:"alias_name"`
	FieldName       string `json:"field_name"`
	FieldType       string `json:"field_type"`
	OriginField     string `json:"origin_field"`
	IsAgg           bool   `json:"is_agg"`
	IsAnalyzed      bool   `json:"is_analyzed"`
	IsCaseSensitive bool   `json:"is_case_sensitive"`
	// ES 别名、多字段和 runtime 字段可以用于查询，返回源字段列表时跳过。
	SearchOnly bool `json:"-"`
	// HasMixedTypes 表示跨索引同名字段的类型不一致，不能按单一类型优化查询。
	HasMixedTypes bool `json:"has_mixed_types,omitempty"`
	// IsCaseInsensitive 只在 mapping 明确证明 keyword/text 会 lowercase 时置 true。
	// 不能只用 IsCaseSensitive 的 false 值，因为历史/手写 FieldsMap 里的 keyword 零值仍应按大小写敏感处理。
	IsCaseInsensitive bool `json:"is_case_insensitive,omitempty"`
	// IsMixedCaseSensitivity 表示跨索引同名字段同时存在大小写敏感和不敏感的索引语义。
	IsMixedCaseSensitivity bool `json:"is_mixed_case_sensitivity,omitempty"`
	// WildcardCase 来自首个映射，只为规则不同的物理索引记录分组。
	WildcardCase        WildcardCase              `json:"-"`
	WildcardIndexGroups map[WildcardCase][]string `json:"-"`
	// 相同的索引分析器可在所有目标分片解析时，直接按名称查询。
	WildcardAnalyzer string `json:"-"`
	// 各索引使用不同分析器时，将显式名称限定在对应的物理索引。
	WildcardAnalyzerGroups map[string][]string `json:"-"`
	// WildcardCaseInsensitive 表示目标 ES 版本是否支持 wildcard.case_insensitive 参数。
	WildcardCaseInsensitive bool     `json:"wildcard_case_insensitive,omitempty"`
	TokenizeOnChars         []string `json:"tokenize_on_chars"`
}

func (f FieldOption) Existed() bool {
	return f.FieldType != ""
}

// ShouldLowercaseTermPattern 判断通配符或正则模式是否需要匹配小写词条。
func (f FieldOption) ShouldLowercaseTermPattern() bool {
	return f.Existed() && !f.IsCaseSensitive && (f.IsAnalyzed || f.IsCaseInsensitive)
}

type VmCondition string

// VmQueryCluster holds VM query routing information returned by VM API response
type VmQueryCluster struct {
	QueryCluster       string   `json:"query_cluster,omitempty"`
	StorageClusterList []string `json:"storage_cluster_list,omitempty"`
}

type FieldAlias map[string]string

// RollupDimension describes a label stored under a JSON or VARIANT column.
type RollupDimension struct {
	Type  string   `json:"type"`
	Field string   `json:"field"`
	Path  []string `json:"path,omitempty"`
}

type TimeField struct {
	Name string `json:"name,omitempty"`
	Type string `json:"type,omitempty"`
	Unit string `json:"unit,omitempty"`
}

// Aggregate 聚合方法
type Aggregate struct {
	// MergeByTarget 标记日志和 APM 按物理存储合并的值聚合。
	MergeByTarget bool `json:"-"`

	Name  string `json:"name,omitempty"`
	Field string `json:"field,omitempty"`

	Dimensions []string `json:"dimensions,omitempty"`
	Without    bool     `json:"without,omitempty"`

	Window         time.Duration `json:"window,omitempty"`
	TimeZone       string        `json:"time_zone,omitempty"`
	TimeZoneOffset int64         `json:"time_zone_offset,omitempty"`

	Args []any `json:"args,omitempty"`
}

// HasTimeBucket 识别显式直方图和存储值聚合生成的时间桶。
func (a Aggregate) HasTimeBucket(storageType string) bool {
	if a.Name == "date_histogram" {
		return true
	}
	return a.Window > 0 && (!a.Without || (storageType != ElasticsearchStorageType && storageType != InfluxDBStorageType))
}

// OffSetInfo Offset的信息存储，供promql查询转换为influxdb查询语句时使用
type OffSetInfo struct {
	OffSet  time.Duration
	Limit   int
	SOffSet int
	SLimit  int
}

type Aggregates []Aggregate

// QueryCostProfile describes structural query properties used for observation.
// It must not be used as an environment-independent admission policy.
type QueryCostProfile struct {
	SelectAllCandidate bool
	RangeFunction      bool
	StepLessThanWindow bool
	ASTBranchCount     int
	SQLPushdown        bool
	Window             time.Duration
	Step               time.Duration
}

// Query 查询扩展信息，为后面查询提供定位
type Query struct {
	RollupDimensions map[string]RollupDimension `json:"rollup_dimensions,omitempty"`

	PhysicalTables map[string]PhysicalTable `json:"physical_tables,omitempty"`
	DirectTables   []PhysicalTable          `json:"direct_tables,omitempty"`
	QueryBackend   string                   `json:"query_backend,omitempty"`
	SourceType     string                   `json:"source_type,omitempty"`
	Password       string                   `json:"password,omitempty"` // 查询鉴权

	ClusterID string `json:"cluster_id,omitempty"` // 存储 ID

	StorageType string `json:"storage_type,omitempty"` // 存储类型
	SliceID     string `json:"slice_id,omitempty"`     // 切片 ID
	StorageID   string `json:"storage_id,omitempty"`
	StorageName string `json:"storage_name,omitempty"`

	ClusterName string   `json:"cluster_name,omitempty"`
	TagsKey     []string `json:"tags_key,omitempty"`

	DataSource string `json:"data_source,omitempty"`
	DataLabel  string `json:"data_label,omitempty"`
	TableID    string `json:"table_id,omitempty"`

	// vm 的 rt
	VmRt          string `json:"vm_rt,omitempty"`
	CmdbLevelVmRt string `json:"cmdb_level_vm_rt,omitempty"`
	// SaltSwitchovers 是这张 VM 表的盐值切换区间（随路由下发），query/systemlabel 据此判断读窗口里可能有没有盐。
	SaltSwitchovers []SaltSwitchover `json:"salt_switchovers,omitempty"`

	// 兼容 InfluxDB 结构体
	RetentionPolicy string     `json:"retention_policy,omitempty"` // 存储 RP
	DB              string     `json:"db,omitempty"`               // 存储 DB
	DBs             []string   `json:"dbs,omitempty"`              // 多个 DB 用于用户合并查询
	Measurement     string     `json:"measurement,omitempty"`      // 存储 Measurement
	MeasurementType string     `json:"measurement_type,omitempty"` // 存储类型
	Field           string     `json:"field,omitempty"`            // 存储 Field
	TimeField       TimeField  `json:"time_field,omitempty"`       // 时间字段
	Timezone        string     `json:"timezone,omitempty"`         // 存储 Timezone
	Fields          []string   `json:"fields,omitempty"`           // 存储命中的 Field 列表，一般情况下为一个，当 Field 为模糊匹配时，解析为多个
	FieldAlias      FieldAlias `json:"field_alias,omitempty"`
	Measurements    []string   `json:"measurements,omitempty"` // 存储命中的 Measurement 列表，一般情况下为一个，当 Measurement 为模糊匹配时，解析为多个
	MetricNames     []string   `json:"metric_names,omitempty"`

	// 用于 promql 查询
	IsHasOr bool `json:"is_has_or,omitempty"` // 标记是否有 or 条件

	Aggregates Aggregates `json:"aggregates,omitempty"` // 聚合方法列表，从内到外排序

	CostProfile QueryCostProfile `json:"-"`

	Condition string `json:"condition,omitempty"` // 过滤条件

	// Vm 过滤条件
	VmCondition    VmCondition `json:"vm_condition,omitempty"`
	VmConditionNum int         `json:"vm_condition_num,omitempty"`

	Filters []map[string]string `json:"filters,omitempty"` // 查询中自带查询条件，用于拼接

	OffsetInfo OffSetInfo `json:"offset_info,omitempty"` // limit等偏移量配置

	SegmentedEnable bool `json:"segmented_enable,omitempty"` // 是否开启分段查询

	RouteStart         time.Time `json:"-"` // 当前存储路由在本次查询中的生效开始时间，用于计算权重
	RouteEnd           time.Time `json:"-"` // 当前存储路由在本次查询中的生效结束时间，用于计算权重
	RouteEndInclusive  bool      `json:"-"` // RouteEnd 是否为本次查询终点；内部路由切换点仍保持半开区间
	RouteQueryStart    time.Time `json:"-"` // 当前存储路由带迁移重叠的查询开始时间
	RouteQueryEnd      time.Time `json:"-"` // 当前存储路由带迁移重叠的查询结束时间
	RangeEndExclusive  bool      `json:"-"` // 区间聚合在内部切换点使用排他上界，避免重复统计
	IsRangeAggregation bool      `json:"-"` // 按原始路由范围执行的无时间分桶聚合

	// 查询扩展
	QueryString string `json:"query_string,omitempty"`
	IsPrefix    bool   `json:"is_prefix,omitempty"`

	// sql 查询
	SQL string `json:"sql,omitempty"`

	AllConditions AllConditions `json:"all_conditions,omitempty"`

	Source []string `json:"source,omitempty"`
	From   int      `json:"from,omitempty"`
	Size   int      `json:"size,omitempty"`
	// ExactTotal asks Elasticsearch to count every hit (track_total_hits); only set when the caller requests it.
	ExactTotal bool `json:"exact_total,omitempty"`

	Scroll            string             `json:"scroll,omitempty"`
	IsSearchAfter     bool               `json:"is_search_after,omitempty"`
	ResultTableOption *ResultTableOption `json:"result_table_option,omitempty"`
	// PaginationDB 仅由查询计划在多个独立 BKSQL 目标共享同一基础键时设置，用于隔离游标键。
	PaginationDB string `json:"-"`

	Orders      Orders    `json:"orders,omitempty"`
	NeedAddTime bool      `json:"need_add_time,omitempty"`
	Collapse    *Collapse `json:"collapse,omitempty"`

	DryRun bool `json:"dry_run,omitempty"`

	// SelectDistinct 记录sql中的 select distinct 字段列表
	SelectDistinct []string `json:"select_distinct,omitempty"`

	// 是否启用合并特性，该特性会合并同一存储集群的不同表，但是在 sql 语法的情况下，如果字段不同会导致错乱，所以开放给到输入方控制，需要确保字段完全一样的情况下才使用
	IsMergeDB bool `json:"is_merge_db"`
}

// ToRouteInfo 生成单条子查询路由摘要，不调用实际 TSDB 查询。
func (q *Query) ToRouteInfo(referenceName, metricName string) RouteInfo {
	var physical map[string]PhysicalTable
	if q.QueryBackend == DorisStorageType {
		physical = q.PhysicalTables
	}
	return RouteInfo{
		QueryBackend: q.QueryBackend, PhysicalTables: physical,
		ReferenceName: referenceName,
		MetricName:    metricName,
		TableID:       q.TableID,
		DB:            q.DB,
		DataLabel:     q.DataLabel,
		DataSource:    q.DataSource,
		StorageType:   q.StorageType,
		StorageID:     q.StorageID,
		Measurement:   q.Measurement,
	}
}

// GetMergeDBStatus 判断是否进行 db 合并处理
func (q *Query) GetMergeDBStatus() bool {
	if q.QueryBackend == DorisStorageType {
		return q.IsMergeDB && len(q.DorisTables()) > 0
	}
	// 如果 db 为空，则不需要合并
	if q.DB == "" {
		return false
	}

	// 如果是 doris 需要通过人工的方式确认是否需要进行合并，因为如果两个表的字段不一致合并会导致数据出错
	if q.IsMergeDB && q.StorageType == BkSqlStorageType && q.Measurement == DorisStorageType {
		return true
	}

	// es 合并逻辑有问题，因为需要获取 mapping 信息，所以一旦字段不一样，查询可能就会有问题
	return false
}

// IsElasticsearchIndexPrefixMissing 表示 ES 查询缺少可用的索引前缀（db / dbs）。
func (q *Query) IsElasticsearchIndexPrefixMissing() bool {
	if q == nil || q.StorageType != ElasticsearchStorageType {
		return false
	}
	if strings.TrimSpace(q.DB) != "" {
		return false
	}
	for _, db := range q.DBs {
		if strings.TrimSpace(db) != "" {
			return false
		}
	}
	return true
}

func (q *Query) VMExpand() *VmExpand {
	return &VmExpand{
		ResultTableList: []string{q.VmRt},
		MetricFilterCondition: map[string]string{
			DefaultReferenceName: q.VmCondition.String(),
		},
		ClusterName: q.StorageName,
		RtDetailList: map[string]RtDetail{
			q.VmRt: {
				TableID:     q.TableID,
				StorageName: q.StorageName,
			},
		},
	}
}

type HighLight struct {
	MaxAnalyzedOffset int       `json:"max_analyzed_offset,omitempty"`
	Enable            bool      `json:"enable,omitempty"`
	FieldsMap         FieldsMap `json:"-"` // 用于高亮时判断字段的大小写敏感性
}

type Collapse struct {
	Field string `json:"field,omitempty"`
}

type Order struct {
	Name         string
	Ast          bool
	UnmappedType string
}

type Orders []Order

type AllConditions [][]ConditionField

// MergeAllConditions 将 source 和 target 做 AND 合并，并保持 AllConditions 的析取范式：
// 外层分组表示 OR 分支，内层字段表示 AND 条件。
func MergeAllConditions(source, target AllConditions) AllConditions {
	if len(source) == 0 {
		return target
	}
	if len(target) == 0 {
		return source
	}

	merged := make(AllConditions, 0, len(source)*len(target))
	for _, sourceGroup := range source {
		for _, targetGroup := range target {
			group := make([]ConditionField, 0, len(sourceGroup)+len(targetGroup))
			group = append(group, sourceGroup...)
			group = append(group, targetGroup...)
			merged = append(merged, group)
		}
	}
	return merged
}

type QueryList []*Query

type QueryMetric struct {
	QueryList QueryList

	ReferenceName string
	MetricName    string

	IsCount bool // 标记是否为 count 方法
}

// ConditionField 过滤条件的字段描述
type ConditionField struct {
	// DimensionName 过滤字段
	DimensionName string
	// Value 查询值
	Value []string
	// Operator 操作符，包含：eq, ne, erq, nreq, contains, ncontains
	Operator string

	// IsWildcard 是否是通配符
	IsWildcard bool

	// IsPrefix 是否是前缀匹配
	IsPrefix bool

	// IsSuffix 是否是后缀匹配
	IsSuffix bool
}

// Signature 生成条件的唯一签名，用于条件比较和去重
// 例如：host|eq|server1 或 status|eq|1,2,3
func (c ConditionField) Signature() string {
	sortedValues := make([]string, len(c.Value))
	copy(sortedValues, c.Value)
	sort.Strings(sortedValues)

	return fmt.Sprintf("%v|%v|%v|%s|%s|%s|",
		c.IsWildcard,
		c.IsSuffix,
		c.IsPrefix,
		c.DimensionName,
		c.Operator,
		strings.Join(sortedValues, ","))
}

// TimeAggregation 时间聚合字段
type TimeAggregation struct {
	// Function 时间聚合方法
	Function string
	// Window 聚合周期
	WindowDuration time.Duration

	Without bool
}

type QueryClusterMetric struct {
	MetricName      string
	Aggregates      Aggregates         // 聚合方法列表，从内到外排序
	Conditions      [][]ConditionField // 用户请求的完整过滤条件，来源 structured 定义
	TimeAggregation TimeAggregation
}

type QueryReference map[string][]*QueryMetric

// RouteInfo 单条子查询路由摘要（与 Query 同源；不含敏感字段；不调真实 TSDB）。
type RouteInfo struct {
	QueryBackend   string                   `json:"query_backend,omitempty"`
	PhysicalTables map[string]PhysicalTable `json:"physical_tables,omitempty"`
	ReferenceName  string                   `json:"reference_name"`
	MetricName     string                   `json:"metric_name,omitempty"`
	TableID        string                   `json:"table_id"`
	DB             string                   `json:"db,omitempty"`
	DataLabel      string                   `json:"data_label,omitempty"`
	DataSource     string                   `json:"data_source,omitempty"`
	StorageType    string                   `json:"storage_type,omitempty"`
	StorageID      string                   `json:"storage_id,omitempty"`
	Measurement    string                   `json:"measurement,omitempty"`
}

// CollectRouteInfo 汇总子查询路由字段；无路由时返回空切片，最终按路由摘要排序以保证输出稳定。
func (qRef QueryReference) CollectRouteInfo() []RouteInfo {
	rows := make([]RouteInfo, 0)
	if len(qRef) == 0 {
		return rows
	}
	refs := make([]string, 0, len(qRef))
	for ref := range qRef {
		refs = append(refs, ref)
	}
	sort.Strings(refs)
	for _, refName := range refs {
		for _, qm := range qRef[refName] {
			if qm == nil {
				continue
			}
			for _, qry := range qm.QueryList {
				if qry == nil {
					continue
				}
				rows = append(rows, qry.ToRouteInfo(refName, qm.MetricName))
			}
		}
	}
	// QueryList 的来源可能受路由表遍历影响，最终统一排序避免响应顺序漂移。
	sort.SliceStable(rows, func(i, j int) bool {
		return routeInfoLess(rows[i], rows[j])
	})
	return rows
}

// routeInfoLess 定义 route_info 的稳定输出顺序。
func routeInfoLess(a, b RouteInfo) bool {
	if a.ReferenceName != b.ReferenceName {
		return a.ReferenceName < b.ReferenceName
	}
	if a.MetricName != b.MetricName {
		return a.MetricName < b.MetricName
	}
	if a.TableID != b.TableID {
		return a.TableID < b.TableID
	}
	if a.DB != b.DB {
		return a.DB < b.DB
	}
	if a.DataLabel != b.DataLabel {
		return a.DataLabel < b.DataLabel
	}
	if a.DataSource != b.DataSource {
		return a.DataSource < b.DataSource
	}
	if a.StorageType != b.StorageType {
		return a.StorageType < b.StorageType
	}
	if a.StorageID != b.StorageID {
		return a.StorageID < b.StorageID
	}
	return a.Measurement < b.Measurement
}

type Queries struct {
	Query QueryReference

	ctx                   context.Context
	directlyClusterID     string
	directlyMetricName    map[string]string
	directlyLabelsMatcher map[string][]*labels.Matcher
	directlyResultTable   map[string][]string
}

type ReplaceLabels map[string]ReplaceLabel

type ReplaceLabel struct {
	Source string
	Target string
}

func ReplaceVmCondition(condition VmCondition, replaceLabels ReplaceLabels) VmCondition {
	if len(replaceLabels) == 0 {
		return condition
	}

	expr, err := metricsql.Parse(condition.ToMatch())
	if err != nil {
		return condition
	}

	me, ok := expr.(*metricsql.MetricExpr)
	if !ok {
		return condition
	}

	var cond []byte
	for i, f := range me.LabelFilterss {
		var dst []byte
		for j, l := range f {
			if rl, exist := replaceLabels[l.Label]; exist {
				if l.Value == rl.Source {
					l.Value = rl.Target
				}
			}

			if j == 0 {
				dst = l.AppendString(dst)
			} else {
				dst = append(dst, ',', ' ')
				dst = l.AppendString(dst)
			}
		}

		if i == 0 {
			cond = dst
		} else {
			cond = append(cond, " or "...)
			cond = append(cond, dst...)
		}
	}

	return VmCondition(cond)
}

func (qRef QueryReference) Count() int {
	var i int
	qRef.Range("", func(qry *Query) {
		i++
	})

	return i
}

func (qRef QueryReference) Filter(fn func(qry *Query) bool) QueryReference {
	filtered := make(QueryReference, len(qRef))
	for refName, references := range qRef {
		for _, reference := range references {
			if reference == nil {
				continue
			}

			queryList := make(QueryList, 0, len(reference.QueryList))
			for _, query := range reference.QueryList {
				if query == nil || !fn(query) {
					continue
				}
				queryList = append(queryList, query)
			}
			if len(queryList) == 0 {
				continue
			}

			nextReference := *reference
			nextReference.QueryList = queryList
			filtered[refName] = append(filtered[refName], &nextReference)
		}
	}

	return filtered
}

// Range 遍历查询列表
func (qRef QueryReference) Range(name string, fn func(qry *Query)) {
	for refName, references := range qRef {
		if name != "" {
			if refName != name {
				continue
			}
		}

		for _, reference := range references {
			if reference == nil {
				continue
			}
			for _, query := range reference.QueryList {
				if query == nil {
					continue
				}

				fn(query)
			}
		}
	}
}

func (qRef QueryReference) GetMaxWindowAndTimezone() (time.Duration, string) {
	var (
		window   time.Duration = 0
		timezone string
	)
	qRef.Range("", func(q *Query) {
		for _, a := range q.Aggregates {
			if a.Window > window && a.HasTimeBucket(q.StorageType) {
				window = a.Window
				timezone = a.TimeZone
			}
		}
	})

	return window, timezone
}

func (vs VmCondition) String() string {
	return string(vs)
}

func (vs VmCondition) ToMatch() string {
	return fmt.Sprintf("{%s}", vs)
}

// TargetMethod 是各物理存储之间使用的值聚合，外层可以还有时间桶。
func (a Aggregates) TargetMethod() string {
	if len(a) > 0 && a[0].MergeByTarget {
		return a[0].Name
	}
	return ""
}

// InnerAggName 获取最内层聚合函数；Aggregates 按内到外排序。
func (a Aggregates) InnerAggName() string {
	if len(a) == 0 {
		return ""
	}

	return a[0].Name
}

// OuterAggName 获取最外层聚合函数；Aggregates 按内到外排序。
func (a Aggregates) OuterAggName() string {
	if len(a) == 0 {
		return ""
	}

	return a[len(a)-1].Name
}

func (a Aggregates) Copy() Aggregates {
	aggs := make(Aggregates, len(a))
	for i, agg := range a {
		aggs[i] = Aggregate{
			MergeByTarget:  agg.MergeByTarget,
			Name:           agg.Name,
			Field:          agg.Field,
			Dimensions:     append([]string{}, agg.Dimensions...),
			Without:        agg.Without,
			Window:         agg.Window,
			TimeZone:       agg.TimeZone,
			TimeZoneOffset: agg.TimeZoneOffset,
			Args:           append([]any{}, agg.Args...),
		}
	}
	return aggs
}

func (fa FieldAlias) OriginField(f string) string {
	if v, ok := fa[f]; ok {
		return v
	}
	return ""
}

func (fa FieldAlias) AliasName(f string) string {
	for k, v := range fa {
		if v == f {
			return k
		}
	}
	return ""
}

// AddAliasKeysWhenOriginalFieldPresent 在行结果上补全别名字段：当结果 map 中已命中「原始字段」（value）作为 key 时，
// 再写入同值的「别名字段」（key），供下游读取；保留双 key。与 ES QueryRawData 中 reverseAlias 循环语义一致。
func (fa FieldAlias) AddAliasKeysWhenOriginalFieldPresent(data map[string]any) {
	if len(fa) == 0 || data == nil {
		return
	}
	for aliasField, originalField := range fa {
		if _, ok := data[originalField]; ok {
			data[aliasField] = data[originalField]
			// TODO: 等前端适配之后，再移除
		}
	}
}
