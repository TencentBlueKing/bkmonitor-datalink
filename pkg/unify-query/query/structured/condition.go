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
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/pkg/errors"
	"github.com/prometheus/prometheus/model/labels"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/internal/function"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/log"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/metadata"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/metric"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/query/promql"
	routerInfluxdb "github.com/TencentBlueKing/bkmonitor-datalink/pkg/utils/router/influxdb"
)

const (
	ConditionOr  = "or"
	ConditionAnd = "and"

	Contains  = "contains"
	Ncontains = "ncontains"
)

// 过滤条件，包含了字段描述以及条件的组合方式
type Conditions struct {
	// FieldList 查询条件
	FieldList []ConditionField `json:"field_list,omitempty"`
	// ConditionList 组合条件，长度 = len(FieldList) - 1的数组，支持 and,or
	ConditionList []string `json:"condition_list,omitempty" example:"and"`
}

// InsertCondition 从数组顶端写入
func (c *Conditions) InsertCondition(s string) {
	cls := make([]string, len(c.ConditionList)+1)
	cls = append([]string{s}, c.ConditionList...)
	c.ConditionList = cls
}

// InsertField 从数组顶端写入
func (c *Conditions) InsertField(field ConditionField) {
	cfs := make([]ConditionField, len(c.FieldList)+1)
	cfs = append([]ConditionField{field}, c.FieldList...)
	c.FieldList = cfs
}

// AnalysisConditions
func (c *Conditions) AnalysisConditions() (AllConditions, error) {
	var (
		totalBuffer = make([][]ConditionField, 0) // 以or作为分界线，and条件的内容都会放入到一起，然后一起渲染处理
		rowBuffer   = make([]ConditionField, 0)   // 每一组的缓存
	)

	// 如果长度为0，直接返回
	if len(c.FieldList) == 0 {
		log.Debugf(context.TODO(), "no conditionField, will return empty one.")
		return nil, nil
	}

	if len(c.FieldList)-1 != len(c.ConditionList) {
		log.Debugf(context.TODO(),
			"field list->[%d] and condition list length->[%d] not match, nothing will affected, return error.",
			len(c.FieldList), len(c.ConditionList),
		)
		return nil, ErrFieldAndConditionListNotMatch
	}

	// 先循环遍历所有的内容，加入到各个列表中
	for index, field := range c.FieldList {
		// 当 value 为空的时候，直接忽略该查询条件，如果 operator 为存在或者不存在，则忽略 values 的值
		if len(field.Value) == 0 && field.Operator != ConditionExisted && field.Operator != ConditionNotExisted {
			continue
		}

		// 第一组的只需要增加即可
		if index == 0 {
			log.Debugf(context.TODO(), "first element->[%s] will add to row buffer", field.String())
			rowBuffer = append(rowBuffer, field)
			continue
		}

		// 第二组的需要先判断条件是否or
		if c.ConditionList[index-1] == ConditionAnd {
			log.Debugf(context.TODO(), "under and condition, element->[%v] will continue add to row buffer", field)
			rowBuffer = append(rowBuffer, field)
		} else if c.ConditionList[index-1] == ConditionOr {
			log.Debugf(context.TODO(), "under or condition, will add element->[%v] to new row.", field)
			// 先追加到结果中
			totalBuffer = append(totalBuffer, rowBuffer)
			// 然后创建一个新的行数组放置新的内容
			rowBuffer = []ConditionField{field}
		} else {
			return nil, metadata.NewMessage(
				metadata.MsgParserUnifyQuery,
				"不支持的条件: %s",
				c.ConditionList[index-1],
			).Error(
				context.TODO(),
				ErrUnknownConditionOperator,
			)
		}
	}
	// 最后结束的时候，需要将所有的缓存放置到结果中
	totalBuffer = append(totalBuffer, rowBuffer)
	return totalBuffer, nil
}

