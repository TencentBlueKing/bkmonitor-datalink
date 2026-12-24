// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package metric

import (
	"context"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/config"
)

// table_id_conditions 被拒绝的原因，取值固定。
const (
	TableIDConditionsEmptyGroup    = "empty_group"
	TableIDConditionsEmptyField    = "empty_field"
	TableIDConditionsEmptyValue    = "empty_value"
	TableIDConditionsUnsupportedOp = "unsupported_op"
	TableIDConditionsInvalidRegexp = "invalid_regexp"
	// TableIDConditionsOther 是不在上述取值中的原因。
	TableIDConditionsOther = "other"
)

var tableIDConditionsRejectedTotal = promauto.NewCounterVec(
	prometheus.CounterOpts{
		Namespace: "unify_query",
		Name:      "table_id_conditions_rejected_total",
		Help:      "queries refused before table selection because their table_id_conditions are malformed",
	},
	[]string{"reason", "version", "commit_id"},
)

// TableIDConditionsRejectedAdd 记一次因 table_id_conditions 不合法、在选表之前被拒绝的查询。
// reason 只接受上面列出的取值，其余记为 other；请求里的字段名、算子和值不进标签。
func TableIDConditionsRejectedAdd(ctx context.Context, reason string) {
	switch reason {
	case TableIDConditionsEmptyGroup, TableIDConditionsEmptyField, TableIDConditionsEmptyValue,
		TableIDConditionsUnsupportedOp, TableIDConditionsInvalidRegexp:
	default:
		reason = TableIDConditionsOther
	}
	metric, _ := tableIDConditionsRejectedTotal.GetMetricWithLabelValues(reason, config.Version, config.CommitHash)
	counterAdd(ctx, metric, 1)
}
