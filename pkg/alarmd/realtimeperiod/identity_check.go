// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package realtimeperiod

import (
	"sort"
	"strings"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeinput"
)

// What a comparison of a realtime group's series, as the stream carried them and as the aggregation link holds them,
// came to (016 B14 section 4).
const (
	// IdentityConsistent: every series of one side the other carries with the same identity, or a series one side
	// lacks is one it lacks altogether - a stream short of series, not of labels.
	IdentityConsistent = "consistent"
	// IdentityMismatchStructural: no series of the two is the same series, every pair of them differs by the same
	// labels in the same direction, and every series of the side with more carries them.
	IdentityMismatchStructural = "mismatch_structural"
	// IdentityMismatch: some pair of a series of one side and one of the other differs by labels one of them has more
	// of, short of the structural shape.
	IdentityMismatch = "mismatch"
	// IdentityIncomparableNoRealtime and IdentityIncomparableNoVM: one side held no series.
	IdentityIncomparableNoRealtime = "incomparable_no_realtime"
	IdentityIncomparableNoVM       = "incomparable_no_vm"
	// IdentityIncomparableLeftover: series of both sides are left once the same ones are taken out, and none of them
	// pairs with one of the other by holding all its labels.
	IdentityIncomparableLeftover = "incomparable_leftover"
	// IdentityIncomparableLabelSets: the series left over of a side come in more label-name sets than a comparison
	// pairs by (IdentityLabelSetsBound).
	IdentityIncomparableLabelSets = "incomparable_label_sets"
)

// IdentityLabelSetsBound is how many label-name sets of one side's series left over a comparison pairs by (016 B14
// section 6, J6): each series of one side is projected onto each set of the other's, so a comparison is linear in the
// series and this bound; past it the comparison is IdentityIncomparableLabelSets.
const IdentityLabelSetsBound = 16

// IdentityResults is the closed set of what a comparison came to.
func IdentityResults() []string {
	return []string{IdentityConsistent, IdentityMismatchStructural, IdentityMismatch, IdentityIncomparableNoRealtime,
		IdentityIncomparableNoVM, IdentityIncomparableLeftover, IdentityIncomparableLabelSets}
}

// Which side of a pair of series held the labels the other did not.
const (
	IdentityVMExtra       = "vm_extra"
	IdentityRealtimeExtra = "realtime_extra"
)

// IdentityCheck is what a comparison came to: its result, and where it found pairs, the side that held more and the
// labels it held more, sorted; Direction is empty where pairs went both ways.
type IdentityCheck struct {
	Result    string
	Direction string
	Names     []string
}

// CompareIdentities compares the series of a period of a realtime group as the stream carried them and as the
// aggregation link holds them, each named by the identity the group's facts derive from it (DeriveSeriesIdentity,
// through PointDimensions), series by series (compareSeries).
func CompareIdentities(facts execution.QueryPlanFacts, stream, vm []realtimeinput.Point) IdentityCheck {
	streamed, held := map[string]map[string]string{}, map[string]map[string]string{}
	for _, point := range stream {
		addIdentitySeries(streamed, facts, point)
	}
	for _, point := range vm {
		addIdentitySeries(held, facts, point)
	}
	return compareSeries(streamed, held)
}

