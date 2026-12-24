// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package metric

import (
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/nodata"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
)

// How a piece took up its sources is counted by kind and result, and a Slot's own read of what its group consumed by
// why; every pair and every reason a series from the start, so a rate reads zero, not absent; a word outside either
// closed set is not counted (016 B9 6.1).
func TestHowPiecesTookUpTheirSourcesIsCounted(t *testing.T) {
	recorder := NewRecorder(BuildInfo{})
	recorder.ObservePieceInherited(observability.PieceInheritedGap, observability.PieceInheritedTaken)
	recorder.ObservePieceInherited(observability.PieceInheritedGap, observability.PieceInheritedTaken)
	recorder.ObservePieceInherited(observability.PieceInheritedNoData, observability.PieceInheritedSourceUnread)
	recorder.ObservePieceInherited("state", observability.PieceInheritedTaken)
	recorder.ObservePieceInherited(observability.PieceInheritedGap, "guessed")
	for labels, want := range map[[2]string]float64{
		{observability.PieceInheritedGap, observability.PieceInheritedTaken}:           2,
		{observability.PieceInheritedNoData, observability.PieceInheritedSourceUnread}: 1,
		{observability.PieceInheritedGap, observability.PieceInheritedSourceEmpty}:     0,
	} {
		if got := testutil.ToFloat64(recorder.phaseTwo.realtimePieceInherited.WithLabelValues(labels[0], labels[1])); got != want {
			t.Errorf("realtime_piece_inherited_total{kind=%q,result=%q} = %v, want %v", labels[0], labels[1], got, want)
		}
	}
	if got, want := testutil.CollectAndCount(recorder.phaseTwo.realtimePieceInherited),
		len(observability.PieceInheritedKinds())*len(observability.PieceInheritedResults()); got != want {
		t.Errorf("%d inherited series, want %d: one a pair of the closed sets, nothing outside them", got, want)
	}
	recorder.ObservePieceConsumedRead(observability.PieceConsumedReadUnknown)
	recorder.ObservePieceConsumedRead("guessed")
	if got := testutil.ToFloat64(recorder.phaseTwo.realtimePieceConsumedReads.WithLabelValues(observability.PieceConsumedReadUnknown)); got != 1 {
		t.Errorf("realtime_piece_consumed_reads_total{reason=unknown} = %v, want 1", got)
	}
	if got, want := testutil.CollectAndCount(recorder.phaseTwo.realtimePieceConsumedReads), len(observability.PieceConsumedReadReasons()); got != want {
		t.Errorf("%d consumed-read series, want %d", got, want)
	}
}

// How piece 0's rounds of its split went and how pieces read their split's watermark are counted by result, every
// result a series from the start; a word outside the closed sets is not counted (016 B9 section 6.2, item 8).
func TestPieceZerosRoundsAndWatermarkReadsAreCounted(t *testing.T) {
	recorder := NewRecorder(BuildInfo{})
	recorder.ObserveCrossPieceJudged(nodata.CrossPieceBeforeCutover)
	recorder.ObserveCrossPieceJudged(nodata.CrossPieceStuckRosterSnapshotSkew)
	recorder.ObserveCrossPieceJudged(nodata.CrossPieceStuckRosterSnapshotSkew)
	recorder.ObserveCrossPieceJudged("guessed")
	recorder.ObserveCrossPieceConfirmation(nodata.CrossPieceConfirmationReturnedUnread)
	recorder.ObserveCrossPieceConfirmation("guessed")
	for _, check := range []struct {
		name   string
		got    float64
		want   float64
		series int
		count  int
	}{
		{"before_cutover", testutil.ToFloat64(recorder.phaseTwo.realtimePieceNoDataCross.WithLabelValues(nodata.CrossPieceBeforeCutover)), 1,
			testutil.CollectAndCount(recorder.phaseTwo.realtimePieceNoDataCross), len(nodata.CrossPieceJudgeResults())},
		{"roster_snapshot_skew", testutil.ToFloat64(recorder.phaseTwo.realtimePieceNoDataCross.WithLabelValues(nodata.CrossPieceStuckRosterSnapshotSkew)), 2,
			testutil.CollectAndCount(recorder.phaseTwo.realtimePieceNoDataCross), len(nodata.CrossPieceJudgeResults())},
		{"returned_unread", testutil.ToFloat64(recorder.phaseTwo.realtimePieceCrossConfirmations.WithLabelValues(nodata.CrossPieceConfirmationReturnedUnread)), 1,
			testutil.CollectAndCount(recorder.phaseTwo.realtimePieceCrossConfirmations), len(nodata.CrossPieceConfirmationResults())},
	} {
		if check.got != check.want || check.series != check.count || check.count < 5 {
			t.Errorf("%s = %v over %d series, want %v over %d", check.name, check.got, check.series, check.want, check.count)
		}
	}
}
