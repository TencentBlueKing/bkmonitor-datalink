// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package execution

import (
	"errors"
	"fmt"
)

// EarlierSinks is a sink of a query asked from earlier: beside the series of
// the query's own range it takes each missed round's share, by its place in
// EarlierReads.Reads.
type EarlierSinks interface {
	ProviderSeriesSink
	EarlierSink(round int) EarlierSink
}

// EarlierSink takes a missed round's share of an answer as the provider
// splits it off: the batches and the completion a read of the round's own
// query would have given.
type EarlierSink interface {
	ProviderSeriesSink
	// BeginEarlier starts the share over: the query is sent, or sent again,
	// and what was handed before it is let go.
	BeginEarlier()
	// CompleteEarlier says the share is whole. A share never completed is
	// not one: the answer broke off, or the share did not read as an answer
	// of the round's query.
	CompleteEarlier(ProviderCompletion)
}

// EarlierReads is the missed rounds a physical query is asked from earlier
// for, each by its own physical query and oldest first, and how doing so
// changes the answer. The query's sink takes their shares (EarlierSinks).
type EarlierReads struct {
	Shape EarlierShape
	Reads []PhysicalQuerySpec
}

// Start is the time the query is asked from: the first round's, or the
// query's own start with none.
func (earlier *EarlierReads) Start(own PhysicalQuerySpec) int64 {
	start := own.ProviderRange.Start
	if earlier == nil {
		return start
	}
	for _, read := range earlier.Reads {
		start = min(start, read.ProviderRange.Start)
	}
	return start
}

func (earlier *EarlierReads) validate(own PhysicalQuerySpec) error {
	if earlier == nil {
		return nil
	}
	if len(earlier.Reads) == 0 {
		return errors.New("alarmd execution: a query asked from earlier names the rounds it is for")
	}
	step := own.PlanFacts.RequestStepMillis()
	for _, read := range earlier.Reads {
		// Steps are counted from the start asked for, so one a part of a
		// step earlier moves every bucket of the query's own range.
		back := (own.ProviderRange.Start - read.ProviderRange.Start) * 1000
		if read.PlanFacts.QueryRevision != own.PlanFacts.QueryRevision || back <= 0 || step <= 0 || back%step != 0 {
			return fmt.Errorf("alarmd execution: a missed round reads the same query a whole number of steps earlier, not %d ms of %d", back, step)
		}
	}
	return nil
}
