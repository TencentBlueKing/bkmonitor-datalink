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
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// The reads of a retry, a replay or a probe after its first share the window
// begun at AttemptStartedAt: each asks for what is left of it, and one begun
// past it asks no one and completes without an answer. Without one, and for a
// first read whatever it carries, the window is the read's own.
func TestAFollowingReadOfARecoverySharesItsAttemptsWindow(t *testing.T) {
	for _, operation := range []execution.Operation{execution.OperationReplay, execution.OperationRetry, execution.OperationProbe} {
		t.Run(string(operation), func(t *testing.T) {
			contractRef, frozen := frozenExecution(t)
			consumer := frozen.Requirements[0].Consumers[0]
			window := time.Duration(consumer.ConsumerDeadlineUnixMilli-int64(contractRef.Slot.EvaluationTime)*1000-
				consumer.DownstreamExecutionReserveMilliSec) * time.Millisecond
			began := time.UnixMilli(2_000_000_000_000)
			for _, read := range []struct {
				name      string
				following bool
				began     time.Time
				at        time.Duration
				deadline  time.Duration
			}{
				{name: "the first read", began: began.Add(-time.Hour), deadline: window},
				{name: "a read after it", following: true, began: began, at: window / 2, deadline: window},
				{name: "a read after it, no window given", following: true, at: window / 2, deadline: window/2 + window},
				{name: "a read begun as the window ends", following: true, began: began, at: window},
			} {
				provider := &fakeProvider{}
				source, err := NewSource(staticFrozenPlan{plan: frozen}, provider, &recordingQueryPermits{}, Config{MinReadyDelay: time.Second})
				if err != nil {
					t.Fatal(err)
				}
				source.now = func() time.Time { return began.Add(read.at) }
				source.wait = func(context.Context, time.Duration) error { return nil }
				completion, err := source.Execute(context.Background(), execution.QueryExecutionRequest{Contract: contractRef, Operation: operation, AttemptNo: 2,
					FollowingRead: read.following, AttemptStartedAt: read.began}, &recordingConsumer{})
				if err != nil {
					t.Fatalf("%s: %v", read.name, err)
				}
				if read.deadline == 0 {
					if len(provider.attempts) != 0 || len(completion.PhysicalQueries) != 1 ||
						completion.PhysicalQueries[0].Completeness != execution.CompletenessUnavailable {
						t.Fatalf("%s: %d queries sent, completed %+v; want none sent and it completed unavailable", read.name, len(provider.attempts), completion.PhysicalQueries)
					}
					continue
				}
				if want := began.Add(read.deadline).UnixMilli(); len(provider.attempts) != 1 || provider.attempts[0].DeadlineUnixMilli != want {
					t.Fatalf("%s: attempts %+v, want one under the deadline %d", read.name, provider.attempts, want)
				}
			}
		})
	}
}