// ToProm
func (c *Conditions) ToProm() ([]*labels.Matcher, [][]ConditionField, error) {
	var (
		err         error
		totalBuffer [][]ConditionField // 以or作为分界线，and条件的内容都会放入到一起，然后一起渲染处理
		label       *labels.Matcher
		labelList   []*labels.Matcher
	)

	// 查询语法转化为 promql
	for i, cond := range c.FieldList {
		c.FieldList[i] = *(cond.ContainsToPromReg())
	}

	// 1. 判断请求是否为空，如果为空，则直接返回空的内容
	if len(c.FieldList) == 0 {
		return nil, nil, nil
	}

	if totalBuffer, err = c.AnalysisConditions(); err != nil {
		err = metadata.NewMessage(
			metadata.MsgParserUnifyQuery,
			"条件分析失败",
		).Error(context.TODO(), err)
		return nil, nil, err
	}

	if totalBuffer == nil {
		return nil, nil, nil
	}

	// 2. 判断是否二维数组，如果是表示过滤存在or关系，需要往ctx中塞入新的过滤条件信息
	if len(totalBuffer) >= 2 {
		return nil, totalBuffer, fmt.Errorf("or 过滤条件无法直接转换为 promql 语句，请使用结构化查询")
	}

	// 3. 如果是一维数组，表示是and关系，可以直接通过prom表达式进行表示
	for _, c := range totalBuffer[0] {
		// 如果发现有任何一个条件是存在contains，那么将这个buffer内容放置在ctx中返回
		// 这样做的原因是为了提高influxdb的实际查询效率，如果是使用正则的方式进行查询，效率会严重减低
		if c.Operator == ConditionContains || c.Operator == ConditionNotContains {
			return nil, totalBuffer, nil
		}

		// 否则，就先构建对应的labelMatcher信息
		op, opErr := c.ToPromOperator(ConditionStoragePromQL)
		if opErr != nil {
			return nil, nil, reportUnsupportedConditionOperator(context.TODO(), opErr)
		}
		if label, err = labels.NewMatcher(op, c.DimensionName, c.Value[0]); err != nil {
			err = metadata.NewMessage(
				metadata.MsgParserPromQL,
				"创建标签匹配器失败",
			).Error(context.TODO(), err)
			return nil, nil, err
		}

		labelList = append(labelList, label)
	}

	return labelList, nil, nil
}

type AllConditions [][]ConditionField

func MergeConditionField(source, target AllConditions) AllConditions {
	if len(target) == 0 {
		return source
	}
	if len(source) == 0 {
		return target
	}

	all := make(AllConditions, 0, len(source)*len(target))

	for _, s := range target {
		for _, t := range source {
			cond := make([]ConditionField, 0, len(s)+len(t))
			cond = append(cond, s...)
			cond = append(cond, t...)
			all = append(all, cond)
		}
	}
	return all
}

func (c AllConditions) MetaDataAllConditions() metadata.AllConditions {
	if len(c) == 0 {
		return nil
	}

	allConditions := make(metadata.AllConditions, 0, len(c))
	for _, conditions := range c {
		conds := make([]metadata.ConditionField, 0, len(conditions))
		for _, cond := range conditions {
			conds = append(conds, metadata.ConditionField{
				DimensionName: cond.DimensionName,
				Value:         cond.Value,
				Operator:      cond.Operator,
				IsWildcard:    cond.IsWildcard,
				IsPrefix:      cond.IsPrefix,
				IsSuffix:      cond.IsSuffix,
			})
		}
		allConditions = append(allConditions, conds)
	}
	return allConditions
}

func (c AllConditions) BkSql() string {
	var conditionsString []string
	for _, cond := range c {
		var conditionString []string
		for _, f := range cond {
			nf := f.BkSql()
			if nf == nil {
				continue
			}

			if len(nf.Value) == 1 {
				conditionString = append(conditionString, fmt.Sprintf("`%s` %s '%s'", nf.DimensionName, nf.Operator, nf.Value[0]))
			} else {
				var vals []string
				for _, v := range nf.Value {
					vals = append(vals, fmt.Sprintf("`%s` %s '%s'", nf.DimensionName, nf.Operator, v))
				}
				logical := promql.OrOperator
				// 如果是不等于，则要用and连接
				if nf.Operator == SqlNotEqual || nf.Operator == SqlNotReg {
					logical = promql.AndOperator
				}

				if len(vals) > 0 {
					if len(vals) == 1 {
						conditionString = append(conditionString, vals[0])
					} else {
						conditionString = append(conditionString, fmt.Sprintf("(%s)", strings.Join(vals, fmt.Sprintf(" %s ", logical))))
					}
				}
			}
		}

		if len(conditionString) > 0 {
			if len(conditionString) == 1 {
				conditionsString = append(conditionsString, conditionString[0])
			} else {
				conditionsString = append(conditionsString, fmt.Sprintf("(%s)", strings.Join(conditionString, fmt.Sprintf(" %s ", promql.AndOperator))))
			}
		}
	}

	return strings.Join(conditionsString, fmt.Sprintf(" %s ", promql.OrOperator))
}

