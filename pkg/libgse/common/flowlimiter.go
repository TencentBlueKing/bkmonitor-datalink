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
	"fmt"
	"sync"
	"time"

	"github.com/elastic/beats/libbeat/logp"
	beatsmonitoring "github.com/elastic/beats/libbeat/monitoring"
	"golang.org/x/time/rate"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/libgse/monitoring"
)

const (
	DefaultRecoveryExitIdleWindow        = 30 * time.Second
	DefaultRecoveryCheckInterval         = 10 * time.Second
	DefaultRecoveryBacklogThresholdBytes = int64(10 * 1024 * 1024)
	DefaultRecoveryMaxDuration           = 10 * time.Minute
	defaultRecoveryConsecutiveChecks     = 3
)

var (
	metricGseClientRecoveryThrottling     = monitoring.NewInt("gse_client_recovery_throttling", beatsmonitoring.Gauge)
	metricGseClientRecoveryForceExitTotal = monitoring.NewInt("gse_client_recovery_force_exit_total")
	metricGseClientRateLimitWaitMs        = monitoring.NewInt("gse_client_rate_limit_wait_ms")
	metricGseClientRateLimitThrottled     = monitoring.NewInt("gse_client_rate_limit_throttled")
)

// bytesRatio 等比缩小 b，即 1KB 表示 1 个 token
// 最少保证有 1 个 token
func bytesRatio(b int) int {
	n := b / 1024
	if n <= 0 {
		n = 1
	}
	return n
}

// FlowLimiter 保留兼容旧版阻塞式字节限流器（legacy 非可靠模式及存量调用方使用）。
type FlowLimiter struct {
	n        int
	consumed int
	limiter  *rate.Limiter
}

func NewFlowLimiter(bytesRate int) *FlowLimiter {
	n := bytesRatio(bytesRate)
	fl := &FlowLimiter{
		n:       n,
		limiter: rate.NewLimiter(rate.Limit(n), n),
	}
	return fl
}

func (fl *FlowLimiter) Consume(n int) {
	now := time.Now()
	fl.consumed += n
	tokens := bytesRatio(n)

	// 确保不能超过 limiter/burst 否则会触发无限等待
	if tokens > fl.n {
		tokens = fl.n
	}

	time.Sleep(fl.limiter.ReserveN(now, tokens).DelayFrom(now))
}

// BacklogChecker 由上游采集器注入，用于评估本地磁盘未读积压与队列水位。
// known 为 false 时表示上游暂不可评估，限速器保守维持恢复期保护。
type BacklogChecker func() (hasBacklog bool, known bool)

// RateLimitConfig 统一流控配置（独立对象键 `rate_limit`）。
type RateLimitConfig struct {
	// 平时常驻上限（默认 0 表示平时不限速，不误伤正常采集大流量；有常驻兜底需求时可按需配置）
	BytesPerSec int64 `config:"bytes_per_sec"`
	// 断连/阻塞恢复期及带积压冷启动期的临时恒定限速上限（Bytes/s，<=0 不启用；持续低积压后自动解除）
	RecoveryBytesPerSec int64 `config:"recovery_bytes_per_sec"`
	// 令牌桶突发上限（Bytes），缺省默认等于当前生效的字节速率上限（建议 <= 1 秒配额）
	BurstBytes    int64 `config:"burst_bytes"`
	MaxFrameBytes int64 `config:"max_frame_bytes"` // 可选：单帧超限观测告警阈值（超 burst 时走分片扣减，不报错）
	QPS           int   `config:"qps"`             // 可选：包速率上限（Packages/s），<=0 不限

	// 临时限速自动解除参数（基于持续真实低积压判据，允许正常周期突发 + 最大时长兜底）
	RecoveryExitIdleWindow        time.Duration `config:"recovery_exit_idle_window"`        // 最短保护观察期，默认 30s（按 10s 步长连续 3 次低积压达标）
	RecoveryBacklogThresholdBytes int64         `config:"recovery_backlog_threshold_bytes"` // 上游磁盘未读积压低水位阈值，默认 10 MiB
	RecoveryMaxDuration           time.Duration `config:"recovery_max_duration"`            // 恢复期临时限速最大持续时长兜底，默认 10m
}

