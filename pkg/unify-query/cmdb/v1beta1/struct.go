// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package v1beta1

import "github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/cmdb"

type ResourceConf struct {
	Name  cmdb.Resource `json:"name"`
	Index cmdb.Index    `json:"index"`
	Info  cmdb.Index    `json:"info"`
	// Exclude 是主键字段表示缺失的取值（relation.FieldDefinition.ExcludeValues），关系查询排除它们。
	Exclude map[string][]string `json:"exclude,omitempty"`
	// SkipSourceInference 的资源不参与按查询条件判断源资源（relation.ResourceDefinition.SkipSourceInference），
	// 调用方须显式给出。
	SkipSourceInference bool `json:"skip_source_inference,omitempty"`
}

type RelationConf struct {
	Resources     []cmdb.Resource `json:"resources"`
	RelationType  string          `json:"relation_type,omitempty"`
	MetricName    string          `json:"metric_name,omitempty"`
	Category      string          `json:"category,omitempty"`
	IsDirectional bool            `json:"is_directional,omitempty"`
}

type Config struct {
	Resource []ResourceConf `json:"resource"`
	Relation []RelationConf `json:"relation"`
}
