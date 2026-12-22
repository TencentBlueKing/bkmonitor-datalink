// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package sql_expr

import (
	"context"
	encodingJson "encoding/json"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/samber/lo"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/internal/doris_parser"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/internal/lucene_parser"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/internal/set"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/metadata"
)

const (
	Doris = "doris"

	ShardKey = "__shard_key__"
	// SearchAfterTieBreaker 是 Doris 日志表的稳定行标识，用于保证 keyset pagination 不会在排序值相同时漏行。
	SearchAfterTieBreaker = "__unique_key__"

	SelectIndex = "_index"

	DefaultKey = "log"
)

// isIgnoreValueField 判断取值字段是否应被忽略：空字符串、"*"(全表)、"_index"(索引占位)
// 这些字段经 dimTransform 返回空后，在聚合逻辑中映射为 COUNT(*)
func isIgnoreValueField(s string) bool {
	return s == "" || s == SelectAll || s == SelectIndex
}

const (
	DorisTypeInt       = "INT"
	DorisTypeTinyInt   = "TINYINT"
	DorisTypeSmallInt  = "SMALLINT"
	DorisTypeLargeInt  = "LARGEINT"
	DorisTypeBigInt    = "BIGINT"
	DorisTypeFloat     = "FLOAT"
	DorisTypeDouble    = "DOUBLE"
	DorisTypeDecimal   = "DECIMAL"
	DorisTypeDecimalV3 = "DECIMALV3"

	DorisTypeDate      = "DATE"
	DorisTypeDatetime  = "DATETIME"
	DorisTypeTimestamp = "TIMESTAMP"

	DorisTypeBoolean = "BOOLEAN"

	DorisTypeString     = "STRING"
	DorisTypeText       = "TEXT"
	DorisTypeVarchar512 = "VARCHAR(512)"

	DorisTypeArrayTransform = "%s ARRAY"
	DorisTypeArray          = "ARRAY<%s>"
)

type DorisSQLExpr struct {
	RollupDimensions map[string]metadata.RollupDimension
	nativeDoris      bool
	DefaultSQLExpr

	encodeFunc func(string) string

	timeField  string
	valueField string

	ignoreFieldSet *set.Set[string]
	fieldsMap      metadata.FieldsMap
	fieldAlias     metadata.FieldAlias

	// forceEq 为 true 时，analyzed 字段不使用 MATCH_PHRASE 系列操作符，
	// 而是直接使用 = / != 进行精确匹配。适用于 TSpider 等不支持全文检索的存储。
	forceEq bool

	// disableShardKeyTimeBucket 为 true 时，分钟级时间聚合也使用 timeField。
	// TSpider 以及字段结构不完整或没有 __shard_key__ 的 Doris 表，需要走该兼容路径。
	disableShardKeyTimeBucket bool

	// disableTimeBucketCast 为 true 时，timeField 时间桶不生成 CAST(... AS INT)。
	// TSpider 的 MySQL 语法检查不兼容该 CAST 写法。
	disableTimeBucketCast bool

	// groupTimeBucketByExpr 为 true 时，使用完整时间桶表达式分组。
	// TSpider 的语义检查不会将 SELECT 别名识别为 GROUP BY 字段。
	groupTimeBucketByExpr bool

	isSetLabels bool
	lock        sync.Mutex
}

var _ SQLExpr = (*DorisSQLExpr)(nil)

func (d *DorisSQLExpr) Type() string {
	return Doris
}

func (d *DorisSQLExpr) WithInternalFields(timeField, valueField string) SQLExpr {
	d.timeField = timeField
	d.valueField = valueField
	return d
}

func (d *DorisSQLExpr) WithFieldAlias(fieldAlias metadata.FieldAlias) SQLExpr {
	d.fieldAlias = fieldAlias
	return d
}

func (d *DorisSQLExpr) WithEncode(fn func(string) string) SQLExpr {
	d.encodeFunc = fn
	return d
}

func (d *DorisSQLExpr) WithFieldsMap(fieldsMap metadata.FieldsMap) SQLExpr {
	d.fieldsMap = fieldsMap
	return d
}

// WithShardKeyTimeBucket 用显式开关控制是否启用 __shard_key__ 时间分桶。
// BKBase 返回的部分 Doris 表结构不包含 __shard_key__ 时，上层会关闭该开关。
func (d *DorisSQLExpr) WithShardKeyTimeBucket(enabled bool) SQLExpr {
	d.disableShardKeyTimeBucket = !enabled
	return d
}

func (d *DorisSQLExpr) WithKeepColumns(cols []string) SQLExpr {
	d.keepColumns = cols
	return d
}

func (d *DorisSQLExpr) FieldMap() metadata.FieldsMap {
	return d.fieldsMap
}

func (d *DorisSQLExpr) useShardKeyTimeBucket(window time.Duration) bool {
	if d.disableShardKeyTimeBucket || int64(window.Seconds())%60 != 0 {
		return false
	}

	return true
}

