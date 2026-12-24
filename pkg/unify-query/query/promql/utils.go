// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package promql

import (
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/influxdata/influxql"
	"github.com/prometheus/prometheus/model/labels"
)

const (
	MIN   = "min"
	MAX   = "max"
	SUM   = "sum"
	COUNT = "count"
	LAST  = "last"
	MEAN  = "mean"
	AVG   = "avg"

	MinOT   = "min_over_time"
	MaxOT   = "max_over_time"
	SumOT   = "sum_over_time"
	CountOT = "count_over_time"
	LastOT  = "last_over_time"
	AvgOT   = "avg_over_time"
)

const (
	StaticMetricName  = "metric_name"
	StaticMetricValue = "metric_value"

	StaticField = "value"

	// 结果集列名常量
	ResultColumnTime  = "_time"
	ResultColumnValue = "_value"
)

// promql内置的几种运算对应的字符串
var PromqlOperatorMapping = map[labels.MatchType]string{
	labels.MatchEqual:     "=",
	labels.MatchNotEqual:  "!=",
	labels.MatchRegexp:    "=~",
	labels.MatchNotRegexp: "!~",
}

// 操作符号映射
type Operator string

const (
	EqualOperator      string = "="
	NEqualOperator     string = "!="
	UpperOperator      string = ">"
	UpperEqualOperator string = ">="
	LowerOperator      string = "<"
	LowerEqualOperator string = "<="
	RegexpOperator     string = "=~"
	NRegexpOperator    string = "!~"
)

// where类型说明，决定了where语句的渲染格式
type ValueType int

const (
	StringType ValueType = 0
	NumType    ValueType = 1
	RegexpType ValueType = 2
	TextType   ValueType = 3
)

const (
	AndOperator string = "and"
	OrOperator  string = "or"
)

// QueryTime
type QueryTime struct {
	Start int64
	End   int64
}

// WhereList
type WhereList struct {
	whereList   []*Where
	logicalList []string
}

// NewWhereList
func NewWhereList() *WhereList {
	return &WhereList{
		whereList:   make([]*Where, 0),
		logicalList: make([]string, 0),
	}
}

// Append
func (l *WhereList) Append(logicalOperator string, where *Where) {
	l.logicalList = append(l.logicalList, logicalOperator)
	l.whereList = append(l.whereList, where)
}

// String
func (l *WhereList) String() string {
	b := new(strings.Builder)
	for index, where := range l.whereList {
		if index != 0 {
			b.WriteString(" " + l.logicalList[index-1] + " ")
		}
		b.WriteString(where.String())
	}
	return b.String()
}

// Check 判断条件里是包含tag的值，例如：tagName: bk_biz_id，tagValue：[1, 2]，bk_biz_id = 1 和 bk_biz_id = 2 都符合
func (l *WhereList) Check(tagName string, tagValue []string) bool {
	tagMap := make(map[string]any)
	for _, v := range tagValue {
		tagMap[v] = nil
	}
	for _, w := range l.whereList {
		if w.Name == tagName && w.ValueType == StringType && w.Operator == EqualOperator {
			if _, ok := tagMap[w.Value]; ok {
				return true
			}
		}
	}
	return false
}

// Where
type Where struct {
	Name      string
	Value     string
	Operator  string
	ValueType ValueType
}

// String
func (w *Where) String() string {
	switch w.ValueType {
	case NumType:
		return fmt.Sprintf("%s %s %s", influxql.QuoteIdent(w.Name), w.Operator, w.Value)
	case RegexpType:
		// influxdb 中以 "/" 为分隔符，所以这里将正则中的 "/" 做个简单的转义 "\/"
		return fmt.Sprintf("%s %s /%s/", influxql.QuoteIdent(w.Name), w.Operator, strings.ReplaceAll(w.Value, "/", "\\/"))
	case TextType:
		// 直接将长文本追加，作为一种特殊处理逻辑，influxQL 需要转义反斜杠
		return w.Value
	default:
		// 默认为字符串类型
		return fmt.Sprintf("%s %s '%s'", influxql.QuoteIdent(w.Name), w.Operator, w.Value)
	}
}

// NewWhere
func NewWhere(name string, value string, operator string, valueType ValueType) *Where {
	return &Where{
		Name:      name,
		Value:     value,
		Operator:  operator,
		ValueType: valueType,
	}
}

// NewTextWhere
func NewTextWhere(value string) *Where {
	return &Where{
		Name:      "",
		Value:     value,
		Operator:  "",
		ValueType: TextType,
	}
}

// SegmentedOpt
type SegmentedOpt struct {
	Enable      bool
	MinInterval string
	MaxRoutines int

	Start    int64
	End      int64
	Interval int64
}

