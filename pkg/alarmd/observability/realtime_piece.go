// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package observability

// StageRealtimePieceSourceUnsettled: a piece's Plan took up its sources past
// their deadline with a group it was re-cut from not settled past the cutover:
// the group, where its Progress stood and the cutover, so a reader of the
// piece's history knows which round it may lack (016 B9 6.1).
const StageRealtimePieceSourceUnsettled = "realtime_piece_source_unsettled"

// StageRealtimePieceSourcesTruncated: a piece joined back from several sources merged more groups than its Plan's
// bound keeps, and dropped the latest-ranked past it (016 B9 6.1): how many it kept and dropped.
const StageRealtimePieceSourcesTruncated = "realtime_piece_sources_truncated"

// What a piece's Slot took up from its sources (016 B9 6.1), by what it read: its gap marker, or its no-data memory.
const (
	PieceInheritedGap    = "gap"
	PieceInheritedNoData = "no_data"
)

// PieceInheritedKinds is the closed set above.
func PieceInheritedKinds() []string { return []string{PieceInheritedGap, PieceInheritedNoData} }

// How a piece's Slot that read its sources took them up.
const (
	// PieceInheritedTaken: its sources held a hole, and the Plan stood under it.
	PieceInheritedTaken = "inherited"
	// PieceInheritedSourceEmpty: its sources held nothing to carry - no
	// marker on any level, or one cleared.
	PieceInheritedSourceEmpty = "source_empty"
	// PieceInheritedSourceUnread: a source could not be read; the Plan stood
	// under its own marker, and starts from nothing if the round writes it.
	PieceInheritedSourceUnread = "source_unread"
	// PieceInheritedSourceUnsettled: a source group had not settled past the
	// cutover when the wait for it ended, and what it held then was taken.
	PieceInheritedSourceUnsettled = "source_unsettled"
	// PieceInheritedConsumedUnread: which of the group's Plans consumed their
	// sources could not be read; the Plan stood under its own marker.
	PieceInheritedConsumedUnread = "consumed_unread"
	// PieceInheritedSourceUnreadable: a source held a no-data memory this
	// build cannot read; the Plan started from nothing at once.
	PieceInheritedSourceUnreadable = "source_unreadable"
	// PieceInheritedMerged: several sources joined back held no-data memories,
	// merged into one record the Plan stood under.
	PieceInheritedMerged = "merged"
	// PieceInheritedTruncatedOverLimit: that merge held more groups than the
	// Plan's bound keeps, and dropped the latest-ranked past it.
	PieceInheritedTruncatedOverLimit = "truncated_over_limit"
	// PieceInheritedSplitUncleared: a Plan joined back unsplit could not clear
	// what its split kept of its groups spanning pieces; its sources stay
	// unconsumed and the next round clears again.
	PieceInheritedSplitUncleared = "split_uncleared"
)

// PieceInheritedResults is the closed set above.
func PieceInheritedResults() []string {
	return []string{PieceInheritedTaken, PieceInheritedSourceEmpty, PieceInheritedSourceUnread, PieceInheritedSourceUnsettled,
		PieceInheritedConsumedUnread, PieceInheritedSourceUnreadable, PieceInheritedMerged, PieceInheritedTruncatedOverLimit,
		PieceInheritedSplitUncleared}
}

// Why a Slot read which of its group's Plans consumed their sources itself,
// its request not saying.
const (
	// PieceConsumedReadSupplement: a supplement's request.
	PieceConsumedReadSupplement = "supplement"
	// PieceConsumedReadExpiredRange: an expired range's.
	PieceConsumedReadExpiredRange = "expired_range"
	// PieceConsumedReadUnknown: any other's - a Slot navigated from its
	// Progress carries them, so a hop between dropped them.
	PieceConsumedReadUnknown = "unknown"
)

// PieceConsumedReadReasons is the closed set above.
func PieceConsumedReadReasons() []string {
	return []string{PieceConsumedReadSupplement, PieceConsumedReadExpiredRange, PieceConsumedReadUnknown}
}