func (d *DorisSQLExpr) ParserQueryString(ctx context.Context, qs string) (string, error) {
	opt := lucene_parser.Option{
		FieldsMap: d.fieldsMap,
		FieldEncodeFunc: func(s string) string {
			s, _ = d.dimTransform(s)
			return s
		},
		NativeSQL: d.nativeDoris,
	}

	node := lucene_parser.ParseLuceneWithVisitor(ctx, qs, opt)
	// 先渲染再取错误：渲染时写进字面量的值不合规会记在根节点的 Error() 里
	sql := node.String()
	return sql, node.Error()
}

func (d *DorisSQLExpr) DescribeTableSQL(table string) string {
	return fmt.Sprintf("SHOW CREATE TABLE %s", table)
}

func (d *DorisSQLExpr) ParserSQLWithVisitor(ctx context.Context, q, table, where string) (sql string, err error) {
	return "", nil
}

func (d *DorisSQLExpr) ParserSQL(ctx context.Context, q string, tables []string, where string, offset, limit int, tableFieldsMap doris_parser.TableFieldsMap) (sql string, err error) {
	return d.parserSQL(ctx, q, tables, where, offset, limit, tableFieldsMap, true)
}

func (d *DorisSQLExpr) parserSQL(ctx context.Context, q string, tables []string, where string, offset, limit int, tableFieldsMap doris_parser.TableFieldsMap, rejectSelectAllUnion bool) (sql string, err error) {
	opt := &doris_parser.Option{
		DimensionTransform: d.dimTransform,
		AddIgnoreField: func(s string) {
			d.ignoreFieldSet.Add(strings.ToUpper(s))
		},
		Tables:               tables,
		Where:                where,
		TableFieldsMap:       tableFieldsMap,
		RejectSelectAllUnion: rejectSelectAllUnion,
		RejectSubquery:       d.nativeDoris,
		Offset:               offset,
		Limit:                limit,
	}

	return doris_parser.ParseDorisSQLWithVisitor(ctx, q, opt)
}

