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
	"encoding/binary"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/elastic/beats/libbeat/beat"
	"github.com/elastic/beats/libbeat/common"
	"github.com/elastic/beats/libbeat/outputs"
	"github.com/elastic/beats/libbeat/publisher"

	bkcommon "github.com/TencentBlueKing/bkmonitor-datalink/pkg/libgse/common"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/libgse/gse"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/libgse/storage"
)

type stubBatch struct {
	events    []publisher.Event
	acked     atomic.Int64
	cancelled atomic.Int64
	dropped   atomic.Int64
}

func (b *stubBatch) Events() []publisher.Event { return b.events }
func (b *stubBatch) ACK()                      { b.acked.Add(1) }
func (b *stubBatch) Drop()                     { b.dropped.Add(1) }
func (b *stubBatch) Retry()                    {}
func (b *stubBatch) RetryEvents([]publisher.Event) {
}
func (b *stubBatch) Cancelled()                    { b.cancelled.Add(1) }
func (b *stubBatch) CancelledEvents([]publisher.Event) { b.cancelled.Add(1) }

func startTempUnixAgent(t *testing.T, allowDeliver *atomic.Bool) (string, chan []byte, func()) {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "outgse-*")
	if err != nil {
		t.Fatalf("MkdirTemp failed: %v", err)
	}
	sockPath := filepath.Join(dir, "ipc.sock")
	frames := make(chan []byte, 32)
	var mu sync.Mutex
	var ln net.Listener
	var conns []net.Conn

	startListen := func() {
		mu.Lock()
		defer mu.Unlock()
		_ = os.Remove(sockPath)
		l, err := net.Listen("unix", sockPath)
		if err != nil {
			t.Fatalf("listen unix failed: %v", err)
		}
		ln = l
		go func(listener net.Listener) {
			for {
				c, err := listener.Accept()
				if err != nil {
					return
				}
				mu.Lock()
				conns = append(conns, c)
				mu.Unlock()
				go func(conn net.Conn) {
					defer conn.Close()
					for {
						hdr := make([]byte, 24)
						if _, err := io.ReadFull(conn, hdr); err != nil {
							return
						}
						msgType := binary.BigEndian.Uint32(hdr[:4])
						bodyLen := binary.BigEndian.Uint32(hdr[12:16])
						if msgType == gse.GSE_TYPE_DYNAMIC {
							extLen := gse.GSE_TYPE_DYNAMIC_EXT_HEAD_LEN + gse.GSE_TYPE_DYNAMIC_DEFAULT_META_MAX_LEN
							if int(bodyLen) >= extLen {
								ext := make([]byte, extLen)
								if _, err := io.ReadFull(conn, ext); err != nil {
									return
								}
								payload := make([]byte, int(bodyLen)-extLen)
								if _, err := io.ReadFull(conn, payload); err != nil {
									return
								}
								frames <- payload
								continue
							}
						}
						body := make([]byte, bodyLen)
						if bodyLen > 0 {
							if _, err := io.ReadFull(conn, body); err != nil {
								return
							}
						}
						if msgType == gse.GSE_TYPE_GET_CONF {
							if allowDeliver != nil && !allowDeliver.Load() {
								continue
							}
							info := []byte(`{"bizid":1,"cloudid":0,"ip":"127.0.0.1"}`)
							var respHdr [8]byte
							binary.BigEndian.PutUint32(respHdr[:4], gse.GSE_TYPE_GET_CONF)
							binary.BigEndian.PutUint32(respHdr[4:], uint32(len(info)))
							_, _ = conn.Write(append(respHdr[:], info...))
						}
					}
				}(c)
			}
		}(l)
	}

	stopListen := func() {
		mu.Lock()
		if ln != nil {
			_ = ln.Close()
			ln = nil
		}
		for _, c := range conns {
			_ = c.Close()
		}
		conns = nil
		mu.Unlock()
		_ = os.Remove(sockPath)
	}

	startListen()
	t.Cleanup(func() {
		stopListen()
		_ = os.RemoveAll(dir)
	})
	return sockPath, frames, stopListen
}

