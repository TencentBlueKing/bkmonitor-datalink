// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package policyv2

import (
	"encoding/json"
	"fmt"

	"linkd/internal/onemodel"
)

const (
	// APIVersion 是 Linkd 2.0 告警策略声明式规范冻结的 apiVersion。
	APIVersion = "kac.kingeye.io/v1alpha1"
	// SchemaVersion 是 Linkd 控制面 v2 策略发布传输协议版本号。
	SchemaVersion = 2
	// GlobalSpace 是全局业务空间统一标识，与单表字段目录 bk_biz_id=0 对齐。
	GlobalSpace = "0"
	// DefaultTimezone 是策略级默认 IANA 时区。
	DefaultTimezone = "Asia/Shanghai"
)

// Kind 标识五类强分型告警策略。
type Kind string

const (
	KindEnrich      Kind = "AlertEnrichPolicy"
	KindSuppression Kind = "AlertSuppressionPolicy"
	KindShield      Kind = "AlertShieldPolicy"
	KindConvergence Kind = "AlertConvergencePolicy"
	KindHandle      Kind = "AlertHandlePolicy"
)

// Valid 判断 Kind 是否属于五类合法策略之一。
func (k Kind) Valid() bool {
	switch k {
	case KindEnrich, KindSuppression, KindShield, KindConvergence, KindHandle:
		return true
	default:
		return false
	}
}

// AllKinds 返回固定顺序的五类策略枚举。
func AllKinds() []Kind {
	return []Kind{KindEnrich, KindSuppression, KindShield, KindConvergence, KindHandle}
}

// Policy 是五类告警策略共享的顶层声明式 Envelope AST。
type Policy struct {
	APIVersion string     `json:"apiVersion"`
	Kind       Kind       `json:"kind"`
	Metadata   Metadata   `json:"metadata"`
	Scope      ScopeSpec  `json:"scope"`
	Spec       PolicySpec `json:"spec"`
}

// Metadata 定义策略稳定身份与治理元信息。
type Metadata struct {
	ID          string            `json:"id"`
	Name        string            `json:"name"`
	Enabled     *bool             `json:"enabled"`
	Description string            `json:"description,omitempty"`
	Labels      map[string]string `json:"labels,omitempty"`
}

// IsEnabled 返回策略是否启用；未设置时返回 false。
func (m Metadata) IsEnabled() bool {
	return m.Enabled != nil && *m.Enabled
}

// ScopeSpec 定义由引擎强制前置校验的治理与数据隔离硬边界。
type ScopeSpec struct {
	Space  string `json:"space,omitempty"`
	Source string `json:"source,omitempty"`
}

// PolicySpec 定义策略评估上下文与规则列表。
type PolicySpec struct {
	Timezone  string `json:"timezone,omitempty"`
	TimeBasis string `json:"timeBasis,omitempty"`
	Priority  *int   `json:"priority,omitempty"`
	Rules     []Rule `json:"rules"`
}

// EnrichStage 标识告警丰富规则所处阶段。
type EnrichStage string

const (
	EnrichStageCMDB   EnrichStage = "cmdb"
	EnrichStageNormal EnrichStage = "normal"
)

// Rule 表示策略内的一条有序规则。
type Rule struct {
	ID      string      `json:"id"`
	Name    string      `json:"name,omitempty"`
	Stage   EnrichStage `json:"stage,omitempty"`
	Enabled *bool       `json:"enabled,omitempty"`
	When    WhenSpec    `json:"when"`
	Then    RuleThen    `json:"then"`
}

// IsEnabled 返回单条规则是否启用；未显式配置时默认启用。
func (r Rule) IsEnabled() bool {
	if r.Enabled == nil {
		return true
	}
	return *r.Enabled
}

