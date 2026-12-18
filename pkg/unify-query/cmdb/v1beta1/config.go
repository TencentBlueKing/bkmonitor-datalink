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
	"sort"
	"strings"
	"sync"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/cmdb"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/utils/relation"
)

var configData = buildConfigData()

func buildConfigData() *Config {
	resources := make([]ResourceConf, 0, len(relation.DefaultResourceDefinitions()))
	for _, rd := range relation.DefaultResourceDefinitions() {
		resources = append(resources, convertResourceDefinition(rd))
	}

	relations := make([]RelationConf, 0, len(relation.DefaultRelationDefinitions()))
	for _, rd := range relation.DefaultRelationDefinitions() {
		// v1beta1 没有办法点名关系，只在显式点名时使用的关系不进它的图。
		if rd.ExplicitOnly {
			continue
		}
		relations = append(relations, RelationConf{
			Resources: []cmdb.Resource{
				cmdb.Resource(rd.FromResource),
				cmdb.Resource(rd.ToResource),
			},
			RelationType:  rd.Name,
			MetricName:    relationMetricName(rd),
			Category:      string(relation.ToRelationCategory(rd.Category)),
			IsDirectional: rd.IsDirectional,
		})
	}

	return &Config{
		Resource: resources,
		Relation: relations,
	}
}

func relationMetricName(rd *relation.RelationDefinition) string {
	if rd == nil {
		return ""
	}
	if rd.Labels != nil && rd.Labels["metric_name"] != "" {
		return rd.Labels["metric_name"]
	}
	if relation.ToRelationCategory(rd.Category) == relation.RelationCategoryDynamic {
		return rd.GetRelationName()
	}
	return ""
}

// builtinExcludeValues 是内置定义里各资源字段表示缺失的取值；覆盖层字段未声明（nil）时沿用它们。
var builtinExcludeValues = func() map[string]map[string][]string {
	result := make(map[string]map[string][]string)
	for _, rd := range relation.DefaultResourceDefinitions() {
		for _, f := range rd.Fields {
			if len(f.ExcludeValues) == 0 {
				continue
			}
			if result[rd.Name] == nil {
				result[rd.Name] = make(map[string][]string)
			}
			result[rd.Name][f.Name] = f.ExcludeValues
		}
	}
	return result
}()

var resourceConfig = make(map[cmdb.Resource]ResourceConf)

// relationMetricConfig 是显式声明了指标名的静态关系（按两端资源字母序的二元组），例如由
// kube_pod_info 承载的 pod_with_pod_owner；其余静态关系仍按两端资源名生成指标名。
var relationMetricConfig = make(map[[2]cmdb.Resource]string)
var resourceConfigMu sync.RWMutex

// updateResourceConfig 更新资源配置映射
func updateResourceConfig(cfg *Config) {
	if cfg == nil || len(cfg.Resource) == 0 {
		cfg = configData
	}
	resourceConfigMu.Lock()
	defer resourceConfigMu.Unlock()
	newConfig := make(map[cmdb.Resource]ResourceConf, len(cfg.Resource))
	for _, c := range cfg.Resource {
		newConfig[c.Name] = c
	}
	resourceConfig = newConfig
	relationMetricConfig = staticRelationMetrics(cfg.Relation)
}

// staticRelationMetrics 收集显式指标名的静态关系；同一对资源有不同的显式指标名时不取任何一个，
// 回到按资源名生成的默认指标名。
func staticRelationMetrics(relations []RelationConf) map[[2]cmdb.Resource]string {
	result := make(map[[2]cmdb.Resource]string)
	conflicted := make(map[[2]cmdb.Resource]bool)
	for _, r := range relations {
		if len(r.Resources) != 2 || r.MetricName == "" || r.Category == string(relation.RelationCategoryDynamic) {
			continue
		}
		key := relationPairKey(r.Resources[0], r.Resources[1])
		if existing, ok := result[key]; ok && existing != r.MetricName {
			conflicted[key] = true
		}
		result[key] = r.MetricName
	}
	for key := range conflicted {
		delete(result, key)
	}
	return result
}

func relationPairKey(a, b cmdb.Resource) [2]cmdb.Resource {
	if b < a {
		a, b = b, a
	}
	return [2]cmdb.Resource{a, b}
}

// RelationMetric 返回两端资源之间静态关系的指标名：显式声明的指标名，否则按资源名字母序生成
// <a>_with_<b>_relation。
func RelationMetric(source, target cmdb.Resource) string {
	resourceConfigMu.RLock()
	metric := relationMetricConfig[relationPairKey(source, target)]
	resourceConfigMu.RUnlock()
	if metric != "" {
		return metric
	}
	resources := []string{string(source), string(target)}
	sort.Strings(resources)
	return fmt.Sprintf("%s_relation", strings.Join(resources, "_with_"))
}

// ResourcesExcludeValues 返回资源主键字段表示缺失的取值。
func ResourcesExcludeValues(resource cmdb.Resource, field string) []string {
	resourceConfigMu.RLock()
	defer resourceConfigMu.RUnlock()
	return resourceConfig[resource].Exclude[field]
}

func ResourcesIndex(resources ...cmdb.Resource) cmdb.Index {
	resourceConfigMu.RLock()
	defer resourceConfigMu.RUnlock()
	var index cmdb.Index
	for _, r := range resources {
		index = append(index, resourceConfig[r].Index...)
	}
	return index
}

func ResourcesInfo(resources ...cmdb.Resource) cmdb.Index {
	resourceConfigMu.RLock()
	defer resourceConfigMu.RUnlock()
	var index []string
	for _, r := range resources {
		index = append(index, resourceConfig[r].Info...)
	}
	return index
}

func AllResources() map[cmdb.Resource]ResourceConf {
	resourceConfigMu.RLock()
	defer resourceConfigMu.RUnlock()
	result := make(map[cmdb.Resource]ResourceConf, len(resourceConfig))
	for k, v := range resourceConfig {
		result[k] = v
	}
	return result
}