// compareSeries compares the series the stream carried with those the aggregation link holds, each by its canonical
// key (016 B14 section 4): the series the two hold alike are taken out, and each series left of one side pairs with
// the ones left of the other it holds all the labels of, with the same values, and more - those holding the most of
// them, each of them where several hold as many. Pairing projects each series onto each label-name set of the other side's series left over, the larger sets
// first, so it costs the series times those sets, at most IdentityLabelSetsBound of a side (J6).
func compareSeries(streamed, held map[string]map[string]string) IdentityCheck {
	switch {
	case len(streamed) == 0:
		return IdentityCheck{Result: IdentityIncomparableNoRealtime}
	case len(held) == 0:
		return IdentityCheck{Result: IdentityIncomparableNoVM}
	}
	alike := 0
	leftStreamed, leftHeld := map[string]map[string]string{}, map[string]map[string]string{}
	for key, labels := range streamed {
		if _, both := held[key]; both {
			alike++
		} else {
			leftStreamed[key] = labels
		}
	}
	for key, labels := range held {
		if _, both := streamed[key]; !both {
			leftHeld[key] = labels
		}
	}
	if len(leftStreamed) == 0 || len(leftHeld) == 0 {
		// The series one side lacks it lacks altogether.
		return IdentityCheck{Result: IdentityConsistent}
	}
	streamedSets, heldSets := labelNameSets(leftStreamed), labelNameSets(leftHeld)
	if len(streamedSets) > IdentityLabelSetsBound || len(heldSets) > IdentityLabelSetsBound {
		return IdentityCheck{Result: IdentityIncomparableLabelSets}
	}
	directions := map[string]bool{}
	nameSets := map[string]bool{}
	names := map[string]bool{}
	pair := func(more map[string]map[string]string, sets [][]string, less map[string]map[string]string, direction string) {
		for _, labels := range more {
			nearest := -1
			for _, set := range sets {
				if len(set) < nearest {
					break
				}
				if len(set) >= len(labels) || !holdsNames(labels, set) {
					continue
				}
				if _, paired := less[seriesKeyOf(labels, set)]; !paired {
					continue
				}
				nearest = len(set)
				extra := extraLabels(labels, set)
				directions[direction] = true
				nameSets[strings.Join(extra, "\x00")] = true
				for _, name := range extra {
					names[name] = true
				}
			}
		}
	}
	pair(leftHeld, streamedSets, leftStreamed, IdentityVMExtra)
	pair(leftStreamed, heldSets, leftHeld, IdentityRealtimeExtra)
	if len(directions) == 0 {
		return IdentityCheck{Result: IdentityIncomparableLeftover}
	}
	check := IdentityCheck{Result: IdentityMismatch, Names: sortedKeys(names)}
	if len(directions) == 1 {
		for direction := range directions {
			check.Direction = direction
		}
	}
	if alike == 0 && check.Direction != "" && len(nameSets) == 1 {
		carriers := held
		if check.Direction == IdentityRealtimeExtra {
			carriers = streamed
		}
		if allHold(carriers, check.Names) {
			check.Result = IdentityMismatchStructural
		}
	}
	return check
}

// addIdentitySeries adds point's series as facts name it - the dimensions of it (PointDimensions: the identity fields,
// or every label but those the contract excludes and the salt) - to series by its canonical key, once. A point whose
// labels name one dimension twice, which is never delivered, is left out.
func addIdentitySeries(series map[string]map[string]string, facts execution.QueryPlanFacts, point realtimeinput.Point) {
	dimensions, err := PointDimensions(facts, point)
	if err != nil {
		return
	}
	labels := make(map[string]string, len(dimensions))
	for name, value := range dimensions {
		labels[name] = string(value)
	}
	series[seriesKeyOf(labels, sortedKeys(labelSet(labels)))] = labels
}

// seriesKeyOf is the canonical key of labels projected onto names, sorted: the key of the series of exactly those
// labels.
func seriesKeyOf(labels map[string]string, names []string) string {
	var key strings.Builder
	for _, name := range names {
		key.WriteString(name)
		key.WriteByte(0)
		key.WriteString(labels[name])
		key.WriteByte(0)
	}
	return key.String()
}

// labelNameSets is the label-name sets of series, each sorted, each once: the larger first, then in order.
func labelNameSets(series map[string]map[string]string) [][]string {
	seen := map[string]bool{}
	var out [][]string
	for _, labels := range series {
		names := sortedKeys(labelSet(labels))
		if joined := strings.Join(names, "\x00"); !seen[joined] {
			seen[joined] = true
			out = append(out, names)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if len(out[i]) != len(out[j]) {
			return len(out[i]) > len(out[j])
		}
		return strings.Join(out[i], "\x00") < strings.Join(out[j], "\x00")
	})
	return out
}

// holdsNames says labels carries every one of names.
func holdsNames(labels map[string]string, names []string) bool {
	for _, name := range names {
		if _, ok := labels[name]; !ok {
			return false
		}
	}
	return true
}

// allHold says every series carries every one of names.
func allHold(series map[string]map[string]string, names []string) bool {
	for _, labels := range series {
		if !holdsNames(labels, names) {
			return false
		}
	}
	return true
}

// extraLabels is the labels more holds outside names, sorted.
func extraLabels(more map[string]string, names []string) []string {
	within := make(map[string]bool, len(names))
	for _, name := range names {
		within[name] = true
	}
	extra := map[string]bool{}
	for name := range more {
		if !within[name] {
			extra[name] = true
		}
	}
	return sortedKeys(extra)
}

func labelSet(labels map[string]string) map[string]bool {
	out := make(map[string]bool, len(labels))
	for name := range labels {
		out[name] = true
	}
	return out
}

func sortedKeys(set map[string]bool) []string {
	out := make([]string, 0, len(set))
	for name := range set {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// IdentityFacts is a comparison of a realtime group's series heard as a read of the aggregation link answered whole
// (SourceConfig.ObserveIdentity): the group, its tenant, table and piece, the period, why it was read, and what the
// comparison came to.
type IdentityFacts struct {
	QueryGroup    execution.QueryGroupIdentity
	TenantID      string
	ResultTableID string
	Shard         execution.ShardRef
	PeriodStart   int64
	Trigger       string
	Check         IdentityCheck
}
