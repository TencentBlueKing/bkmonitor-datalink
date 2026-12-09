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

// CrossPieceRead is what piece 0 read of one piece of its split to judge a period (016 B9 section 6.2): the piece's
// candidate hash, each group with its last sighting there; its returned hash; and, of the groups read by name, the
// piece's memory - each one's last sighting and the round its absence there began.
type CrossPieceRead struct {
	Candidates  map[string]int64
	Returned    map[string]execution.CrossPieceReturn
	LastSeen    map[string]int64
	FirstAbsent map[string]int64
}

// CrossPieceEvidence is the pieces' reads made the period's, as CrossPieceJudgeInput takes them.
type CrossPieceEvidence struct {
	Candidates   map[string]int64
	SeenByName   map[string]int64
	AbsentByName map[string][]int64
	Returned     map[string]int64
}

// crossPieceGapCovers says the gap of a piece's returned entry - the rounds after the last sighting before its return
// and before the return - covers period.
func crossPieceGapCovers(back execution.CrossPieceReturn, period int64) bool {
	return int64(back.Since) < period && period < int64(back.At)
}

// CrossPieceNames is the groups piece 0 reads by name to judge period: those some piece did not see in it - listed
// there with a last sighting before it, or seen there again only after it across a gap the period falls in - each with
// the latest round before the period such a piece last saw it in (016 B9 section 6.2, item 3). A group every piece
// that holds it saw in the period is not among them; nor is one only new to a piece after it (its return's Since zero):
// no piece remembered it, and the unsplit Plan says nothing of a group it never saw - its entry still says the piece
// did not see it in the period, where another piece names it.
func CrossPieceNames(period int64, reads []CrossPieceRead) map[string]int64 {
	names := map[string]int64{}
	for _, read := range reads {
		for group, last := range read.Candidates {
			if last < period {
				names[group] = max(names[group], last)
			}
		}
		for group, back := range read.Returned {
			if back.Since > 0 && crossPieceGapCovers(back, period) {
				names[group] = max(names[group], int64(back.Since))
			}
		}
	}
	return names
}

// CrossPieceEvidenceOf is the pieces' reads made the period's, piece by piece before any is merged (016 B9 section
// 6.2). A piece saw a group in the period when its memory last saw it there or after, and no gap the piece holds of it
// covers the period - its candidate entry's, from a last sighting before it, or its returned entry's (Since, At): what
// a piece has seen since the period never speaks for it, as piece 0 judges a period behind and a piece may have run
// past it. A gap one piece holds does not unsee what another saw. unseen, of a target roster, are the groups the
// pieces' accounts of the period say none saw: none saw them in it, whatever their memories hold.
//
// Candidates is names; SeenByName each group read by name, the period where a piece saw it in it, else the latest
// round before it a piece did; AbsentByName each piece's start of its absence - its memory's, or the round after its
// gap's last sighting; Returned each group's latest return at or before the period.
func CrossPieceEvidenceOf(period, periodSeconds int64, reads []CrossPieceRead, names map[string]int64,
	unseen map[string]bool,
) CrossPieceEvidence {
	evidence := CrossPieceEvidence{Candidates: make(map[string]int64, len(names)), SeenByName: map[string]int64{},
		AbsentByName: map[string][]int64{}, Returned: map[string]int64{}}
	for group, last := range names {
		evidence.Candidates[group] = last
	}
	for _, read := range reads {
		for group, back := range read.Returned {
			if at := int64(back.At); at <= period {
				evidence.Returned[group] = max(evidence.Returned[group], at)
			}
		}
		for group, last := range read.LastSeen {
			back, returned := read.Returned[group]
			gapped := returned && crossPieceGapCovers(back, period)
			listed, isListed := read.Candidates[group]
			switch {
			case last >= period && !gapped && !(isListed && listed < period) && !unseen[group]:
				evidence.SeenByName[group] = period
			case gapped:
				evidence.SeenByName[group] = max(evidence.SeenByName[group], int64(back.Since))
			case last < period:
				evidence.SeenByName[group] = max(evidence.SeenByName[group], last)
			}
			if start := read.FirstAbsent[group]; start > 0 {
				evidence.AbsentByName[group] = append(evidence.AbsentByName[group], start)
			}
			if gapped && back.Since > 0 {
				evidence.AbsentByName[group] = append(evidence.AbsentByName[group], int64(back.Since)+periodSeconds)
			}
		}
	}
	return evidence
}