func TestReliableOutputPublishAckCloseAndReportNonBlock(t *testing.T) {
	storage.InitMemory()
	t.Cleanup(storage.Close)

	var allowConf atomic.Bool
	allowConf.Store(true)
	sockPath, frames, stopAgent := startTempUnixAgent(t, &allowConf)

	cfg, err := common.NewConfigFrom(map[string]interface{}{
		"endpoint":         sockPath,
		"reliable_mode":    true,
		"retryinterval":    "20ms",
		"retrymaxinterval": "50ms",
		"mqsize":           1,
		"hostip":           "127.0.0.1",
	})
	if err != nil {
		t.Fatalf("NewConfigFrom failed: %v", err)
	}
	grp, err := MakeGSE(nil, beat.Info{Beat: "test"}, nil, cfg)
	if err != nil {
		t.Fatalf("MakeGSE failed: %v", err)
	}
	out := grp.Clients[0].(*Output)
	t.Cleanup(func() {
		_ = out.Close()
		setActiveOutput(nil)
	})

	// 1. Valid event gets ACKed only after write completes.
	b1 := &stubBatch{
		events: []publisher.Event{{
			Content: beat.Event{Fields: common.MapStr{"dataid": 1001, "data": "line1"}},
		}},
	}
	if err := out.Publish(b1); err != nil {
		t.Fatalf("Publish failed: %v", err)
	}
	if b1.acked.Load() != 1 || b1.cancelled.Load() != 0 {
		t.Fatalf("b1 acked=%d cancelled=%d, want 1/0", b1.acked.Load(), b1.cancelled.Load())
	}
	select {
	case <-frames:
	case <-time.After(time.Second):
		t.Fatal("expected frame delivered to mock agent")
	}

	// 2. Disconnect agent: Publish blocks until Close, then returns ErrClientClosed WITHOUT ACK or Cancelled.
	stopAgent()
	b2 := &stubBatch{
		events: []publisher.Event{{
			Content: beat.Event{Fields: common.MapStr{"dataid": 1001, "data": "line2"}},
		}},
	}
	pubErrCh := make(chan error, 1)
	go func() {
		pubErrCh <- out.Publish(b2)
	}()

	// Report (self-monitoring) must never deadlock even while Publish blocks / queue fills.
	for i := 0; i < 5; i++ {
		_ = out.Report(1100006, common.MapStr{"status": "ok"})
	}

	_ = out.Close()
	select {
	case pErr := <-pubErrCh:
		if !errors.Is(pErr, gse.ErrClientClosed) {
			t.Fatalf("blocked Publish returned %v, want ErrClientClosed", pErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("blocked Publish did not return promptly on Close")
	}

	if err := WaitPublishDone(time.Second); err != nil {
		t.Fatalf("WaitPublishDone failed: %v", err)
	}
	if b2.acked.Load() != 0 || b2.cancelled.Load() != 0 {
		t.Fatalf("b2 acked=%d cancelled=%d on close, want 0/0", b2.acked.Load(), b2.cancelled.Load())
	}
}

func TestWaitPublishDoneZeroTimeoutDoesNotHang(t *testing.T) {
	out := &Output{
		reliableMode: true,
		closeCh:      make(chan struct{}),
	}
	out.publishWg.Add(1)
	defer out.publishWg.Done()

	start := time.Now()
	err := out.WaitPublishDone(0)
	if err == nil {
		t.Fatal("expected WaitPublishDone(0) to return timeout error when publish is active")
	}
	if time.Since(start) > 100*time.Millisecond {
		t.Fatalf("WaitPublishDone(0) blocked unexpectedly: %s", time.Since(start))
	}
}

func TestCancelStartupPreemptsMakeGSE(t *testing.T) {
	allowDeliver := &atomic.Bool{}
	allowDeliver.Store(true)
	sockPath, _, _ := startTempUnixAgent(t, allowDeliver)

	rawCfg, err := common.NewConfigFrom(map[string]interface{}{
		"endpoint":      sockPath,
		"hostip":        "127.0.0.1",
		"cloudid":       0,
		"reliable_mode": true,
	})
	if err != nil {
		t.Fatalf("NewConfigFrom: %v", err)
	}

	CancelStartup()
	defer ResetStartupCancel()

	_, err = MakeGSE(nil, beat.Info{Beat: "test"}, outputs.NewNilObserver(), rawCfg)
	if !errors.Is(err, gse.ErrClientClosed) {
		t.Fatalf("MakeGSE after CancelStartup = %v, want ErrClientClosed", err)
	}
}

func TestReliablePublishCloseWaitPublishDoneConcurrentNoRace(t *testing.T) {
	for iter := 0; iter < 50; iter++ {
		out := &Output{
			reliableMode: true,
			closeCh:      make(chan struct{}),
		}

		const workers = 8
		startCh := make(chan struct{})
		var pubWg sync.WaitGroup
		batches := make([]*stubBatch, workers)
		for i := 0; i < workers; i++ {
			b := &stubBatch{}
			batches[i] = b
			pubWg.Add(1)
			go func(batch *stubBatch) {
				defer pubWg.Done()
				<-startCh
				_ = out.Publish(batch)
			}(b)
		}

		close(startCh)
		_ = out.Close()
		if err := out.WaitPublishDone(time.Second); err != nil {
			t.Fatalf("iter %d: WaitPublishDone failed: %v", iter, err)
		}

		// After Close() + WaitPublishDone() returns, any tracked batches must already be done
		// and a fresh Publish must be rejected with ErrClientClosed without ACK.
		snapAcked := make([]int64, workers)
		for i, b := range batches {
			snapAcked[i] = b.acked.Load()
		}
		pubWg.Wait()
		for i, b := range batches {
			if got := b.acked.Load(); got != snapAcked[i] {
				t.Fatalf("iter %d worker %d acked changed after WaitPublishDone returned: %d -> %d", iter, i, snapAcked[i], got)
			}
		}

		late := &stubBatch{}
		if err := out.Publish(late); !errors.Is(err, gse.ErrClientClosed) || late.acked.Load() != 0 {
			t.Fatalf("iter %d: late Publish err=%v acked=%d, want ErrClientClosed/0", iter, err, late.acked.Load())
		}
	}
}

func TestLegacyModeRejectsExplicitRateLimitAndKeepsFlowLimit(t *testing.T) {
	rejectCases := []struct {
		name string
		cfg  map[string]interface{}
	}{
		{
			name: "legacy_with_bytes_per_sec",
			cfg: map[string]interface{}{
				"endpoint":      "/tmp/nonexistent.sock",
				"reliable_mode": false,
				"rate_limit": map[string]interface{}{
					"bytes_per_sec": 1024,
				},
			},
		},
		{
			name: "legacy_with_recovery_bytes_per_sec",
			cfg: map[string]interface{}{
				"endpoint":      "/tmp/nonexistent.sock",
				"reliable_mode": false,
				"rate_limit": map[string]interface{}{
					"recovery_bytes_per_sec": 2048,
				},
			},
		},
		{
			name: "legacy_with_qps",
			cfg: map[string]interface{}{
				"endpoint":      "/tmp/nonexistent.sock",
				"reliable_mode": false,
				"rate_limit": map[string]interface{}{
					"qps": 10,
				},
			},
		},
	}

	for _, tc := range rejectCases {
		t.Run(tc.name, func(t *testing.T) {
			rawCfg, err := common.NewConfigFrom(tc.cfg)
			if err != nil {
				t.Fatalf("NewConfigFrom: %v", err)
			}
			_, err = MakeGSE(nil, beat.Info{Beat: "test"}, outputs.NewNilObserver(), rawCfg)
			if err == nil || !strings.Contains(err.Error(), "reliable_mode=true") {
				t.Fatalf("expected error mentioning reliable_mode=true, got: %v", err)
			}
		})
	}

	legacyCfg := Config{
		ReliableMode: false,
		FlowLimit:    1024,
	}
	if err := legacyCfg.Validate(); err != nil {
		t.Fatalf("legacy flowlimit config should remain valid, got: %v", err)
	}

	reliableCfg := Config{
		ReliableMode: true,
		RateLimit: bkcommon.RateLimitConfig{
			BytesPerSec: 1024,
		},
	}
	if err := reliableCfg.Validate(); err != nil {
		t.Fatalf("reliable rate_limit config should be valid, got: %v", err)
	}
}
