// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package controlplane_test

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/controlplane"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// saltRound is the moment the salt cells judge at.
var saltRound = time.Unix(1_800_000_000, 0)

// saltedTable is a table its switchover enabled salt on an hour before the round, its topic of partitions, every row
// of it salted for eleven minutes.
func saltedTable(partitions int32) controlplane.RealtimeSaltTable {
	return controlplane.RealtimeSaltTable{
		Windows: []controlplane.RealtimeSaltWindow{{Kind: controlplane.SaltWindowEnable, From: saltRound.Unix() - 3700,
			To: saltRound.Unix() - 3600, Applied: true}},
		Partitions: partitions, SaltedSince: saltRound.Add(-11 * time.Minute)}
}

// saltPiecesOf is the dimension, count and topic partitions every realtime group of catalog shares, failing the case
// where they differ.
func saltPiecesOf(t *testing.T, catalog controlplane.Catalog) (string, int, int32, int) {
	t.Helper()
	groups := realtimeGroupsOf(catalog)
	dimension, count, partitions := "", 1, int32(0)
	for index, group := range groups {
		shard, facts := execution.ShardOf(group.QueryPlan.Shard), group.QueryPlan.Realtime
		if index > 0 && (shard.Dimension != dimension || shard.Count != count || facts.Partitions != partitions) {
			t.Fatalf("pieces differ: %+v / %d against %s %d / %d", shard, facts.Partitions, dimension, count, partitions)
		}
		dimension, count, partitions = shard.Dimension, max(shard.Count, 1), facts.Partitions
	}
	return dimension, count, partitions, len(groups)
}

