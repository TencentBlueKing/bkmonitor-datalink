// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package pipelinev2

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	redis "github.com/redis/go-redis/v9"
)

func TestMemoryWindowStateDebounceAndSlidingExpiry(t *testing.T) {
	w := NewMemoryWindowState()
	base := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)

	req1 := DebounceRequest{
		TenantID: "t1", SourceID: "s1", Fingerprint: "fp1",
		PolicyID: "p1", PolicyVersion: 1, RuleID: "r1",
		EventID: "ev-1", At: base, Window: time.Minute, Threshold: 2,
	}
	r1, err := w.RecordDebounce(context.Background(), req1)
	if err != nil || r1.Count != 1 || r1.Allowed {
		t.Fatalf("unexpected r1: %+v err=%v", r1, err)
	}

	// 同 EventID 重复写入不递增计数。
	r1Dup, err := w.RecordDebounce(context.Background(), req1)
	if err != nil || r1Dup.Count != 1 || r1Dup.Allowed {
		t.Fatalf("duplicate event must not increment count: %+v err=%v", r1Dup, err)
	}

	// 超出滑动窗口（61 秒后）旧事件过期，计数重新为 1。
	req2 := req1
	req2.EventID = "ev-2"
	req2.At = base.Add(61 * time.Second)
	r2, err := w.RecordDebounce(context.Background(), req2)
	if err != nil || r2.Count != 1 || r2.Allowed {
		t.Fatalf("expired window should drop ev-1, got %+v err=%v", r2, err)
	}

	// 窗口内再到达 1 条不同 EventID -> count=2 >= threshold=2 放行。
	req3 := req1
	req3.EventID = "ev-3"
	req3.At = base.Add(90 * time.Second)
	r3, err := w.RecordDebounce(context.Background(), req3)
	if err != nil || r3.Count != 2 || !r3.Allowed {
		t.Fatalf("expected allowed count=2, got %+v err=%v", r3, err)
	}

	// ClearDebounce 清除后重新从 1 开始计数。
	if err := w.ClearDebounce(context.Background(), "t1", "s1", "fp1"); err != nil {
		t.Fatalf("ClearDebounce failed: %v", err)
	}
	req4 := req1
	req4.EventID = "ev-4"
	req4.At = base.Add(95 * time.Second)
	r4, err := w.RecordDebounce(context.Background(), req4)
	if err != nil || r4.Count != 1 || r4.Allowed {
		t.Fatalf("expected count=1 after clear, got %+v err=%v", r4, err)
	}
}

func TestMemoryWindowStateConcurrentAggregateElection(t *testing.T) {
	w := NewMemoryWindowState()
	base := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)

	const workers = 16
	var primaries atomic.Int32
	var primaryIDs sync.Map
	var wg sync.WaitGroup

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			res, err := w.ElectAggregatePrimary(context.Background(), AggregateElectRequest{
				TenantID:      "t1",
				PolicyID:      "p-agg",
				PolicyVersion: 1,
				RuleID:        "r1",
				GroupKey:      "group-xyz",
				AlertID:       fmt.Sprintf("alert-%02d", idx),
				At:            base.Add(time.Duration(idx) * time.Millisecond),
				Window:        5 * time.Minute,
			})
			if err != nil {
				t.Errorf("ElectAggregatePrimary failed: %v", err)
				return
			}
			if res.IsPrimary {
				primaries.Add(1)
			}
			primaryIDs.Store(res.PrimaryAlertID, struct{}{})
		}(i)
	}
	wg.Wait()

	if primaries.Load() != 1 {
		t.Fatalf("expected exactly 1 elected primary, got %d", primaries.Load())
	}
	uniqueCount := 0
	primaryIDs.Range(func(_, _ any) bool {
		uniqueCount++
		return true
	})
	if uniqueCount != 1 {
		t.Fatalf("expected all goroutines to observe the same primary, got %d distinct IDs", uniqueCount)
	}
}

type fakeScripter struct {
	mu       sync.Mutex
	lastKeys []string
	lastArgs []any
	result   any
	err      error
}

func (f *fakeScripter) Eval(_ context.Context, _ string, keys []string, args ...any) *redis.Cmd {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastKeys = keys
	f.lastArgs = args
	cmd := redis.NewCmd(context.Background())
	if f.err != nil {
		cmd.SetErr(f.err)
	} else {
		cmd.SetVal(f.result)
	}
	return cmd
}