// HasExplicitRateLimit 判断新版 `rate_limit` 是否显式配置了核心限速参数（用于新旧限流冲突校验）。
func (c RateLimitConfig) HasExplicitRateLimit() bool {
	return c.BytesPerSec > 0 || c.RecoveryBytesPerSec > 0 || c.BurstBytes > 0 || c.QPS > 0
}

// Enabled 判断是否配置了任意生效限速（常驻上限、恢复期上限或 QPS）。
func (c RateLimitConfig) Enabled() bool {
	return c.BytesPerSec > 0 || c.RecoveryBytesPerSec > 0 || c.QPS > 0
}

// ValidateAndNormalizeRateLimit 校验新旧限流配置并填充默认值。
func ValidateAndNormalizeRateLimit(legacyFlowLimit int64, rc RateLimitConfig) (RateLimitConfig, error) {
	if legacyFlowLimit < 0 {
		return rc, fmt.Errorf("flowlimit must not be negative: %d", legacyFlowLimit)
	}
	if rc.BytesPerSec < 0 || rc.RecoveryBytesPerSec < 0 || rc.BurstBytes < 0 ||
		rc.MaxFrameBytes < 0 || rc.QPS < 0 || rc.RecoveryExitIdleWindow < 0 ||
		rc.RecoveryBacklogThresholdBytes < 0 || rc.RecoveryMaxDuration < 0 {
		return rc, errors.New("rate_limit fields must not be negative")
	}
	if legacyFlowLimit > 0 && rc.HasExplicitRateLimit() {
		return rc, errors.New("conflict: legacy flowlimit and rate_limit cannot be configured together")
	}
	if legacyFlowLimit > 0 {
		rc.BytesPerSec = legacyFlowLimit
	}
	if rc.BurstBytes > 0 && rc.BytesPerSec <= 0 && rc.RecoveryBytesPerSec <= 0 {
		return rc, errors.New("rate_limit.burst_bytes requires positive bytes_per_sec or recovery_bytes_per_sec")
	}
	if rc.RecoveryExitIdleWindow == 0 {
		rc.RecoveryExitIdleWindow = DefaultRecoveryExitIdleWindow
	}
	if rc.RecoveryBacklogThresholdBytes == 0 {
		rc.RecoveryBacklogThresholdBytes = DefaultRecoveryBacklogThresholdBytes
	}
	if rc.RecoveryMaxDuration == 0 {
		rc.RecoveryMaxDuration = DefaultRecoveryMaxDuration
	}
	if rc.RecoveryMaxDuration < rc.RecoveryExitIdleWindow {
		logp.Warn("rate_limit.recovery_max_duration (%s) < recovery_exit_idle_window (%s), clamping to %s",
			rc.RecoveryMaxDuration, rc.RecoveryExitIdleWindow, rc.RecoveryExitIdleWindow)
		rc.RecoveryMaxDuration = rc.RecoveryExitIdleWindow
	}
	return rc, nil
}

// AdaptiveFlowLimiter 支持平时不限速、断连恢复/带积压冷启动临时恒定限速、
// 持续低积压安全解除、recovery_max_duration 兜底、大包分片、退出可中断与控制帧优先调度。
type AdaptiveFlowLimiter struct {
	mu sync.Mutex

	cfg           RateLimitConfig
	steadyByteLim *rate.Limiter
	steadyBurst   int64
	recoveryLim   *rate.Limiter
	recoveryBurst int64
	qpsLim        *rate.Limiter

	recoveryActive         bool
	recoveryEpoch          uint64
	coldStartChecked       bool
	recoveryFirstSuccessAt time.Time
	lastCheckAt            time.Time
	consecutiveLowBacklog  int
	backlogChecker         BacklogChecker
	checkInterval          time.Duration
	nowFn                  func() time.Time
}

