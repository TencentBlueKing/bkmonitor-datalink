// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package ftaclean

import (
	"fmt"
	"sort"
	"time"

	"github.com/jmespath/go-jmespath"
	"github.com/pkg/errors"
	"golang.org/x/time/rate"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/config"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/utils/logger"
)

const (
	// fieldIngestTime 事件数据采集时间字段
	fieldIngestTime = "bk_ingest_time"
	// fieldCleanTime 事件数据清洗时间字段
	fieldCleanTime = "bk_clean_time"
	// fieldTags 事件标签字段
	fieldTags = "tags"
	// fieldDimensions 事件维度字段
	fieldDimensions = "dimensions"
	// fieldDedupeKeys 事件去重字段
	fieldDedupeKeys = "dedupe_keys"
	// fieldDefaultEventID 默认事件ID字段
	fieldDefaultEventID = "__bk_event_id__"
	// fieldEventID 事件ID字段
	fieldEventID = "event_id"
	// fieldAlertName 告警名称字段
	fieldAlertName = "alert_name"
	// fieldDefaultPluginID 默认插件ID字段
	fieldDefaultPluginID = "bk_plugin_id"
	// fieldPluginID 插件ID字段
	fieldPluginID = "plugin_id"
	// fieldCleanConfig 清洗配置字段
	fieldCleanConfig = "clean_configs"
	// fieldDefaultNormalizations 默认清洗配置字段
	fieldDefaultNormalizations = "normalization_config"
	// fieldDefaultAlerts 默认告警配置字段
	fieldDefaultAlerts = "alert_config"
)

func extractTags(name string, exprMap map[string]*jmespath.JMESPath, data map[string]interface{}, to map[string]any, report func(string, ...interface{})) error {
	var dedupeKeys []string

	// 提取dimensions字段
	dimensions := map[string]interface{}{}
	if expr, ok := exprMap[fieldDimensions]; ok {
		value, err := expr.Search(data)
		if err != nil {
			return errors.Wrapf(err, "search dimension expr %v failed", expr)
		}

		// 将dimensions的key作为dedupe_keys
		switch t := value.(type) {
		case map[string]interface{}:
			for k, v := range t {
				// 过滤掉空key或非字符串类型的值
				if len(k) == 0 {
					continue
				}
				dedupeKeys = append(dedupeKeys, fmt.Sprintf("tags.%s", k))
				dimensions[k] = v
			}
		default:
			report("%s dimensions type %T not supported", name, value)
		}
		sort.Strings(dedupeKeys)
	}

	// 提取tags字段
	if tagExpr, ok := exprMap[fieldTags]; ok {
		tags, err := tagExpr.Search(data)
		if err != nil {
			return errors.Wrapf(err, "search tag expr %v failed", tagExpr)
		}

		// 转换为统一格式 [{"key": "a", "value": "b"}]
		var tagsList []map[string]interface{}
		switch t := tags.(type) {
		case map[string]interface{}:
			// 针对 tags 为 {"a": "b"} 格式的转换
			for key, value := range t {
				// 过滤掉空key
				if len(key) == 0 {
					continue
				}
				tagsList = append(tagsList, map[string]interface{}{"key": key, "value": value})
			}
		case []interface{}:
			// 针对 tags 为 [{"key": "a", "value": "b"}] 的转换
			for _, item := range t {
				item, _ := item.(map[string]interface{})
				if item == nil {
					continue
				}

				key := item["key"]
				value := item["value"]
				if nonemptyString(key) {
					tagsList = append(tagsList, map[string]interface{}{"key": key, "value": value})
				}
			}
		case []map[string]interface{}:
			// 针对 tags 为 [{"key": "a", "value": "b"}] 的转换
			for _, item := range t {
				key := item["key"]
				value := item["value"]
				if nonemptyString(key) {
					tagsList = append(tagsList, map[string]interface{}{"key": key, "value": value})
				}
			}
		default:
			report("%s tags type %T not supported", name, tags)
		}

		// 将dimensions补充到tags中
		if dimensions != nil {
			for key, value := range dimensions {
				tagsList = append(tagsList, map[string]interface{}{"key": key, "value": value})
			}
		}

		// 排序
		sort.Slice(tagsList, func(i, j int) bool {
			return tagsList[i]["key"].(string) < tagsList[j]["key"].(string)
		})

		// 推送数据
		to[fieldTags] = tagsList
		if len(dedupeKeys) > 0 {
			to[fieldDedupeKeys] = dedupeKeys
		}
	}
	return nil
}