// VMString 渲染 VM 的标签选择器。条件里有 VM 渲染不了的算子时返回 *UnsupportedConditionOperatorError，
// 不计数：这里对所有存储都会渲染，只有查询最终落到 VM 时才由 buildStorageQuery 返回并计数。
func (c AllConditions) VMString(vmRt, metric string, isRegexp bool) (metadata.VmCondition, int, error) {
	var (
		defaultLabels = make([]string, 0)
		and           = ", "
		or            = " or "
	)

	if vmRt != "" {
		defaultLabels = append(defaultLabels, "result_table_id"+promql.EqualOperator+vmStringLiteral(vmRt))
	}
	if metric != "" {
		operator := promql.EqualOperator
		if isRegexp {
			operator = promql.RegexpOperator
		}

		defaultLabels = append(defaultLabels, labels.MetricName+operator+vmStringLiteral(metric))
	}

	if len(c) == 0 {
		return metadata.VmCondition(strings.Join(defaultLabels, and)), len(defaultLabels), nil
	}

	num := 0
	vmLabels := make([]string, 0, len(c))

	for _, cond := range c {
		lbl := make([]string, 0, len(cond)+len(defaultLabels))
		for _, f := range cond {
			nf := f.ContainsToPromReg()
			if len(nf.Value) == 0 {
				continue
			}

			op, err := nf.ToPromOperator(ConditionStorageVM)
			if err != nil {
				return "", 0, err
			}
			lbl = append(lbl, fmt.Sprintf("%s%s%s", nf.DimensionName, op, vmStringLiteral(nf.Value[0])))
		}
		for _, dl := range defaultLabels {
			lbl = append(lbl, dl)
		}

		num += len(lbl)
		vmLabels = append(vmLabels, strings.Join(lbl, and))
	}

	return metadata.VmCondition(strings.Join(vmLabels, or)), num, nil
}

// vmStringLiteral 把值写成 MetricsQL 的双引号字符串字面量。MetricsQL 用 strconv.Unquote
// 解析双引号字面量，所以这里用它的逆 strconv.Quote：反斜杠、双引号之外，换行、回车、制表符
// 等控制字符也被转义；只转义反斜杠和双引号时，含控制字符的值会让整条查询无法解析。
func vmStringLiteral(value string) string {
	return strconv.Quote(value)
}

// Compare 比较 AllConditions 中的条件 condition
// 当存在 condition 的维度名与 key 相等，则进行比较操作, 一经出现不满足条件则直接返回 false
// 当所有的 condition 维度都不与 key 相等 也会放行
func (c AllConditions) Compare(key, value string) (bool, error) {
	// 当没有任何条件的时候则默认返回 true
	if len(c) == 0 {
		return true, nil
	}

	// 循环 or 条件，只要任意一个 and 条件满足，则可以跳出该循环，否则继续判断
	for _, cond := range c {
		// 循环 and 条件，只要任意一个不满足则跳出该循环认为不满足，所有条件验证之后，则认为满足该判断
		andCheck, err := func() (bool, error) {
			for _, field := range cond {
				// 只针对传入的维度进行判断，例如：bcs_cluster_id
				if field.DimensionName != key {
					continue
				}

				switch field.Operator {
				case ConditionEqual, ConditionContains:
					// 等号判断：当出现 value 不属于 field.Value 列表的时候可以判定为 compare 失败
					if !containElement(field.Value, value) {
						return false, nil
					}
				case ConditionNotEqual, ConditionNotContains:
					// 不等于判断：当出现 value 属于 field.Value 列表的时候可以判定为 compare 失败
					if containElement(field.Value, value) {
						return false, nil
					}
				case ConditionRegEqual:
					// 正则判断：
					for _, val := range field.Value {
						reExp, err := regexp.Compile(val)
						// 编译正则表达式失败的情况下直接返回 false 以及错误信息
						if err != nil {
							return false, err
						}
						matched := reExp.Match([]byte(value))
						// 如果出现匹配不上的情况，可以判定 compare 失败
						if !matched {
							return false, nil
						}
					}
					// 反正则判断:
				case ConditionNotRegEqual:
					for _, val := range field.Value {
						reExp, err := regexp.Compile(val)
						// 编译正则表达式失败的情况下直接返回 false 以及错误信息
						if err != nil {
							return false, err
						}
						matched := reExp.Match([]byte(value))
						// 如果出现正则匹配上的情况，视为 compare 失败
						if matched {
							return false, nil
						}
					}
				}
			}

			return true, nil
		}()
		if err != nil {
			return false, err
		}

		if andCheck {
			return true, nil
		}
	}
	return false, nil
}

