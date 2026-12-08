// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package structured

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/prometheus/prometheus/model/labels"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/metadata"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/metric"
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
)

// ConditionIn、ConditionNotIn 是调用方常用的集合写法，在 VM、InfluxDB 和 PromQL 的渲染上分别是 contains、ncontains
// 的别名：单值即等于、不等于，多值按集合匹配。见 promOperatorAlias。
const (
	ConditionIn    = "in"
	ConditionNotIn = "notin"
)

const (
	ConditionExact = "exact"
	ConditionGt    = "gt"
	ConditionGte   = "gte"
	ConditionLt    = "lt"
	ConditionLte   = "lte"
)

const (
	SqlEqual    = "="
	SqlNotEqual = "!="
	SqlReg      = "REGEXP"
	SqlNotReg   = "NOT REGEXP"
	SqlGt       = ">"
	SqlGte      = ">="
	SqlLt       = "<"
	SqlLte      = "<="
)

// 特殊处理的字段
const (
	BizID              = "bk_biz_id"
	ProjectID          = "project_id"
	ClusterID          = "bcs_cluster_id"
	ApmApplicationName = "apm_application_name"
)

func PromOperatorToConditions(matchType labels.MatchType) string {
	switch matchType {
	case labels.MatchEqual:
		return ConditionEqual
	case labels.MatchNotEqual:
		return ConditionNotEqual
	case labels.MatchRegexp:
		return ConditionRegEqual
	case labels.MatchNotRegexp:
		return ConditionNotRegEqual
	default:
		metadata.NewMessage(
			metadata.MsgParserUnifyQuery,
			"类型 %v 不存在",
			matchType,
		).Warn(context.TODO())
		return ConditionEqual
	}
}

// ConditionField 过滤条件的字段描述
type ConditionField struct {
	// DimensionName 过滤字段
	DimensionName string `json:"field_name" example:"bk_biz_id"`
	// Value 查询值
	Value []string `json:"value" example:"2"`
	// Operator 操作符，包含：eq,ne,req,nreq,contains,ncontains；in、notin 是 contains、ncontains 的别名
	Operator string `json:"op" example:"contains"`
	// IsWildcard 是否是通配符
	IsWildcard bool `json:"is_wildcard,omitempty"`
	// IsPrefix 是否是前缀
	IsPrefix bool `json:"is_prefix,omitempty"`
	// IsSuffix 是否是后缀
	IsSuffix bool `json:"is_suffix,omitempty"`
}

// String
func (c *ConditionField) String() string {
	return fmt.Sprintf("dimension_name->[%s] op->[%s] value->[%s]", c.DimensionName, c.Operator, c.Value)
}

// 渲染成 Prometheus 标签匹配器的几条路径，作为不支持算子错误和计数里的存储名。
const (
	ConditionStorageVM       = metadata.VictoriaMetricsStorageType
	ConditionStorageInfluxDB = metadata.InfluxDBStorageType
	// ConditionStoragePromQL 是把结构化条件转成 PromQL 文本的路径（struct_to_promql、check、表标签路由选择器）。
	ConditionStoragePromQL = "promql"
)

// UnsupportedConditionOperatorError 是某条渲染路径没有对应写法的条件算子。
type UnsupportedConditionOperatorError struct {
	Operator string
	Storage  string
}

func (e *UnsupportedConditionOperatorError) Error() string {
	return fmt.Sprintf("condition operator %q is not supported on %s", e.Operator, e.Storage)
}

func (e *UnsupportedConditionOperatorError) Unwrap() error {
	return ErrUnsupportedConditionOperator
}

// ToPromOperator 返回条件在 Prometheus 标签匹配器上的类型，storage 只用于错误信息。
// 只认 eq、exact、ne、contains、ncontains、req、nreq；existed、nexisted 由 ContainsToPromReg
// 或 ConvertToPromBuffer 先改写成对空串的不等于、等于，in、notin 也在那里先换成 contains、ncontains。
// 其余算子（包括 gt、gte、lt、lte）返回 *UnsupportedConditionOperatorError：按等于渲染会静默选错序列。
func (c *ConditionField) ToPromOperator(storage string) (labels.MatchType, error) {
	switch c.Operator {
	case ConditionEqual, ConditionExact:
		return labels.MatchEqual, nil
	case ConditionNotEqual:
		return labels.MatchNotEqual, nil
	case ConditionContains:
		// 包含的过滤条件，改为使用正则，然后多个条件用正则竖线分割提供
		return labels.MatchRegexp, nil
	case ConditionNotContains:
		return labels.MatchNotRegexp, nil
	case ConditionRegEqual:
		return labels.MatchRegexp, nil
	case ConditionNotRegEqual:
		return labels.MatchNotRegexp, nil
	default:
		return labels.MatchEqual, &UnsupportedConditionOperatorError{Operator: c.Operator, Storage: storage}
	}
}

// reportUnsupportedConditionOperator 给不支持的算子计数后原样返回 err。只在错误返回给请求方的地方调用：
// 渲染函数本身不计数，因为 VM 和 InfluxDB 两种渲染对所有存储都会做。
func reportUnsupportedConditionOperator(ctx context.Context, err error) error {
	var unsupported *UnsupportedConditionOperatorError
	if errors.As(err, &unsupported) {
		metric.ConditionOperatorUnsupportedAdd(ctx, unsupported.Operator, unsupported.Storage)
		metadata.NewMessage(
			metadata.MsgParserUnifyQuery,
			"条件算子 %s 在 %s 上不支持",
			unsupported.Operator, unsupported.Storage,
		).Warn(ctx)
	}
	return err
}

