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

// RealtimeByQuery is realtime objects of a strategy judged on the query
// service for one reason their channel is not read: Reason in words in Word,
// how many, and since when the first of them has been. AtLeast says another of
// the strategy's objects may be judged so too, for this reason or another: its
// worker was not read, or does not name it.
type RealtimeByQuery struct {
	Reason  string    `json:"reason"`
	Word    string    `json:"word"`
	Objects int       `json:"objects"`
	AtLeast bool      `json:"at_least,omitempty"`
	Since   time.Time `json:"since"`
}

// realtimeByQueryOf groups the standing's Plans judged off their channels by
// why, each Query Group once, the longest first.
func realtimeByQueryOf(standing *StrategyStanding) (groups []RealtimeByQuery) {
	if standing == nil {
		return nil
	}
	atLeast := false
	byReason, counted := map[string]*RealtimeByQuery{}, map[string]bool{}
	for _, plan := range standing.Plans {
		off := plan.RealtimeOffChannel
		if off == nil && plan.Replica == "" || off != nil && off.Unknown {
			atLeast = true
			continue
		}
		if off == nil || counted[plan.QueryGroup] {
			continue
		}
		counted[plan.QueryGroup] = true
		since := time.Unix(off.SinceUnix, 0).UTC()
		group := byReason[off.Reason]
		if group == nil {
			group = &RealtimeByQuery{Reason: off.Reason, Word: RealtimeOffChannelWord(off.Reason), Since: since}
			byReason[off.Reason] = group
		}
		group.Objects++
		if since.Before(group.Since) {
			group.Since = since
		}
	}
	for _, group := range byReason {
		group.AtLeast = atLeast
		groups = append(groups, *group)
	}
	sort.Slice(groups, func(left, right int) bool {
		if !groups[left].Since.Equal(groups[right].Since) {
			return groups[left].Since.Before(groups[right].Since)
		}
		return groups[left].Reason < groups[right].Reason
	})
	return groups
}

// StrategyRealtimeByQuery is a strategy's realtime objects judged on the
// query service, on its board row, absent for a strategy with none: since
// when the one judged so longest has been and why, and how many they are for
// whatever reason.
type StrategyRealtimeByQuery struct {
	Since   time.Time  `json:"since"`
	Reason  string     `json:"reason"`
	Word    string     `json:"word"`
	Objects BoardCount `json:"objects"`
}

// strategyRealtimeByQueryOf is the standing's row, nil with none.
func strategyRealtimeByQueryOf(standing *StrategyStanding) *StrategyRealtimeByQuery {
	groups := realtimeByQueryOf(standing)
	if len(groups) == 0 {
		return nil
	}
	row := &StrategyRealtimeByQuery{Since: groups[0].Since, Reason: groups[0].Reason, Word: groups[0].Word,
		Objects: BoardCount{AtLeast: groups[0].AtLeast}}
	for _, group := range groups {
		row.Objects.Value += group.Objects
	}
	return row
}

// realtimeByQueryFacetOf is how many of the rows have realtime objects judged
// on the query service: nil where no worker read has a realtime input, and at
// least so many while a worker was not read, one's list was cut, or one lists
// an object no single worker owns - whose strategies' rows may say nothing.
// An object one worker has released and the next has not yet published is in
// neither's list: it is not counted until that publish.
func realtimeByQueryFacetOf(view *View, rows []BoardRow) *BoardCount {
	if view == nil || view.realtimeOffChannel == nil {
		return nil
	}
	reading := view.realtimeOffChannel
	facet := &BoardCount{AtLeast: len(reading.cut) > 0 || len(reading.unsettled) > 0 || !pauseReadingOf(view).coverage.whole()}
	for _, row := range rows {
		if row.RealtimeByQuery != nil {
			facet.Value++
		}
	}
	return facet
}

// OverviewRealtimeByQuery is the overview's runtime line of realtime objects
// judged on the query service: how many, and since when the one judged so
// longest has been. An object two workers name counts once, and AtLeast says
// a worker was not read. How many strategies is the board's realtime_by_query
// facet; the line leads there.
type OverviewRealtimeByQuery struct {
	Objects      BoardCount `json:"objects"`
	LongestSince *time.Time `json:"longest_since,omitempty"`
}

