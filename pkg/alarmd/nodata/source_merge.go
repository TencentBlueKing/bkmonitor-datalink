// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package nodata

import "github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"

// MergeSourceHeaders is the memory header a piece takes from the memories of its sources, read whole (016 B9 6.1, item
// 3): PresentAsOf the latest of theirs - an earlier one would draw the compact groups' last sight of the later source
// back and read their absence longer; TrackingExhaustedAt the latest a source was exhausted at, none where none was -
// a source exhausted and another empty from the start merge into a roster exhausted, not one that never held a group,
// which would judge the whole item absent; the value is read only where the merged roster is empty or every group of
// it left in one round, and there a time is the safe reading. The roster version is not taken: the next write derives
// it. Nor are the manual closes: they are kept by strategy, not by piece (NoDataManualCloseKey), so a piece reads the
// same ones with its own header.
func MergeSourceHeaders(sources []execution.NoDataMemorySnapshot) execution.NoDataMemorySnapshot {
	var merged execution.NoDataMemorySnapshot
	for _, source := range sources {
		merged.PresentAsOf = max(merged.PresentAsOf, source.PresentAsOf)
		merged.TrackingExhaustedAt = max(merged.TrackingExhaustedAt, source.TrackingExhaustedAt)
	}
	return merged
}

// MergeSourceGroup is the one memory of a group several sources hold (016 B9 6.1, item 3): the entry last seen latest,
// its LastSeen as its source's record reads it; of entries seen as late, the present one. A group absent in every
// source and taken over by piece 0 (judged, nil for none) takes piece 0's FirstAbsent and SuppressedAt - the
// absence's start across pieces, where a piece's own FirstAbsent only marks it listed there - and the latest LastSeen
// of either; one absent in every source and not taken over takes the absence with the latest FirstAbsent, its
// SuppressedAt with it.
func MergeSourceGroup(entries []execution.NoDataGroupMemory, judged *execution.CrossPieceJudgedGroup) execution.NoDataGroupMemory {
	var merged, latestAbsence execution.NoDataGroupMemory
	for index, entry := range entries {
		if index == 0 || entry.LastSeen > merged.LastSeen || (entry.LastSeen == merged.LastSeen && entry.FirstAbsent == 0) {
			merged = entry
		}
		if entry.FirstAbsent > latestAbsence.FirstAbsent {
			latestAbsence = entry
		}
	}
	if merged.FirstAbsent == 0 {
		return merged
	}
	// Absent in every source that saw it last.
	if judged != nil {
		merged.FirstAbsent, merged.SuppressedAt = judged.FirstAbsent, judged.SuppressedAt
		merged.LastSeen = max(merged.LastSeen, judged.LastSeen)
		return merged
	}
	merged.FirstAbsent, merged.SuppressedAt = latestAbsence.FirstAbsent, latestAbsence.SuppressedAt
	return merged
}