// promOperatorAlias 把集合写法 in、notin 换成 contains、ncontains，其余算子原样返回。
// 只用在 Prometheus 家族的渲染上（VM、InfluxDB、PromQL）：这几条路径在严格校验算子以前把不认识的算子当等于，
// 单值 in 因此一直查得对，调用方已经在用；严格校验以后它变成报错。多值 in 以前在 VM 上什么都匹配不上，
// notin 以前被当成等于、选中的正好相反，换成别名后两者都按集合语义渲染。只认这两个小写写法，其余仍具名报错。
func promOperatorAlias(operator string) string {
	switch operator {
	case ConditionIn:
		return ConditionContains
	case ConditionNotIn:
		return ConditionNotContains
	default:
		return operator
	}
}

// existenceToEmptyMatch 把 existed、nexisted 改写成对空串的不等于、等于，忽略原来的值。
// PromQL 和 InfluxQL 都把缺失的标签当作空串：k!="" 选出带 k 的序列，k="" 选出不带 k 的序列。
func (c *ConditionField) existenceToEmptyMatch() bool {
	switch c.Operator {
	case ConditionExisted:
		c.Operator = ConditionNotEqual
	case ConditionNotExisted:
		c.Operator = ConditionEqual
	default:
		return false
	}
	c.Value = []string{""}
	return true
}

func (c *ConditionField) BkSql() *ConditionField {
	if len(c.Value) == 0 {
		return nil
	}

	// bksql 查询遇到单引号需要转义
	for k, v := range c.Value {
		if strings.Contains(v, "'") {
			v = strings.ReplaceAll(v, "'", "''")
			c.Value[k] = v
		}
	}

	switch c.Operator {
	case ConditionEqual, ConditionExact, ConditionContains:
		c.Operator = SqlEqual
	case ConditionNotEqual, ConditionNotContains:
		c.Operator = SqlNotEqual
	case ConditionRegEqual:
		c.Operator = SqlReg
	case ConditionNotRegEqual:
		c.Operator = SqlNotReg
	case ConditionGt:
		c.Operator = SqlGt
	case ConditionGte:
		c.Operator = SqlGte
	case ConditionLt:
		c.Operator = SqlLt
	case ConditionLte:
		c.Operator = SqlLte
	}

	return c
}

// ContainsToPromReg 将结构化查询中的contains条件改为 正则 "x|y" 的方式
func (c *ConditionField) ContainsToPromReg() *ConditionField {
	// existed、nexisted 不看值，值为空时也要渲染
	if c.existenceToEmptyMatch() {
		return c
	}
	// in、notin 按 contains、ncontains 处理：单值转等于、不等于，多值转锚定的正则
	c.Operator = promOperatorAlias(c.Operator)

	// value 个数为 0, 不处理
	if len(c.Value) == 0 {
		return c
	}

	// value 个数为 1, 转换为 等于/不等于, 效率最高
	if len(c.Value) == 1 {
		switch c.Operator {
		case ConditionContains:
			c.Operator = ConditionEqual
		case ConditionNotContains:
			c.Operator = ConditionNotEqual
		}
		return c
	}

	isRegx := false
	// value 个数大于 1，转换为正则表达式处理
	switch c.Operator {
	case ConditionEqual, ConditionExact:
		c.Operator = ConditionRegEqual
	case ConditionNotEqual:
		c.Operator = ConditionNotRegEqual
	case ConditionContains:
		c.Operator = ConditionRegEqual
	case ConditionNotContains:
		c.Operator = ConditionNotRegEqual
	case ConditionRegEqual:
		isRegx = true
	case ConditionNotRegEqual:
		isRegx = true
	}

	// 防止contains中含有特殊字符，导致错误的正则匹配，需要预先转义一下
	resultValues := make([]string, 0, len(c.Value))
	for _, v := range c.Value {
		var nv string
		if isRegx {
			nv = v
		} else {
			nv = regexp.QuoteMeta(v)
		}
		resultValues = append(resultValues, nv)
	}

	newValue := strings.Join(resultValues, "|")

	// 如果非正则查询需要补充头尾，达到完全匹配
	if !isRegx {
		newValue = fmt.Sprintf("^(%s)$", newValue)
	}
	c.Value = []string{newValue}

	return c
}

// LabelMatcherToConditions
func LabelMatcherToConditions(lm []*labels.Matcher) (string, []ConditionField, error) {
	var (
		metricName string
		conds      = make([]ConditionField, 0, len(lm))
	)

	for _, label := range lm {
		if label.Name == labels.MetricName {
			metricName = label.Value
			continue
		}

		cond := ConditionField{
			DimensionName: label.Name,
			Value:         []string{label.Value},
		}

		op := convertOp(label.Type)
		if op == "" {
			return metricName, nil, fmt.Errorf("failed to decode the '%s' operation symbol", label.Type)
		}
		cond.Operator = op
		conds = append(conds, cond)
	}
	return metricName, conds, nil
}