// NewAdaptiveFlowLimiter 根据规范化后的配置创建流控器。
func NewAdaptiveFlowLimiter(cfg RateLimitConfig) *AdaptiveFlowLimiter {
	norm, err := ValidateAndNormalizeRateLimit(0, cfg)
	if err == nil {
		cfg = norm
	}

	fl := &AdaptiveFlowLimiter{
		cfg:           cfg,
		checkInterval: DefaultRecoveryCheckInterval,
		nowFn:         time.Now,
	}
	if cfg.BytesPerSec > 0 {
		fl.steadyBurst = effectiveBurstBytes(cfg.BytesPerSec, cfg.BurstBytes)
		fl.steadyByteLim = rate.NewLimiter(rate.Limit(cfg.BytesPerSec), int(fl.steadyBurst))
	}
	if cfg.RecoveryBytesPerSec > 0 {
		fl.recoveryBurst = effectiveBurstBytes(cfg.RecoveryBytesPerSec, cfg.BurstBytes)
		fl.recoveryLim = rate.NewLimiter(rate.Limit(cfg.RecoveryBytesPerSec), int(fl.recoveryBurst))
	}
	if cfg.QPS > 0 {
		fl.qpsLim = rate.NewLimiter(rate.Limit(cfg.QPS), cfg.QPS)
	}
	return fl
}

func effectiveBurstBytes(ratePerSec, configuredBurst int64) int64 {
	if configuredBurst > 0 {
		return configuredBurst
	}
	return ratePerSec
}

// Config 返回生效后的流控配置副本。
func (fl *AdaptiveFlowLimiter) Config() RateLimitConfig {
	fl.mu.Lock()
	defer fl.mu.Unlock()
	return fl.cfg
}

// SetBacklogChecker 注册上游磁盘与队列积压检测回调。
func (fl *AdaptiveFlowLimiter) SetBacklogChecker(fn BacklogChecker) {
	fl.mu.Lock()
	fl.backlogChecker = fn
	fl.mu.Unlock()
}

// SetClock 覆盖内部时钟函数（仅用于确定性单元测试）。
func (fl *AdaptiveFlowLimiter) SetClock(fn func() time.Time) {
	fl.mu.Lock()
	if fn != nil {
		fl.nowFn = fn
	}
	fl.mu.Unlock()
}

// SetCheckInterval 覆盖低积压周期检查步长（默认 10s，仅用于测试）。
func (fl *AdaptiveFlowLimiter) SetCheckInterval(d time.Duration) {
	if d <= 0 {
		return
	}
	fl.mu.Lock()
	fl.checkInterval = d
	fl.mu.Unlock()
}

// IsRecoveryActive 返回当前是否处于恢复期临时限速状态。
func (fl *AdaptiveFlowLimiter) IsRecoveryActive() bool {
	fl.mu.Lock()
	defer fl.mu.Unlock()
	return fl.recoveryActive
}

// ActivateRecovery 在写失败或读侧 EOF 时激活（或重置）恢复期临时恒定限速。
func (fl *AdaptiveFlowLimiter) ActivateRecovery() {
	fl.mu.Lock()
	defer fl.mu.Unlock()
	fl.activateRecoveryLocked()
}

func (fl *AdaptiveFlowLimiter) activateRecoveryLocked() {
	if fl.cfg.RecoveryBytesPerSec <= 0 {
		return
	}
	fl.recoveryActive = true
	fl.coldStartChecked = true
	fl.recoveryEpoch++
	fl.recoveryFirstSuccessAt = time.Time{}
	fl.lastCheckAt = time.Time{}
	fl.consecutiveLowBacklog = 0
	metricGseClientRecoveryThrottling.Set(1)
}

// MaybeActivateColdStart 在首批业务数据发送前检查是否存在磁盘/队列积压，
// 防止 Agent 已先恢复的冷启动场景绕过恢复期限速直冲 DS（闭环 V4-03）。
func (fl *AdaptiveFlowLimiter) MaybeActivateColdStart() {
	fl.mu.Lock()
	if fl.cfg.RecoveryBytesPerSec <= 0 || fl.coldStartChecked || fl.recoveryActive {
		fl.mu.Unlock()
		return
	}
	fl.coldStartChecked = true
	checker := fl.backlogChecker
	epoch := fl.recoveryEpoch
	fl.mu.Unlock()

	hasBacklog, known := true, false
	if checker != nil {
		hasBacklog, known = checker()
	}
	if known && !hasBacklog {
		return
	}

	fl.mu.Lock()
	if fl.recoveryEpoch == epoch && !fl.recoveryActive {
		fl.activateRecoveryLocked()
		logp.Info("flowlimiter cold-start recovery throttling activated: hasBacklog=%t known=%t rate=%d B/s",
			hasBacklog, known, fl.cfg.RecoveryBytesPerSec)
	}
	fl.mu.Unlock()
}

