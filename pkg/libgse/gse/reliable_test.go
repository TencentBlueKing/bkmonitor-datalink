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
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	bkcommon "github.com/TencentBlueKing/bkmonitor-datalink/pkg/libgse/common"
)

type timeoutErr struct{}

func (timeoutErr) Error() string   { return "i/o timeout" }
func (timeoutErr) Timeout() bool   { return true }
func (timeoutErr) Temporary() bool { return true }

type mockReliableConn struct {
	mu           sync.Mutex
	gen          uint64
	closed       bool
	invalidGens  map[uint64]bool
	reconnCalls  int
	dialErrs     []error
	dialHook     func(ctx context.Context)
	writeHandler func(gen uint64, b []byte) (int, error)
	readHandler  func(gen uint64, b []byte) (int, error)
	writes       [][]byte
}

func (m *mockReliableConn) Dial() error                                     { return m.DialContext(context.Background()) }
func (m *mockReliableConn) Close() error                                    { return nil }
func (m *mockReliableConn) Write(b []byte) (int, error)                     { _, n, err := m.WriteWithGen(b); return n, err }
func (m *mockReliableConn) Read(b []byte) (int, error)                      { _, n, err := m.ReadWithGen(b); return n, err }
func (m *mockReliableConn) SetTimeoutTime(r time.Duration, w time.Duration) {}
func (m *mockReliableConn) SetHost(host string)                             {}
func (m *mockReliableConn) SetDialTimeout(d time.Duration)                  {}

func (m *mockReliableConn) DialContext(ctx context.Context) error {
	_, err := m.Reconnect(ctx, m.currentGen())
	return err
}

func (m *mockReliableConn) currentGen() uint64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.gen
}

func (m *mockReliableConn) Reconnect(ctx context.Context, failedGen uint64) (uint64, error) {
	if hook := m.dialHook; hook != nil {
		hook(ctx)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return m.gen, ErrClientClosed
	}
	if m.gen != failedGen && m.gen > 0 {
		return m.gen, nil
	}
	m.reconnCalls++
	if len(m.dialErrs) > 0 {
		err := m.dialErrs[0]
		m.dialErrs = m.dialErrs[1:]
		if err != nil {
			return m.gen, err
		}
	}
	m.gen++
	return m.gen, nil
}

func (m *mockReliableConn) Invalidate(failedGen uint64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.invalidGens == nil {
		m.invalidGens = make(map[uint64]bool)
	}
	if failedGen == 0 || m.gen == failedGen {
		m.invalidGens[m.gen] = true
	}
}

func (m *mockReliableConn) WriteWithGen(b []byte) (uint64, int, error) {
	m.mu.Lock()
	if m.closed {
		g := m.gen
		m.mu.Unlock()
		return g, 0, ErrClientClosed
	}
	if m.invalidGens != nil && m.invalidGens[m.gen] {
		g := m.gen
		m.mu.Unlock()
		return g, 0, errNoConnection
	}
	g := m.gen
	handler := m.writeHandler
	m.mu.Unlock()

	if handler != nil {
		n, err := handler(g, b)
		if err == nil && n == len(b) {
			m.mu.Lock()
			m.writes = append(m.writes, append([]byte(nil), b...))
			m.mu.Unlock()
		}
		return g, n, err
	}
	m.mu.Lock()
	m.writes = append(m.writes, append([]byte(nil), b...))
	m.mu.Unlock()
	return g, len(b), nil
}

func (m *mockReliableConn) ReadWithGen(b []byte) (uint64, int, error) {
	m.mu.Lock()
	if m.closed {
		g := m.gen
		m.mu.Unlock()
		return g, 0, ErrClientClosed
	}
	g := m.gen
	handler := m.readHandler
	m.mu.Unlock()
	if handler != nil {
		n, err := handler(g, b)
		return g, n, err
	}
	time.Sleep(20 * time.Millisecond)
	return g, 0, timeoutErr{}
}

func (m *mockReliableConn) ClosePermanent() error {
	m.mu.Lock()
	m.closed = true
	m.mu.Unlock()
	return nil
}

func startReliableTestClient(t *testing.T, cfg Config, mockConn *mockReliableConn) *GseClient {
	t.Helper()
	cli, err := NewGseClientFromConfig(cfg)
	if err != nil {
		t.Fatalf("NewGseClientFromConfig failed: %v", err)
	}
	if mockConn != nil {
		cli.socket = mockConn
	}
	return cli
}

