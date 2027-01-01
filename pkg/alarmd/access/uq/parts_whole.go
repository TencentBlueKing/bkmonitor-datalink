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
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

const (
	// partsWholeEvery is how long a query is read in parts before it is read
	// whole once more beside a round: at the hour of the day it was last not
	// answered so. partsWholeWithin is how long that read is given, well short
	// of a round's own.
	partsWholeEvery  = 24 * time.Hour
	partsWholeWithin = 15 * time.Second
)

// discardedAnswer is the sink of a read that is for whether it is answered.
type discardedAnswer struct{}

func (discardedAnswer) ConsumeProviderSeries(context.Context, execution.ProviderSeriesBatch) error {
	return nil
}

// tryWhole reads the query of attempt whole beside the round that has just been
// answered in parts, when that is due and a permit is free: only so is it known
// that the data has shrunk, or was never too much. Nothing is judged by the
// answer. One that gave its permit back says nothing and is due as before. The
// reading's lock is held.
func (client *Client) tryWhole(attempt queryIdentity, cut *partsCut) {
	before, now := cut.wholeAt, client.now()
	if now.Sub(before) < partsWholeEvery {
		return
	}
	reading, revision := client.parts, attempt.Spec.PlanFacts.QueryRevision
	if !reading.beside(partsWholeWithin, func(ctx context.Context, gaveWay func() bool) {
		completion, err := client.executeRequest(ctx, ctx, queryIdentity{Spec: attempt.Spec, AttemptNo: attempt.AttemptNo,
			SharedSchema: attempt.SharedSchema, Strategies: attempt.Strategies, QueryGroup: attempt.QueryGroup}, discardedAnswer{}, nil)
		answered := err == nil && completion.Completeness == execution.CompletenessFull
		reading.mu.Lock()
		defer reading.mu.Unlock()
		switch {
		case reading.cuts[revision] != cut:
		case answered:
			reading.see(revision, client.now()).merged = true
			delete(reading.cuts, revision)
		case gaveWay():
			cut.wholeAt = before
		}
	}) {
		return
	}
	cut.wholeAt = now
}
