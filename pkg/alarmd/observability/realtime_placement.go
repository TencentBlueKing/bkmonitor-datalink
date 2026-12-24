// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package observability

// StageRealtimePlacementRead is a Leader round that could not read which Query Groups of the publication carry a
// realtime part: it places them by the set it read last, and a round with none yet places them anywhere, where a
// worker that does not read realtime input refuses them by name (016 B7).
const StageRealtimePlacementRead = "realtime_placement_read"

// ReasonRealtimePlacementUnread is that round's reason; the error says what could not be read.
const ReasonRealtimePlacementUnread ReasonCode = "realtime_placement_unread"

// RealtimePlacementReasons is the closed list of the reasons a realtime placement line names.
var RealtimePlacementReasons = []ReasonCode{ReasonRealtimePlacementUnread}

// StageRealtimeRouteBaseline is a Control Leader term's first publication: the REAL_TIME items it reads in process
// and polled, which the term's switches (alarmd_realtime_route_switches_total) are counted against from then on and
// which it counts none of itself (016 B7).
const StageRealtimeRouteBaseline = "realtime_route_baseline"

// StageRealtimePieceSplit is a Control Leader's publication that split a realtime Query Group into more pieces (016
// B9 section 11, 3c), one line a group: a split is not joined back, so the line is what says, later, why a group has
// the pieces it has (alarmd_realtime_piece_splits_total counts them by reason).
const StageRealtimePieceSplit = "realtime_piece_split"

// RealtimePieceSplitFacts is one split: the Query Group's identity unsplit, the pieces it had and has, and why
// (controlplane.RealtimePieceSplitReasons).
type RealtimePieceSplitFacts struct {
	QueryGroup string
	From, To   int
	Reason     string
}

// RealtimeRouteFacts is a publication's REAL_TIME items by the way each is read.
type RealtimeRouteFacts struct {
	Realtime int
	Polled   int
}