// GetSegmented : 分段查询，通过时间拆分多段，使用并发提高查询速度
func GetSegmented(opt SegmentedOpt) []QueryTime {
	var (
		queryTimes       []QueryTime
		defaultQueryTime = []QueryTime{
			{
				Start: opt.Start,
				End:   opt.End,
			},
		}
	)

	if !opt.Enable {
		return defaultQueryTime
	}

	minInterval, err := time.ParseDuration(opt.MinInterval)
	if err != nil {
		return defaultQueryTime
	}
	interval := opt.Interval
	if interval < minInterval.Milliseconds() {
		interval = minInterval.Milliseconds()
	}
	left := opt.End - opt.Start
	add := 1
	routinesNum := int(math.Floor(float64(left) / float64(interval)))
	if routinesNum > opt.MaxRoutines {
		add = int(math.Ceil(float64(routinesNum) / float64(opt.MaxRoutines)))
	}
	if routinesNum < 1 {
		return defaultQueryTime
	}

	var timeList []int64
	for j := 0; j < routinesNum; j += add {
		t := opt.Start + int64(j)*interval
		timeList = append(timeList, t)
	}
	timeList = append(timeList, opt.End)
	for j := 0; j < len(timeList)-1; j++ {
		queryTimes = append(queryTimes, QueryTime{
			Start: timeList[j],
			End:   timeList[j+1],
		})
	}
	return queryTimes
}

// makeExpression 将单个 ConditionField 渲染为 InfluxQL 条件表达式。
// 保持原有左嵌套括号语义（((a or b) or c)），使用 strings.Builder 将拼接复杂度从 O(N^2) 降至 O(N)。
func makeExpression(condition ConditionField) string {
	n := len(condition.Value)
	if n == 0 {
		return ""
	}
	quotedDim := influxql.QuoteIdent(condition.DimensionName)
	isRegexp := condition.Operator == NRegexpOperator || condition.Operator == RegexpOperator

	writeItem := func(b *strings.Builder, value string) {
		b.WriteString(quotedDim)
		b.WriteString(condition.Operator)
		if isRegexp {
			// influxdb 中以 "/" 为分隔符，所以这里将正则中的 "/" 做个简单的转义 "\/"
			b.WriteByte('/')
			b.WriteString(strings.ReplaceAll(value, "/", "\\/"))
			b.WriteByte('/')
		} else {
			b.WriteByte('\'')
			b.WriteString(value)
			b.WriteByte('\'')
		}
	}

	if n == 1 {
		var b strings.Builder
		writeItem(&b, condition.Value[0])
		return b.String()
	}

	// value多值的情况，目前只限于==和!=的场景
	logical := OrOperator
	// 如果是不等于，则要用and连接
	if condition.Operator == NEqualOperator || condition.Operator == NRegexpOperator {
		logical = AndOperator
	}

	var b strings.Builder
	// 预估容量，避免高频扩容
	b.Grow(n * (len(quotedDim) + len(condition.Operator) + len(logical) + 16))
	for i := 0; i < n-1; i++ {
		b.WriteByte('(')
	}
	writeItem(&b, condition.Value[0])
	for i := 1; i < n; i++ {
		b.WriteByte(' ')
		b.WriteString(logical)
		b.WriteByte(' ')
		writeItem(&b, condition.Value[i])
		b.WriteByte(')')
	}
	return b.String()
}

// MakeAndConditions: 传入多个条件，拼接为对应的表达式（保持右嵌套语义并避免递归 O(N^2) 拷贝）
func MakeAndConditions(row []ConditionField) string {
	n := len(row)
	if n == 0 {
		return ""
	}
	if n == 1 {
		return makeExpression(row[0])
	}

	var b strings.Builder
	for i := 0; i < n-1; i++ {
		b.WriteByte('(')
		b.WriteString(makeExpression(row[i]))
		b.WriteString(" and ")
	}
	b.WriteString(makeExpression(row[n-1]))
	for i := 0; i < n-1; i++ {
		b.WriteByte(')')
	}
	return b.String()
}

// MakeOrExpression: 传入多组条件，拼接为 or 表达式（保持右嵌套语义并避免递归 O(N^2) 拷贝）
func MakeOrExpression(row [][]ConditionField) string {
	n := len(row)
	if n == 0 {
		return ""
	}
	if n == 1 {
		return MakeAndConditions(row[0])
	}

	var b strings.Builder
	for i := 0; i < n-1; i++ {
		b.WriteByte('(')
		b.WriteString(MakeAndConditions(row[i]))
		b.WriteString(" or ")
	}
	b.WriteString(MakeAndConditions(row[n-1]))
	for i := 0; i < n-1; i++ {
		b.WriteByte(')')
	}
	return b.String()
}
