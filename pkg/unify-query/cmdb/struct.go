// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package cmdb

// Index 实例关键维度
type Index []string

// Matcher 维度映射
type Matcher map[string]string

// Matchers 多组维度映射
type Matchers []Matcher

// MatchersWithTimestamp 带时间的多维度映射
type MatchersWithTimestamp struct {
	Timestamp int64     `json:"timestamp"`
	Matchers  []Matcher `json:"items"`
}

// Resource 资源
type Resource string

// Relation 两点关联路径
type Relation struct {
	V            []Resource
	RelationType string `json:"relation_type,omitempty"`
	MetricName   string `json:"metric_name,omitempty"`
	Category     string `json:"category,omitempty"`
	Direction    string `json:"direction,omitempty"`
}

// RelationPathStep describes one resource hop and the relation schema that
// produced it. The relation metadata is optional for legacy callers that
// only provide resource-type paths.
type RelationPathStep struct {
	ResourceType Resource `json:"resource_type"`
	RelationType string   `json:"relation_type,omitempty"`
	Category     string   `json:"category,omitempty"`
	Direction    string   `json:"direction,omitempty"`
	MetricName   string   `json:"metric_name,omitempty"`
}

// RelationPath is a planned source-to-target path with relation metadata for
// each hop.
type RelationPath struct {
	Steps []RelationPathStep `json:"steps"`
}

// Path 关联路径 (v1)
type Path []Relation

// Paths 多组关联路径
type Paths []Path

// PathNode describes a resource on a relation path together with its dimensions.
type PathNode struct {
	ResourceType Resource `json:"resource_type"`
	Dimensions   Matcher  `json:"dimensions"`
}

// SharedTopologyQuery 描述一次 instant 或 range 完整局部拓扑查询。它与旧路径
// 请求分离：目标类型只过滤返回节点，遍历仍使用完整的候选关系图。
// 时间支持秒或整秒对应的毫秒格式；VM 协议仅支持整数秒，step 也必须是正整秒。
type SharedTopologyQuery struct {
	// Per-item output format. Omitted or empty selects snapshots; compact-v1 is opt-in.
	ResponseFormat string `json:"response_format,omitempty" enums:"snapshots,compact-v1" default:"snapshots"`
	SpaceUID       string `json:"-"`
	// Required and nonzero for topology; forbidden for topology_range. Unix seconds (<1e12) or whole-second Unix milliseconds (>=1e12). Responses always use milliseconds.
	Timestamp int64 `json:"timestamp,omitempty"`
	// Required and nonzero with end_time for topology_range; forbidden for topology. Same units as timestamp.
	StartTime int64 `json:"start_time,omitempty"`
	// Inclusive range end; must be >= start_time and exactly aligned to step. Same units as timestamp.
	EndTime int64 `json:"end_time,omitempty"`
	// Range grid spacing, a positive whole-second Go duration. Empty defaults to 1m. Independent of look_back_delta. Ignored by instant topology (response step 0s).
	Step string `json:"step,omitempty" default:"1m"`
	// Root selectors, 1 to 20. Each frame's roots are the union of nodes matched by any selector; hops count from the nearest root.
	Sources []TopologySource `json:"sources" binding:"required"`
	// Output node-type filter after traversal, always retaining every selector's source_type nodes. Removes excluded nodes and incident edges, never collapses paths. Empty returns all reachable types.
	TargetTypes []Resource `json:"target_types,omitempty"`
	// Hop count. Zero/omitted uses configured default (built-in 2); negative is invalid. Configured ceiling defaults to 6.
	MaxHops int `json:"max_hops,omitempty" default:"2" minimum:"0"`
	// Relation category allowlist. Empty allows all categories; unknown categories match no relations.
	AllowedCategories []string `json:"allowed_categories,omitempty"`
	// Exact relation-type allowlist from the active schema. Empty allows all types; unknown names match no relations. Intersects allowed_categories.
	AllowedRelationTypes []string `json:"allowed_relation_types,omitempty"`
	// Traversal orientation: out follows dynamic relations from caller to callee and belong-to relations from child to parent; in is the reverse; both follows either. Other static relations are always bidirectional.
	Direction string `json:"direction,omitempty" enums:"out,in,both" default:"both"`
	// Relation group allowlist derived from the schema: BELONG_TO (static relations marked is_belongs_to) and SERVICE_CALL (dynamic relations). Empty allows all relations; any other value is rejected with 400. Intersects allowed_categories and allowed_relation_types.
	RelationGroups []string `json:"relation_groups,omitempty" enums:"BELONG_TO,SERVICE_CALL"`
	// Positive Go duration used by count_over_time observation windows, independent of step. Empty uses configured lookback (built-in 24h); observed edges do not prove exact simultaneous existence.
	LookBackDelta string `json:"look_back_delta,omitempty" default:"24h"`
	// Optional dynamic augmentations (e.g. ["trace"]) attached to topology edges in instant snapshots responses.
	Dynamic []string `json:"dynamic,omitempty"`
	// Resource types whose reached nodes also get the Info fields of <type>_info_relation, read after traversal on the same grid and window and attached only to frames where the node is reachable. Never adds nodes, changes roots, traversal or partial; per field the lexicographically larger value wins. Types must exist in the schema (unknown types are rejected with 400); duplicates are ignored. Empty or omitted reads nothing and the item has no node_info_status.
	NodeInfoTypes []Resource `json:"node_info_types,omitempty"`
}