func nonemptyString(v any) bool { s, ok := v.(string); return ok && s != "" }

func extractDefaultFields(to, from map[string]any) error {
	stamp, err := autoTimestamp(from[fieldIngestTime])
	if err != nil {
		return err
	}
	to[fieldIngestTime] = stamp
	plugin, ok := from[fieldDefaultPluginID]
	if !ok {
		return fmt.Errorf("missing %s", fieldDefaultPluginID)
	}
	to[fieldPluginID] = plugin
	to[fieldCleanTime] = time.Now().Unix()
	if !nonemptyString(to[fieldEventID]) {
		if !nonemptyString(from[fieldDefaultEventID]) {
			return fmt.Errorf("event_id is empty")
		}
		to[fieldEventID] = from[fieldDefaultEventID]
	}
	return nil
}

func newAlertRecord(name string, options map[string]any, rt *config.FTAResultTable) (func(map[string]any, map[string]any) error, error) {
	if options[fieldCleanConfig] == nil && options[fieldDefaultNormalizations] == nil {
		return nil, fmt.Errorf("%s missing normalization rules", name)
	}
	cleanConfig, err := NewCleanConfig(options)
	if err != nil {
		return nil, err
	}
	type fieldTransform struct {
		name  string
		apply func(any) (any, error)
	}
	fields := make([]fieldTransform, 0, len(rt.FieldList))
	for _, field := range rt.FieldList {
		if field.FieldName == fieldTags || field.FieldName == fieldDedupeKeys {
			continue
		}
		fields = append(fields, fieldTransform{field.FieldName, fieldConverter(field)})
	}

	// 同一份规则可能连续处理大量异常字段。只记录字段名与失败阶段，避免输出事件内容。
	limiter := rate.NewLimiter(rate.Every(time.Minute), 1)
	report := func(format string, args ...interface{}) {
		if limiter.Allow() {
			logger.Errorf(format, args...)
		}
	}
	return func(from, to map[string]any) (err error) {
		// 处理panic，避免不合理的配置导致程序崩溃
		defer func() {
			if recover() != nil {
				err = fmt.Errorf("%s invalid alert field", name)
				report("%s panic while extracting alert fields", name)
			}
		}()

		// 为了避免获取到外层gse补全的默认字段，因此仅获取data字段，部分内置字段后续会单独处理
		result := from["data"]
		if result == nil {
			return nil
		}

		// 将数据转换为map格式
		data, ok := result.(map[string]any)
		if !ok {
			return fmt.Errorf("unexpected data type %T", result)
		}

		// 获取匹配的配置
		alerts, exprMap, err := cleanConfig.GetMatchConfig(data)
		if err != nil {
			return errors.Errorf("%s get match config failed: %+v", name, err)
		}
		if exprMap == nil {
			return nil
		}

		// 按照配置的字段表达式，提取字段，忽略字段提取错误
		for _, spec := range fields {
			// 读取字段表达式
			expr, ok := exprMap[spec.name]
			if !ok {
				continue
			}

			// 提取字段
			field, err := expr.Search(data)
			if err != nil {
				report("%s field %s expression failed", name, spec.name)
				continue
			}

			// 字段类型转换
			field, err = spec.apply(field)
			if err != nil {
				report("%s field %s conversion failed", name, spec.name)
				continue
			}

			to[spec.name] = field
		}

		// 告警名称匹配
		alertName := to[fieldAlertName]
		if !nonemptyString(alertName) {
			alertName, err := getMatchAlertName(alerts, data)
			if err != nil {
				return errors.Errorf("%s get match alert name failed: %+v", name, err)
			}
			if alertName == "" {
				return errors.Errorf("%s alert name is empty", name)
			}
			to[fieldAlertName] = alertName
		}

		// 默认字段处理
		if err := extractDefaultFields(to, from); err != nil {
			return errors.Errorf("%s extract default fields failed: %+v", name, err)
		}

		// 提取tags字段
		if err := extractTags(name, exprMap, data, to, report); err != nil {
			return errors.Errorf("%s extract tags failed: %+v", name, err)
		}

		return nil
	}, nil
}