// OnWriteSuccess 在业务帧完整写入 socket 后调用，推进恢复期安全解限状态机。
func (fl *AdaptiveFlowLimiter) OnWriteSuccess() {
	fl.mu.Lock()
	if !fl.recoveryActive {
		fl.mu.Unlock()
		return
	}
	now := fl.nowFn()
	if fl.recoveryFirstSuccessAt.IsZero() {
		fl.recoveryFirstSuccessAt = now
		fl.lastCheckAt = now
	}

	// V5-01 兜底：到达最大恢复限速时长后强制解限，防热点主机永久锁死。
	if fl.cfg.RecoveryMaxDuration > 0 && now.Sub(fl.recoveryFirstSuccessAt) >= fl.cfg.RecoveryMaxDuration {
		epoch := fl.recoveryEpoch
		checker := fl.backlogChecker
		elapsed := now.Sub(fl.recoveryFirstSuccessAt)
		rateLimit := fl.cfg.RecoveryBytesPerSec
		fl.mu.Unlock()

		hasBacklog, known := false, false
		if checker != nil {
			hasBacklog, known = checker()
		}

		fl.mu.Lock()
		if fl.recoveryActive && fl.recoveryEpoch == epoch {
			fl.recoveryActive = false
			fl.consecutiveLowBacklog = 0
			metricGseClientRecoveryThrottling.Set(0)
			metricGseClientRecoveryForceExitTotal.Add(1)
			logp.Warn("flowlimiter force-exited recovery throttling after max duration %s (rate=%d B/s, hasBacklog=%t, known=%t); increase rate_limit.recovery_bytes_per_sec for high-throughput hosts",
				elapsed, rateLimit, hasBacklog, known)
		}
		fl.mu.Unlock()
		return
	}

	if now.Sub(fl.lastCheckAt) < fl.checkInterval {
		fl.mu.Unlock()
		return
	}
	fl.lastCheckAt = now
	epoch := fl.recoveryEpoch
	checker := fl.backlogChecker
	fl.mu.Unlock()

	hasBacklog, known := false, false
	if checker != nil {
		hasBacklog, known = checker()
	}

	fl.mu.Lock()
	defer fl.mu.Unlock()
	if !fl.recoveryActive || fl.recoveryEpoch != epoch {
		return
	}

	if !known || hasBacklog {
		fl.consecutiveLowBacklog = 0
		return
	}

	fl.consecutiveLowBacklog++
	nowAfterCheck := fl.nowFn()
	if fl.consecutiveLowBacklog >= defaultRecoveryConsecutiveChecks &&
		nowAfterCheck.Sub(fl.recoveryFirstSuccessAt) >= fl.cfg.RecoveryExitIdleWindow {
		fl.recoveryActive = false
		fl.consecutiveLowBacklog = 0
		metricGseClientRecoveryThrottling.Set(0)
		logp.Info("flowlimiter exited recovery throttling cleanly: elapsed=%s steady_rate=%d B/s",
			nowAfterCheck.Sub(fl.recoveryFirstSuccessAt), fl.cfg.BytesPerSec)
	}
}

// QuotaCharge 记录当前帧已扣减的限流维度，既避免重试重复扣费，又保证由不限速切入恢复限速时补扣字节配额。
type QuotaCharge struct {
	BytesPaid bool
	QPSPaid   bool
}

