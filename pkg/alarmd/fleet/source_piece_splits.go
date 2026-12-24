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
	"sort"
	"time"
)

// RealtimePieceSplitFacts is the last split of one realtime Query Group the Leader made in this process (016 B9
// section 11, 3c): the group's identity unsplit, the pieces it had and has, why (observed or n_max_zero), and when.
// A split is not joined back, so this is what says later why a group has the pieces it has; the realtime_piece_split
// line says it once, when it happens.
type RealtimePieceSplitFacts struct {
	QueryGroup string    `json:"query_group"`
	From       int       `json:"from"`
	To         int       `json:"to"`
	Reason     string    `json:"reason"`
	At         time.Time `json:"at"`
}

// MaxRealtimePieceSplits bounds the groups a Leader keeps the last split of: one each, and past this many the one split
// longest ago goes first. A deployment's split groups are its largest realtime tables; their count is far below it.
const MaxRealtimePieceSplits = 256

// RealtimePieceSplitLedger keeps each realtime Query Group's last split - a group's earlier ones are not kept, nor
// crowded out by other groups' later ones - bounded by MaxRealtimePieceSplits. It is the process's: a Leader that
// starts anew starts it empty, and the lines it wrote are where the earlier ones are. Not safe for concurrent use.
type RealtimePieceSplitLedger struct {
	byGroup map[string]RealtimePieceSplitFacts
}

// Note keeps each split as its group's last.
func (ledger *RealtimePieceSplitLedger) Note(splits []RealtimePieceSplitFacts) {
	if len(splits) == 0 {
		return
	}
	if ledger.byGroup == nil {
		ledger.byGroup = make(map[string]RealtimePieceSplitFacts, len(splits))
	}
	for _, split := range splits {
		ledger.byGroup[split.QueryGroup] = split
	}
	for len(ledger.byGroup) > MaxRealtimePieceSplits {
		oldest := ""
		for group, split := range ledger.byGroup {
			if kept, seen := ledger.byGroup[oldest]; oldest == "" || !seen || split.At.Before(kept.At) ||
				split.At.Equal(kept.At) && group < oldest {
				oldest = group
			}
		}
		delete(ledger.byGroup, oldest)
	}
}

// Facts is every group's last split, the latest first, by group between equals; nil when none was made.
func (ledger *RealtimePieceSplitLedger) Facts() []RealtimePieceSplitFacts {
	if len(ledger.byGroup) == 0 {
		return nil
	}
	facts := make([]RealtimePieceSplitFacts, 0, len(ledger.byGroup))
	for _, split := range ledger.byGroup {
		facts = append(facts, split)
	}
	sort.Slice(facts, func(left, right int) bool {
		if !facts[left].At.Equal(facts[right].At) {
			return facts[left].At.After(facts[right].At)
		}
		return facts[left].QueryGroup < facts[right].QueryGroup
	})
	return facts
}
