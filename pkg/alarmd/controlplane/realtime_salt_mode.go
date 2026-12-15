// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package controlplane

import (
	"sort"
	"strings"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// The kinds of a table's salt switchover (saltswitch's), as the Leader reads them.
const (
	SaltWindowEnable  = "enable"
	SaltWindowDisable = "disable"
	SaltWindowRekey   = "rekey"
)

// RealtimeSaltWindow is one salt switchover of a table as metadata wrote it (006 design 7.2 item 3): its kind, from
// From to To in Unix seconds, To zero while it is open, and whether it was applied.
type RealtimeSaltWindow struct {
	Kind    string
	From    int64
	To      int64
	Applied bool
}

// RealtimeSaltTable is what the Leader knows of a table's salt (016 section 4): its switchovers; the partitions P the
// ready workers reading its topic list - zero where two that report differ, or none reports; since when every row of
// it they read carried a salt, zero where that is not known; whether a row they read lately carried none, Unsalted;
// and since when a soft condition of it has failed in a row (splitBySalt), zero while none does.
type RealtimeSaltTable struct {
	Windows          []RealtimeSaltWindow
	Partitions       int32
	SaltedSince      time.Time
	Unsalted         bool
	SoftFailingSince time.Time
}

// RealtimeSaltSoftHold is how long a group split by salt keeps its pieces while a soft condition of its table fails
// in a row (splitBySalt): a rolling restart's worker not yet registered or declaring salt-pieces.v1, its P not yet
// reported, its counts read afresh. Past it the group goes back by series hash.
const RealtimeSaltSoftHold = 30 * time.Minute

// RealtimeSaltInput is what a round splits realtime Query Groups by salt on (016 section 4): Known, whether the
// switchovers and the workers' readings were read at all; Acks, whether metadata waits for this Leader's confirmation
// before it turns salt off or changes its key - the confirmation key configured and the switchovers carrying __acks__ -
// without which no table enters salt mode, so the turning off stays open; Unaware, the ready workers that do not
// declare salt-pieces.v1; and Tables, by <tenant>|<table> in lower case.
type RealtimeSaltInput struct {
	Known   bool
	Acks    bool
	Unaware []string
	Tables  map[string]RealtimeSaltTable
}

// RealtimeSaltedFor is how long every row of a table must have carried a salt before its groups are split by it
// (016 section 4 item 10): its switchover's to past guarantees the writers moved; this guards a to written early,
// ten fleet readings long, far past the 61 s a writer takes.
const RealtimeSaltedFor = 10 * time.Minute

// Why a group that would be split is not split by salt this round, or a group split by salt keeps its pieces though a
// soft condition fails (splitBySalt), the closed set RealtimeSaltHeldReasons lists: unknown, the switchovers or
// readings not read; acks_off, metadata would not wait to turn salt off; version_short, a ready worker does not
// declare salt-pieces.v1; not_salted, the table's latest applied switchover is none, or turned salt off; window_open, a
// switchover of it is open or its latest applied one not yet over; partitions_unknown, the workers do not agree on its
// topic's partitions; partitions_changed, they agree on another than its pieces name; partitions_too_few, the pieces
// its readings call for are more than any count dividing its topic's partitions; unsalted, a row of it read lately
// carried no salt; salted_short, its rows not known to have carried one for RealtimeSaltedFor yet, counted from its latest applied
// switchover's end too.
const (
	SaltHeldUnknown           = "unknown"
	SaltHeldAcksOff           = "acks_off"
	SaltHeldVersionShort      = "version_short"
	SaltHeldNotSalted         = "not_salted"
	SaltHeldWindowOpen        = "window_open"
	SaltHeldPartitionsUnknown = "partitions_unknown"
	SaltHeldPartitionsChanged = "partitions_changed"
	SaltHeldPartitionsTooFew  = "partitions_too_few"
	SaltHeldUnsalted          = "unsalted"
	SaltHeldSaltedShort       = "salted_short"
)

// RealtimeSaltHeldReasons is the closed set of why a group is not split by salt.
func RealtimeSaltHeldReasons() []string {
	return []string{SaltHeldUnknown, SaltHeldAcksOff, SaltHeldVersionShort, SaltHeldNotSalted, SaltHeldWindowOpen,
		SaltHeldPartitionsUnknown, SaltHeldPartitionsChanged, SaltHeldPartitionsTooFew, SaltHeldUnsalted, SaltHeldSaltedShort}
}

// saltTableKey is a group's table as the salt input names it: <tenant>|<table>, the table in lower case.
func saltTableKey(facts execution.QueryPlanFacts) string {
	if facts.Realtime == nil {
		return ""
	}
	return facts.TenantID + "|" + strings.ToLower(facts.Realtime.ResultTableID)
}

// splitBySalt is whether a group of facts, split by salt over current partitions into published pieces - zero
// partitions where it is not - and of wanted pieces, is split by salt at now: its topic's partitions and its pieces
// where it is, with why where it keeps its pieces though a soft condition fails; zero and why not otherwise
// (RealtimeSaltHeldReasons). Only a group its readings split into more than one piece asks: a group of one piece gains
// nothing.
//
// The conditions are hard or soft (016 section 4). A hard one failing sends a group back by series hash at once:
// metadata not waiting for this Leader, a switchover open, salt turned off, its P changed, too few partitions for its
// pieces, a row read without a salt. A soft one is what a rolling restart or a new Leader fails for a while - a worker
// not yet declaring salt-pieces.v1, the P not reported, the rows not yet seen salted for long, the switchovers or the
// workers not read - and only keeps a group out: one split by salt keeps its pieces while it fails, up to
// RealtimeSaltSoftHold in a row, rather than be split anew twice a restart. It keeps the pieces it was published in,
// however many its readings call for: those are judged once the condition holds again, by the hard ones - more than
// any count dividing its partitions sends it back by series hash. A group split by salt was judged salted by a Leader
// before: one that has not seen its rows salted for long yet keeps it.
func (salt RealtimeSaltInput) splitBySalt(facts execution.QueryPlanFacts, now time.Time, current int32, published, wanted int,
) (int32, int, string) {
	table := salt.Tables[saltTableKey(facts)]
	soft := func(why string) (int32, int, string) {
		if current > 0 && (table.SoftFailingSince.IsZero() || now.Sub(table.SoftFailingSince) < RealtimeSaltSoftHold) {
			return current, published, why
		}
		return 0, 0, why
	}
	if !salt.Known {
		return soft(SaltHeldUnknown)
	}
	if !salt.Acks {
		return 0, 0, SaltHeldAcksOff
	}
	var latest *RealtimeSaltWindow
	for index := range table.Windows {
		window := &table.Windows[index]
		if window.To == 0 {
			// Any window open, whatever its kind and applied (016 section 4 item 9, 2a): a turning off or a key change
			// waits for this Leader, and the table enters no salt mode until it is over.
			return 0, 0, SaltHeldWindowOpen
		}
		if window.Applied && (latest == nil || window.From > latest.From) {
			latest = window
		}
	}
	switch {
	case latest == nil || latest.Kind == SaltWindowDisable:
		return 0, 0, SaltHeldNotSalted
	case now.Unix() <= latest.To:
		return 0, 0, SaltHeldWindowOpen
	case table.Unsalted:
		return 0, 0, SaltHeldUnsalted
	case current > 0 && table.Partitions > 0 && table.Partitions != current:
		return 0, 0, SaltHeldPartitionsChanged
	}
	partitions := table.Partitions
	if partitions <= 0 {
		partitions = current
	}
	if partitions > 0 && saltPieces(wanted, partitions) == 0 {
		return 0, 0, SaltHeldPartitionsTooFew
	}
	// Salted long enough counts from the latest applied switchover's end as well: across a rekey every row carries a
	// salt, and the backlog still holds rows of the old key for a while after its to.
	salted := table.SaltedSince
	if ended := time.Unix(latest.To, 0); !salted.IsZero() && ended.After(salted) {
		salted = ended
	}
	switch {
	case len(salt.Unaware) > 0:
		return soft(SaltHeldVersionShort)
	case table.Partitions <= 0:
		return soft(SaltHeldPartitionsUnknown)
	case current == 0 && (salted.IsZero() || now.Sub(salted) < RealtimeSaltedFor):
		return soft(SaltHeldSaltedShort)
	}
	return table.Partitions, saltPieces(wanted, table.Partitions), ""
}

// saltPieces is how many pieces a group split by salt of a topic of partitions is: the fewest that divide partitions -
// so each piece reads partitions of its own - no fewer than wanted, the pieces its readings call for, and no more than
// the salts; zero where none is, the topic's partitions too few for the group.
func saltPieces(wanted int, partitions int32) int {
	limit := min(int(partitions), execution.SaltValues)
	for count := max(wanted, 1); count <= limit; count++ {
		if int(partitions)%count == 0 {
			return count
		}
	}
	return 0
}

// RealtimeSaltAck is the Leader's confirmation for one table that it may turn salt off or change its key (006 design
// 7.2 item 3, 016 section 4 item 9): the mode the table is in - series_hash, every group of it out of salt mode -
// the from of the switchover it answers, as metadata wrote it, and when it was first given, kept as it is renewed.
type RealtimeSaltAck struct {
	Mode    string `json:"mode"`
	ForFrom int64  `json:"for_from"`
	At      int64  `json:"at"`
}

// RealtimeSaltAckModeSeriesHash is the mode an ack confirms: no group of the table split by salt.
const RealtimeSaltAckModeSeriesHash = "series_hash"

// RealtimeSaltAcks is the confirmations the Leader gives at now (016 section 4 item 9): one for each table with a
// switchover turning salt off or changing its key open, answering the latest of them, once no published group of the
// table is split by salt - salted names those tables. A table split by salt waits: the open switchover sends its
// groups back by series hash (splitBySalt), and its confirmation follows the publication that did. A table never split
// by salt, or of no group here, is confirmed at once. A confirmation answering the same from as before keeps its time.
func RealtimeSaltAcks(windows map[string][]RealtimeSaltWindow, salted map[string]bool, before map[string]RealtimeSaltAck,
	now time.Time) map[string]RealtimeSaltAck {
	acks := map[string]RealtimeSaltAck{}
	for table, list := range windows {
		var forFrom int64
		for _, window := range list {
			if window.To == 0 && (window.Kind == SaltWindowDisable || window.Kind == SaltWindowRekey) && window.From > forFrom {
				forFrom = window.From
			}
		}
		if forFrom == 0 || salted[table] {
			continue
		}
		ack := RealtimeSaltAck{Mode: RealtimeSaltAckModeSeriesHash, ForFrom: forFrom, At: now.Unix()}
		if previous, given := before[table]; given && previous.ForFrom == forFrom {
			ack.At = previous.At
		}
		acks[table] = ack
	}
	return acks
}

// RealtimeSaltMode is how a round split one realtime Query Group, by the identity it has unsplit (016 section 4): its
// table and its topic; split by salt over Partitions of the topic, zero where by series hash; into Pieces; and Reason,
// why it is not split by salt, or why it keeps its pieces split by salt though a soft condition fails
// (RealtimeSaltHeldReasons) - empty where nothing holds it. A group of one piece no condition holds is none.
type RealtimeSaltMode struct {
	QueryGroup execution.QueryGroupIdentity
	Table      string
	Cluster    string
	Topic      string
	Partitions int32
	Pieces     int
	Reason     string
}

// saltModesOf is the round's RealtimeSaltMode of each group of facts, by their identity unsplit, in order of it.
func (pieces realtimePieces) saltModesOf(facts map[execution.QueryGroupIdentity]execution.QueryPlanFacts) []RealtimeSaltMode {
	var modes []RealtimeSaltMode
	for base, group := range facts {
		count, partitions, reason := max(pieces.count[base], 1), pieces.salt[base], pieces.saltHeld[base]
		if (count <= 1 && partitions == 0 && reason == "") || group.Realtime == nil {
			continue
		}
		modes = append(modes, RealtimeSaltMode{QueryGroup: base, Table: saltTableKey(group), Cluster: group.Realtime.Cluster,
			Topic: group.Realtime.Topic, Partitions: partitions, Pieces: count, Reason: reason})
	}
	sort.Slice(modes, func(left, right int) bool { return modes[left].QueryGroup < modes[right].QueryGroup })
	return modes
}

// How a write of the Leader's confirmations went (RealtimeSaltAcksWriteResults): ok, or failed.
const (
	RealtimeSaltAcksWriteOK     = "ok"
	RealtimeSaltAcksWriteFailed = "failed"
)

// RealtimeSaltAcksWriteResults is the closed set of how a write of the Leader's confirmations went.
func RealtimeSaltAcksWriteResults() []string {
	return []string{RealtimeSaltAcksWriteOK, RealtimeSaltAcksWriteFailed}
}