// A group its readings split into more than one piece is split by salt where its table's salt allows (016 section 4):
// its latest applied switchover turned salt on and is over, none is open, metadata waits for the Leader's confirmation,
// every ready worker declares salt-pieces.v1, the workers agree on the topic's partitions, and every row read of it
// carried a salt for ten minutes. Its pieces are then the fewest dividing the partitions no fewer than the readings
// call for, each naming the partitions; the group unsplit keeps its identity. Short of any of these it is split by
// series hash as before. A group split by salt goes back by series hash, into a power of two no fewer than its
// pieces, at once where a hard condition fails - metadata not waiting, a switchover open, salt turned off, its
// partitions changed, a row read without a salt - and where a soft one fails only once it has for the soft hold in a
// row: a worker not declaring salt-pieces.v1, the partitions not agreed, the switchovers not read. Its rows not seen
// salted for long - a new Leader's - keep a group out, never send one back. Too few partitions for the pieces called
// for keep it by series hash, never in fewer pieces than it needs.
func TestASplitGroupIsSplitBySaltWhereItsTableAllows(t *testing.T) {
	first := defaultRealtimeStrategy(1001)
	sources := []controlplane.SourceStrategy{first.source()}
	input := routed(controlplane.RealtimeInput{Admission: admitted(), Channels: appliedChannel(first.ref()), Pieces: everyWorkerSplits,
		Now: saltRound})
	unsplit := buildRealtimeOver(t, input, nil, sources...)
	group := realtimeGroupsOf(unsplit)[0]
	table := group.QueryPlan.TenantID + "|" + strings.ToLower(group.QueryPlan.Realtime.ResultTableID)
	input.SeriesPlans = map[execution.QueryGroupIdentity]controlplane.SeriesPlanReading{group.Identity: {Observed: 300_000, Bound: 100_000}}
	allows := func() controlplane.RealtimeSaltInput {
		return controlplane.RealtimeSaltInput{Known: true, Acks: true,
			Tables: map[string]controlplane.RealtimeSaltTable{table: saltedTable(6)}}
	}

	input.Salt = allows()
	salted := buildRealtimeOver(t, input, publishedAs(unsplit), sources...)
	if dimension, count, partitions, groups := saltPiecesOf(t, salted); dimension != execution.SaltDimension || count != 6 ||
		partitions != 6 || groups != 6 {
		t.Fatalf("readings of four pieces, P 6: %d groups of %s %d, partitions %d; want six pieces split by salt naming P 6",
			groups, dimension, count, partitions)
	}

	onTable := func(change func(*controlplane.RealtimeSaltTable)) func(*controlplane.RealtimeSaltInput) {
		return func(in *controlplane.RealtimeSaltInput) {
			read := in.Tables[table]
			change(&read)
			in.Tables[table] = read
		}
	}
	type cell struct {
		change func(*controlplane.RealtimeSaltInput)
		// hard sends a group split by salt back at once; soft keeps its pieces until it has failed for the soft hold
		// in a row; entry only keeps a group out, one split by salt keeping its pieces however long it fails.
		hard, entry bool
	}
	for name, cell := range map[string]cell{
		"switchovers not read":       {change: func(in *controlplane.RealtimeSaltInput) { in.Known = false }},
		"no confirmation waited for": {change: func(in *controlplane.RealtimeSaltInput) { in.Acks = false }, hard: true},
		"a worker not declaring it":  {change: func(in *controlplane.RealtimeSaltInput) { in.Unaware = []string{"worker-b"} }},
		"no switchover of the table": {change: func(in *controlplane.RealtimeSaltInput) { in.Tables = nil }, hard: true},
		"partitions not agreed":      {change: onTable(func(read *controlplane.RealtimeSaltTable) { read.Partitions = 0 })},
		"salted nine minutes": {change: onTable(func(read *controlplane.RealtimeSaltTable) {
			read.SaltedSince = saltRound.Add(-9 * time.Minute)
		}), entry: true},
		"salted since not known, a new Leader's": {change: onTable(func(read *controlplane.RealtimeSaltTable) {
			read.SaltedSince = time.Time{}
		}), entry: true},
		"a row unsalted lately": {change: onTable(func(read *controlplane.RealtimeSaltTable) {
			read.SaltedSince, read.Unsalted = time.Time{}, true
		}), hard: true},
		"the enable not over": {change: onTable(func(read *controlplane.RealtimeSaltTable) {
			read.Windows[0].To = saltRound.Unix() + 1
		}), hard: true},
		"a disable open, not applied": {change: onTable(func(read *controlplane.RealtimeSaltTable) {
			read.Windows = append(read.Windows, controlplane.RealtimeSaltWindow{Kind: controlplane.SaltWindowDisable,
				From: saltRound.Unix() - 60})
		}), hard: true},
		"salt turned off since": {change: onTable(func(read *controlplane.RealtimeSaltTable) {
			read.Windows = append(read.Windows, controlplane.RealtimeSaltWindow{Kind: controlplane.SaltWindowDisable,
				From: saltRound.Unix() - 600, To: saltRound.Unix() - 500, Applied: true})
		}), hard: true},
	} {
		input.Salt = allows()
		cell.change(&input.Salt)
		held := buildRealtimeOver(t, input, publishedAs(unsplit), sources...)
		if dimension, count, partitions, _ := saltPiecesOf(t, held); dimension != execution.SeriesHashDimension || count != 4 || partitions != 0 {
			t.Errorf("%s: %s %d, partitions %d; want four pieces by series hash", name, dimension, count, partitions)
		}
		back := buildRealtimeOver(t, input, publishedAs(salted), sources...)
		dimension, count, partitions, _ := saltPiecesOf(t, back)
		switch {
		case cell.hard && (dimension != execution.SeriesHashDimension || count != 8 || partitions != 0):
			t.Errorf("%s, split by salt before: %s %d, partitions %d; want eight pieces by series hash at once", name,
				dimension, count, partitions)
		case !cell.hard && (dimension != execution.SaltDimension || count != 6 || partitions != 6):
			t.Errorf("%s, split by salt before: %s %d, partitions %d; want its six pieces kept", name, dimension, count, partitions)
		}
		if cell.hard || input.Salt.Tables == nil {
			continue
		}
		soft := input.Salt.Tables[table]
		soft.SoftFailingSince = saltRound.Add(-controlplane.RealtimeSaltSoftHold)
		input.Salt.Tables[table] = soft
		dimension, count, _, _ = saltPiecesOf(t, buildRealtimeOver(t, input, publishedAs(salted), sources...))
		switch {
		case cell.entry && (dimension != execution.SaltDimension || count != 6):
			t.Errorf("%s for the soft hold in a row, split by salt before: %s %d; want its six pieces kept, a condition "+
				"of entering alone", name, dimension, count)
		case !cell.entry && (dimension != execution.SeriesHashDimension || count != 8):
			t.Errorf("%s for the soft hold in a row, split by salt before: %s %d; want eight pieces by series hash", name,
				dimension, count)
		}
	}
	input.Salt = allows()
	changed := input.Salt.Tables[table]
	changed.Partitions = 12
	input.Salt.Tables[table] = changed
	if dimension, count, _, _ := saltPiecesOf(t, buildRealtimeOver(t, input, publishedAs(salted), sources...)); dimension != execution.SeriesHashDimension || count != 8 {
		t.Errorf("its topic's partitions 12, its pieces of 6: %s %d; want eight pieces by series hash at once", dimension, count)
	}
	// Too few partitions for the pieces called for: no count dividing them is enough, and the group is split by
	// series hash, never into fewer pieces than it needs.
	for _, few := range []struct {
		partitions     int32
		observed, want int
	}{{1, 300_000, 4}, {6, 500_000, 8}} {
		input.Salt = allows()
		short := input.Salt.Tables[table]
		short.Partitions = few.partitions
		input.Salt.Tables[table] = short
		input.SeriesPlans = map[execution.QueryGroupIdentity]controlplane.SeriesPlanReading{group.Identity: {
			Observed: uint64(few.observed), Bound: 100_000}}
		if dimension, count, _, _ := saltPiecesOf(t, buildRealtimeOver(t, input, publishedAs(unsplit), sources...)); dimension != execution.SeriesHashDimension || count != few.want {
			t.Errorf("P %d, readings calling for %d pieces: %s %d; want %d pieces by series hash", few.partitions, few.want,
				dimension, count, few.want)
		}
	}
	input.SeriesPlans = map[execution.QueryGroupIdentity]controlplane.SeriesPlanReading{group.Identity: {Observed: 300_000, Bound: 100_000}}
	input.Salt = allows()
	input.SeriesPlans = nil
	kept := buildRealtimeOver(t, input, publishedAs(salted), sources...)
	if dimension, count, partitions, _ := saltPiecesOf(t, kept); dimension != execution.SaltDimension || count != 6 || partitions != 6 {
		t.Fatalf("split by salt, no readings yet: %s %d, partitions %d; want the six pieces kept", dimension, count, partitions)
	}
	input.Salt = controlplane.RealtimeSaltInput{}
	input.SeriesPlans = map[execution.QueryGroupIdentity]controlplane.SeriesPlanReading{group.Identity: {Observed: 300_000, Bound: 100_000}}
	plain := buildRealtimeOver(t, input, publishedAs(unsplit), sources...)
	if dimension, count, _, _ := saltPiecesOf(t, plain); dimension != execution.SeriesHashDimension || count != 4 {
		t.Fatalf("a deployment reading no salt: %s %d, want four pieces by series hash", dimension, count)
	}
}