// WhenSpec 定义策略的统一领域谓词，非空子块之间固定取交集。
type WhenSpec struct {
	Target   *TargetSpec   `json:"target,omitempty"`
	Alert    *AlertExpr    `json:"alert,omitempty"`
	Schedule *ScheduleSpec `json:"schedule,omitempty"`
}

// TargetSpec 复用 onemodel.TargetSelector 表达 OneModel 对象模型与实例选择范围。
type TargetSpec struct {
	Model     string                    `json:"model"`
	Selectors []onemodel.TargetSelector `json:"selectors,omitempty"`
}

// AlertOp 是公共三值逻辑树支持的 7 类统一操作符。
type AlertOp string

const (
	OpEq          AlertOp = "eq"
	OpNeq         AlertOp = "neq"
	OpIn          AlertOp = "in"
	OpNotIn       AlertOp = "not_in"
	OpContains    AlertOp = "contains"
	OpNotContains AlertOp = "not_contains"
	OpRegex       AlertOp = "regex"
)

// Valid 判断操作符是否属于统一 7 操作符集合。
func (o AlertOp) Valid() bool {
	switch o {
	case OpEq, OpNeq, OpIn, OpNotIn, OpContains, OpNotContains, OpRegex:
		return true
	default:
		return false
	}
}

// AlertExpr 是三值安全逻辑树节点，组合节点（all/any/not）与叶子节点互斥。
// HasValue 与 HasValues 用于精确区分“字段缺失”和“显式传入 null / 空串 / 0 / false”。
type AlertExpr struct {
	All []*AlertExpr `json:"all,omitempty"`
	Any []*AlertExpr `json:"any,omitempty"`
	Not *AlertExpr   `json:"not,omitempty"`

	Field         string  `json:"field,omitempty"`
	Op            AlertOp `json:"op,omitempty"`
	Value         any     `json:"value,omitempty"`
	HasValue      bool    `json:"-"`
	Values        []any   `json:"values,omitempty"`
	HasValues     bool    `json:"-"`
	ValueRef      string  `json:"valueRef,omitempty"`
	ValueTemplate string  `json:"valueTemplate,omitempty"`
}

// MarshalJSON 按节点实际形态序列化，确保显式 null 的 value 不会丢失。
func (e AlertExpr) MarshalJSON() ([]byte, error) {
	out := make(map[string]any, 4)
	if len(e.All) > 0 {
		out["all"] = e.All
	}
	if len(e.Any) > 0 {
		out["any"] = e.Any
	}
	if e.Not != nil {
		out["not"] = e.Not
	}
	if e.Field != "" {
		out["field"] = e.Field
	}
	if e.Op != "" {
		out["op"] = e.Op
	}
	if e.HasValue || e.Value != nil {
		out["value"] = e.Value
	}
	if e.HasValues || e.Values != nil {
		out["values"] = e.Values
	}
	if e.ValueRef != "" {
		out["valueRef"] = e.ValueRef
	}
	if e.ValueTemplate != "" {
		out["valueTemplate"] = e.ValueTemplate
	}
	return json.Marshal(out)
}