// 节点属性读取状态，取值有界。
const (
	TopologyNodeInfoOK        = "ok"
	TopologyNodeInfoNoRoute   = "no_route"
	TopologyNodeInfoError     = "error"
	TopologyNodeInfoTruncated = "truncated"
)

// TopologyNodeInfoStatus 是 node_info_types 中一类资源的属性读取结果。读不到属性不改变拓扑和
// partial，只在这里报告。
type TopologyNodeInfoStatus struct {
	// ok: every batch was read (a type without Info fields, without reached nodes, or removed by target_types is ok with no reads). no_route: <type>_info_relation has no route in this space. error: some or all batches failed or came back incomplete. truncated: a single identity still exceeded the backend response-byte boundary. error wins over truncated when both occur.
	Status string `json:"status" enums:"ok,no_route,error,truncated"`
	// Batches whose Info fields were not (completely) attached because of error or truncated; omitted when zero.
	FailedBatches int `json:"failed_batches,omitempty"`
	// Reached nodes in those batches; omitted when zero.
	FailedNodes int `json:"failed_nodes,omitempty"`
}

// TopologySource selects roots of one resource type.
type TopologySource struct {
	// Root resource type from the active schema; required.
	SourceType Resource `json:"source_type" binding:"required"`
	// Root identity matchers (string values). Partial or empty identity selects multiple relation endpoints; use the resource catalogue for complete primary keys.
	SourceInfo Matcher `json:"source_info,omitempty"`
	// Explicit root attribute predicates for this selector, evaluated per frame. Defined primary keys may complete identity, but conflicting identity or unknown fields fail. Does not filter neighbor attributes or other selectors.
	SourceExpandInfo Matcher `json:"source_expand_info,omitempty"`
}

type SharedTopologyRequest struct {
	// Ordered batch; empty or omitted returns an empty data array. Each item has its own code; HTTP 200 alone does not imply all succeeded. Defaults to at most 16 items.
	QueryList []SharedTopologyQuery `json:"query_list"`
}

// SharedTopologyResult 是模型层返回的规范化拓扑结果。
type SharedTopologyResult struct {
	StartTime  int64
	EndTime    int64
	Step       string
	PointCount int
	// NodeInfoStatus 按资源类型报告 node_info_types 的读取状态；未请求时为 nil。
	NodeInfoStatus map[string]TopologyNodeInfoStatus
	Snapshots      []SharedTopologySnapshot
	Compact        *CompactTopology
}