// ParserAggregatesAndOrders 解析聚合函数，生成 select 和 group by 字段
func (d *DorisSQLExpr) ParserAggregatesAndOrders(selectDistinct []string, aggregates metadata.Aggregates, orders metadata.Orders) (selectFields []string, groupByFields []string, orderByFields []string, dimensionSet *set.Set[string], timeAggregate TimeAggregate, err error) {
	// 默认需要支持
	d.ignoreFieldSet.Add([]string{
		strings.ToUpper(Value),
		strings.ToUpper(TimeStamp),
		strings.ToUpper(d.timeField),
	}...)

	// _time 替换为内置时间字段（如 dtEventTimeStamp），其余由 dimTransform 处理
	vf := d.valueField
	if vf == FieldTime && d.timeField != "" {
		vf = d.timeField
	}
	valueField, _ := d.dimTransform(vf)

	var (
		window         time.Duration
		timeZoneOffset int64
		// valueProjected 标记 SELECT 中是否真的生成了 `_value_`，避免 raw 查询跳过 NULL 投影后仍按 `_value` 排序。
		valueProjected bool
	)

	dimensionSet = set.New[string]([]string{FieldValue}...)
	stringGroupExprs := make(map[string]string)

	for _, agg := range aggregates {
		for _, dim := range agg.Dimensions {
			var (
				as          string
				newDim      string
				selectAlias string
			)

			dimensionSet.Add(dim)

			newDim, as = d.dimTransform(dim)
			if agg.MergeByTarget && d.isStringGroup(dim) {
				// ES terms 将缺失字符串放进单空格桶。必须在 GROUP BY 和 LIMIT 前合并两种值。
				alias := newDim
				if as != "" {
					alias = fmt.Sprintf("`%s`", as)
				}
				newDim = fmt.Sprintf("COALESCE(%s, ' ')", newDim)
				selectAlias = newDim + " AS " + alias
				stringGroupExprs[dim] = newDim
			} else if as != "" {
				selectAlias = fmt.Sprintf("%s AS `%s`", newDim, as)
				newDim = d.encodeFunc(dim)
			} else {
				selectAlias = newDim
			}

			selectFields = append(selectFields, selectAlias)
			groupByFields = append(groupByFields, newDim)
		}

		if valueField == "" {
			valueField = SelectAll
		}

		switch agg.Name {
		case "cardinality":
			selectFields = append(selectFields, fmt.Sprintf("COUNT(DISTINCT %s) AS `%s`", valueField, Value))
			valueProjected = true
		// date_histogram 不支持无需进行函数聚合
		case "date_histogram":
		default:
			selectFields = append(selectFields, metricValueFields(agg, valueField)...)
			valueProjected = true
		}

		if agg.Window > 0 {
			window = agg.Window
			timeZoneOffset = agg.TimeZoneOffset
		}
	}

	// 回传时间聚合信息
	timeAggregate = TimeAggregate{
		Window:       window,
		OffsetMillis: timeZoneOffset,
	}

	if window > 0 {
		fh1 := "+"
		fh2 := "-"
		if timeZoneOffset > 0 {
			fh1 = "-"
			fh2 = "+"
		} else {
			timeZoneOffset *= -1
		}

		// Doris 按分钟聚合时优先使用 __shard_key__；当上层根据字段表关闭该优化时回退到 timeField。
		var timeField string
		if d.useShardKeyTimeBucket(window) {
			windowMinutes := int(window.Minutes())
			timeField = fmt.Sprintf(`((CAST((FLOOR(%s / 1000) %s %d) / %d AS INT) * %d %s %d) * 60 * 1000)`, ShardKey, fh1, timeZoneOffset/6e4, windowMinutes, windowMinutes, fh2, timeZoneOffset/6e4)
		} else if d.disableTimeBucketCast {
			timeField = fmt.Sprintf(`(FLOOR((%s %s %d) / %d) * %d %s %d)`, d.timeField, fh1, timeZoneOffset, window.Milliseconds(), window.Milliseconds(), fh2, timeZoneOffset)
		} else {
			timeField = fmt.Sprintf(`(CAST((FLOOR(%s %s %d) / %d) AS INT) * %d %s %d)`, d.timeField, fh1, timeZoneOffset, window.Milliseconds(), window.Milliseconds(), fh2, timeZoneOffset)
		}

		if d.groupTimeBucketByExpr {
			selectFields = append(selectFields, fmt.Sprintf("MAX%s AS `%s`", timeField, TimeStamp))
			groupByFields = append(groupByFields, timeField)
		} else {
			selectFields = append(selectFields, fmt.Sprintf("%s AS `%s`", timeField, TimeStamp))
			groupByFields = append(groupByFields, TimeStamp)
		}

		// 只有时间聚合的条件下，才可以使用时间聚合排序
		dimensionSet.Add(FieldTime)
	}

	if len(selectDistinct) > 0 {
		selectFields = append(selectFields, lo.Map(selectDistinct, func(item string, index int) string {
			field, as := d.dimTransform(item)
			if as != "" {
				return fmt.Sprintf("%s AS `%s`", field, as)
			}
			return field
		})...)
	}

	if len(selectFields) == 0 {
		if len(d.keepColumns) > 0 {
			selectFields = append(selectFields, lo.Map(d.keepColumns, func(item string, index int) string {
				field, as := d.dimTransform(item)
				if as != "" {
					return fmt.Sprintf("%s AS `%s`", field, as)
				}
				return field
			})...)
		} else {
			selectFields = append(selectFields, SelectAll)
		}

		if valueField != "" && valueField != metadata.Null {
			selectFields = append(selectFields, fmt.Sprintf("%s AS `%s`", valueField, Value))
			valueProjected = true
		}
		if d.timeField != "" {
			selectFields = append(selectFields, fmt.Sprintf("`%s` AS `%s`", d.timeField, TimeStamp))
		}

	}

	orderNameSet := set.New[string]()
	for _, order := range orders {
		// 如果是聚合操作的话，只能使用维度进行排序
		if len(aggregates) > 0 {
			if !dimensionSet.Existed(order.Name) {
				continue
			}
		}

		var orderField string
		switch order.Name {
		case FieldValue:
			if !valueProjected {
				continue
			}
			orderField = Value
		case FieldTime:
			orderField = TimeStamp
		default:
			orderField = order.Name
		}

		if order.Name == FieldValue && aggregates.TargetMethod() == "avg" {
			orderField = fmt.Sprintf("AVG(%s)", valueField)
		} else if group, ok := stringGroupExprs[order.Name]; ok {
			orderField = group
		} else {
			orderField = d.orderFieldTransform(orderField)
			if orderField == "" {
				continue
			}
		}

		// 移除重复的排序字段
		if orderNameSet.Existed(orderField) {
			continue
		}
		orderNameSet.Add(orderField)

		ascName := "ASC"
		if !order.Ast {
			ascName = "DESC"
		}
		orderByFields = append(orderByFields, fmt.Sprintf("%s %s", orderField, ascName))
	}

	return selectFields, groupByFields, orderByFields, dimensionSet, timeAggregate, err
}

func (d *DorisSQLExpr) orderFieldTransform(field string) string {
	transformed, _ := d.dimTransform(field)
	if transformed != metadata.Null {
		return transformed
	}

	if field == d.timeField {
		return fmt.Sprintf("`%s`", normalizeDorisFieldName(field))
	}

	return ""
}

func (d *DorisSQLExpr) ParserRangeTime(timeField string, start, end time.Time) string {
	return fmt.Sprintf("`%s` >= %d AND `%s` <= %d", timeField, start.UnixMilli(), timeField, end.UnixMilli())
}

type searchAfterField struct {
	expr    string
	literal string
	asc     bool
	isNull  bool
}