// A group split by salt keeps the pieces it was published in while a soft condition fails, however many its readings
// call for (016 section 4): not one piece, its topic read whole by one worker, where they call for more than the
// partitions; not a split anew by salt where they call for a count within them. What they call for is judged once the
// condition holds again, or the soft hold runs out: by the hard conditions, more than any count dividing the
// partitions sending it back by series hash at once - already where a condition after that one fails.
func TestAGroupSplitBySaltKeepsItsPiecesWhileASoftConditionFailsThoughItsReadingsCallForMore(t *testing.T) {
	first := defaultRealtimeStrategy(1001)
	sources := []controlplane.SourceStrategy{first.source()}
	input := routed(controlplane.RealtimeInput{Admission: admitted(), Channels: appliedChannel(first.ref()), Pieces: everyWorkerSplits,
		Now: saltRound})
	unsplit := buildRealtimeOver(t, input, nil, sources...)
	group := realtimeGroupsOf(unsplit)[0]
	table := group.QueryPlan.TenantID + "|" + strings.ToLower(group.QueryPlan.Realtime.ResultTableID)
	allows := func(partitions int32) controlplane.RealtimeSaltInput {
		return controlplane.RealtimeSaltInput{Known: true, Acks: true,
			Tables: map[string]controlplane.RealtimeSaltTable{table: saltedTable(partitions)}}
	}
	onTable := func(change func(*controlplane.RealtimeSaltTable)) func(*controlplane.RealtimeSaltInput) {
		return func(in *controlplane.RealtimeSaltInput) {
			read := in.Tables[table]
			change(&read)
			in.Tables[table] = read
		}
	}
	soft := map[string]func(*controlplane.RealtimeSaltInput){
		"switchovers not read":      func(in *controlplane.RealtimeSaltInput) { in.Known = false },
		"a worker not declaring it": func(in *controlplane.RealtimeSaltInput) { in.Unaware = []string{"worker-b"} },
		"partitions not agreed":     onTable(func(read *controlplane.RealtimeSaltTable) { read.Partitions = 0 }),
	}
	for _, shape := range []struct {
		name       string
		partitions int32
		// pieces is what readings calling for four split the group into by salt; the readings then call for eight.
		pieces int
		// past says eight is more than any count dividing the partitions: a condition read after that one - every
		// soft one but the switchovers read - sends the group back by series hash at once.
		past bool
		// grown is the pieces by salt the eight called for take once the condition holds; zero where by series hash.
		grown int
	}{
		{name: "P 6, its six pieces, eight called for", partitions: 6, pieces: 6, past: true},
		{name: "P 12, its four pieces, eight called for", partitions: 12, pieces: 4, grown: 12},
	} {
		input.Salt = allows(shape.partitions)
		input.SeriesPlans = map[execution.QueryGroupIdentity]controlplane.SeriesPlanReading{group.Identity: {Observed: 300_000, Bound: 100_000}}
		salted := buildRealtimeOver(t, input, publishedAs(unsplit), sources...)
		if dimension, count, partitions, _ := saltPiecesOf(t, salted); dimension != execution.SaltDimension ||
			count != shape.pieces || partitions != shape.partitions {
			t.Fatalf("%s: split %s %d, partitions %d; want %d pieces by salt", shape.name, dimension, count, partitions, shape.pieces)
		}
		// Its pieces' readings, summed, call for eight.
		input.SeriesPlans = map[execution.QueryGroupIdentity]controlplane.SeriesPlanReading{}
		for _, piece := range realtimeGroupsOf(salted) {
			input.SeriesPlans[piece.Identity] = controlplane.SeriesPlanReading{Observed: uint64(600_000 / shape.pieces), Bound: 100_000}
		}
		for name, change := range soft {
			input.Salt = allows(shape.partitions)
			change(&input.Salt)
			dimension, count, partitions, _ := saltPiecesOf(t, buildRealtimeOver(t, input, publishedAs(salted), sources...))
			switch {
			case shape.past && name != "switchovers not read" && (dimension != execution.SeriesHashDimension || count != 8):
				t.Errorf("%s, %s: %s %d; want eight pieces by series hash at once, too few partitions", shape.name, name,
					dimension, count)
			case (!shape.past || name == "switchovers not read") && (dimension != execution.SaltDimension ||
				count != shape.pieces || partitions != shape.partitions):
				t.Errorf("%s, %s: %s %d, partitions %d; want its %d pieces by salt kept", shape.name, name, dimension, count,
					partitions, shape.pieces)
			}
			ran := input.Salt.Tables[table]
			ran.SoftFailingSince = saltRound.Add(-controlplane.RealtimeSaltSoftHold)
			input.Salt.Tables[table] = ran
			if dimension, count, _, _ := saltPiecesOf(t, buildRealtimeOver(t, input, publishedAs(salted), sources...)); dimension != execution.SeriesHashDimension || count != 8 {
				t.Errorf("%s, %s for the soft hold in a row: %s %d; want eight pieces by series hash", shape.name, name,
					dimension, count)
			}
		}
		input.Salt = allows(shape.partitions)
		dimension, count, partitions, _ := saltPiecesOf(t, buildRealtimeOver(t, input, publishedAs(salted), sources...))
		switch {
		case shape.grown == 0 && (dimension != execution.SeriesHashDimension || count != 8):
			t.Errorf("%s, every condition holding: %s %d; want eight pieces by series hash, too few partitions", shape.name,
				dimension, count)
		case shape.grown > 0 && (dimension != execution.SaltDimension || count != shape.grown || partitions != shape.partitions):
			t.Errorf("%s, every condition holding: %s %d, partitions %d; want %d pieces by salt", shape.name, dimension, count,
				partitions, shape.grown)
		}
	}
}