// MayMatchLabel 判断已知标签值是否仍可能满足样本条件，只用于候选表剪枝，不替代样本过滤。
// 仅投影 key 维度，保留 AND/OR 结构；不含该维度的 OR 分支必须放行。
// 正则同时考虑 InfluxDB 的子串匹配和 VM 的全字符串匹配，任一后端可能匹配即保留。
func (c AllConditions) MayMatchLabel(key, value string) (bool, error) {
	if len(c) == 0 {
		return true, nil
	}
	for _, group := range c {
		possible := true
		for _, field := range group {
			if field.DimensionName != key || len(field.Value) == 0 {
				continue
			}
			switch field.Operator {
			case ConditionEqual, ConditionNotEqual, ConditionContains, ConditionNotContains,
				ConditionRegEqual, ConditionNotRegEqual:
			default:
				// 未知操作不作为排除表的依据，由原样本过滤处理。
				continue
			}
			// field 是副本，转换多值条件不会改写下游仍需使用的样本条件。
			originalOperator := field.Operator
			originalValues := field.Value
			field.ContainsToPromReg()
			op, opErr := field.ToPromOperator(ConditionStorageVM)
			if opErr != nil {
				// 上面已按白名单放行，不会走到这里；保持「未知操作不排除」
				continue
			}
			matcher, err := labels.NewMatcher(op, key, field.Value[0])
			if err != nil {
				return false, err
			}
			matched := matcher.Matches(value)
			if originalOperator == ConditionRegEqual || originalOperator == ConditionNotRegEqual {
				influxMatched := false
				for _, expression := range originalValues {
					re, err := regexp.Compile(expression)
					if err != nil {
						return false, err
					}
					influxMatched = influxMatched || re.MatchString(value)
				}
				if originalOperator == ConditionRegEqual {
					matched = matched || influxMatched
				} else {
					matched = matched || !influxMatched
				}
			}
			if !matched {
				possible = false
				break
			}
		}
		if possible {
			return true, nil
		}
	}
	return false, nil
}

// resultTableLabelValueMatchesAny 判断标签值 val 是否命中条件值列表中任一项：精确相等，或两侧均可解析为时间戳且表示同一时刻（见 function.EquivalentTimestampStrings）。
func resultTableLabelValueMatchesAny(values []string, val string) bool {
	if val == "" || len(values) == 0 {
		return false
	}
	for _, v := range values {
		if v == val || function.EquivalentTimestampStrings(v, val) {
			return true
		}
	}
	return false
}

// 同一 AND 组内，同一维度的条件必须有共同的候选值。只在本组记录淘汰项，不改写路由缓存。
func matchResultTableLabelField(field ConditionField, label routerInfluxdb.LabelValue, present bool, excluded []bool) (bool, error) {
	negative := field.Operator == ConditionNotEqual || field.Operator == ConditionNotRegEqual
	if !present || (label.Values != nil && len(label.Values) == 0) {
		return negative, nil
	}
	values := label.Values
	if values == nil {
		values = []string{label.Scalar}
	}
	// 正则合法性由 ValidateTableIDConditions 统一校验。单值命中即停止，多值复用已编译的前缀。
	var patterns []*regexp.Regexp
	anyMatch := false
	for i, value := range values {
		if excluded != nil && excluded[i] {
			continue
		}
		matched := false
		switch field.Operator {
		case ConditionEqual, ConditionNotEqual:
			matched = resultTableLabelValueMatchesAny(field.Value, value)
		case ConditionRegEqual, ConditionNotRegEqual:
			for j, pattern := range field.Value {
				var re *regexp.Regexp
				if j < len(patterns) {
					re = patterns[j]
				} else {
					var err error
					re, err = regexp.Compile(pattern)
					if err != nil {
						return false, err
					}
					if len(values) > 1 {
						patterns = append(patterns, re)
					}
				}
				if re.MatchString(value) {
					matched = true
					break
				}
			}
		default:
			return false, nil
		}
		if matched != negative {
			if excluded == nil {
				return true, nil
			}
			anyMatch = true
		} else if excluded != nil {
			excluded[i] = true
		}
	}
	return anyMatch, nil
}