// SharedTopologyNode 是响应中的节点身份和维度信息。
type SharedTopologyNode struct {
	ID           uint64   `json:"id"`
	ResourceType Resource `json:"resource_type"`
	Dimensions   Matcher  `json:"dimensions"`
}

// SharedTopologyEdge 是响应中的关系身份和端点。
type SharedTopologyEdge struct {
	Source       uint64 `json:"source"`
	Target       uint64 `json:"target"`
	RelationType string `json:"relation_type"`
	MetricName   string `json:"metric_name"`
	Category     string `json:"category"`
	Direction    string `json:"direction"`
}

// TraceBusinessWindow 描述业务归属时间窗（左开右闭，Unix 秒）。
type TraceBusinessWindow struct {
	StartExclusive int64 `json:"start_exclusive"`
	EndInclusive   int64 `json:"end_inclusive"`
}

// TraceRawWindows 描述两轮物理读取窗口（Unix 秒闭区间）。
type TraceRawWindows struct {
	Client [2]int64 `json:"client"`
	Server [2]int64 `json:"server"`
}

// TraceSpanPair 描述一对已核准的直接调用父子 Span。
type TraceSpanPair struct {
	CallerSpanID string `json:"caller_span_id"`
	CalleeSpanID string `json:"callee_span_id"`
	CallMode     string `json:"call_mode"`
}

// TraceMatch 按业务 TraceID 分组保存经过该调用边的直接调用对。
type TraceMatch struct {
	TraceID   string          `json:"trace_id"`
	SpanPairs []TraceSpanPair `json:"span_pairs"`
}

// EdgeDynamicTrace 描述挂在单条服务调用边上的 Trace 关联查询结果。
type EdgeDynamicTrace struct {
	Status              string               `json:"status"`
	EvidenceType        string               `json:"evidence_type"`
	CoverageEndPaddingS int64                `json:"coverage_end_padding_s,omitempty"`
	BusinessWindowS     *TraceBusinessWindow `json:"business_window_s,omitempty"`
	RawWindowsS         *TraceRawWindows     `json:"raw_windows_s,omitempty"`
	Matches             []TraceMatch         `json:"matches"`
	PartialReasons      []string             `json:"partial_reasons,omitempty"`
	UnavailableReason   string               `json:"unavailable_reason,omitempty"`
}

// EdgeDynamic 承载单条边在当前帧的动态关联数据；通过帧旁路挂载以保持 SharedTopologyEdge 可比较。
type EdgeDynamic struct {
	Trace *EdgeDynamicTrace `json:"trace,omitempty"`
}

// SharedTopologySnapshot 是一个评估时间点的诱导子图。
type SharedTopologySnapshot struct {
	Timestamp     int64                `json:"timestamp"`
	Nodes         []SharedTopologyNode `json:"nodes"`
	Edges         []SharedTopologyEdge `json:"edges"`
	Partial       bool                 `json:"partial"`
	PartialReason string               `json:"partial_reason,omitempty"`
	// EdgeDynamic 按帧内边索引挂载动态关联结果，编码器随当帧拼接输出而不破坏 SharedTopologyEdge 缓存键。
	EdgeDynamic map[int]*EdgeDynamic `json:"-"`
}

// SharedTopologyResponseData 是一个 query_list 项的 HTTP 响应。
type SharedTopologyResponseData struct {
	Code           int                               `json:"code"`
	StartTime      int64                             `json:"start_time"`
	EndTime        int64                             `json:"end_time"`
	Step           string                            `json:"step"`
	PointCount     int                               `json:"point_count"`
	NodeInfoStatus map[string]TopologyNodeInfoStatus `json:"node_info_status,omitempty"`
	Snapshots      []SharedTopologySnapshot          `json:"snapshots"`
	Message        string                            `json:"message,omitempty"`
}

// SharedTopologyResponse 是共享拓扑 HTTP 响应。
type SharedTopologyResponse struct {
	TraceID string                       `json:"trace_id"`
	Data    []SharedTopologyResponseData `json:"data"`
}