func (d *DorisSQLExpr) ParserSearchAfter(orders metadata.Orders, values []any) (string, error) {
	if len(values) == 0 {
		return "", nil
	}

	fields, err := d.parseSearchAfterFields(orders, values)
	if err != nil {
		return "", err
	}

	conditions := make([]string, 0, len(fields))
	for idx, field := range fields {
		parts := make([]string, 0, idx+1)
		for previous := 0; previous < idx; previous++ {
			parts = append(parts, fields[previous].equalCondition())
		}

		strictCondition, compound := field.afterCondition()
		if strictCondition == "" {
			continue
		}
		if compound && len(parts) > 0 {
			strictCondition = fmt.Sprintf("(%s)", strictCondition)
		}
		parts = append(parts, strictCondition)
		conditions = append(conditions, fmt.Sprintf("(%s)", strings.Join(parts, " AND ")))
	}
	if len(conditions) == 0 {
		return "FALSE", nil
	}

	return fmt.Sprintf("(%s)", strings.Join(conditions, " OR ")), nil
}

func (f searchAfterField) equalCondition() string {
	if f.isNull {
		return fmt.Sprintf("%s IS NULL", f.expr)
	}
	return fmt.Sprintf("%s = %s", f.expr, f.literal)
}

func (f searchAfterField) afterCondition() (condition string, compound bool) {
	if f.isNull {
		if f.asc {
			return fmt.Sprintf("%s IS NOT NULL", f.expr), false
		}
		return "", false
	}

	op := ">"
	if !f.asc {
		op = "<"
		return fmt.Sprintf("%s %s %s OR %s IS NULL", f.expr, op, f.literal, f.expr), true
	}
	return fmt.Sprintf("%s %s %s", f.expr, op, f.literal), false
}

func (d *DorisSQLExpr) ParserSearchAfterFields(orders metadata.Orders) ([]string, error) {
	fields, err := d.parseSearchAfterFields(orders, nil)
	if err != nil {
		return nil, err
	}

	expressions := make([]string, 0, len(fields))
	for _, field := range fields {
		expressions = append(expressions, field.expr)
	}
	return expressions, nil
}

func (d *DorisSQLExpr) parseSearchAfterFields(orders metadata.Orders, values []any) ([]searchAfterField, error) {
	if len(orders) == 0 {
		return nil, fmt.Errorf("search_after requires order fields")
	}
	if values != nil && len(orders) != len(values) {
		return nil, fmt.Errorf("search_after values count %d does not match order fields count %d", len(values), len(orders))
	}

	fields := make([]searchAfterField, 0, len(orders))
	fieldSet := set.New[string]()

	for idx, order := range orders {
		fieldName := order.Name
		switch fieldName {
		case FieldTime:
			fieldName = d.timeField
		case FieldValue:
			fieldName = d.valueField
		}
		if fieldName == "" {
			return nil, fmt.Errorf("search_after order field %s is empty", order.Name)
		}

		originField := fieldName
		if alias, ok := d.fieldAlias[originField]; ok {
			originField = alias
		}
		fieldOption, existed := d.getField(originField)
		if !existed || fieldOption.FieldType == "" {
			return nil, fmt.Errorf("search_after order field %s does not exist", order.Name)
		}

		fieldExpr, _ := d.dimTransform(fieldName)
		if fieldExpr == "" || fieldExpr == metadata.Null {
			return nil, fmt.Errorf("search_after order field %s cannot be transformed", order.Name)
		}
		if fieldSet.Existed(fieldExpr) {
			return nil, fmt.Errorf("search_after contains duplicate order field %s", order.Name)
		}
		fieldSet.Add(fieldExpr)

		field := searchAfterField{expr: fieldExpr, asc: order.Ast}
		if values != nil {
			if values[idx] == nil {
				field.isNull = true
			} else {
				literal, err := d.searchAfterLiteral(order.Name, values[idx], fieldOption.FieldType)
				if err != nil {
					return nil, fmt.Errorf("invalid search_after value for field %s: %w", order.Name, err)
				}
				field.literal = literal
			}
		}
		fields = append(fields, field)
	}

	return fields, nil
}