func (f *fakeScripter) EvalSha(ctx context.Context, sha1 string, keys []string, args ...any) *redis.Cmd {
	return f.Eval(ctx, sha1, keys, args...)
}

func (f *fakeScripter) EvalRO(ctx context.Context, script string, keys []string, args ...any) *redis.Cmd {
	return f.Eval(ctx, script, keys, args...)
}

func (f *fakeScripter) EvalShaRO(ctx context.Context, sha1 string, keys []string, args ...any) *redis.Cmd {
	return f.Eval(ctx, sha1, keys, args...)
}

func (f *fakeScripter) ScriptExists(_ context.Context, hashes ...string) *redis.BoolSliceCmd {
	res := make([]bool, len(hashes))
	for i := range res {
		res[i] = true
	}
	return redis.NewBoolSliceResult(res, nil)
}

func (f *fakeScripter) ScriptLoad(_ context.Context, _ string) *redis.StringCmd {
	return redis.NewStringResult("sha-mock", nil)
}

func TestRedisWindowStateLuaProtocolAndTenantIsolation(t *testing.T) {
	scripter := &fakeScripter{}
	rw := newRedisWindowState(scripter, "linkd:test")
	base := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)

	// 1. RecordDebounce 正常返回与租户哈希标签校验。
	scripter.result = []any{"ok", int64(2)}
	res, err := rw.RecordDebounce(context.Background(), DebounceRequest{
		TenantID: "tenant-a", SourceID: "src-1", Fingerprint: "fp-1",
		PolicyID: "p-1", PolicyVersion: 1, RuleID: "r-1",
		EventID: "ev-1", At: base, Window: time.Minute, Threshold: 2,
	})
	if err != nil {
		t.Fatalf("RecordDebounce failed: %v", err)
	}
	if !res.Allowed || res.Count != 2 {
		t.Fatalf("unexpected debounce result: %+v", res)
	}
	if len(scripter.lastKeys) != 2 || !strings.Contains(scripter.lastKeys[0], "linkd:test:{") {
		t.Fatalf("expected tenant-scoped hash tag keys, got %v", scripter.lastKeys)
	}

	// 2. RecordDebounce 预算超限返回 ErrWindowBudget。
	scripter.result = []any{"budget", int64(0)}
	_, err = rw.RecordDebounce(context.Background(), DebounceRequest{
		TenantID: "tenant-a", SourceID: "src-1", Fingerprint: "fp-1",
		PolicyID: "p-1", PolicyVersion: 1, RuleID: "r-1",
		EventID: "ev-over", At: base, Window: time.Minute, Threshold: 2,
	})
	if !errors.Is(err, ErrWindowBudget) {
		t.Fatalf("expected ErrWindowBudget, got %v", err)
	}

	// 3. ClearDebounce 校验。
	scripter.result = "ok"
	if err := rw.ClearDebounce(context.Background(), "tenant-a", "src-1", "fp-1"); err != nil {
		t.Fatalf("ClearDebounce failed: %v", err)
	}

	// 4. ElectAggregatePrimary 校验。
	scripter.result = []any{int64(0), "alert-primary-1"}
	elect, err := rw.ElectAggregatePrimary(context.Background(), AggregateElectRequest{
		TenantID: "tenant-a", PolicyID: "p-agg", PolicyVersion: 1, RuleID: "r-1",
		GroupKey: "g1", AlertID: "alert-child-2", At: base, Window: 5 * time.Minute,
	})
	if err != nil {
		t.Fatalf("ElectAggregatePrimary failed: %v", err)
	}
	if elect.IsPrimary || elect.PrimaryAlertID != "alert-primary-1" {
		t.Fatalf("unexpected elect result: %+v", elect)
	}

	// 5. InvalidateAggregatePrimary 校验。
	scripter.result = int64(1)
	if err := rw.InvalidateAggregatePrimary(context.Background(), AggregateElectRequest{
		TenantID: "tenant-a", PolicyID: "p-agg", PolicyVersion: 1, RuleID: "r-1",
		GroupKey: "g1", AlertID: "alert-child-2", At: base, Window: 5 * time.Minute,
	}, "alert-primary-1"); err != nil {
		t.Fatalf("InvalidateAggregatePrimary failed: %v", err)
	}
}
