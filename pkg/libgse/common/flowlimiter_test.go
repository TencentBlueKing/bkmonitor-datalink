// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package common

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestValidateAndNormalizeRateLimit(t *testing.T) {
	// 1. Legacy flowlimit converts cleanly when rate_limit is not explicitly set.
	norm, err := ValidateAndNormalizeRateLimit(2097152, RateLimitConfig{})
	if err != nil {
		t.Fatalf("unexpected error for legacy flowlimit: %v", err)
	}
	if norm.BytesPerSec != 2097152 {
		t.Fatalf("BytesPerSec = %d, want 2097152", norm.BytesPerSec)
	}
	if norm.RecoveryExitIdleWindow != DefaultRecoveryExitIdleWindow ||
		norm.RecoveryBacklogThresholdBytes != DefaultRecoveryBacklogThresholdBytes ||
		norm.RecoveryMaxDuration != DefaultRecoveryMaxDuration {
		t.Fatalf("defaults not populated: %+v", norm)
	}

	// 2. Conflict between legacy flowlimit and explicit rate_limit fields must fail.
	for _, rc := range []RateLimitConfig{
		{BytesPerSec: 1024},
		{RecoveryBytesPerSec: 1024},
		{BurstBytes: 1024},
		{QPS: 10},
	} {
		if _, err := ValidateAndNormalizeRateLimit(1024, rc); err == nil {
			t.Fatalf("expected conflict error for flowlimit + %+v", rc)
		}
	}

	// 3. Legacy flowlimit alongside template default recovery window/threshold/max_duration is allowed.
	if _, err := ValidateAndNormalizeRateLimit(1024, RateLimitConfig{
		RecoveryExitIdleWindow:        DefaultRecoveryExitIdleWindow,
		RecoveryBacklogThresholdBytes: DefaultRecoveryBacklogThresholdBytes,
		RecoveryMaxDuration:           DefaultRecoveryMaxDuration,
	}); err != nil {
		t.Fatalf("unexpected error for legacy flowlimit with default windows: %v", err)
	}

	// 4. burst_bytes alone without any rate limit must fail.
	if _, err := ValidateAndNormalizeRateLimit(0, RateLimitConfig{BurstBytes: 4096}); err == nil {
		t.Fatal("expected error when burst_bytes is set without rate limit")
	}

	// 5. recovery_max_duration smaller than recovery_exit_idle_window is clamped safely.
	norm, err = ValidateAndNormalizeRateLimit(0, RateLimitConfig{
		RecoveryBytesPerSec:    1024,
		RecoveryExitIdleWindow: 45 * time.Second,
		RecoveryMaxDuration:    20 * time.Second,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if norm.RecoveryMaxDuration != 45*time.Second {
		t.Fatalf("RecoveryMaxDuration = %s, want 45s", norm.RecoveryMaxDuration)
	}
}

func TestAdaptiveFlowLimiterColdStartAndSteadyMode(t *testing.T) {
	// Case A: Cold start with known no-backlog stays unthrottled.
	flNoBacklog := NewAdaptiveFlowLimiter(RateLimitConfig{
		BytesPerSec:         0,
		RecoveryBytesPerSec: 2 * 1024 * 1024,
	})
	flNoBacklog.SetBacklogChecker(func() (bool, bool) { return false, true })
	if err := flNoBacklog.Wait(context.Background(), 1024, nil, nil); err != nil {
		t.Fatalf("Wait failed: %v", err)
	}
	if flNoBacklog.IsRecoveryActive() {
		t.Fatal("expected recovery throttling to remain inactive when cold-start backlog is false/known")
	}

	// Case B: Cold start with backlog=true activates temporary throttling immediately.
	flWithBacklog := NewAdaptiveFlowLimiter(RateLimitConfig{
		BytesPerSec:         0,
		RecoveryBytesPerSec: 2 * 1024 * 1024,
	})
	flWithBacklog.SetBacklogChecker(func() (bool, bool) { return true, true })
	if err := flWithBacklog.Wait(context.Background(), 1024, nil, nil); err != nil {
		t.Fatalf("Wait failed: %v", err)
	}
	if !flWithBacklog.IsRecoveryActive() {
		t.Fatal("expected cold-start with backlog=true to activate recovery throttling")
	}

	// Case C: Cold start with known=false activates conservatively.
	flUnknown := NewAdaptiveFlowLimiter(RateLimitConfig{
		BytesPerSec:         0,
		RecoveryBytesPerSec: 2 * 1024 * 1024,
	})
	flUnknown.SetBacklogChecker(func() (bool, bool) { return false, false })
	if err := flUnknown.Wait(context.Background(), 1024, nil, nil); err != nil {
		t.Fatalf("Wait failed: %v", err)
	}
	if !flUnknown.IsRecoveryActive() {
		t.Fatal("expected cold-start with known=false to activate recovery throttling conservatively")
	}
}

func TestAdaptiveFlowLimiterSafeExitPreventFalseClearAndAllowBursts(t *testing.T) {
	var mu sync.Mutex
	now := time.Unix(1700000000, 0)
	advance := func(d time.Duration) {
		mu.Lock()
		now = now.Add(d)
		mu.Unlock()
	}

	var hasBacklog atomic.Bool
	var known atomic.Bool
	hasBacklog.Store(true)
	known.Store(true)

	fl := NewAdaptiveFlowLimiter(RateLimitConfig{
		BytesPerSec:            0,
		RecoveryBytesPerSec:    2 * 1024 * 1024,
		BurstBytes:             2 * 1024 * 1024,
		RecoveryExitIdleWindow: 30 * time.Second,
		RecoveryMaxDuration:    10 * time.Minute,
	})
	fl.SetClock(func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	})
	fl.SetBacklogChecker(func() (bool, bool) {
		return hasBacklog.Load(), known.Load()
	})

	fl.ActivateRecovery()
	fl.OnWriteSuccess() // t=0s: starts 30s protection window

	// Simulate 60s upstream pause while disk backlog stays above threshold (> 30s window).
	for i := 0; i < 6; i++ {
		advance(10 * time.Second)
		fl.OnWriteSuccess()
		if !fl.IsRecoveryActive() {
			t.Fatalf("step %d: exited early while hasBacklog=true", i)
		}
	}

	// Known=false must reset consecutive low-backlog counter and keep protection active.
	hasBacklog.Store(false)
	for i := 0; i < 2; i++ {
		advance(10 * time.Second)
		fl.OnWriteSuccess()
	}
	known.Store(false)
	advance(10 * time.Second)
	fl.OnWriteSuccess() // resets counter
	if !fl.IsRecoveryActive() {
		t.Fatal("expected known=false to prevent recovery exit")
	}

	// Now known=true, hasBacklog=false continuously; even if normal bursts trigger
	// throttled Wait() (3 MiB on 2 MiB burst), 3 consecutive low-backlog checks exit recovery!
	known.Store(true)
	for i := 0; i < 2; i++ {
		if err := fl.Wait(context.Background(), 2*1024*1024+1024, nil, nil); err != nil {
			t.Fatalf("burst Wait failed: %v", err)
		}
		advance(10 * time.Second)
		fl.OnWriteSuccess()
		if !fl.IsRecoveryActive() {
			t.Fatalf("exited before 3 consecutive low-backlog checks (check %d)", i+1)
		}
	}
	advance(10 * time.Second)
	fl.OnWriteSuccess()
	if fl.IsRecoveryActive() {
		t.Fatal("expected recovery throttling to exit cleanly after 3 consecutive low-backlog checks despite bursts")
	}
}

func TestAdaptiveFlowLimiterMaxDurationFallbackAndReset(t *testing.T) {
	var mu sync.Mutex
	now := time.Unix(1700000000, 0)
	advance := func(d time.Duration) {
		mu.Lock()
		now = now.Add(d)
		mu.Unlock()
	}

	fl := NewAdaptiveFlowLimiter(RateLimitConfig{
		BytesPerSec:            0,
		RecoveryBytesPerSec:    2 * 1024 * 1024,
		RecoveryExitIdleWindow: 30 * time.Second,
		RecoveryMaxDuration:    10 * time.Minute,
	})
	fl.SetClock(func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	})
	// Continuous backlog > threshold so low-backlog check never succeeds.
	fl.SetBacklogChecker(func() (bool, bool) { return true, true })

	fl.ActivateRecovery()
	// Disconnect itself lasts 25 minutes (> RecoveryMaxDuration=10m) before first write succeeds.
	advance(25 * time.Minute)
	if !fl.IsRecoveryActive() {
		t.Fatal("recovery throttling should still be active before first write succeeds")
	}

	// First frame succeeds at t=25m: timer MUST start here, NOT at disconnect!
	fl.OnWriteSuccess()
	if !fl.IsRecoveryActive() {
		t.Fatal("expected recovery throttling to remain active right after first write success")
	}

	// 9m50s later: still active.
	advance(9*time.Minute + 50*time.Second)
	fl.OnWriteSuccess()
	if !fl.IsRecoveryActive() {
		t.Fatal("expected recovery throttling to remain active before 10m max duration")
	}

	// Reaches 10m after first success: force-exit fires.
	beforeForceExit := metricGseClientRecoveryForceExitTotal.Get()
	advance(10 * time.Second)
	fl.OnWriteSuccess()
	if fl.IsRecoveryActive() {
		t.Fatal("expected force exit once recovery_max_duration elapsed")
	}
	if got := metricGseClientRecoveryForceExitTotal.Get(); got != beforeForceExit+1 {
		t.Fatalf("force_exit metric = %d, want %d", got, beforeForceExit+1)
	}

	// Another disconnect resets the timer cleanly for another full window.
	fl.ActivateRecovery()
	fl.OnWriteSuccess()
	advance(5 * time.Minute)
	fl.OnWriteSuccess()
	if !fl.IsRecoveryActive() {
		t.Fatal("expected re-activation to reset max duration timer")
	}
}