// UnmarshalJSON 严格解析 AlertExpr，拒绝未知字段与重复键，并保留 value/values 显式存在标记。
func (e *AlertExpr) UnmarshalJSON(data []byte) error {
	rawMap, err := decodeStrictObjectMap(data)
	if err != nil {
		return err
	}
	*e = AlertExpr{}
	for k, v := range rawMap {
		switch k {
		case "all":
			if err := decodeStrictJSONBytes(v, &e.All); err != nil {
				return fmt.Errorf("all: %w", err)
			}
		case "any":
			if err := decodeStrictJSONBytes(v, &e.Any); err != nil {
				return fmt.Errorf("any: %w", err)
			}
		case "not":
			if string(v) == "null" {
				e.Not = nil
				continue
			}
			var child AlertExpr
			if err := decodeStrictJSONBytes(v, &child); err != nil {
				return fmt.Errorf("not: %w", err)
			}
			e.Not = &child
		case "field":
			if err := decodeStrictJSONBytes(v, &e.Field); err != nil {
				return fmt.Errorf("field: %w", err)
			}
		case "op":
			if err := decodeStrictJSONBytes(v, &e.Op); err != nil {
				return fmt.Errorf("op: %w", err)
			}
		case "value":
			e.HasValue = true
			if err := decodeJSONValue(v, &e.Value); err != nil {
				return fmt.Errorf("value: %w", err)
			}
		case "values":
			e.HasValues = true
			if err := decodeJSONValuesSlice(v, &e.Values); err != nil {
				return fmt.Errorf("values: %w", err)
			}
		case "valueRef":
			if err := decodeStrictJSONBytes(v, &e.ValueRef); err != nil {
				return fmt.Errorf("valueRef: %w", err)
			}
		case "valueTemplate":
			if err := decodeStrictJSONBytes(v, &e.ValueTemplate); err != nil {
				return fmt.Errorf("valueTemplate: %w", err)
			}
		default:
			return fmt.Errorf("unknown alert expression field %q", k)
		}
	}
	return nil
}

// WindowType 标识时间窗口周期类型。
type WindowType string

const (
	WindowOnce    WindowType = "once"
	WindowDaily   WindowType = "daily"
	WindowWeekly  WindowType = "weekly"
	WindowMonthly WindowType = "monthly"
)

// CalendarMode 标识共享日历裁剪方式。
type CalendarMode string

const (
	CalendarInclude CalendarMode = "include"
	CalendarExclude CalendarMode = "exclude"
)

// ScheduleSpec 定义策略生效时间窗及可选共享日历引用。
type ScheduleSpec struct {
	Windows  []ScheduleWindow `json:"windows"`
	Calendar *CalendarRef     `json:"calendar,omitempty"`
}

// ScheduleWindow 定义单条时间窗口。
type ScheduleWindow struct {
	Type        WindowType `json:"type"`
	StartAt     string     `json:"startAt,omitempty"`
	EndAt       string     `json:"endAt,omitempty"`
	StartTime   string     `json:"startTime,omitempty"`
	EndTime     string     `json:"endTime,omitempty"`
	DaysOfWeek  []int      `json:"daysOfWeek,omitempty"`
	DaysOfMonth []int      `json:"daysOfMonth,omitempty"`
}

// CalendarRef 引用外部共享日历资产。
type CalendarRef struct {
	Ref  string       `json:"ref"`
	Mode CalendarMode `json:"mode"`
}

// DurationSpec 表示带单位的正整数时间长度。
type DurationSpec struct {
	Value int    `json:"value"`
	Unit  string `json:"unit"` // second | minute | hour
}

// RuleThen 是五类强分型 then 动作的联合体，同一条规则仅允许一个分支非空。
type RuleThen struct {
	Enrich      *EnrichThen      `json:"-"`
	Suppression *SuppressionThen `json:"-"`
	Shield      *ShieldThen      `json:"-"`
	Convergence *ConvergenceThen `json:"-"`
	Handle      *HandleThen      `json:"-"`
	raw         json.RawMessage
}

// MarshalJSON 将已选中的强分型 then 分支序列化为扁平 JSON 对象。
func (t RuleThen) MarshalJSON() ([]byte, error) {
	switch {
	case t.Enrich != nil:
		return json.Marshal(t.Enrich)
	case t.Suppression != nil:
		return json.Marshal(t.Suppression)
	case t.Shield != nil:
		return json.Marshal(t.Shield)
	case t.Convergence != nil:
		return json.Marshal(t.Convergence)
	case t.Handle != nil:
		return json.Marshal(t.Handle)
	case len(t.raw) > 0:
		return t.raw, nil
	default:
		return []byte("null"), nil
	}
}

// EnrichMode 标识告警丰富的执行模式。
type EnrichMode string