func (d *DorisSQLExpr) searchAfterLiteral(field string, value any, fieldType string) (string, error) {
	if value == nil {
		return "", fmt.Errorf("null value is unsupported")
	}

	fieldType = strings.ToUpper(fieldType)
	if strings.HasPrefix(fieldType, "ARRAY<") || strings.HasSuffix(fieldType, " ARRAY") {
		return "", fmt.Errorf("array field type %s is unsupported", fieldType)
	}

	if isDorisNumericType(fieldType) {
		var number string
		switch value := value.(type) {
		case encodingJson.Number:
			number = value.String()
		case int:
			number = strconv.FormatInt(int64(value), 10)
		case int8:
			number = strconv.FormatInt(int64(value), 10)
		case int16:
			number = strconv.FormatInt(int64(value), 10)
		case int32:
			number = strconv.FormatInt(int64(value), 10)
		case int64:
			number = strconv.FormatInt(value, 10)
		case uint:
			number = strconv.FormatUint(uint64(value), 10)
		case uint8:
			number = strconv.FormatUint(uint64(value), 10)
		case uint16:
			number = strconv.FormatUint(uint64(value), 10)
		case uint32:
			number = strconv.FormatUint(uint64(value), 10)
		case uint64:
			number = strconv.FormatUint(value, 10)
		case float32:
			if math.IsNaN(float64(value)) || math.IsInf(float64(value), 0) {
				return "", fmt.Errorf("non-finite number is unsupported")
			}
			number = strconv.FormatFloat(float64(value), 'g', -1, 32)
		case float64:
			if math.IsNaN(value) || math.IsInf(value, 0) {
				return "", fmt.Errorf("non-finite number is unsupported")
			}
			number = strconv.FormatFloat(value, 'g', -1, 64)
		case string:
			number = value
		default:
			return "", fmt.Errorf("value type %T is incompatible with numeric field type %s", value, fieldType)
		}
		if !numberLiteralPattern.MatchString(number) {
			return "", fmt.Errorf("value %q is not a valid number", number)
		}
		return number, nil
	}

	if fieldType == DorisTypeBoolean {
		switch value := value.(type) {
		case bool:
			return strings.ToUpper(strconv.FormatBool(value)), nil
		case string:
			parsed, err := strconv.ParseBool(value)
			if err != nil {
				return "", fmt.Errorf("value %q is not a valid boolean", value)
			}
			return strings.ToUpper(strconv.FormatBool(parsed)), nil
		default:
			return "", fmt.Errorf("value type %T is incompatible with boolean field", value)
		}
	}

	if isDorisStringType(fieldType) || isDorisDateType(fieldType) {
		valueString, ok := value.(string)
		if !ok {
			return "", fmt.Errorf("value type %T is incompatible with field type %s", value, fieldType)
		}
		content, err := d.valueTransform(field, valueString)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("'%s'", content), nil
	}

	return "", fmt.Errorf("field type %s is unsupported", fieldType)
}

func isDorisNumericType(fieldType string) bool {
	for _, prefix := range []string{
		DorisTypeTinyInt, DorisTypeSmallInt, DorisTypeInt, DorisTypeBigInt, DorisTypeLargeInt,
		DorisTypeFloat, DorisTypeDouble, DorisTypeDecimalV3, DorisTypeDecimal,
	} {
		if fieldType == prefix || strings.HasPrefix(fieldType, prefix+"(") {
			return true
		}
	}
	return false
}

func isDorisStringType(fieldType string) bool {
	return fieldType == DorisTypeString || fieldType == DorisTypeText ||
		strings.HasPrefix(fieldType, "VARCHAR(") || strings.HasPrefix(fieldType, "CHAR(")
}

func (d *DorisSQLExpr) isStringGroup(dim string) bool {
	t := strings.ToUpper(d.getFieldType(d.physicalFieldName(dim)).FieldType)
	return t == "VARCHAR" || t == "CHAR" || isDorisStringType(t)
}

func isDorisDateType(fieldType string) bool {
	return fieldType == DorisTypeDate || fieldType == "DATEV2" ||
		fieldType == DorisTypeDatetime || fieldType == "DATETIMEV2" || fieldType == DorisTypeTimestamp ||
		strings.HasPrefix(fieldType, DorisTypeDatetime+"(") || strings.HasPrefix(fieldType, "DATETIMEV2(")
}

func (d *DorisSQLExpr) ParserAllConditions(allConditions metadata.AllConditions) (string, error) {
	return parserAllConditions(allConditions, d.buildCondition)
}