// The Leader confirms a table may turn salt off or change its key (016 section 4 item 9) where a switchover doing so
// is open, answering the latest of them: at once for a table no published group of which is split by salt, only after
// the publication sending its groups back for one that is. An open enable asks for none. A confirmation answering the
// same from keeps the time it was first given; one answering a new from is given anew.
func TestTheLeaderConfirmsATableOnceNoGroupOfItIsSplitBySalt(t *testing.T) {
	open := func(kind string, from int64) controlplane.RealtimeSaltWindow {
		return controlplane.RealtimeSaltWindow{Kind: kind, From: from}
	}
	windows := map[string][]controlplane.RealtimeSaltWindow{
		"t|off":    {{Kind: controlplane.SaltWindowEnable, From: 100, To: 200, Applied: true}, open(controlplane.SaltWindowDisable, 300)},
		"t|rekey":  {open(controlplane.SaltWindowRekey, 400), open(controlplane.SaltWindowRekey, 450)},
		"t|salted": {open(controlplane.SaltWindowDisable, 500)},
		"t|on":     {open(controlplane.SaltWindowEnable, 600)},
		"t|closed": {{Kind: controlplane.SaltWindowDisable, From: 700, To: 800, Applied: true}},
	}
	first := controlplane.RealtimeSaltAcks(windows, map[string]bool{"t|salted": true}, nil, saltRound)
	want := map[string]controlplane.RealtimeSaltAck{
		"t|off":   {Mode: controlplane.RealtimeSaltAckModeSeriesHash, ForFrom: 300, At: saltRound.Unix()},
		"t|rekey": {Mode: controlplane.RealtimeSaltAckModeSeriesHash, ForFrom: 450, At: saltRound.Unix()},
	}
	if !reflect.DeepEqual(first, want) {
		t.Fatalf("confirmations %+v, want %+v: the table split by salt waits, an enable asks none", first, want)
	}
	later := saltRound.Add(time.Minute)
	windows["t|off"] = append(windows["t|off"], open(controlplane.SaltWindowDisable, 900))
	second := controlplane.RealtimeSaltAcks(windows, nil, first, later)
	want = map[string]controlplane.RealtimeSaltAck{
		"t|off":    {Mode: controlplane.RealtimeSaltAckModeSeriesHash, ForFrom: 900, At: later.Unix()},
		"t|rekey":  {Mode: controlplane.RealtimeSaltAckModeSeriesHash, ForFrom: 450, At: saltRound.Unix()},
		"t|salted": {Mode: controlplane.RealtimeSaltAckModeSeriesHash, ForFrom: 500, At: later.Unix()},
	}
	if !reflect.DeepEqual(second, want) {
		t.Fatalf("a round later, no group split by salt: %+v, want %+v", second, want)
	}
}