const (
	EnrichModeLookupCMDB EnrichMode = "lookup_cmdb"
	EnrichModeTransform  EnrichMode = "transform"
)

// EnrichThen 定义 AlertEnrichPolicy 的强分型 then 结构。
type EnrichThen struct {
	Mode          EnrichMode         `json:"mode"`
	Model         string             `json:"model,omitempty"`
	InstanceMatch *InstanceMatchSpec `json:"instanceMatch,omitempty"`
	Mappings      []CMDBMapping      `json:"mappings,omitempty"`
	Steps         []TransformStep    `json:"steps,omitempty"`
}

// InstanceMatchSpec 定义 CMDB 实例定位条件。
type InstanceMatchSpec struct {
	All []InstanceMatchCond `json:"all,omitempty"`
	Any []InstanceMatchCond `json:"any,omitempty"`
}

// InstanceMatchCond 描述单条告警字段与 CMDB 模型属性的比对规则。
type InstanceMatchCond struct {
	AlertField string  `json:"alertField"`
	Op         AlertOp `json:"op"`
	ModelAttr  string  `json:"modelAttr"`
}

// CMDBMapping 描述单条 CMDB 模型属性到告警目标字段的回填映射。
type CMDBMapping struct {
	TargetField string `json:"targetField"`
	ModelAttr   string `json:"modelAttr"`
	Overwrite   bool   `json:"overwrite"`
}

// TransformStepType 标识常规丰富的步骤操作类型。
type TransformStepType string

const (
	StepSet     TransformStepType = "set"
	StepExtract TransformStepType = "extract"
	StepReplace TransformStepType = "replace"
)

// TransformStep 定义常规丰富单步补丁规则。
type TransformStep struct {
	ID          string            `json:"id"`
	Type        TransformStepType `json:"type"`
	TargetField string            `json:"targetField"`
	Overwrite   bool              `json:"overwrite"`
	Value       any               `json:"value,omitempty"`
	HasValue    bool              `json:"-"`
	SourceField string            `json:"sourceField,omitempty"`
	Pattern     string            `json:"pattern,omitempty"`
	Group       *int              `json:"group,omitempty"`
	Replacement *string           `json:"replacement,omitempty"`
}

// MarshalJSON 保留 set 步骤中显式 null/空串/0/false 值以及 replace 空替换串。
func (s TransformStep) MarshalJSON() ([]byte, error) {
	out := map[string]any{
		"id":          s.ID,
		"type":        s.Type,
		"targetField": s.TargetField,
		"overwrite":   s.Overwrite,
	}
	if s.HasValue || s.Value != nil {
		out["value"] = s.Value
	}
	if s.SourceField != "" {
		out["sourceField"] = s.SourceField
	}
	if s.Pattern != "" {
		out["pattern"] = s.Pattern
	}
	if s.Group != nil {
		out["group"] = *s.Group
	}
	if s.Replacement != nil {
		out["replacement"] = *s.Replacement
	}
	return json.Marshal(out)
}