func (d *DorisSQLExpr) buildCondition(c metadata.ConditionField) (string, error) {
	if len(c.Value) == 0 && c.Operator != metadata.ConditionExisted && c.Operator != metadata.ConditionNotExisted {
		return "", nil
	}

	var (
		oldKey string
		key    string
		op     string
		val    string

		filter []string

		err error
	)

	if c.DimensionName == "*" || c.DimensionName == "" {
		c.DimensionName = DefaultKey
	}

	oldKey = c.DimensionName
	key, _ = d.dimTransform(oldKey)
	// 字段属性（分词、数组）须按 dimTransform 解析出的物理字段读取
	c.DimensionName = d.physicalFieldName(oldKey)

	// 对值进行转义处理。不要改写 c.Value，它可能与上游 Query 被多个并发路由共享。
	values := make([]string, len(c.Value))
	for i, v := range c.Value {
		if values[i], err = d.valueTransform(oldKey, v); err != nil {
			return "", err
		}
	}

	// doris 里面 array<int> 类型需要特殊处理
	checkArrayIntByOp := func(o string) (string, string, error) {
		if len(values) != 1 {
			return "", "", fmt.Errorf("operator %s only support 1 value", o)
		}
		literal, err := comparisonLiteral(oldKey, c.Value[0], d.valueTransform)
		if err != nil {
			return "", "", err
		}
		if d.isArray(c.DimensionName) {
			val = fmt.Sprintf("ARRAY_MATCH_ANY(x -> x %s %s, %s)", o, literal, key)
			key = ""
		} else {
			val = literal
		}
		return key, val, nil
	}

	// doris 里面 array<string> 类型需要特殊处理
	checkArrayStringByOp := func(op string) (string, string) {
		if d.isArray(c.DimensionName) {
			val = fmt.Sprintf("ARRAY_MATCH_ANY(x -> x %s '%s', %s)", op, strings.Join(values, "|"), key)
			key = ""
		} else {
			val = fmt.Sprintf("'%s'", strings.Join(values, "|")) // 多个值用|连接
		}
		return key, val
	}

	// 根据操作符类型生成不同的SQL表达式
	switch c.Operator {
	case metadata.ConditionExisted:
		op = "IS NOT NULL"
	case metadata.ConditionNotExisted:
		op = "IS NULL"
	// 处理等于类操作符（=, IN, LIKE）
	case metadata.ConditionEqual, metadata.ConditionExact, metadata.ConditionContains:
		if len(values) == 1 && values[0] == "" {
			op = "IS NULL"
			break
		}

		if len(values) > 1 && !c.IsWildcard && !d.isAnalyzed(c.DimensionName) && !d.isArray(c.DimensionName) && c.Operator != metadata.ConditionContains {
			op = "IN"
			val = fmt.Sprintf("('%s')", strings.Join(values, "', '"))
			break
		}

		if d.isArray(c.DimensionName) {
			for _, v := range values {
				var value string
				if c.IsWildcard {
					value = fmt.Sprintf("ARRAY_MATCH_ANY(x -> x LIKE '%s', %s)", d.likeValue(v), key)
				} else {
					value = fmt.Sprintf("ARRAY_CONTAINS(%s, '%s') == 1", key, v)
				}
				filter = append(filter, value)
			}
		} else {
			if c.IsWildcard {
				op = "LIKE"
			} else if key == metadata.Null || d.forceEq {
				op = "="
			} else if c.IsPrefix {
				op = "MATCH_PHRASE_PREFIX"
			} else if c.IsSuffix {
				op = "MATCH_PHRASE_EDGE"
			} else if c.Operator == metadata.ConditionContains && !d.isAnalyzed(c.DimensionName) {
				// 不分词字段上 MATCH_PHRASE 等同整值匹配，与 ES keyword 的 *value* 对齐为子串匹配
				op = "LIKE"
			} else if d.isAnalyzed(c.DimensionName) {
				op = "MATCH_PHRASE"
			} else {
				op = "="
			}

			for i, v := range values {
				if c.IsWildcard {
					v = d.likeValue(v)
				} else if op == "LIKE" {
					// LIKE 的转义作用在原值上，再按字面量规则转义一次
					if v, err = d.valueTransform(oldKey, substringLikeValue(c.Value[i])); err != nil {
						return "", err
					}
				} else if key == metadata.Null {
					// key 为 null 时，根据 IsPrefix/IsSuffix 转换值
					if c.IsPrefix {
						v = v + "*"
					} else if c.IsSuffix {
						v = "*" + v
					}
				}
				filter = append(filter, fmt.Sprintf("%s %s '%s'", key, op, v))
			}
		}

		key = ""
		if len(filter) == 1 {
			val = filter[0]
		} else {
			val = fmt.Sprintf("(%s)", strings.Join(filter, " OR "))
		}
	// 处理不等于类操作符（!=, NOT IN, NOT LIKE）
	case metadata.ConditionNotEqual, metadata.ConditionNotContains:
		if len(values) == 1 && values[0] == "" {
			op = "IS NOT NULL"
			break
		}

		if len(values) > 1 && !c.IsWildcard && !d.isAnalyzed(c.DimensionName) && !d.isArray(c.DimensionName) && c.Operator != metadata.ConditionNotContains {
			op = "NOT IN"
			val = fmt.Sprintf("('%s')", strings.Join(values, "', '"))
			break
		}

		if d.isArray(c.DimensionName) {
			for _, v := range values {
				var value string
				if c.IsWildcard {
					value = fmt.Sprintf("ARRAY_MATCH_ANY(x -> x NOT LIKE '%%%s%%', %s)", v, key)
				} else {
					value = fmt.Sprintf("ARRAY_CONTAINS(%s, '%s') != 1", key, v)
				}
				filter = append(filter, value)
			}
		} else {
			// key 为 null 或 forceEq 时，使用 = 或 != 代替分词操作；
			// 但 IsWildcard 优先，因为 TSpider 不支持分词但支持 LIKE。
			if c.IsWildcard {
				op = "NOT LIKE"
			} else if key == metadata.Null || d.forceEq {
				op = "!="
			} else if c.IsPrefix {
				op = "NOT MATCH_PHRASE_PREFIX"
			} else if c.IsSuffix {
				op = "NOT MATCH_PHRASE_EDGE"
			} else if c.Operator == metadata.ConditionNotContains && !d.isAnalyzed(c.DimensionName) {
				op = "NOT LIKE"
			} else if d.isAnalyzed(c.DimensionName) {
				op = "NOT MATCH_PHRASE"
			} else {
				op = "!="
			}

			for i, v := range values {
				if c.IsWildcard {
					v = d.likeValue(v)
				} else if op == "NOT LIKE" {
					// LIKE 的转义作用在原值上，再按字面量规则转义一次
					if v, err = d.valueTransform(oldKey, substringLikeValue(c.Value[i])); err != nil {
						return "", err
					}
				}
				filter = append(filter, fmt.Sprintf("%s %s '%s'", key, op, v))
			}
		}

		key = ""
		if len(filter) == 1 {
			val = filter[0]
		} else {
			val = fmt.Sprintf("(%s)", strings.Join(filter, " AND "))
		}
	// 处理正则表达式匹配
	case metadata.ConditionRegEqual:
		op = "REGEXP"
		key, val = checkArrayStringByOp(op)
	case metadata.ConditionNotRegEqual:
		op = "NOT REGEXP"
		key, val = checkArrayStringByOp(op)
	// 处理数值比较操作符（>, >=, <, <=）
	case metadata.ConditionGt:
		op = ">"
		key, val, err = checkArrayIntByOp(op)
		if err != nil {
			return "", err
		}
	case metadata.ConditionGte:
		op = ">="
		key, val, err = checkArrayIntByOp(op)
		if err != nil {
			return "", err
		}
	case metadata.ConditionLt:
		op = "<"
		key, val, err = checkArrayIntByOp(op)
		if err != nil {
			return "", err
		}
	case metadata.ConditionLte:
		op = "<="
		key, val, err = checkArrayIntByOp(op)
		if err != nil {
			return "", err
		}
	default:
		return "", fmt.Errorf("unknown operator %s", c.Operator)
	}

	if key != "" {
		condition := fmt.Sprintf("%s %s", key, op)
		if val != "" {
			condition = fmt.Sprintf("%s %s", condition, val)
		}
		return condition, nil
	}
	return val, nil
}