func TestAdaptiveFlowLimiterOversizedFrameCtrlAndCancel(t *testing.T) {
	// Low rate + tiny burst to exercise chunked oversized-frame quota + ctrl priority + ctx cancel.
	fl := NewAdaptiveFlowLimiter(RateLimitConfig{
		BytesPerSec:         10000, // 10 KB/s
		RecoveryBytesPerSec: 10000,
		BurstBytes:          100, // 100 B burst
		MaxFrameBytes:       250,
	})
	fl.SetBacklogChecker(func() (bool, bool) { return false, true })

	ctrlCh := make(chan struct{}, 1)
	var ctrlFlushed atomic.Int64
	go func() {
		time.Sleep(10 * time.Millisecond)
		ctrlCh <- struct{}{}
	}()

	// Frame size 350 > burst 100 must succeed via chunked Wait (~25ms at 10 KB/s).
	if err := fl.Wait(context.Background(), 350, ctrlCh, func() {
		ctrlFlushed.Add(1)
	}); err != nil {
		t.Fatalf("oversized frame Wait failed: %v", err)
	}
	if ctrlFlushed.Load() < 1 {
		t.Fatal("expected control callback to be invoked during rate-limit wait")
	}

	// Context cancellation interrupts long wait immediately.
	slowFL := NewAdaptiveFlowLimiter(RateLimitConfig{
		BytesPerSec: 100, // very slow
		BurstBytes:  10,
	})
	// Drain initial burst.
	if err := slowFL.Wait(context.Background(), 10, nil, nil); err != nil {
		t.Fatalf("initial Wait failed: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(15 * time.Millisecond)
		cancel()
	}()
	start := time.Now()
	err := slowFL.Wait(ctx, 1000, nil, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Wait error = %v, want context.Canceled", err)
	}
	if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
		t.Fatalf("cancelled Wait took too long: %s", elapsed)
	}
}