// ValidateTableIDConditions 在按结果表 Labels 选表之前校验表标签条件，畸形输入具名报错（400），不再静默选错表；
// 被拒绝的查询按原因计数（unify_query_table_id_conditions_rejected_total）。互转（ToPromQL）写回条件前也调用它。
//   - 任何空组都拒绝：空组匹配所有表。只有 `[]` 表示不过滤，`[[]]` 也拒绝（它还会跳过容器默认过滤和入参完整性检查）；
//   - field_name 不能为空，值列表不能为空：ne、nreq 遇到表上没有该标签就判满足，会把结果扩成全表；eq、req 配空值会静默选不到表；
//   - 算子只认 eq、ne、req、nreq，其余一律拒绝（matchResultTableLabelField 的 default 分支会把它们静默判为不满足）；
//   - req、nreq 的每个值都先编译正则，不看表上有没有这个标签（nreq 遇到缺失标签直接判满足，非法正则不会被编译到）。
//
// 只在未指定 table_id / data_label 时校验：指定了的话条件不参与选表（DataList）。分组下标从 1 开始。
func ValidateTableIDConditions(ctx context.Context, tableID TableID, conditions AllConditions) error {
	if db, _ := tableID.Split(); db != "" {
		return nil
	}
	reason, err := checkTableIDConditions(conditions)
	if err != nil {
		metric.TableIDConditionsRejectedAdd(ctx, reason)
	}
	return err
}

func checkTableIDConditions(conditions AllConditions) (string, error) {
	for index, group := range conditions {
		number := index + 1
		if len(group) == 0 {
			return metric.TableIDConditionsEmptyGroup, fmt.Errorf(
				"%w: group %d of %d is empty and would match every result table; send [] for no filter",
				ErrInvalidTableIDConditions, number, len(conditions))
		}
		for _, field := range group {
			if field.DimensionName == "" {
				return metric.TableIDConditionsEmptyField, fmt.Errorf("%w: group %d: a condition has no field_name",
					ErrInvalidTableIDConditions, number)
			}
			switch field.Operator {
			case ConditionEqual, ConditionNotEqual, ConditionRegEqual, ConditionNotRegEqual:
			default:
				return metric.TableIDConditionsUnsupportedOp, fmt.Errorf(
					"%w: group %d: field %q op %q is not supported, use eq, ne, req or nreq",
					ErrInvalidTableIDConditions, number, field.DimensionName, field.Operator)
			}
			if len(field.Value) == 0 {
				return metric.TableIDConditionsEmptyValue, fmt.Errorf("%w: group %d: field %q op %q has no value",
					ErrInvalidTableIDConditions, number, field.DimensionName, field.Operator)
			}
			if field.Operator == ConditionRegEqual || field.Operator == ConditionNotRegEqual {
				for _, value := range field.Value {
					if _, err := regexp.Compile(value); err != nil {
						return metric.TableIDConditionsInvalidRegexp, fmt.Errorf(
							"%w: group %d: field %q op %q: invalid regexp %q: %s",
							ErrInvalidTableIDConditions, number, field.DimensionName, field.Operator, value, err)
					}
				}
			}
		}
	}
	return "", nil
}

// MatchResultTableLabels 表标签匹配：AllConditions 形态，多组 OR（任一组内全部条件满足即通过）；空或 nil 视为不过滤（返回 true）。
func (c AllConditions) MatchResultTableLabels(labels map[string]string) (bool, error) {
	return c.matchLabelGroups(func(key string) (routerInfluxdb.LabelValue, bool) {
		v, ok := labels[key]
		return routerInfluxdb.LabelValue{Scalar: v}, ok
	})
}

func (c AllConditions) matchTableLabels(labels map[string]routerInfluxdb.LabelValue) (bool, error) {
	return c.matchLabelGroups(func(key string) (routerInfluxdb.LabelValue, bool) {
		v, ok := labels[key]
		return v, ok
	})
}