func (d *DorisSQLExpr) isArray(k string) bool {
	fieldType := d.getFieldType(k)
	_, ok := d.caseAs(fieldType.FieldType)
	return ok
}

func (d *DorisSQLExpr) isText(k string) bool {
	return d.getFieldType(k).FieldType == DorisTypeText
}

func (d *DorisSQLExpr) isAnalyzed(k string) bool {
	return d.getFieldType(k).IsAnalyzed
}

// 反斜杠先被 Doris 字符串字面量消费一次，再作为 LIKE 转义符，所以字面反斜杠要写 4 个
// likeMetaEscaper 是 LIKE 模式这一层的转义，字面量那一层由 valueTransform 另做
var likeMetaEscaper = strings.NewReplacer(`\`, `\\`, "%", `\%`, "_", `\_`)

var (
	numberLiteralPattern = regexp.MustCompile(`^[+-]?(?:\d+(?:\.\d*)?|\.\d+)(?:[eE][+-]?\d+)?$`)
	arrayTypePattern     = regexp.MustCompile(`ARRAY<([^>]+)>`) // 匹配 < 和 > 之间的非 > 字符
	minuteFieldPattern   = regexp.MustCompile(`MINUTE\d+`)
)

// substringLikeValue 把原值包成 LIKE 子串模式，值里的 \、% 和 _ 按字面匹配；返回的是模式本身，
// 写进 SQL 前还要经 valueTransform 转成字面量
func substringLikeValue(s string) string {
	return "%" + likeMetaEscaper.Replace(s) + "%"
}

func (d *DorisSQLExpr) likeValue(s string) string {
	if s == "" {
		return s
	}

	charChange := func(cur, last rune) rune {
		if last == '\\' {
			return cur
		}

		if cur == '*' {
			return '%'
		}

		if cur == '?' {
			return '_'
		}

		return cur
	}

	var (
		ns       []rune
		lastChar rune
	)
	for _, char := range s {
		ns = append(ns, charChange(char, lastChar))
		lastChar = char
	}

	return string(ns)
}

func (d *DorisSQLExpr) getFieldType(s string) (opt metadata.FieldOption) {
	return d.fieldsMap.Field(s)
}

func (d *DorisSQLExpr) caseAs(s string) (string, bool) {
	// 如果字段不存在则默认使用 string 类型
	if s == "" {
		return DorisTypeString, false
	}

	matches := arrayTypePattern.FindStringSubmatch(s)
	if len(matches) > 1 {
		return fmt.Sprintf("%s ARRAY", matches[1]), true
	}
	return s, false
}

func (d *DorisSQLExpr) getArrayType(s string) string {
	return fmt.Sprintf(DorisTypeArray, s)
}

func (d *DorisSQLExpr) arrayTypeTransform(s string) string {
	return fmt.Sprintf(DorisTypeArrayTransform, s)
}

func (d *DorisSQLExpr) getField(s string) (metadata.FieldOption, bool) {
	fo := d.fieldsMap.Field(s)
	if fo.Existed() {
		return fo, true
	}

	s = strings.ToUpper(s)

	// 检查是否是内置的 MINUTE 字段
	if minuteFieldPattern.MatchString(s) {
		return fo, true
	}

	// 检查是否是可以跳过的字段
	if d.ignoreFieldSet.Existed(s) {
		return fo, true
	}

	return fo, false
}

func (d *DorisSQLExpr) physicalFieldName(s string) string {
	s = normalizeDorisFieldName(s)
	if alias, ok := d.fieldAlias[s]; ok {
		return alias
	}
	return s
}

// WithNativeDoris 标记 UQ 直连 Doris：SQL 不经计算平台的查询引擎，承接 BKBase 执行前对平台虚拟时间字段的转换，
// 字符串字面量只转义、不做 CheckSQLStringValue 检查。
func (d *DorisSQLExpr) WithNativeDoris() { d.nativeDoris = true }

func (d *DorisSQLExpr) dimTransform(s string) (ns string, as string) {
	if isIgnoreValueField(s) {
		return ns, as
	}

	ns = normalizeDorisFieldName(s)
	if dim, ok := d.RollupDimensions[ns]; ok {
		field := "`" + strings.ReplaceAll(dim.Field, "`", "``") + "`"
		keys := append(append([]string{}, dim.Path...), ns)
		if dim.Type == "json" {
			path := "$"
			for _, key := range keys {
				path += "." + strconv.Quote(key)
			}
			return "JSON_UNQUOTE(JSON_EXTRACT(" + field + ", '" + escapeRollupKey(path) + "'))", ns
		}
		for _, key := range keys {
			field += "['" + escapeRollupKey(key) + "']"
		}
		return "CAST(" + field + " AS STRING)", ns
	}
	if d.nativeDoris && !d.fieldsMap.Field(ns).Existed() {
		lower := strings.ToLower(ns)
		if strings.HasPrefix(lower, "minute") {
			if n, err := strconv.ParseInt(strings.TrimPrefix(lower, "minute"), 10, 32); err == nil && n > 0 {
				return fmt.Sprintf("FROM_UNIXTIME((`dtEventTimeStamp` - (`dtEventTimeStamp` %% %d)) / 1000, '%%Y%%m%%d%%H%%i')", n*60000), ns
			}
		}
	}
	if alias, ok := d.fieldAlias[ns]; ok {
		as = ns
		ns = alias
		d.ignoreFieldSet.Add(strings.ToUpper(as))
	}

	fieldOption, existed := d.getField(ns)
	if !existed {
		if d.encodeFunc != nil {
			ns = d.encodeFunc(ns)
		}
		return metadata.Null, ns
	}

	castType, _ := d.caseAs(strings.ToUpper(fieldOption.FieldType))

	fs := strings.Split(ns, ".")
	if len(fs) == 1 {
		ns = fmt.Sprintf("`%s`", ns)

		return ns, as
	}

	// 如果是 resource 或 attributes 字段里都是用户上报的内容，采用 . 作为 key 上报，所以这里增加了特殊处理
	// 例如： events['attributes']['exception.type']
	mapFieldSet := set.New[string]([]string{"resource", "attributes"}...)

	var (
		suffixFields strings.Builder
		// 协议自定义是 map 结构
		sep string
	)
	for index, f := range fs {
		// 第一个补充开头
		if index == 0 {
			sep = `['`
		} else if index == len(fs)-1 {
			// 最后一个不需要补充
			sep = `']`
		}

		suffixFields.WriteString(f + sep)
		// 用户上报的分隔符为 .
		if mapFieldSet.Existed(f) {
			sep = "."
		} else if sep != "." {
			sep = "']['"
		}
	}

	as = s
	if d.encodeFunc != nil {
		as = d.encodeFunc(as)
	}

	ns = fmt.Sprintf(`CAST(%s AS %s)`, suffixFields.String(), castType)
	return ns, as
}

func escapeRollupKey(s string) string {
	return strings.NewReplacer("\\", "\\\\", "'", "''").Replace(s)
}

func normalizeDorisFieldName(s string) string {
	s = strings.TrimSpace(s)
	if len(s) < 2 || s[0] != '`' || s[len(s)-1] != '`' {
		return s
	}
	name := s[1 : len(s)-1]
	if strings.Contains(name, "`") {
		return s
	}
	return name
}

// valueTransform 是值在单引号字面量里的写法：Doris、TSpider 转义反斜杠（mysqlLiteralContent）。
func (d *DorisSQLExpr) valueTransform(field, s string) (string, error) {
	return mysqlLiteralContent(field, s, d.nativeDoris)
}