// overviewRealtimeByQueryOf counts the groups the workers judge off their
// channels, nil when no worker has a realtime input. A cut list names the
// longest, so the earliest is among those named.
func overviewRealtimeByQueryOf(view *View) *OverviewRealtimeByQuery {
	reading := view.realtimeOffChannel
	if reading == nil {
		return nil
	}
	line := &OverviewRealtimeByQuery{Objects: BoardCount{Value: len(reading.owned) + len(reading.unsettled) + reading.more,
		AtLeast: !pauseReadingOf(view).coverage.whole()}}
	for _, named := range []map[string]RealtimeOffChannel{reading.owned, reading.unsettled} {
		for _, off := range named {
			if since := time.Unix(off.SinceUnix, 0).UTC(); line.LongestSince == nil || since.Before(*line.LongestSince) {
				line.LongestSince = &since
			}
		}
	}
	return line
}

// RealtimePolled is one reason a strategy's realtime items are read polled:
// what it means to who reads the strategy, and the round's own words for this
// strategy - which Kafka cluster, which condition - where it gave any.
type RealtimePolled struct {
	Reason string `json:"reason"`
	Word   string `json:"word"`
	Detail string `json:"detail,omitempty"`
}

// realtimePolledWords says controlplane.RealtimePolledReasons, the closed set
// of why a REAL_TIME item is polled, to who reads the strategy: the reason
// alone. What to do of it, and where in alarmd, is withheldWords'.
var realtimePolledWords = map[string]string{
	"REALTIME_CHANNEL_ABSENT":           "这张结果表没有可用的实时通道",
	"REALTIME_CONDITION_UNSUPPORTED":    "过滤条件用了实时读取不支持的匹配方式",
	"REALTIME_CONDITION_INVALID":        "正则条件的值按整串匹配编译不过",
	"REALTIME_SHAPE_UNSUPPORTED":        "监控项带了函数、表达式、多个查询或聚合维度，实时读取只支持单个查询的原始点",
	"REALTIME_INTERVAL_UNSUPPORTED":     "检测周期不是 60 秒，实时读取只支持 60 秒",
	"REALTIME_ALGORITHM_UNSUPPORTED":    "用了静态阈值以外的检测算法，实时读取只支持静态阈值",
	"REALTIME_INPUT_HELD":               "alarmd 还有实例读不了实时数据，或没有就绪的实例，多见于升级或重启期间",
	"REALTIME_DECODE_FAILING":           "这张表的实时消息持续解析不出来",
	"REALTIME_FIELD_UNSUPPORTED":        "实时消息里没有这个指标字段，或者它不是每条都有的数值",
	"REALTIME_RULE_REFUSED":             "实时通道没有接这个监控项",
	"REALTIME_CHANNEL_PENDING":          "策略刚改过，实时通道还没应用这个监控项",
	"REALTIME_CHANNEL_MISSING":          "策略更新已超过 10 分钟，实时通道仍没应用这个监控项",
	"REALTIME_SPACE_ROUTE_UNREAD":       "没读到策略所在空间能看哪些数据",
	"REALTIME_SPACE_TABLE_ABSENT":       "策略所在的空间里没有这张结果表",
	"REALTIME_SPACE_FILTER_UNSUPPORTED": "空间对这张表的过滤条件在实时数据上判断不了",
	"REALTIME_SPACE_TABLES_UNDECIDED":   "监控项的表名对应多张结果表，实时数据分不出该读哪一张",
}

// realtimePolledOf is the standing's reasons its realtime items are polled
// for, each reason once with the first detail given.
func realtimePolledOf(standing *StrategyStanding) []RealtimePolled {
	if standing == nil {
		return nil
	}
	var polled []RealtimePolled
	listed := map[string]bool{}
	for _, disposition := range standing.Dispositions {
		word, known := realtimePolledWords[disposition.Reason]
		if !known || listed[disposition.Reason] {
			continue
		}
		listed[disposition.Reason] = true
		polled = append(polled, RealtimePolled{Reason: disposition.Reason, Word: word, Detail: disposition.Detail})
	}
	return polled
}