// UnmarshalJSON 严格解析 TransformStep 并保留 value 显式存在状态。
func (s *TransformStep) UnmarshalJSON(data []byte) error {
	rawMap, err := decodeStrictObjectMap(data)
	if err != nil {
		return err
	}
	*s = TransformStep{}
	for k, v := range rawMap {
		switch k {
		case "id":
			if err := decodeStrictJSONBytes(v, &s.ID); err != nil {
				return fmt.Errorf("id: %w", err)
			}
		case "type":
			if err := decodeStrictJSONBytes(v, &s.Type); err != nil {
				return fmt.Errorf("type: %w", err)
			}
		case "targetField":
			if err := decodeStrictJSONBytes(v, &s.TargetField); err != nil {
				return fmt.Errorf("targetField: %w", err)
			}
		case "overwrite":
			if err := decodeStrictJSONBytes(v, &s.Overwrite); err != nil {
				return fmt.Errorf("overwrite: %w", err)
			}
		case "value":
			s.HasValue = true
			if err := decodeJSONValue(v, &s.Value); err != nil {
				return fmt.Errorf("value: %w", err)
			}
		case "sourceField":
			if err := decodeStrictJSONBytes(v, &s.SourceField); err != nil {
				return fmt.Errorf("sourceField: %w", err)
			}
		case "pattern":
			if err := decodeStrictJSONBytes(v, &s.Pattern); err != nil {
				return fmt.Errorf("pattern: %w", err)
			}
		case "group":
			var g int
			if err := decodeStrictJSONBytes(v, &g); err != nil {
				return fmt.Errorf("group: %w", err)
			}
			s.Group = &g
		case "replacement":
			var rep string
			if err := decodeStrictJSONBytes(v, &rep); err != nil {
				return fmt.Errorf("replacement: %w", err)
			}
			s.Replacement = &rep
		default:
			return fmt.Errorf("unknown transform step field %q", k)
		}
	}
	return nil
}

// SuppressionThen 定义 AlertSuppressionPolicy 的强分型 then 结构。
type SuppressionThen struct {
	Decision string        `json:"decision"`
	Debounce *DebounceSpec `json:"debounce"`
}

// DebounceSpec 定义防抖滑动窗口与放行阈值。
type DebounceSpec struct {
	Window    DurationSpec `json:"window"`
	Threshold int          `json:"threshold"`
}

// ShieldThen 定义 AlertShieldPolicy 的强分型 then 结构。
type ShieldThen struct {
	Decision string   `json:"decision"`
	Reason   string   `json:"reason"`
	AddTags  []string `json:"addTags,omitempty"`
}

// ConvergenceSchemeType 标识告警收敛的三种方案。
type ConvergenceSchemeType string

const (
	SchemeCustomDependency ConvergenceSchemeType = "custom_dependency"
	SchemeCMDBDependency   ConvergenceSchemeType = "cmdb_dependency"
	SchemeAggregate        ConvergenceSchemeType = "aggregate"
)

// ConvergenceThen 定义 AlertConvergencePolicy 的强分型 then 结构。
type ConvergenceThen struct {
	Decision string             `json:"decision"`
	Scheme   *ConvergenceScheme `json:"scheme"`
}

// ConvergenceScheme 定义收敛方案参数。
type ConvergenceScheme struct {
	Type    ConvergenceSchemeType   `json:"type"`
	Window  DurationSpec            `json:"window"`
	Primary *ConvergenceEndpoint    `json:"primary,omitempty"`
	Child   *ConvergenceEndpoint    `json:"child,omitempty"`
	Targets []CMDBConvergenceTarget `json:"targets,omitempty"`
	GroupBy []string                `json:"groupBy,omitempty"`
}

// ConvergenceEndpoint 描述收敛主告警或子告警匹配条件。
type ConvergenceEndpoint struct {
	Model string     `json:"model,omitempty"`
	Alert *AlertExpr `json:"alert"`
}

// CMDBConvergenceTarget 描述 CMDB 依赖收敛的单条下游分支。
type CMDBConvergenceTarget struct {
	Model    string       `json:"model"`
	Relation CMDBRelation `json:"relation"`
	Alert    *AlertExpr   `json:"alert"`
}

// CMDBRelation 引用 OneModel 有向规范关联关系 ID。
type CMDBRelation struct {
	AsstID string `json:"asstId"`
}

// HandleAction 标识告警处理的四大主动作。
type HandleAction string

const (
	ActionAutoClose    HandleAction = "auto_close"
	ActionDispatch     HandleAction = "dispatch"
	ActionCreateTicket HandleAction = "create_ticket"
	ActionAutoHeal     HandleAction = "auto_heal"
)

