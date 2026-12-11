// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package handle

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	redis "github.com/redis/go-redis/v9"
)

func TestFiveLevelArbitration(t *testing.T) {
	base := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)

	t.Run("level 1: priority ASC", func(t *testing.T) {
		winner, ok := Arbitrate([]MatchedHandleRule{
			{PolicyID: "p-high-num", RuleID: "r1", Priority: 20, Action: ActionAutoClose, PolicyUpdatedAt: base.Add(time.Hour)},
			{PolicyID: "p-low-num", RuleID: "r1", Priority: 5, Action: ActionDispatch, PolicyUpdatedAt: base},
		})
		if !ok || winner.PolicyID != "p-low-num" {
			t.Fatalf("expected priority 5 to win, got %+v", winner)
		}
	})

	t.Run("level 2: action rank auto_close > auto_heal > create_ticket > dispatch", func(t *testing.T) {
		rules := []MatchedHandleRule{
			{PolicyID: "p-disp", RuleID: "r1", Priority: 10, Action: ActionDispatch, PolicyUpdatedAt: base.Add(3 * time.Hour)},
			{PolicyID: "p-ticket", RuleID: "r1", Priority: 10, Action: ActionCreateTicket, PolicyUpdatedAt: base.Add(2 * time.Hour)},
			{PolicyID: "p-heal", RuleID: "r1", Priority: 10, Action: ActionAutoHeal, PolicyUpdatedAt: base.Add(time.Hour)},
			{PolicyID: "p-close", RuleID: "r1", Priority: 10, Action: ActionAutoClose, PolicyUpdatedAt: base},
		}
		winner, ok := Arbitrate(rules)
		if !ok || winner.Action != ActionAutoClose {
			t.Fatalf("expected auto_close to win, got %+v", winner)
		}
		winner2, _ := Arbitrate(rules[:3])
		if winner2.Action != ActionAutoHeal {
			t.Fatalf("expected auto_heal to beat create_ticket and dispatch, got %+v", winner2)
		}
		winner3, _ := Arbitrate(rules[:2])
		if winner3.Action != ActionCreateTicket {
			t.Fatalf("expected create_ticket to beat dispatch, got %+v", winner3)
		}
	})

	t.Run("level 3: updated_at DESC", func(t *testing.T) {
		winner, ok := Arbitrate([]MatchedHandleRule{
			{PolicyID: "p-a", RuleID: "r1", Priority: 10, Action: ActionDispatch, PolicyUpdatedAt: base},
			{PolicyID: "p-z", RuleID: "r9", Priority: 10, Action: ActionDispatch, PolicyUpdatedAt: base.Add(time.Minute)},
		})
		if !ok || winner.PolicyID != "p-z" {
			t.Fatalf("expected newer updated_at to win, got %+v", winner)
		}
	})

	t.Run("level 4: policy_id ASC", func(t *testing.T) {
		winner, ok := Arbitrate([]MatchedHandleRule{
			{PolicyID: "policy-b", RuleID: "r-a", Priority: 10, Action: ActionDispatch, PolicyUpdatedAt: base},
			{PolicyID: "policy-a", RuleID: "r-z", Priority: 10, Action: ActionDispatch, PolicyUpdatedAt: base},
		})
		if !ok || winner.PolicyID != "policy-a" {
			t.Fatalf("expected policy-a to win, got %+v", winner)
		}
	})

	t.Run("level 5: rule_id ASC", func(t *testing.T) {
		winner, ok := Arbitrate([]MatchedHandleRule{
			{PolicyID: "policy-a", RuleID: "rule-02", Priority: 10, Action: ActionDispatch, PolicyUpdatedAt: base},
			{PolicyID: "policy-a", RuleID: "rule-01", Priority: 10, Action: ActionDispatch, PolicyUpdatedAt: base},
		})
		if !ok || winner.RuleID != "rule-01" {
			t.Fatalf("expected rule-01 to win, got %+v", winner)
		}
	})

	t.Run("empty returns false", func(t *testing.T) {
		if _, ok := Arbitrate(nil); ok {
			t.Fatalf("expected false for empty slice")
		}
	})
}