func (c AllConditions) matchLabelGroups(lookup func(string) (routerInfluxdb.LabelValue, bool)) (bool, error) {
	if len(c) == 0 {
		return true, nil
	}
	for _, group := range c { //外层：OR 组
		andOk := true
		var excluded map[string][]bool
		for i, field := range group { // 内层：AND 条件
			label, present := lookup(field.DimensionName)
			// 仅同一维度还有后续条件时，才需要记录已淘汰的候选值。
			if len(label.Values) > 1 && excluded[field.DimensionName] == nil && slices.ContainsFunc(group[i+1:], func(next ConditionField) bool {
				return next.DimensionName == field.DimensionName
			}) {
				if excluded == nil {
					excluded = make(map[string][]bool)
				}
				excluded[field.DimensionName] = make([]bool, len(label.Values))
			}
			stillAnd, err := matchResultTableLabelField(field, label, present, excluded[field.DimensionName])
			if err != nil {
				return false, err
			}
			if !stillAnd {
				andOk = false
				break
			}
		}
		if andOk { // 该 OR 组通过
			return true, nil
		}
	}
	return false, nil
}

// MatchesResultTableLabels 表标签过滤：语义同 MatchResultTableLabels，仅返回是否匹配
func (c AllConditions) MatchesResultTableLabels(labels map[string]string) bool {
	ok, _ := c.MatchResultTableLabels(labels)
	return ok
}

// ToPromMatchers 将单组表标签路由条件转为 __bk_query_label_selector_* matchers，与 Conditions.ToProm 单组 AND 分支一致。
// 多组 OR 无法写入单条 PromQL，返回错误。
func (c AllConditions) ToPromMatchers(ctx context.Context, encodeFunc func(string) string) ([]*labels.Matcher, error) {
	if len(c) == 0 {
		return nil, nil
	}
	if len(c) > 1 {
		return nil, metadata.NewMessage(
			metadata.MsgQueryTs,
			"多组表标签路由条件(OR)无法转换为单条 PromQL，请使用结构化查询或拆分为多次查询",
		).Error(ctx, errors.New("table_id_conditions OR"))
	}
	group := c[0]
	if len(group) == 0 {
		return nil, nil
	}
	if encodeFunc == nil {
		encodeFunc = func(s string) string { return s }
	}
	out := make([]*labels.Matcher, 0, len(group))
	for _, f := range group {
		cf := f
		cf.Value = append([]string(nil), cf.Value...)
		cf.ContainsToPromReg()
		// ContainsToPromReg 会将多值合并为单条（如拼成正则）并写回 cf.Value，通常仅剩一项。
		// 下面取 Value[0] 表示该合并后的完整匹配串，而不是原始多值里“只取第一个”。
		if cf.Operator == ConditionContains || cf.Operator == ConditionNotContains {
			return nil, metadata.NewMessage(
				metadata.MsgQueryTs,
				"表标签路由条件无法转换为 PromQL matcher，请使用结构化查询",
			).Error(ctx, errors.New("table_id_conditions contains"))
		}
		val := ""
		if len(cf.Value) > 0 {
			val = cf.Value[0]
		}
		name := encodeFunc(QueryBkLabelSelectorPrefix + cf.DimensionName)
		op, opErr := cf.ToPromOperator(ConditionStoragePromQL)
		if opErr != nil {
			return nil, reportUnsupportedConditionOperator(ctx, opErr)
		}
		m, err := labels.NewMatcher(op, name, val)
		if err != nil {
			return nil, metadata.NewMessage(
				metadata.MsgParserPromQL,
				"创建标签匹配器失败",
			).Error(ctx, err)
		}
		out = append(out, m)
	}
	return out, nil
}

