// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package gse

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/elastic/beats/libbeat/logp"

	bkcommon "github.com/TencentBlueKing/bkmonitor-datalink/pkg/libgse/common"
)

func completeEnvelope(env sendEnvelope, err error) {
	if env.doneCh == nil {
		return
	}
	env.doneCh <- err
	close(env.doneCh)
}

// IsReliableMode 返回客户端是否开启可靠模式。
func (c *GseClient) IsReliableMode() bool {
	return c.cfg.ReliableMode
}

// IsBlocked 返回当前是否处于断连或写阻塞恢复保护状态。
func (c *GseClient) IsBlocked() bool {
	return c.blocked.Load()
}

// RegisterBacklogChecker 注入上游磁盘与队列积压检测回调。
func (c *GseClient) RegisterBacklogChecker(fn bkcommon.BacklogChecker) {
	if c.limiter != nil {
		c.limiter.SetBacklogChecker(fn)
	}
}

// SetOnUnblocked 注册链路写通恢复通知回调（供异步触发延迟的重载交接）。
func (c *GseClient) SetOnUnblocked(fn func()) {
	c.hookMu.Lock()
	c.onUnblockedFn = fn
	c.hookMu.Unlock()
}

// FlowLimiter 返回当前客户端持有的统一限流器实例（测试或可观测用）。
func (c *GseClient) FlowLimiter() *bkcommon.AdaptiveFlowLimiter {
	return c.limiter
}

// SendWithConfirm 提交业务帧并返回写入结果通道；仅在完整写入 socket 后通知 nil。
func (c *GseClient) SendWithConfirm(msg GseMsg) (<-chan error, error) {
	c.sendMu.Lock()
	if c.closing || c.msgChan == nil {
		c.sendMu.Unlock()
		return nil, ErrClientClosed
	}
	c.inFlightSenders.Add(1)
	msgChan := c.msgChan
	quitCh := c.quitCh
	c.sendMu.Unlock()
	defer c.inFlightSenders.Done()

	doneCh := make(chan error, 1)
	env := sendEnvelope{msg: msg, doneCh: doneCh}

	select {
	case <-quitCh:
		return nil, ErrClientClosed
	default:
	}

	select {
	case msgChan <- env:
		metricGseClientReceived.Add(1)
		return doneCh, nil
	case <-quitCh:
		return nil, ErrClientClosed
	}
}

// TrySend 非阻塞发送（无回执，供自监控 Report 避免阻塞 reporter.Stop()）。
func (c *GseClient) TrySend(msg GseMsg) error {
	c.sendMu.Lock()
	if c.closing || c.msgChan == nil {
		c.sendMu.Unlock()
		return ErrClientClosed
	}
	c.inFlightSenders.Add(1)
	msgChan := c.msgChan
	quitCh := c.quitCh
	c.sendMu.Unlock()
	defer c.inFlightSenders.Done()

	env := sendEnvelope{msg: msg}
	select {
	case <-quitCh:
		return ErrClientClosed
	case msgChan <- env:
		metricGseClientReceived.Add(1)
		return nil
	default:
		return ErrMsgQueueFull
	}
}

func (c *GseClient) enqueueEnvelope(msg GseMsg, withConfirm bool) error {
	c.sendMu.Lock()
	if c.closing || c.msgChan == nil {
		c.sendMu.Unlock()
		return ErrClientClosed
	}
	c.inFlightSenders.Add(1)
	msgChan := c.msgChan
	quitCh := c.quitCh
	c.sendMu.Unlock()
	defer c.inFlightSenders.Done()

	var doneCh chan error
	if withConfirm {
		doneCh = make(chan error, 1)
	}
	env := sendEnvelope{msg: msg, doneCh: doneCh}

	select {
	case <-quitCh:
		return ErrClientClosed
	case msgChan <- env:
		metricGseClientReceived.Add(1)
		return nil
	}
}

// RequestAgentInfoAsync 触发非阻塞 GET_CONF 请求（占用独立控制槽位，不入 msgChan）。
func (c *GseClient) RequestAgentInfoAsync() {
	c.confPending.Store(true)
	select {
	case c.confNotifyCh <- struct{}{}:
	default:
	}
}

func (c *GseClient) invalidateConn(failedGen uint64) {
	if ic, ok := c.socket.(interface{ Invalidate(uint64) }); ok {
		ic.Invalidate(failedGen)
		return
	}
	if failedGen == 0 {
		_ = c.socket.Close()
	}
}

