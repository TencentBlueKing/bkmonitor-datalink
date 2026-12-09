// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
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
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// DimensionValues lists the values the dimensions of request's Query Group
// hold, as its provider lists them for the Slot's first physical query
// (execution.DimensionValuesSource): the frozen execution resolved and
// prepared as a read of it is, nothing read, no permit taken - a listing is
// one request of the provider's index, asked once at a Query Group's cold
// start (015 C2 section 4.9, (d)). Every dimension a Query Group is sliced
// on is a group-by of each of its physical queries, so the first lists
// them. A provider that cannot list values is an error.
func (source *Source) DimensionValues(ctx context.Context, request execution.QueryExecutionRequest, dimensions []string, limit int,
	budget time.Duration) (map[string][]string, error) {
	if source == nil {
		return nil, errors.New("alarmd access: an initialized source is required")
	}
	lister, ok := source.provider.(execution.DimensionValuesProvider)
	if !ok {
		return nil, errors.New("alarmd access: the provider lists no dimension values")
	}
	frozen, err := source.plans.ResolveFrozenPlan(ctx, request.Contract)
	if err != nil {
		return nil, fmt.Errorf("alarmd access: resolve frozen plan: %w", err)
	}
	prepared, err := prepare(request.Contract, frozen, source.config.MinReadyDelay, request.Operation != execution.OperationNormal, source.config.LiveReserve)
	if err != nil {
		return nil, err
	}
	if len(prepared.Queries) == 0 {
		return nil, errors.New("alarmd access: a frozen execution of no physical query")
	}
	return lister.DimensionValues(ctx, prepared.Queries[0].Spec, dimensions, limit, budget)
}