// Wait 在实际写出 socket 前按当前生效速率扣除整帧配额：
// - 支持冷启动首批积压检查；
// - 超大单帧 (> burst_bytes) 循环分片扣减后再一次性写出；
// - 监听 ctx 取消并立刻归还预留令牌；
// - 限速等待间隙优先回调 flushCtrl 发送 GET_CONF。
// 注意：限速等待本身仅累计可观测指标，绝不清零连续低积压计数（闭环 V4-02）。
func (fl *AdaptiveFlowLimiter) Wait(
	ctx context.Context,
	frameBytes int,
	ctrlNotify <-chan struct{},
	flushCtrl func(),
) error {
	_, err := fl.WaitCharge(ctx, frameBytes, QuotaCharge{}, ctrlNotify, flushCtrl)
	return err
}

// WaitCharge 按当前激活策略扣减尚未支付的配额维度，并返回更新后的已扣费标记。
func (fl *AdaptiveFlowLimiter) WaitCharge(
	ctx context.Context,
	frameBytes int,
	paid QuotaCharge,
	ctrlNotify <-chan struct{},
	flushCtrl func(),
) (QuotaCharge, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	fl.MaybeActivateColdStart()

	fl.mu.Lock()
	var byteLim *rate.Limiter
	var burst int64
	if fl.recoveryActive && fl.recoveryLim != nil {
		byteLim = fl.recoveryLim
		burst = fl.recoveryBurst
	} else if fl.steadyByteLim != nil {
		byteLim = fl.steadyByteLim
		burst = fl.steadyBurst
	}
	qpsLim := fl.qpsLim
	maxFrame := fl.cfg.MaxFrameBytes
	fl.mu.Unlock()

	if maxFrame > 0 && int64(frameBytes) > maxFrame {
		logp.Warn("gse frame size %d exceeds max_frame_bytes %d; charging quota in chunks", frameBytes, maxFrame)
	}

	throttledFrame := false

	if !paid.QPSPaid && qpsLim != nil {
		waited, err := fl.waitReservation(ctx, qpsLim, 1, ctrlNotify, flushCtrl)
		if err != nil {
			return paid, err
		}
		paid.QPSPaid = true
		if waited > 0 {
			throttledFrame = true
			metricGseClientRateLimitWaitMs.Add(waited.Milliseconds())
		}
	}

	if !paid.BytesPaid && byteLim != nil && frameBytes > 0 {
		remain := int64(frameBytes)
		if burst <= 0 {
			burst = remain
		}
		for remain > 0 {
			chunk := remain
			if chunk > burst {
				chunk = burst
			}
			waited, err := fl.waitReservation(ctx, byteLim, int(chunk), ctrlNotify, flushCtrl)
			if err != nil {
				return paid, err
			}
			if waited > 0 {
				throttledFrame = true
				metricGseClientRateLimitWaitMs.Add(waited.Milliseconds())
			}
			remain -= chunk
		}
		paid.BytesPaid = true
	}

	if throttledFrame {
		metricGseClientRateLimitThrottled.Add(1)
	}
	return paid, nil
}

func (fl *AdaptiveFlowLimiter) waitReservation(
	ctx context.Context,
	lim *rate.Limiter,
	tokens int,
	ctrlNotify <-chan struct{},
	flushCtrl func(),
) (time.Duration, error) {
	if tokens <= 0 {
		return 0, nil
	}
	now := time.Now()
	res := lim.ReserveN(now, tokens)
	if !res.OK() {
		return 0, nil
	}
	delay := res.DelayFrom(now)
	if delay <= 0 {
		return 0, nil
	}

	// 若尚未收到等待通知期间控制请求信号已就绪，先发控制帧再进入等待。
	if ctrlNotify != nil {
		select {
		case _, ok := <-ctrlNotify:
			if !ok {
				ctrlNotify = nil
			} else if flushCtrl != nil {
				flushCtrl()
			}
		default:
		}
	}

	timer := time.NewTimer(delay)
	defer timer.Stop()

	for {
		select {
		case <-ctx.Done():
			res.CancelAt(time.Now())
			return 0, ctx.Err()
		case _, ok := <-ctrlNotify:
			if !ok {
				ctrlNotify = nil
				continue
			}
			if flushCtrl != nil {
				flushCtrl()
			}
		case <-timer.C:
			return delay, nil
		}
	}
}