// flushPendingControl 在帧边界或限速等待间隙由单写协程独占写出 GET_CONF 控制帧（免业务限速）。
func (c *GseClient) flushPendingControl() {
	if c.isClosed() || !c.confPending.Swap(false) {
		return
	}
	data := NewGseRequestConfMsg().ToBytes()
	gen, n, err := c.writeWithConnSnapshot(data)
	if err == nil && n == len(data) {
		return
	}
	if errors.Is(err, ErrClientClosed) || c.isClosed() {
		return
	}
	if n > 0 {
		c.invalidateConn(gen)
	}
	// 连接尚未就绪或半包断开时尝试单次代次重连再补发；补发若仍短写或失败必须立即废弃 gen2，避免污染后续业务帧。
	if reconnErr := c.reconnectWithGen(gen); reconnErr == nil {
		gen2, n2, err2 := c.writeWithConnSnapshot(data)
		if err2 == nil && n2 == len(data) {
			return
		}
		if errors.Is(err2, ErrClientClosed) || c.isClosed() {
			return
		}
		c.invalidateConn(gen2)
	}
	if !c.isClosed() {
		c.onWriteBlockedReliable()
		c.confPending.Store(true)
	}
}

func (c *GseClient) isClosed() bool {
	c.sendMu.Lock()
	closing := c.closing
	c.sendMu.Unlock()
	if closing {
		return true
	}
	if c.quitCh != nil {
		select {
		case <-c.quitCh:
			return true
		default:
		}
	}
	return false
}

func (c *GseClient) readWithConnSnapshot(b []byte) (uint64, int, error) {
	if rc, ok := c.socket.(reliableConnection); ok {
		return rc.ReadWithGen(b)
	}
	n, err := c.socket.Read(b)
	return 0, n, err
}

func (c *GseClient) writeWithConnSnapshot(b []byte) (uint64, int, error) {
	if rc, ok := c.socket.(reliableConnection); ok {
		return rc.WriteWithGen(b)
	}
	n, err := c.socket.Write(b)
	return 0, n, err
}

func (c *GseClient) reconnectWithGen(failedGen uint64) error {
	if rc, ok := c.socket.(reliableConnection); ok {
		_, err := rc.Reconnect(c.quitCtx, failedGen)
		if err == nil {
			metricGseClientConnected.Add(1)
		}
		return err
	}
	_ = c.socket.Close()
	if err := c.socket.Dial(); err != nil {
		return err
	}
	metricGseClientConnected.Add(1)
	return nil
}

func (c *GseClient) connectReliable(ctx context.Context) error {
	if GseCheck {
		return c.connect()
	}

	startupWait := c.cfg.ReliableMode
	if c.cfg.StartupWaitAgent != nil {
		startupWait = *c.cfg.StartupWaitAgent
	}

	backoff := c.cfg.RetryInterval
	maxBackoff := c.cfg.RetryMaxInterval
	attempt := uint64(0)

	if !startupWait {
		retries := c.cfg.RetryTimes
		if retries == 0 {
			retries = 1
		}
		for i := uint(0); i < retries; i++ {
			if c.isClosed() {
				return ErrClientClosed
			}
			var err error
			if rc, ok := c.socket.(reliableConnection); ok {
				err = rc.DialContext(ctx)
			} else {
				err = c.socket.Dial()
			}
			if err == nil {
				metricGseClientConnected.Add(1)
				logp.Info("gse client socket connected")
				return nil
			}
			if strings.Contains(err.Error(), "no such file or directory") && IsContainerMode && !c.cfg.ReliableMode {
				time.Sleep(3 * time.Second)
				return err
			}
			metricGseClientConnectRetry.Add(1)
			logp.Err("gse connect attempt %d failed: %v", i+1, err)
			if i+1 < retries {
				if !c.sleepWithQuit(backoff) {
					return ErrClientClosed
				}
			}
		}
		metricGseClientConnectFailed.Add(1)
		return errors.New("gse client connect failed")
	}

	for {
		if c.isClosed() {
			return ErrClientClosed
		}
		var err error
		if rc, ok := c.socket.(reliableConnection); ok {
			err = rc.DialContext(ctx)
		} else {
			err = c.socket.Dial()
		}
		if err == nil {
			metricGseClientConnected.Add(1)
			logp.Info("gse client socket connected (reliable startup)")
			return nil
		}
		if errors.Is(err, ErrClientClosed) || c.isClosed() {
			return ErrClientClosed
		}
		metricGseClientConnectRetry.Add(1)
		attempt++
		c.logRetryThrottled(attempt, "gse startup connect failed (attempt=%d, backoff=%s): %v", attempt, backoff, err)
		if !c.sleepWithQuit(c.jitteredBackoff(backoff)) {
			return ErrClientClosed
		}
		backoff = nextBackoff(backoff, maxBackoff)
	}
}