// Precedence 返回同优先级下动作仲裁序号（数值越小优先级越高）。
func (a HandleAction) Precedence() int {
	switch a {
	case ActionAutoClose:
		return 1
	case ActionAutoHeal:
		return 2
	case ActionCreateTicket:
		return 3
	case ActionDispatch:
		return 4
	default:
		return 99
	}
}

// HandleThen 定义 AlertHandlePolicy 的强分型 then 结构。
type HandleThen struct {
	Action             HandleAction   `json:"action"`
	PreSteps           []PreStep      `json:"preSteps,omitempty"`
	Reason             string         `json:"reason,omitempty"`
	Assignees          *Assignees     `json:"assignees,omitempty"`
	Remark             string         `json:"remark,omitempty"`
	TicketSystemID     string         `json:"ticketSystemId,omitempty"`
	TicketFlowID       string         `json:"ticketFlowId,omitempty"`
	HealFlowID         string         `json:"healFlowId,omitempty"`
	NeedApproval       *bool          `json:"needApproval,omitempty"`
	Approvers          *Assignees     `json:"approvers,omitempty"`
	RetryTimes         *int           `json:"retryTimes,omitempty"`
	CloseAlertOnFinish *bool          `json:"closeAlertOnFinish,omitempty"`
	Params             map[string]any `json:"params,omitempty"`
	Notify             *HandleNotify  `json:"notify,omitempty"`
}

// PreStep 是告警处理策略预留的前置辅助分析扩展位。
type PreStep struct {
	ID     string         `json:"id"`
	Type   string         `json:"type"`
	Params map[string]any `json:"params,omitempty"`
}

// Assignees 表示分派或审批对象集合。
type Assignees struct {
	DutyGroups  []string `json:"dutyGroups,omitempty"`
	Users       []string `json:"users,omitempty"`
	Groups      []string `json:"groups,omitempty"`
	Departments []string `json:"departments,omitempty"`
}

// Empty 判断是否未配置任何人员或组。
func (a *Assignees) Empty() bool {
	if a == nil {
		return true
	}
	return len(a.DutyGroups) == 0 && len(a.Users) == 0 && len(a.Groups) == 0 && len(a.Departments) == 0
}

// HandleNotify 定义处理动作的通知、机器人、提醒与升级配置。
type HandleNotify struct {
	Scenes                   []string       `json:"scenes,omitempty"`
	DelaySeconds             *int           `json:"delaySeconds,omitempty"`
	Methods                  []string       `json:"methods,omitempty"`
	Robots                   []NotifyRobot  `json:"robots,omitempty"`
	NotResponseRemindMinutes *int           `json:"notResponseRemindMinutes,omitempty"`
	NotCloseRemindMinutes    *int           `json:"notCloseRemindMinutes,omitempty"`
	Upgrade                  *NotifyUpgrade `json:"upgrade,omitempty"`
}

// NotifyRobot 描述群机器人通知配置。
type NotifyRobot struct {
	Channel string `json:"channel"`
	RobotID string `json:"robotId"`
	AtType  string `json:"atType,omitempty"`
}

// NotifyUpgrade 描述超时升级配置。
type NotifyUpgrade struct {
	AfterMinutes int        `json:"afterMinutes"`
	Assignees    *Assignees `json:"assignees"`
}

// FieldBinding 是单表字段目录随 Release 冻结的精简字段路径绑定。
type FieldBinding struct {
	Key      string `json:"key"`
	Path     string `json:"path"`
	Type     string `json:"type"`
	Method   string `json:"method"`
	Writable *bool  `json:"writable,omitempty"`
}

// BoolPtr 返回 bool 指针，便于构造 AST 测试或字面量。
func BoolPtr(v bool) *bool { return &v }

// IntPtr 返回 int 指针，便于构造 AST 测试或字面量。
func IntPtr(v int) *int { return &v }

// StrPtr 返回 string 指针，便于构造 AST 测试或字面量。
func StrPtr(v string) *string { return &v }