// ConvertToPromBuffer 把条件转成 InfluxQL 的 where 条件。条件里有 InfluxDB 渲染不了的算子时返回
// *UnsupportedConditionOperatorError，不计数，理由同 VMString。
func ConvertToPromBuffer(totalBuffer [][]ConditionField) ([][]promql.ConditionField, error) {
	var promBuffer [][]promql.ConditionField
	promBuffer = make([][]promql.ConditionField, 0, len(totalBuffer))
	for _, buf := range totalBuffer {
		var fieldList []promql.ConditionField
		fieldList = make([]promql.ConditionField, 0, len(buf))
		for _, item := range buf {
			// influxdb 不支持 __name__ 查询条件，先过滤掉
			if item.DimensionName == promql.MetricLabelName {
				continue
			}

			// existed、nexisted 改写成 "k"!='' 和 "k"=''：InfluxDB 把缺失的 tag 当作空值
			item.existenceToEmptyMatch()
			// in、notin 是 contains、ncontains 的别名
			item.Operator = promOperatorAlias(item.Operator)
			// contain和notcontiain，对应将operator转为eq和neq就行了,实际的信息以value为准即可
			if item.Operator == Contains {
				item.Operator = "eq"
			}
			if item.Operator == Ncontains {
				item.Operator = "ne"
			}
			op, err := item.ToPromOperator(ConditionStorageInfluxDB)
			if err != nil {
				return nil, err
			}
			fieldList = append(
				fieldList,
				promql.ConditionField{
					DimensionName: item.DimensionName, Value: item.Value, Operator: op.String(),
				},
			)
		}
		if len(fieldList) > 0 {
			promBuffer = append(promBuffer, fieldList)
		}
	}
	return promBuffer, nil
}

// GetRequiredFiled: 从conditions中过滤出bk_biz_id, bcs_cluster, project_id
// bk_biz_id : 只支持eq和contains
// bcs_cluster_id : 支持eq contains ne reg nreg ncontains (不过建议还是能用eq和contains就用这俩)
// project_id : 只支持eq和contains
// todo: 这里bcs_cluster后续考虑在unify-query做全部的方法过滤
func (c *Conditions) GetRequiredFiled() ([]int, []string, []string, error) {
	var (
		bizIDs     []int
		projectIDs []string
		clusterIDs []string
	)

	for _, field := range c.FieldList {

		// 查询参数长度为0，忽略
		if len(field.Value) == 0 {
			continue
		}
		switch field.DimensionName {
		case BizID:
			if field.Operator != ConditionEqual && field.Operator != ConditionContains {
				return bizIDs, projectIDs, clusterIDs, fmt.Errorf("unsupport operations to filter %s, "+
					"only support %s, %s", BizID, ConditionEqual, ConditionContains)
			}
			for _, idStr := range field.Value {
				id, err := strconv.Atoi(idStr)
				if err != nil {
					return bizIDs, projectIDs, clusterIDs, errors.Wrap(err, "get required field")
				}
				bizIDs = append(bizIDs, id)
			}
		case ProjectID:
			if field.Operator != ConditionEqual && field.Operator != ConditionContains {
				return bizIDs, projectIDs, clusterIDs, fmt.Errorf("unsupport operations to filter %s, "+
					"only support %s, %s", ProjectID, ConditionEqual, ConditionContains)
			}
			projectIDs = append(projectIDs, field.Value...)
		case ClusterID:
			// bcs_cluster只在unify-query计算equal和contains 其他的类型暂时直接交给底层查询自己计算
			switch field.Operator {
			case ConditionEqual, ConditionContains:
				clusterIDs = append(clusterIDs, field.Value...)
			}
		}
	}

	return bizIDs, projectIDs, clusterIDs, nil
}

// ReplaceOrAddCondition: 替换或添加条件
func ReplaceOrAddCondition(c *Conditions, dimension string, values []string) *Conditions {
	// 无效的替换或添加
	if len(values) == 0 {
		return c
	}

	var (
		hasDimension = false
		allowOpMap   = map[string]struct{}{
			ConditionContains: {},
			ConditionEqual:    {},
		}
		op string
	)

	if len(values) == 1 {
		op = ConditionEqual
	} else {
		op = ConditionContains
	}

	for i, f := range c.FieldList {

		if f.DimensionName != dimension {
			continue
		}

		if _, has := allowOpMap[f.Operator]; !has {
			continue
		}
		hasDimension = true

		c.FieldList[i].Value = values
		c.FieldList[i].Operator = op
	}

	if hasDimension {
		return c
	}

	// 如果未替换bizID，则添加bizID中的值到条件中
	c.FieldList = append(c.FieldList, ConditionField{
		DimensionName: dimension,
		Value:         values,
		Operator:      op,
	})
	if len(c.FieldList) != 1 {
		c.ConditionList = append(c.ConditionList, ConditionAnd)
	}

	return c
}
