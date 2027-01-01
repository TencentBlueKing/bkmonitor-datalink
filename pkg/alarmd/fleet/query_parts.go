// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package fleet

import (
	"fmt"
	"time"
)

// QueryPartsFacts is how the query of a row's object is read in parts, the
// storage having refused it whole for its samples, or not answered it in two
// rounds in a row: how many it is read in now, and how the last round's read
// went - when it ended and how long it took, absent before one, the part not
// answered, and whether that one is refused with the query cut as small as it
// gets.
type QueryPartsFacts struct {
	Of          int        `json:"of"`
	ReadAt      *time.Time `json:"read_at,omitempty"`
	TookSeconds float64    `json:"took_seconds,omitempty"`
	NotRead     string     `json:"not_read,omitempty"`
	AtMost      bool       `json:"at_most,omitempty"`
}

// AttachQueryParts puts facts, by query group, on the rows of the objects
// whose query is read in parts.
func AttachQueryParts(rows []Anomaly, facts map[string]QueryPartsFacts) {
	for index := range rows {
		if of, read := facts[rows[index].QueryGroup]; read {
			rows[index].QueryParts = &of
		}
	}
}

// queryPartsWords is what the sentence of a query refused or not answered adds
// when it is one read in parts. A last read answered whole was not that.
func queryPartsWords(facts *QueryPartsFacts) string {
	switch {
	case facts == nil || facts.ReadAt != nil && facts.NotRead == "":
		return ""
	case facts.AtMost:
		return fmt.Sprintf("。alarmd 已把这条取前 N 的查询拆成 %d 份读，其中一份（%s）仍然超过上限，不能再拆，没有在检测", facts.Of, facts.NotRead)
	case facts.ReadAt != nil:
		return fmt.Sprintf("。alarmd 已把这条取前 N 的查询拆成 %d 份读，上一轮有一份（%s）没读到，下一轮接着读", facts.Of, facts.NotRead)
	default:
		return fmt.Sprintf("。这条是取前 N 的查询，先不用改策略：alarmd 从下一轮起把它拆成 %d 份读，读到就自动恢复检测", facts.Of)
	}
}
