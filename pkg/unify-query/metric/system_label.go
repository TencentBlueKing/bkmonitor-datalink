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

// What the query path did about the system label, once per request and action. The values are fixed.
const (
	// SystemLabelWithoutAdded: a without grouping got the system label.
	SystemLabelWithoutAdded = "without_added"
	// SystemLabelIgnoringAdded: a vector matching got the system label as an ignored label.
	SystemLabelIgnoringAdded = "ignoring_added"
	// SystemLabelStripped: result series lost the system label.
	SystemLabelStripped = "stripped"
	// SystemLabelMerged: result series with the same labels after stripping were merged into one.
	SystemLabelMerged = "merged"
	// SystemLabelExplicit: the expression uses the system label itself and was left as written.
	SystemLabelExplicit = "explicit"
	// SystemLabelOther is an action outside the values above.
	SystemLabelOther = "other"
)

var systemLabelTotal = promauto.NewCounterVec(
	prometheus.CounterOpts{
		Namespace: "unify_query",
		Name:      "system_label_total",
		Help:      "requests whose expression or result the query path adjusted for the system label, by action",
	},
	[]string{"action", "version", "commit_id"},
)

// SystemLabelAdd counts one request for an action; actions outside the fixed values count as other.
func SystemLabelAdd(ctx context.Context, action string) {
	switch action {
	case SystemLabelWithoutAdded, SystemLabelIgnoringAdded, SystemLabelStripped, SystemLabelMerged, SystemLabelExplicit:
	default:
		action = SystemLabelOther
	}
	metric, _ := systemLabelTotal.GetMetricWithLabelValues(action, config.Version, config.CommitHash)
	counterAdd(ctx, metric, 1)
}