func TestRenderTemplate(t *testing.T) {
	alert := AlertView{
		BKTenantID: "t1",
		AlertID:    "a1",
		Severity:   "critical",
		Title:      "CPU High",
		Object:     "10.0.0.1",
		Dimensions: map[string]any{"ip": "10.0.0.1", "zone": "sz"},
		ExtraData:  map[string]any{"region": "ap-guangzhou"},
	}

	got, err := RenderTemplate("[{{severity}}] {{name}} on {{object}} ({{dimensions.zone}}/{{extra_data.region}})", alert.LookupField)
	if err != nil {
		t.Fatalf("RenderTemplate failed: %v", err)
	}
	want := "[critical] CPU High on 10.0.0.1 (sz/ap-guangzhou)"
	if got != want {
		t.Fatalf("unexpected template output: got %q want %q", got, want)
	}

	// 拒绝 Jinja 脚本与管道语法
	for _, bad := range []string{"{% if true %}x{% endif %}", "{{ name | upper }}"} {
		if _, err := RenderTemplate(bad, alert.LookupField); !errors.Is(err, ErrInvalidInput) {
			t.Fatalf("expected ErrInvalidInput for %q, got %v", bad, err)
		}
	}
}

func TestMemoryLeaseManager(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	clock := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	mgr := NewMemoryLeaseManager(clock)

	l1, err := mgr.Acquire(ctx, "t1", "a1", 30*time.Second)
	if err != nil {
		t.Fatalf("Acquire l1: %v", err)
	}
	// 同租户同告警互斥
	if _, err := mgr.Acquire(ctx, "t1", "a1", 30*time.Second); !errors.Is(err, ErrLeaseBusy) {
		t.Fatalf("expected ErrLeaseBusy, got %v", err)
	}
	// 不同租户同告警互不阻塞
	l2, err := mgr.Acquire(ctx, "t2", "a1", 30*time.Second)
	if err != nil {
		t.Fatalf("Acquire l2 (different tenant): %v", err)
	}
	if err := mgr.Release(ctx, l2); err != nil {
		t.Fatalf("Release l2: %v", err)
	}

	// 续租与过期接管
	if err := mgr.Renew(ctx, l1, 60*time.Second); err != nil {
		t.Fatalf("Renew l1: %v", err)
	}
	mu.Lock()
	now = now.Add(61 * time.Second)
	mu.Unlock()

	if err := mgr.Renew(ctx, l1, 30*time.Second); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("expected ErrLeaseLost after expiry, got %v", err)
	}
	l3, err := mgr.Acquire(ctx, "t1", "a1", 30*time.Second)
	if err != nil {
		t.Fatalf("Acquire l3 after expiry: %v", err)
	}
	// 旧 token 不可释放新持有者的租约
	if err := mgr.Release(ctx, l1); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("expected ErrLeaseLost releasing stale token, got %v", err)
	}
	if err := mgr.Release(ctx, l3); err != nil {
		t.Fatalf("Release l3: %v", err)
	}
}

type fakeLeaseRedis struct {
	mu   sync.Mutex
	data map[string]string
}

func (f *fakeLeaseRedis) SetNX(ctx context.Context, key string, value any, _ time.Duration) *redis.BoolCmd {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.data == nil {
		f.data = make(map[string]string)
	}
	if _, exists := f.data[key]; exists {
		return redis.NewBoolResult(false, nil)
	}
	f.data[key] = value.(string)
	return redis.NewBoolResult(true, nil)
}

func (f *fakeLeaseRedis) Eval(ctx context.Context, script string, keys []string, args ...any) *redis.Cmd {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := keys[0]
	token := args[0].(string)
	cur, ok := f.data[key]
	if !ok || cur != token {
		return redis.NewCmdResult(int64(0), nil)
	}
	if script == leaseReleaseScript {
		delete(f.data, key)
	}
	return redis.NewCmdResult(int64(1), nil)
}

func TestRedisLeaseManagerWithFakeClient(t *testing.T) {
	ctx := context.Background()
	fake := &fakeLeaseRedis{}
	mgr := &RedisLeaseManager{client: fake, keyPrefix: "linkd:handle:lease"}

	lease, err := mgr.Acquire(ctx, "tenant-a", "alert-1", 30*time.Second)
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	if lease.Key != "linkd:handle:lease:tenant-a:alert-1" {
		t.Fatalf("unexpected tenant-scoped lease key: %q", lease.Key)
	}
	if _, err := mgr.Acquire(ctx, "tenant-a", "alert-1", 30*time.Second); !errors.Is(err, ErrLeaseBusy) {
		t.Fatalf("expected ErrLeaseBusy, got %v", err)
	}
	if err := mgr.Renew(ctx, lease, 30*time.Second); err != nil {
		t.Fatalf("Renew: %v", err)
	}
	if err := mgr.Release(ctx, lease); err != nil {
		t.Fatalf("Release: %v", err)
	}
	if err := mgr.Release(ctx, lease); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("expected ErrLeaseLost on second release, got %v", err)
	}
}
