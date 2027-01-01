// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package linkdoutput

import "strconv"

// ActionClosed is the action of a level written to end its alert closed
// (status_setter close; LevelAction).
const ActionClosed = "closed"

// SeverityAll is the link's reserved severity of a close at every level: the
// active alert of the fingerprint is closed whatever level it is at, and keeps
// that level (standard-event.md, "__ALL__"). Only with ActionClosed.
const SeverityAll = "__ALL__"

// StaleCloseReason is the action_reason of an alert its series' absence closed
// (016 B16): alarmd's machine-readable "alarmd: strategy N series absent",
// which the alert center words in the reader's language as the platform's
// expired alert.
func StaleCloseReason(strategyID int64) string {
	return "alarmd: strategy " + strconv.FormatInt(strategyID, 10) + " series absent"
}

// The changes an edit close names as the reason an alert of its strategy
// was orphaned (package editclose).
const (
	StrategyChangedMetric     = "metric_changed"
	StrategyChangedCondition  = "condition_changed"
	StrategyChangedDimensions = "dimensions_changed"
	StrategyChangedLevel      = "level_removed"
	StrategyChangedNoData     = "no_data_disabled"
)