func (c *GseClient) sendRawDataReliable(data []byte) error {
	backoff := c.cfg.RetryInterval
	maxBackoff := c.cfg.RetryMaxInterval
	var attempt uint64
	var paid bkcommon.QuotaCharge

	for {
		if c.isClosed() {
			return ErrClientClosed
		}

		// 唯一出口限速检查点：按维度记录已付配额，既保证重试不重复扣费，又保证切入恢复期时补扣字节配额。
		if c.limiter != nil {
			var err error
			paid, err = c.limiter.WaitCharge(c.quitCtx, len(data), paid, c.confNotifyCh, c.flushPendingControl)
			if err != nil {
				return ErrClientClosed
			}
		}

		// 等待配额结束后再获取最新连接快照，避免代次错配。
		gen, n, err := c.writeWithConnSnapshot(data)
		if err == nil && n == len(data) {
			metricGseClientSendBytesTotal.Add(int64(n))
			c.onWriteSuccessReliable()
			c.timeoutCount = 0
			return nil
		}

		if c.isClosed() || errors.Is(err, ErrClientClosed) {
			return ErrClientClosed
		}

		c.onWriteBlockedReliable()
		metricGseClientSendRetry.Add(1)
		attempt++

		needReconnect := false
		if n > 0 {
			// R4: 任意半包或短写，立即废弃当前连接重新建立流。
			needReconnect = true
			c.timeoutCount = 0
		} else if err != nil && c.getOpErrno(err) == ErrIOTimeout {
			metricGseClientSendTimeout.Add(1)
			c.timeoutCount++
			if c.timeoutCount >= maxTimeoutCount {
				needReconnect = true
				c.timeoutCount = 0
			}
		} else {
			needReconnect = true
			c.timeoutCount = 0
			if err != nil {
				op := c.getOpErrno(err)
				if op == ErrNetClosing || op == ErrNotConnected {
					metricGseClientClose.Add(1)
				}
			}
		}

		if needReconnect {
			if reconnErr := c.reconnectWithGen(gen); reconnErr != nil {
				if errors.Is(reconnErr, ErrClientClosed) || c.isClosed() {
					return ErrClientClosed
				}
				metricGseClientConnectRetry.Add(1)
				c.logRetryThrottled(attempt, "gse reconnect failed: writeErr=%v n=%d/%d reconnErr=%v backoff=%s",
					err, n, len(data), reconnErr, backoff)
			} else {
				// R6: Dial 成功不重置 backoff；仅首次断连即刻重连成功时直接尝试，
				// 连续连上即断（attempt > 1）仍走退避等待防止高频重连风暴。
				if attempt == 1 {
					continue
				}
			}
		} else {
			c.logRetryThrottled(attempt, "gse write timeout(n=0): timeoutCount=%d err=%v backoff=%s",
				c.timeoutCount, err, backoff)
		}

		if !c.sleepWithQuit(c.jitteredBackoff(backoff)) {
			return ErrClientClosed
		}
		backoff = nextBackoff(backoff, maxBackoff)
	}
}

func (c *GseClient) onWriteBlockedReliable() {
	if c.blocked.CompareAndSwap(false, true) {
		c.blockedSinceNano.Store(time.Now().UnixNano())
	}
	if c.limiter != nil {
		c.limiter.ActivateRecovery()
	}
}

func (c *GseClient) onWriteSuccessReliable() {
	c.onWriteSuccess()
	if c.blocked.Swap(false) {
		startedNano := c.blockedSinceNano.Swap(0)
		if startedNano > 0 {
			dur := time.Since(time.Unix(0, startedNano))
			if dur > 0 {
				metricGseClientBlockedDurationSeconds.Add(dur.Seconds())
			}
		}
		c.hookMu.RLock()
		hook := c.onUnblockedFn
		c.hookMu.RUnlock()
		if hook != nil {
			go hook()
		}
	}
	if c.limiter != nil {
		c.limiter.OnWriteSuccess()
	}
}

func (c *GseClient) sleepWithQuit(d time.Duration) bool {
	if d <= 0 {
		return !c.isClosed()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-c.quitCh:
		return false
	case <-timer.C:
		return !c.isClosed()
	}
}

func (c *GseClient) jitteredBackoff(d time.Duration) time.Duration {
	if d <= 0 {
		return 0
	}
	half := d / 2
	if half <= 0 {
		return d
	}
	c.randMu.Lock()
	delta := time.Duration(c.rng.Int63n(int64(half) + 1))
	c.randMu.Unlock()
	return half + delta
}

func nextBackoff(cur, max time.Duration) time.Duration {
	if cur <= 0 {
		cur = time.Second
	}
	next := cur * 2
	if max > 0 && next > max {
		return max
	}
	return next
}

func (c *GseClient) logRetryThrottled(attempt uint64, format string, args ...interface{}) {
	now := time.Now()
	c.logMu.Lock()
	shouldLog := attempt <= 3 || now.Sub(c.lastLogAt) >= 60*time.Second
	if shouldLog {
		c.lastLogAt = now
	}
	c.logMu.Unlock()
	if shouldLog {
		logp.Err(format, args...)
	}
}
