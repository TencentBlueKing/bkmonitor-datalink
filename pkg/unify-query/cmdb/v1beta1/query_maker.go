// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package v1beta1

import (
	"fmt"
	"slices"
	"strings"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/cmdb"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/query/structured"
)

const ascii = 97 // a

type QueryFactory struct {
	Path []string

	Step  string
	Start string
	End   string

	Source        cmdb.Resource
	IndexMatcher  cmdb.Matcher
	ExpandMatcher cmdb.Matcher

	Target     cmdb.Resource
	ExpandShow bool

	index       int
	metricMerge string
}

func (q *QueryFactory) pathParser(p []string) (cmdb.Path, error) {
	if len(p) < 2 {
		return nil, fmt.Errorf("path format is wrong %s", p)
	}

	path := make(cmdb.Path, 0, len(p)-1)
	for i := 0; i < len(p)-1; i++ {
		v := []cmdb.Resource{cmdb.Resource(p[i]), cmdb.Resource(p[i+1])}
		path = append(path, cmdb.Relation{
			V: v,
		})
	}
	return path, nil
}

func (q *QueryFactory) matcherToConditionFields(matcher cmdb.Matcher, op string) (conditionFields []structured.ConditionField) {
	for k, v := range matcher {
		if k == "" {
			continue
		}
		conditionFields = append(conditionFields, structured.ConditionField{
			DimensionName: k,
			Value:         []string{v},
			Operator:      op,
		})
	}
	return conditionFields
}

func (q *QueryFactory) MakeQueryTs() (*structured.QueryTs, error) {
	var queryList []*structured.Query

	if len(q.Path) > 1 {
		cmdbPath, err := q.pathParser(q.Path)
		if err != nil {
			return nil, err
		}
		for _, node := range cmdbPath {
			queries, err := q.buildRelationQueries(node)
			if err != nil {
				return nil, err
			}

			queryList = append(queryList, queries...)
		}
	}

	// target_info_show is a projection switch. Targets with no Info fields
	// have nothing to expand; ignore the flag instead of failing the relation query.
	// With a relation path the Info fields come from a second query (MakeTargetInfoQueryTs)
	// joined in code: a PromQL group_left fails as soon as one target has two info series in
	// a step (a host moving rack, a renamed host), which an info-only query does not.
	if q.ExpandShow && q.metricMerge == "" {
		infoIndex := ResourcesInfo(q.Target)
		if len(infoIndex) > 0 {
			ref := string(rune(ascii + q.index))
			queries, err := q.buildInfoQuery(q.Target, q.IndexMatcher, q.ExpandMatcher)
			if err != nil {
				return nil, err
			}

			queryList = append(queryList, queries)
			q.metricMerge = fmt.Sprintf("count(%s) by (%s)", ref, strings.Join(targetInfoFields(q.Target), ","))
		}
	}

	return &structured.QueryTs{
		QueryList:    queryList,
		MetricMerge:  q.metricMerge,
		Start:        q.Start,
		End:          q.End,
		Step:         q.Step,
		NotTimeAlign: true,
	}, nil
}

// buildConditionFields 给出主键的等于条件，未给值的主键要求非空，并排除 resources 中该字段表示缺失的取值。
func (q *QueryFactory) buildConditionFields(allIndex []string, indexMatcher, expandMatcher cmdb.Matcher, resources ...cmdb.Resource) structured.Conditions {
	eqMatcher := make(cmdb.Matcher)
	neMatcher := make(cmdb.Matcher)
	for _, i := range allIndex {
		if v, ok := indexMatcher[i]; ok {
			eqMatcher[i] = v
		} else {
			neMatcher[i] = ""
		}
	}

	for k, v := range expandMatcher {
		eqMatcher[k] = v
	}

	fieldList := make([]structured.ConditionField, 0, len(eqMatcher)+len(neMatcher))
	fieldList = append(fieldList, q.matcherToConditionFields(eqMatcher, structured.ConditionEqual)...)
	for _, field := range q.matcherToConditionFields(neMatcher, structured.ConditionNotEqual) {
		for _, resource := range resources {
			for _, value := range ResourcesExcludeValues(resource, field.DimensionName) {
				if !slices.Contains(field.Value, value) {
					field.Value = append(field.Value, value)
				}
			}
		}
		fieldList = append(fieldList, field)
	}

	if len(fieldList) == 0 {
		return structured.Conditions{}
	}

	var conditionList []string
	for i := 1; i < len(fieldList); i++ {
		conditionList = append(conditionList, structured.ConditionAnd)
	}

	return structured.Conditions{
		FieldList:     fieldList,
		ConditionList: conditionList,
	}
}