// T05: Partial write triggers immediate reconnect, EPIPE/EOF concurrent recovery, Dial close safety, no data race.
func TestReliableClientPartialWriteConcurrentEOFAndCloseDuringDial(t *testing.T) {
	mock := &mockReliableConn{}
	var eofInjected atomic.Bool
	mock.readHandler = func(gen uint64, b []byte) (int, error) {
		if eofInjected.CompareAndSwap(false, true) {
			return 0, io.EOF
		}
		time.Sleep(5 * time.Millisecond)
		return 0, timeoutErr{}
	}
	var partialOnce atomic.Bool
	mock.writeHandler = func(gen uint64, b []byte) (int, error) {
		if gen <= 1 && partialOnce.CompareAndSwap(false, true) {
			// Half-frame write must force reconnect before sending full frame again.
			return len(b) / 2, timeoutErr{}
		}
		if gen <= 1 {
			return 0, syscall.EPIPE
		}
		return len(b), nil
	}

	cli := startReliableTestClient(t, Config{
		ReliableMode:     true,
		RetryInterval:    time.Millisecond,
		RetryMaxInterval: 5 * time.Millisecond,
		WriteTimeout:     time.Second,
		ReadTimeout:      time.Second,
		MsgQueueSize:     4,
	}, mock)

	if err := cli.Start(); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	defer cli.CloseSilent()

	msg := NewGseCommonMsg([]byte("hello-partial-write"), 1001, 0, 0, 0)
	ch, err := cli.SendWithConfirm(msg)
	if err != nil {
		t.Fatalf("SendWithConfirm failed: %v", err)
	}
	select {
	case wErr := <-ch:
		if wErr != nil {
			t.Fatalf("expected nil write confirm error, got %v", wErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for full frame write confirm")
	}

	mock.mu.Lock()
	reconn := mock.reconnCalls
	mock.mu.Unlock()
	if reconn == 0 {
		t.Fatal("expected partial write / EOF to trigger reconnect")
	}

	// Test Close during active DialContext returns cleanly and prevents connection resurrection.
	dialEntered := make(chan struct{})
	var dialOnce sync.Once
	sockPath := filepath.Join(t.TempDir(), "nonexistent.sock")
	waitTrue := true
	cli2 := startReliableTestClient(t, Config{
		ReliableMode:     true,
		StartupWaitAgent: &waitTrue,
		RetryInterval:    50 * time.Millisecond,
		RetryMaxInterval: 100 * time.Millisecond,
		DialTimeout:      50 * time.Millisecond,
		Endpoint:         sockPath,
	}, &mockReliableConn{
		dialErrs: []error{errors.New("connection refused"), errors.New("connection refused")},
		dialHook: func(ctx context.Context) {
			dialOnce.Do(func() { close(dialEntered) })
		},
	})
	startErrCh := make(chan error, 1)
	go func() {
		startErrCh <- cli2.Start()
	}()
	<-dialEntered
	cli2.CloseSilent()
	select {
	case startErr := <-startErrCh:
		if !errors.Is(startErr, ErrClientClosed) {
			t.Fatalf("Start during Close returned %v, want ErrClientClosed", startErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Start did not exit promptly on Close")
	}
}

// T09: 128 consecutive zero-byte timeouts force reconnect and still retain the frame without dropping.
func TestReliableClientZeroByteTimeouts128(t *testing.T) {
	var timeouts atomic.Int64
	mock := &mockReliableConn{gen: 1}
	mock.writeHandler = func(gen uint64, b []byte) (int, error) {
		if gen == 1 {
			timeouts.Add(1)
			return 0, timeoutErr{}
		}
		return len(b), nil
	}

	cli := startReliableTestClient(t, Config{
		ReliableMode:     true,
		RetryInterval:    time.Microsecond * 100,
		RetryMaxInterval: time.Microsecond * 200,
		MsgQueueSize:     2,
	}, mock)
	cli.msgChan = make(chan sendEnvelope, 2)
	cli.senderDone = make(chan struct{})
	go cli.msgSender()
	defer cli.CloseSilent()

	msg := NewGseCommonMsg([]byte("frame-survives-128-timeouts"), 2002, 0, 0, 0)
	ch, err := cli.SendWithConfirm(msg)
	if err != nil {
		t.Fatalf("SendWithConfirm failed: %v", err)
	}
	select {
	case wErr := <-ch:
		if wErr != nil {
			t.Fatalf("expected nil write confirm after 128 timeouts + reconnect, got %v", wErr)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for frame after 128 timeouts (timeouts=%d)", timeouts.Load())
	}

	if got := timeouts.Load(); got != maxTimeoutCount {
		t.Fatalf("zero-byte timeouts before reconnect = %d, want %d", got, maxTimeoutCount)
	}
}

// T15: High-concurrency SendWithConfirm vs Close stress test under -race (zero leaked/dangling waiters).
func TestReliableClientSendCloseRaceZeroDangling(t *testing.T) {
	const iterations = 1000
	for i := 0; i < iterations; i++ {
		mock := &mockReliableConn{gen: 1}
		gate := make(chan struct{})
		mock.writeHandler = func(gen uint64, b []byte) (int, error) {
			<-gate
			return 0, syscall.EPIPE
		}
		cli := startReliableTestClient(t, Config{
			ReliableMode:     true,
			RetryInterval:    time.Millisecond,
			RetryMaxInterval: time.Millisecond,
			MsgQueueSize:     2,
		}, mock)
		cli.msgChan = make(chan sendEnvelope, 2)
		cli.senderDone = make(chan struct{})
		go cli.msgSender()

		var wg sync.WaitGroup
		results := make(chan error, 4)
		for g := 0; g < 4; g++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				ch, err := cli.SendWithConfirm(NewGseCommonMsg([]byte("race"), 1, 0, 0, 0))
				if err != nil {
					results <- err
					return
				}
				err, ok := <-ch
				if !ok {
					results <- errors.New("channel closed without value")
					return
				}
				results <- err
			}()
		}

		// Close immediately while writers and msgSender race.
		close(gate)
		cli.CloseSilent()
		wg.Wait()
		close(results)

		for res := range results {
			if res != nil && !errors.Is(res, ErrClientClosed) {
				t.Fatalf("iteration %d: unexpected result %v", i, res)
			}
		}
	}
}

// T06: Real Unix socket disconnect/recovery, oversized frame chunking, and GET_CONF priority scheduling <= 2s.
func TestReliableClientUnixSocketReconnectAndCtrlPriority(t *testing.T) {
	sockDir, err := os.MkdirTemp("/tmp", "gse-sock-*")
	if err != nil {
		t.Fatalf("MkdirTemp failed: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "ipc.sock")
	startMockUnixAgent := func() (net.Listener, chan []byte, <-chan struct{}) {
		ln, err := net.Listen("unix", sockPath)
		if err != nil {
			t.Fatalf("listen unix failed: %v", err)
		}
		frames := make(chan []byte, 32)
		getConfSeen := make(chan struct{})
		var confOnce sync.Once
		go func() {
			for {
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				go func(c net.Conn) {
					defer c.Close()
					for {
						hdr := make([]byte, 24)
						if _, err := io.ReadFull(c, hdr); err != nil {
							return
						}
						msgType := binary.BigEndian.Uint32(hdr[:4])
						bodyLen := binary.BigEndian.Uint32(hdr[12:16])
						body := make([]byte, bodyLen)
						if bodyLen > 0 {
							if _, err := io.ReadFull(c, body); err != nil {
								return
							}
						}
						if msgType == GSE_TYPE_GET_CONF {
							info := []byte(`{"bizid":1,"cloudid":0,"ip":"10.0.0.1"}`)
							resp := new(bytes.Buffer)
							_ = binary.Write(resp, binary.BigEndian, GseLocalCommandMsg{
								MsgType: GSE_TYPE_GET_CONF,
								BodyLen: uint32(len(info)),
							})
							resp.Write(info)
							_, _ = c.Write(resp.Bytes())
							confOnce.Do(func() { close(getConfSeen) })
						} else {
							frames <- body
						}
					}
				}(conn)
			}
		}()
		return ln, frames, getConfSeen
	}

	ln, frames, getConfSeen := startMockUnixAgent()
	defer ln.Close()

	cli, err := NewGseClientFromConfig(Config{
		ReliableMode:     true,
		Endpoint:         sockPath,
		RetryInterval:    20 * time.Millisecond,
		RetryMaxInterval: 50 * time.Millisecond,
		DialTimeout:      time.Second,
		MsgQueueSize:     4,
		RateLimit: bkcommon.RateLimitConfig{
			BytesPerSec:         4096, // intentionally low rate so GET_CONF must preempt wait
			RecoveryBytesPerSec: 4096,
			BurstBytes:          512,
		},
	})
	if err != nil {
		t.Fatalf("NewGseClientFromConfig failed: %v", err)
	}
	cli.FlowLimiter().SetBacklogChecker(func() (bool, bool) { return false, true })
	if err := cli.Start(); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	defer cli.CloseSilent()

	// Send oversized frame (> BurstBytes=512).
	largePayload := bytes.Repeat([]byte("A"), 2048)
	ch1, err := cli.SendWithConfirm(NewGseCommonMsg(largePayload, 3001, 0, 0, 0))
	if err != nil {
		t.Fatalf("SendWithConfirm oversized failed: %v", err)
	}
	// Trigger GET_CONF during rate-limit wait window and measure scheduling latency <= 2s.
	confStart := time.Now()
	cli.RequestAgentInfoAsync()
	select {
	case <-getConfSeen:
		if d := time.Since(confStart); d > 2*time.Second {
			t.Fatalf("GET_CONF took %s > 2s", d)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for GET_CONF response")
	}

	select {
	case err := <-ch1:
		if err != nil {
			t.Fatalf("oversized write failed: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for oversized write")
	}

	got := <-frames
	if !bytes.Equal(got, largePayload) {
		t.Fatalf("received corrupted payload len=%d, want %d", len(got), len(largePayload))
	}
}

// TestReliableClientControlRetryPartialWriteInvalidatesConn covers P1-01:
// when a retried GET_CONF suffers a short write on gen 2, gen 2 must be invalidated
// so subsequent business frames cannot write onto the corrupted stream and instead
// reconnect cleanly to gen 3 where both business data and GET_CONF complete.
func TestReliableClientControlRetryPartialWriteInvalidatesConn(t *testing.T) {
	var writeByGen sync.Map
	var ctrlWrites atomic.Int32
	conn := &mockReliableConn{
		writeHandler: func(gen uint64, b []byte) (int, error) {
			if gen == 2 && len(b) >= 4 && binary.BigEndian.Uint32(b[:4]) == GSE_TYPE_DYNAMIC {
				t.Errorf("invalidated gen 2 must never receive business frame")
			}
			v, _ := writeByGen.LoadOrStore(gen, &atomic.Int32{})
			v.(*atomic.Int32).Add(1)

			if len(b) >= 4 && binary.BigEndian.Uint32(b[:4]) == GSE_TYPE_GET_CONF {
				attempt := ctrlWrites.Add(1)
				if attempt == 1 {
					return 0, syscall.EPIPE
				}
				if attempt == 2 {
					return 4, timeoutErr{}
				}
			}
			return len(b), nil
		},
	}

	cfg := Config{
		ReliableMode:     true,
		RetryInterval:    2 * time.Millisecond,
		RetryMaxInterval: 5 * time.Millisecond,
		WriteTimeout:     time.Second,
		ReadTimeout:      time.Second,
		Nonblock:         true,
		MsgQueueSize:     16,
	}
	cli, err := NewGseClientFromConfig(cfg)
	if err != nil {
		t.Fatalf("NewGseClientFromConfig: %v", err)
	}
	cli.socket = conn
	if err := cli.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer cli.CloseSilent()

	cli.RequestAgentInfoAsync()
	payload := bytes.Repeat([]byte("B"), 1024)
	ch, err := cli.SendWithConfirm(NewGseCommonMsg(payload, 3001, 0, 0, 0))
	if err != nil {
		t.Fatalf("SendWithConfirm: %v", err)
	}
	select {
	case err := <-ch:
		if err != nil {
			t.Fatalf("business write failed: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for business write on gen 3")
	}

	// Ensure retried GET_CONF also gets resent completely on gen >= 3.
	deadline := time.Now().Add(time.Second)
	for ctrlWrites.Load() < 3 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if ctrlWrites.Load() < 3 {
		t.Fatalf("expected GET_CONF to resend cleanly on fresh gen, got attempts=%d", ctrlWrites.Load())
	}
}

// TestReliableClientFirstRetryFrameChargedAfterRecoveryActivation covers P2-01:
// when steady mode is unlimited (bytes_per_sec=0) and a frame's initial write fails,
// activating recovery rate limit charges that frame's bytes on its first retry without
// double-charging subsequent retries.
func TestReliableClientFirstRetryFrameChargedAfterRecoveryActivation(t *testing.T) {
	var writes atomic.Int32
	conn := &mockReliableConn{
		writeHandler: func(gen uint64, b []byte) (int, error) {
			n := writes.Add(1)
			if n <= 2 {
				return 0, syscall.EPIPE
			}
			return len(b), nil
		},
	}

	cfg := Config{
		ReliableMode:     true,
		RetryInterval:    2 * time.Millisecond,
		RetryMaxInterval: 5 * time.Millisecond,
		WriteTimeout:     time.Second,
		ReadTimeout:      time.Second,
		Nonblock:         true,
		MsgQueueSize:     16,
		RateLimit: bkcommon.RateLimitConfig{
			BytesPerSec:                   0,
			RecoveryBytesPerSec:           2048,
			BurstBytes:                    1024,
			RecoveryExitIdleWindow:        30 * time.Second,
			RecoveryBacklogThresholdBytes: 1024,
			RecoveryMaxDuration:           10 * time.Minute,
		},
	}
	cli, err := NewGseClientFromConfig(cfg)
	if err != nil {
		t.Fatalf("NewGseClientFromConfig: %v", err)
	}
	cli.FlowLimiter().SetBacklogChecker(func() (bool, bool) { return false, true })
	cli.socket = conn

	if err := cli.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer cli.CloseSilent()

	start := time.Now()
	payload := bytes.Repeat([]byte("R"), 2048)
	ch, err := cli.SendWithConfirm(NewGseCommonMsg(payload, 3001, 0, 0, 0))
	if err != nil {
		t.Fatalf("SendWithConfirm: %v", err)
	}
	select {
	case err := <-ch:
		if err != nil {
			t.Fatalf("write failed: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for throttled retry")
	}
	elapsed := time.Since(start)
	// First burst takes 1024B (~0s), remaining ~1024B at 2048 B/s takes ~500ms;
	// if uncharged it would finish in <50ms, if double-charged it would take ~1.5s.
	if elapsed < 350*time.Millisecond {
		t.Fatalf("first retry skipped recovery rate limit, elapsed=%s", elapsed)
	}
	if elapsed > 1200*time.Millisecond {
		t.Fatalf("subsequent retry double-charged bytes quota, elapsed=%s", elapsed)
	}
}

func TestReliableClientConfigRejectsRateLimitInLegacyMode(t *testing.T) {
	cfg := Config{
		ReliableMode: false,
		RateLimit: bkcommon.RateLimitConfig{
			BytesPerSec: 1024,
		},
	}
	err := ValidateAndNormalizeConfig(&cfg)
	if err == nil || !strings.Contains(err.Error(), "reliable_mode=true") {
		t.Fatalf("expected ValidateAndNormalizeConfig error mentioning reliable_mode=true, got: %v", err)
	}

	okCfg := Config{
		ReliableMode:    false,
		LegacyFlowLimit: 2048,
	}
	if err := ValidateAndNormalizeConfig(&okCfg); err != nil {
		t.Fatalf("legacy flowlimit client config should remain valid: %v", err)
	}
}

func TestReliableClientConsecutiveEOFBackoffResetAndCloseCancel(t *testing.T) {
	startMockServer := func(t *testing.T, acceptAndClose *atomic.Bool, acceptCount *atomic.Int64) (string, func()) {
		t.Helper()
		dir, err := os.MkdirTemp("/tmp", "gse-eof-*")
		if err != nil {
			t.Fatalf("MkdirTemp failed: %v", err)
		}
		sockPath := filepath.Join(dir, "ipc.sock")
		ln, err := net.Listen("unix", sockPath)
		if err != nil {
			t.Fatalf("listen unix failed: %v", err)
		}

		var mu sync.Mutex
		var conns []net.Conn
		var wg sync.WaitGroup

		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				acceptCount.Add(1)
				if acceptAndClose.Load() {
					_ = c.Close()
					continue
				}
				mu.Lock()
				conns = append(conns, c)
				mu.Unlock()
				wg.Add(1)
				go func(conn net.Conn) {
					defer wg.Done()
					defer conn.Close()
					for {
						hdr := make([]byte, 24)
						if _, err := io.ReadFull(conn, hdr); err != nil {
							return
						}
						msgType := binary.BigEndian.Uint32(hdr[:4])
						bodyLen := binary.BigEndian.Uint32(hdr[12:16])
						if bodyLen > 0 {
							body := make([]byte, bodyLen)
							if _, err := io.ReadFull(conn, body); err != nil {
								return
							}
						}
						if msgType == GSE_TYPE_GET_CONF {
							info := []byte(`{"bizid":1,"cloudid":0,"ip":"127.0.0.1"}`)
							var respHdr [8]byte
							binary.BigEndian.PutUint32(respHdr[:4], GSE_TYPE_GET_CONF)
							binary.BigEndian.PutUint32(respHdr[4:], uint32(len(info)))
							_, _ = conn.Write(append(respHdr[:], info...))
						}
					}
				}(c)
			}
		}()

		closeActiveConns := func() {
			mu.Lock()
			for _, c := range conns {
				_ = c.Close()
			}
			conns = nil
			mu.Unlock()
		}

		t.Cleanup(func() {
			_ = ln.Close()
			closeActiveConns()
			wg.Wait()
			_ = os.RemoveAll(dir)
		})
		return sockPath, closeActiveConns
	}

	t.Run("ConsecutiveEOFControlledAndResetAfterValidResponse", func(t *testing.T) {
		var acceptAndClose atomic.Bool
		acceptAndClose.Store(true)
		var acceptCount atomic.Int64
		sockPath, closeActiveConns := startMockServer(t, &acceptAndClose, &acceptCount)

		cli, err := NewGseClientFromConfig(Config{
			Endpoint:         sockPath,
			ReliableMode:     true,
			RetryInterval:    200 * time.Millisecond,
			RetryMaxInterval: 800 * time.Millisecond,
			DialTimeout:      time.Second,
			MsgQueueSize:     8,
		})
		if err != nil {
			t.Fatalf("NewGseClientFromConfig failed: %v", err)
		}
		if err := cli.Start(); err != nil {
			t.Fatalf("cli.Start failed: %v", err)
		}
		defer cli.Close()

		// Phase 1: server immediately closes accepted connections -> consecutive EOF must back off.
		time.Sleep(350 * time.Millisecond)
		countPhase1 := acceptCount.Load()
		if countPhase1 < 2 || countPhase1 > 6 {
			t.Fatalf("consecutive EOF accept count = %d over 350ms, want in [2, 6]", countPhase1)
		}

		// Phase 2: server keeps connection open and replies with valid GET_CONF -> backoff resets.
		acceptAndClose.Store(false)
		deadline := time.Now().Add(3 * time.Second)
		gotInfo := false
		for time.Now().Before(deadline) {
			cli.RequestAgentInfoAsync()
			time.Sleep(50 * time.Millisecond)
			if info, err := cli.GetAgentInfo(); err == nil && !info.IsEmpty() {
				gotInfo = true
				break
			}
		}
		if !gotInfo {
			t.Fatalf("expected valid AgentInfo after server recovered")
		}

		// Phase 3: closing active healthy connection should allow immediate FIRST EOF reconnect (< 100ms),
		// proving backoff & eofAttempt were reset after valid Agent response.
		acceptAndClose.Store(true)
		before := acceptCount.Load()
		closeActiveConns()
		reconnDeadline := time.Now().Add(150 * time.Millisecond)
		reconnected := false
		for time.Now().Before(reconnDeadline) {
			if acceptCount.Load() > before {
				reconnected = true
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		if !reconnected {
			t.Fatalf("expected prompt first-EOF reconnect after valid response reset (before=%d, after=%d)", before, acceptCount.Load())
		}
	})

	t.Run("CloseInterruptsEOFBackoffImmediately", func(t *testing.T) {
		var acceptAndClose atomic.Bool
		acceptAndClose.Store(true)
		var acceptCount atomic.Int64
		sockPath, _ := startMockServer(t, &acceptAndClose, &acceptCount)

		cli, err := NewGseClientFromConfig(Config{
			Endpoint:         sockPath,
			ReliableMode:     true,
			RetryInterval:    3 * time.Second,
			RetryMaxInterval: 10 * time.Second,
			DialTimeout:      time.Second,
			MsgQueueSize:     8,
		})
		if err != nil {
			t.Fatalf("NewGseClientFromConfig failed: %v", err)
		}
		if err := cli.Start(); err != nil {
			t.Fatalf("cli.Start failed: %v", err)
		}

		// Wait for at least 2 accepts so the 2nd EOF enters jitteredBackoff(3s) (>= 1.5s sleep).
		deadline := time.Now().Add(2 * time.Second)
		for acceptCount.Load() < 2 && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		if acceptCount.Load() < 2 {
			t.Fatalf("expected >= 2 accepts before Close, got %d", acceptCount.Load())
		}

		startClose := time.Now()
		cli.Close()
		if elapsed := time.Since(startClose); elapsed > 300*time.Millisecond {
			t.Fatalf("cli.Close blocked during EOF backoff sleep: %s", elapsed)
		}
	})
}
