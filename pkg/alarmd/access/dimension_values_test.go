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
	"reflect"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// listingProvider is fakeProvider that lists dimension values: what it was
// asked, and the values it answers.
type listingProvider struct {
	fakeProvider
	values     map[string][]string
	specs      []execution.PhysicalQuerySpec
	dimensions []string
	limit      int
	budget     time.Duration
}

func (provider *listingProvider) DimensionValues(_ context.Context, spec execution.PhysicalQuerySpec, dimensions []string, limit int,
	budget time.Duration) (map[string][]string, error) {
	provider.specs, provider.dimensions, provider.limit, provider.budget = append(provider.specs, spec), dimensions, limit, budget
	return provider.values, nil
}

// A Slot's Query Group's dimension values are listed for its first physical
// query as the Slot would read it - the frozen execution resolved and
// prepared, its spec the one a read sends - and nothing is read: no query
// attempt, no permit. A provider that lists no values is an error, never an
// empty list (015 C2 section 4.9, (d)).
func TestASlotsDimensionValuesAreListedForItsFirstPhysicalQuery(t *testing.T) {
	const settling = 30 * time.Second
	contractRef, frozen, _ := historyAheadExecution(t)
	prepared, err := prepare(contractRef, frozen, settling, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	provider := &listingProvider{values: map[string][]string{"host": {"a", "b"}}}
	permits := &recordingQueryPermits{}
	source, err := NewSource(staticFrozenPlan{plan: frozen}, provider, permits, Config{MinReadyDelay: settling})
	if err != nil {
		t.Fatal(err)
	}
	request := execution.QueryExecutionRequest{Contract: contractRef, Operation: execution.OperationNormal, AttemptNo: 1}
	values, err := source.DimensionValues(context.Background(), request, []string{"host"}, 10000, 2*time.Second)
	if err != nil || !reflect.DeepEqual(values, provider.values) {
		t.Fatalf("DimensionValues = %v, %v; want the provider's %v", values, err, provider.values)
	}
	if len(provider.specs) != 1 || provider.specs[0].Digest != prepared.Queries[0].Spec.Digest ||
		!reflect.DeepEqual(provider.dimensions, []string{"host"}) || provider.limit != 10000 || provider.budget != 2*time.Second {
		t.Fatalf("asked %d specs, dimensions %v, limit %d, budget %v; want the first physical query's, host, 10000, 2s",
			len(provider.specs), provider.dimensions, provider.limit, provider.budget)
	}
	if len(provider.attempts) != 0 || len(permits.attempts) != 0 {
		t.Fatalf("listing the values read %d query attempts and took %d permits, want none", len(provider.attempts), len(permits.attempts))
	}
	unlisting, err := NewSource(staticFrozenPlan{plan: frozen}, &fakeProvider{}, permits, Config{MinReadyDelay: settling})
	if err != nil {
		t.Fatal(err)
	}
	if values, err := unlisting.DimensionValues(context.Background(), request, []string{"host"}, 10000, time.Second); err == nil {
		t.Fatalf("a provider that lists no values listed %v, want an error", values)
	}
}