// targetInfoFields 是目标资源的主键加 Info 字段，即 info 查询按它聚合的维度。
func targetInfoFields(resource cmdb.Resource) []string {
	fields := append([]string{}, ResourcesIndex(resource)...)
	return append(fields, ResourcesInfo(resource)...)
}

// MakeTargetInfoQueryTs 返回 target_info_show 在有关联路径时的第二个查询：目标资源的
// <target>_info_relation 按主键和 Info 字段计数，条件、步长与改动前 group_left 的右侧相同。
// 调用方按主键和时间戳把 Info 字段合到主查询的结果上（mergeTargetInfo）。不需要时返回 nil：
// 没开 target_info_show、目标没有 Info 字段，或者没有关联路径（那时 MakeQueryTs 本身就是 info 查询）。
func (q *QueryFactory) MakeTargetInfoQueryTs() (*structured.QueryTs, error) {
	if !q.ExpandShow || len(q.Path) < 2 || len(ResourcesInfo(q.Target)) == 0 {
		return nil, nil
	}
	info := &QueryFactory{Step: q.Step}
	ref := string(rune(ascii + info.index))
	query, err := info.buildInfoQuery(q.Target, q.IndexMatcher, q.ExpandMatcher)
	if err != nil {
		return nil, err
	}
	return &structured.QueryTs{
		QueryList:    []*structured.Query{query},
		MetricMerge:  fmt.Sprintf("count(%s) by (%s)", ref, strings.Join(targetInfoFields(q.Target), ",")),
		Start:        q.Start,
		End:          q.End,
		Step:         q.Step,
		NotTimeAlign: true,
	}, nil
}

func (q *QueryFactory) buildInfoQuery(resource cmdb.Resource, indexMatcher, expandMatcher cmdb.Matcher) (query *structured.Query, err error) {
	if resource == "" {
		return query, err
	}

	allIndex := ResourcesIndex(resource)

	field := fmt.Sprintf("%s_info_relation", resource)
	ref := string(rune(ascii + q.index))
	query = &structured.Query{
		FieldName:     field,
		ReferenceName: ref,
		Step:          q.Step,
	}
	if q.Step != "" {
		query.TimeAggregation = structured.TimeAggregation{
			Function: structured.CountOT,
			Window:   structured.Window(q.Step),
		}
	}

	query.Conditions = q.buildConditionFields(allIndex, indexMatcher, expandMatcher, resource)
	q.index++
	return query, err
}

func (q *QueryFactory) buildRelationQueries(path cmdb.Relation) (queries []*structured.Query, err error) {
	if len(path.V) != 2 {
		return queries, err
	}

	source, target := path.V[0], path.V[1]

	field := RelationMetric(source, target)

	ref := string(rune(ascii + q.index))

	query := &structured.Query{
		FieldName:     field,
		ReferenceName: ref,
		Step:          q.Step,
	}
	if q.Step != "" {
		query.TimeAggregation = structured.TimeAggregation{
			Function: structured.CountOT,
			Window:   structured.Window(q.Step),
		}
	}

	query.Conditions = q.buildConditionFields(ResourcesIndex(source, target), q.IndexMatcher, nil, source, target)
	queries = append(queries, query)
	q.index++

	targetIndex := strings.Join(ResourcesIndex(target), ",")
	sourceIndex := strings.Join(ResourcesIndex(source), ",")

	// 拼接入 info 查询扩展
	if source == q.Source && len(q.ExpandMatcher) > 0 {
		infoRef := string(rune(ascii + q.index))
		infoQuery, infoErr := q.buildInfoQuery(source, q.IndexMatcher, q.ExpandMatcher)
		if infoErr != nil {
			err = infoErr
			return queries, err
		}
		queries = append(queries, infoQuery)
		// 右侧先按主键计数：同一源在一个步长里有两条 info 序列（换机架、改名的切换时刻）时，
		// 未聚合的右侧会让 group_left 报重复；这里只取左侧标签，计数不改变结果标签。
		// 结果的值是左侧乘右侧的计数（改动前乘的是未聚合的 info 值）；读方只用标签和时间戳、不读值。
		ref = fmt.Sprintf("%s * on(%s) group_left() (count(%s) by (%s))", ref, sourceIndex, infoRef, sourceIndex)
	}

	if q.metricMerge == "" {
		q.metricMerge = fmt.Sprintf("count(%s) by (%s)", ref, targetIndex)
	} else {
		q.metricMerge = fmt.Sprintf("count(%s * on(%s) group_left() (%s)) by (%s)", ref, sourceIndex, q.metricMerge, targetIndex)
	}

	return queries, err
}
