// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package uq

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// earlierSplit splits the answer of a query asked from earlier between the
// query's own range and each missed round's: a series' points go to every
// round whose own range they fall in, and each round's share is read,
// normalized and completed as an answer to the round's own query
// (seriesDecoder). What the query's own range is left with is the answer it
// has when it is asked alone.
type earlierSplit struct {
	shape  execution.EarlierShape
	start  int64
	shares []*earlierShare
}

// earlierShare is one round's share: its decoder, and where it ends. sink is
// what its series go to.
type earlierShare struct {
	*seriesDecoder
	window execution.QueryWindow
	sink   execution.EarlierSink
}

func (client *Client) newEarlierSplit(attempt queryIdentity) *earlierSplit {
	if attempt.Earlier == nil || attempt.Part != nil {
		return nil
	}
	split := &earlierSplit{shape: attempt.Earlier.Shape, start: attempt.Spec.ProviderRange.Start}
	for round, read := range attempt.Earlier.Reads {
		share := attempt.EarlierSinks.EarlierSink(round)
		share.BeginEarlier()
		sink := execution.ProviderSeriesSink(share)
		if attempt.EarlierSeen != nil {
			sink = attempt.EarlierSeen.around(sink)
		}
		split.shares = append(split.shares, &earlierShare{window: read.ProviderRange, sink: share,
			seriesDecoder: client.newSeriesDecoder(queryIdentity{Spec: read, AttemptNo: attempt.AttemptNo}, sink, nil)})
	}
	return split
}

// take hands each round its share of a series, and leaves series the query's
// own; false when it has none. A share that cannot be read fails on its own.
func (split *earlierSplit) take(ctx context.Context, from *seriesDecoder, series *responseSeries, encodedBytes uint64) (uint64, bool) {
	columns := rowColumnsOf(series.Columns, from.attempt.Spec.PlanFacts.QueryList)
	if columns.err != nil {
		return encodedBytes, true
	}
	rows := series.Values
	times := make([]int64, len(rows))
	inOrder := true
	for index, row := range rows {
		if len(row) != len(series.Columns) {
			return encodedBytes, true
		}
		at, err := rowSourceTime(row[columns.timeIndex])
		if err != nil || at <= 0 {
			// Refused as the query's own, as it is when asked alone.
			return encodedBytes, true
		}
		times[index] = at / 1000
		inOrder = inOrder && (index == 0 || times[index] > times[index-1])
	}
	part := func(first, end int) (responseSeries, uint64, bool) {
		if first >= end || split.shape.ZeroFilledGroups && !anyNotZero(rows[first:end], columns.valueIndex) {
			return responseSeries{}, 0, false
		}
		own := *series
		own.Values = rows[first:end]
		return own, max(encodedBytes*uint64(end-first)/uint64(len(rows)), 1), true
	}
	for _, share := range split.shares {
		if share.failed != nil {
			continue
		}
		if !inOrder {
			// Which points are the round's is not known; the query's own
			// range says for itself whether it is in order.
			share.failed = errors.New("alarmd access uq: source order contract broken")
			continue
		}
		first, end := rowsWithin(times, share.window.Start, share.window.End)
		if own, bytes, some := part(first, end); some {
			share.framed, share.receivedAt = from.framed, from.receivedAt
			if err := share.accept(ctx, own, bytes); err != nil {
				share.failed = err
			}
		}
	}
	first, _ := rowsWithin(times, split.start, split.start)
	own, bytes, some := part(first, len(rows))
	if some {
		*series = own
	}
	return bytes, some
}

// rowsWithin is the first row at or after start, and the first at or after
// end from there.
func rowsWithin(times []int64, start, end int64) (int, int) {
	first := 0
	for first < len(times) && times[first] < start {
		first++
	}
	last := first
	for last < len(times) && times[last] < end {
		last++
	}
	return first, last
}

func anyNotZero(rows [][]json.RawMessage, column int) bool {
	for _, row := range rows {
		value, err := strconv.ParseFloat(strings.Trim(string(row[column]), "\" \t\r\n"), 64)
		if err != nil && string(row[column]) == "null" {
			continue
		}
		if err != nil || value != 0 {
			return true
		}
	}
	return false
}

func (split *earlierSplit) handOn(ctx context.Context) {
	if split == nil {
		return
	}
	for _, share := range split.shares {
		_ = share.handOn(ctx)
	}
}

// complete completes each share whole as the answer completed.
func (split *earlierSplit) complete(ctx context.Context, status *responseStatus, isPartial *bool, resultTableIDs []string) {
	for _, share := range split.shares {
		if completion, err := share.seriesDecoder.complete(ctx, status, isPartial, resultTableIDs); err == nil {
			share.sink.CompleteEarlier(completion)
		}
	}
}

// cut is whether the answer holds as many series as its source answers
// groups at most.
func (split *earlierSplit) cut(series uint64) bool {
	return split != nil && split.shape.GroupCap > 0 && series >= split.shape.GroupCap
}

// earlierSeen marks an answer carried with its APM application not unique
// when a missed round's share repeats a series, as its own range's does
// (apmHeldSeries).
type earlierSeen struct{ held *apmHeldSeries }

func (seen *earlierSeen) around(sink execution.ProviderSeriesSink) execution.ProviderSeriesSink {
	return &earlierSeenSink{ProviderSeriesSink: sink, held: seen.held, seen: map[string]struct{}{}}
}

type earlierSeenSink struct {
	execution.ProviderSeriesSink
	held *apmHeldSeries
	seen map[string]struct{}
}

func (sink *earlierSeenSink) ConsumeProviderSeries(ctx context.Context, batch execution.ProviderSeriesBatch) error {
	if record, ok := batch.Dataset.Record(0); ok {
		identity := record.DimensionIdentityDigest()
		if _, again := sink.seen[identity]; again {
			sink.held.repeated = true
		}
		sink.seen[identity] = struct{}{}
	}
	return sink.ProviderSeriesSink.ConsumeProviderSeries(ctx, batch)
}
