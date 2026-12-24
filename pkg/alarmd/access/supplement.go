// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2025 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package access

import (
	"context"
	"errors"
	"fmt"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// KeptRead is a later read of one Slot's frozen physical queries, kept for a
// supplement of the Slot: the series of each query that the supplement is
// to evaluate, as the provider delivered them.
//
// It is what a supplement runs on instead of a query. The supplement is
// decided from the same read that found its series late, so the query
// service is asked once for both, and the read is replayed through the same
// series admission a first read goes through.
type KeptRead interface {
	// Replay delivers the kept series of one physical query, in the order
	// they were read, and returns the query's completion restated for what
	// it delivered: its delivery accumulated over those series alone, or
	// empty when it kept none. An error means the query was not kept.
	Replay(ctx context.Context, spec execution.PhysicalQuerySpec, sink execution.ProviderSeriesSink) (execution.ProviderCompletion, error)
	// Keeps says whether the read holds the physical query of digest.
	Keeps(digest execution.PhysicalQueryDigest) bool
}

type keptReadKey struct{}

// WithKeptRead gives a supplement execution the read it runs on.
func WithKeptRead(ctx context.Context, read KeptRead) context.Context {
	return context.WithValue(ctx, keptReadKey{}, read)
}

// KeptReadOf is the read WithKeptRead gave ctx, if any.
func KeptReadOf(ctx context.Context) (KeptRead, bool) {
	read, found := ctx.Value(keptReadKey{}).(KeptRead)
	return read, found && read != nil
}

// executeSupplement runs a supplement of a Slot on the read kept for it.
//
// Nothing here waits or queries: the Slot's data was ready when it was read,
// and it was read by the lookback under its own permits. So there is no
// readiness wait, no query permit and no recovery channel, and the read is
// not a first read the lookback could take. What is the same as a Slot's
// execution is what decides what the worker receives: the frozen plan of the
// Slot, planned as the Slot planned it - a consumer whose frozen budget ends
// before its data is ready was set aside by the Slot and is set aside here,
// since a supplement decides nothing the Slot would not have - and the
// series admission of every Plan's target. The admission and series-pulled
// counters are not fed: they count what the Slots of this process read, and
// a replay reads nothing.
// PlannedExecution is the header a Slot frozen as contract is executed
// under and the physical queries it plans, each with requirements: what the
// lookback reads a Slot its previous owner handed over again by (014 B4
// H1) - the queries that Slot's supplement then plans and finds kept, and
// the Plans whose stable segments say which series it keeps.
func (source *Source) PlannedExecution(ctx context.Context, contract execution.FrozenExecutionContractRef) (
	execution.InternalExecutionHeader, []execution.PhysicalQuerySpec, error) {
	if source == nil {
		return execution.InternalExecutionHeader{}, nil, errors.New("alarmd access: initialized source is required")
	}
	frozen, err := source.plans.ResolveFrozenPlan(ctx, contract)
	if err != nil {
		return execution.InternalExecutionHeader{}, nil, fmt.Errorf("alarmd access: resolve frozen plan: %w", err)
	}
	frozen.Skips = source.planSkips(ctx, contract, frozen, false)
	prepared, err := prepare(contract, frozen, source.config.MinReadyDelay, false, source.config.LiveReserve)
	if err != nil {
		return execution.InternalExecutionHeader{}, nil, err
	}
	var specs []execution.PhysicalQuerySpec
	for _, query := range prepared.Queries {
		if len(query.Requirements) != 0 {
			specs = append(specs, query.Spec)
		}
	}
	return prepared.Header, specs, nil
}

func (source *Source) executeSupplement(
	ctx context.Context,
	request execution.QueryExecutionRequest,
	consumer execution.QueryExecutionConsumer,
) (execution.QueryExecutionCompletion, error) {
	read, found := KeptReadOf(ctx)
	if !found {
		return execution.QueryExecutionCompletion{}, errors.New("alarmd access: a supplement runs on a kept read, and none was given")
	}
	frozen, err := source.plans.ResolveFrozenPlan(ctx, request.Contract)
	if err != nil {
		return execution.QueryExecutionCompletion{}, fmt.Errorf("alarmd access: resolve frozen plan: %w", err)
	}
	// The Plans the Slot's read skipped for a table's salt switchover are skipped here too: a late series of one is not
	// evaluated at the Slot's time on a read reaching across the switchover (016 section 5.7). The Slot's attempt
	// counted the decision; this takes it uncounted.
	frozen.Skips = source.planSkips(ctx, request.Contract, frozen, false)
	prepared, err := prepare(request.Contract, frozen, source.config.MinReadyDelay, false, source.config.LiveReserve)
	if err != nil {
		return execution.QueryExecutionCompletion{}, err
	}
	// Every query the Slot plans has to be the one kept, asked before
	// anything is handed to the worker: a query the read does not hold
	// would stop the supplement halfway, and a supplement either runs
	// whole or not at all.
	for _, query := range prepared.Queries {
		if len(query.Requirements) != 0 && !read.Keeps(query.Spec.Digest) {
			// Both digests, planned and kept: whether the Slot's query was
			// planned again differently or the read kept another query is
			// what the next occurrence has to tell apart.
			kept := execution.PhysicalQueryDigest("")
			if digested, ok := read.(interface {
				Digest() execution.PhysicalQueryDigest
			}); ok {
				kept = digested.Digest()
			}
			return execution.QueryExecutionCompletion{}, fmt.Errorf("%w: planned query %s, kept %s",
				execution.ErrSupplementKeptReadAbsent, query.Spec.Digest, kept)
		}
	}
	if err := consumer.Begin(ctx, prepared.Header); err != nil {
		return execution.QueryExecutionCompletion{}, err
	}
	scopes := buildPlanScopes(prepared.Header.DuePlans, consumer.ResolvedTargets(), consumer.ResolvedScopeGroups())
	completion := execution.QueryExecutionCompletion{PhysicalQueries: make([]execution.PhysicalQueryCompletion, 0, len(prepared.Queries))}
	for _, query := range prepared.Queries {
		if len(query.Requirements) == 0 {
			completion = completeReadinessInvalidQuery(completion, query, request.AttemptNo)
			continue
		}
		adapter := &seriesAdapter{consumer: consumer, query: query, attemptNo: request.AttemptNo,
			admission: source.config.Admission, scopes: scopes}
		replayed, err := read.Replay(ctx, query.Spec, adapter)
		if err != nil {
			return execution.QueryExecutionCompletion{}, fmt.Errorf("alarmd access: replay kept read: %w", err)
		}
		if !trustedProviderCompletion(query.Spec.Digest, replayed) {
			return execution.QueryExecutionCompletion{}, errors.New("alarmd access: kept read returned an untrusted completion")
		}
		completion = appendQueryCompletion(completion, query, adapter.reconcileCompletion(replayed), request.AttemptNo)
	}
	completion.AllRequiredCompleted = true
	return completion, nil
}