// RelationMultiResourceRequest 请求参数
type RelationMultiResourceRequest struct {
	QueryList []struct {
		// Unix seconds or milliseconds; see the endpoint guide for instant/default-time behavior.
		Timestamp int64 `json:"timestamp"`

		// Source resource type; omitted types are inferred from legacy identity dimensions.
		SourceType Resource `json:"source_type,omitempty"`
		// Source identity dimensions as strings; partial identities can match multiple roots.
		SourceInfo Matcher `json:"source_info,omitempty"`
		// Explicit source attribute predicates; preserve this object through consumer serializers.
		SourceExpandInfo Matcher `json:"source_expand_info,omitempty"`

		// Requested legacy target resource type, not a topology output filter.
		TargetType Resource `json:"target_type,omitempty"`
		// Whether to return target information fields in the legacy target response.
		TargetInfoShow bool `json:"target_info_show,omitempty"`

		// Optional legacy resource-type path; preserve the old target/path response contract.
		PathResource []Resource `json:"path_resource,omitempty"`
		// Positive Go duration; empty uses the query engine lookback (built-in 5m), like the legacy instant selector.
		LookBackDelta string `json:"look_back_delta,omitempty"`
	} `json:"query_list"`
}

// RelationMultiResourceResponseData 响应数据
type RelationMultiResourceResponseData struct {
	Code int `json:"code"`

	SourceType Resource `json:"source_type"`
	SourceInfo Matcher  `json:"source_info"`
	TargetType Resource `json:"target_type"`

	TargetList Matchers `json:"target_list"`
	Path       []string `json:"path"`
	Message    string   `json:"message"`
}

// RelationMultiResourceResponse 请求返回
type RelationMultiResourceResponse struct {
	TraceID string                              `json:"trace_id"`
	Data    []RelationMultiResourceResponseData `json:"data"`
}

// RelationMultiResourceRangeRequest 请求参数
type RelationMultiResourceRangeRequest struct {
	QueryList []struct {
		// Range start in Unix seconds or milliseconds; used with end_time.
		StartTs int64 `json:"start_time"`
		// Range end in Unix seconds or milliseconds; used with start_time.
		EndTs int64 `json:"end_time"`
		// Positive whole-second Go duration; omitted defaults to 1m.
		Step string `json:"step"`

		// Source resource type; omitted types are inferred from legacy identity dimensions.
		SourceType Resource `json:"source_type,omitempty"`
		// Source identity dimensions as strings; partial identities can match multiple roots.
		SourceInfo Matcher `json:"source_info,omitempty"`
		// Explicit source attribute predicates; preserve this object through consumer serializers.
		SourceExpandInfo Matcher `json:"source_expand_info,omitempty"`

		// Requested legacy target resource type, not a topology output filter.
		TargetType Resource `json:"target_type,omitempty"`
		// Whether to return target information fields in the legacy target response.
		TargetInfoShow bool `json:"target_info_show,omitempty"`

		// Optional legacy resource-type path; preserve the old target/path response contract.
		PathResource []Resource `json:"path_resource,omitempty"`
		// Positive Go duration, validated only; each bucket observes one step, independent of this value.
		LookBackDelta string `json:"look_back_delta,omitempty"`
	} `json:"query_list"`
}

// RelationMultiResourceRangeResponseData 响应数据
type RelationMultiResourceRangeResponseData struct {
	Code int `json:"code"`

	SourceType Resource `json:"source_type"`
	SourceInfo Matcher  `json:"source_info"`
	TargetType Resource `json:"target_type"`

	TargetList []MatchersWithTimestamp `json:"target_list"`
	Path       []string                `json:"path"`
	Message    string                  `json:"message"`
}

// RelationMultiResourceRangeResponse 请求返回
type RelationMultiResourceRangeResponse struct {
	TraceID string                                   `json:"trace_id"`
	Data    []RelationMultiResourceRangeResponseData `json:"data"`
}
