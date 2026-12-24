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
	"net"
	"sync"
	"time"
)

const defaultDialTimeout = 5 * time.Second

// lockedConnHolder 为 Unix 与 Windows 连接提供同锁原子代次快照、防复活校验与可取消拨号。
type lockedConnHolder struct {
	mu           sync.RWMutex
	reconnMu     sync.Mutex
	conn         net.Conn
	gen          uint64
	closed       bool
	host         string
	netType      string
	dialTimeout  time.Duration
	writeTimeout time.Duration
	readTimeout  time.Duration
}

func (h *lockedConnHolder) SetTimeoutTime(r time.Duration, w time.Duration) {
	h.mu.Lock()
	h.readTimeout = r
	h.writeTimeout = w
	h.mu.Unlock()
}

func (h *lockedConnHolder) SetDialTimeout(d time.Duration) {
	if d <= 0 {
		return
	}
	h.mu.Lock()
	h.dialTimeout = d
	h.mu.Unlock()
}

func (h *lockedConnHolder) SetHost(host string) {
	h.mu.Lock()
	h.host = host
	h.mu.Unlock()
}

func (h *lockedConnHolder) snapshotForIO() (net.Conn, uint64, time.Duration, time.Duration, bool) {
	h.mu.RLock()
	conn := h.conn
	gen := h.gen
	rTimeout := h.readTimeout
	wTimeout := h.writeTimeout
	closed := h.closed
	h.mu.RUnlock()
	return conn, gen, rTimeout, wTimeout, closed
}

func (h *lockedConnHolder) DialContext(ctx context.Context) error {
	h.mu.RLock()
	currentGen := h.gen
	h.mu.RUnlock()
	_, err := h.Reconnect(ctx, currentGen)
	return err
}

func (h *lockedConnHolder) Dial() error {
	return h.DialContext(context.Background())
}

// Reconnect 串行化重连并比对失败代次，防止并发路径重复重连或 Close 后连接复活。
func (h *lockedConnHolder) Reconnect(ctx context.Context, failedGen uint64) (uint64, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	h.reconnMu.Lock()
	defer h.reconnMu.Unlock()

	h.mu.Lock()
	if h.closed {
		gen := h.gen
		h.mu.Unlock()
		return gen, ErrClientClosed
	}
	// 其他协程已成功装入更新代次的有效连接，直接复用。
	if h.conn != nil && h.gen != failedGen {
		gen := h.gen
		h.mu.Unlock()
		return gen, nil
	}
	oldConn := h.conn
	h.conn = nil
	netType := h.netType
	addr := h.host
	dialTimeout := h.dialTimeout
	if dialTimeout <= 0 {
		dialTimeout = defaultDialTimeout
	}
	h.mu.Unlock()

	if oldConn != nil {
		_ = oldConn.Close()
	}

	dialer := net.Dialer{Timeout: dialTimeout}
	newConn, err := dialer.DialContext(ctx, netType, addr)
	if err != nil {
		h.mu.RLock()
		gen := h.gen
		h.mu.RUnlock()
		return gen, err
	}

	h.mu.Lock()
	if h.closed {
		gen := h.gen
		h.mu.Unlock()
		_ = newConn.Close()
		return gen, ErrClientClosed
	}
	if h.conn != nil && h.gen != failedGen {
		gen := h.gen
		h.mu.Unlock()
		_ = newConn.Close()
		return gen, nil
	}
	h.conn = newConn
	h.gen++
	gen := h.gen
	h.mu.Unlock()
	return gen, nil
}

func (h *lockedConnHolder) WriteWithGen(b []byte) (uint64, int, error) {
	conn, gen, _, wTimeout, closed := h.snapshotForIO()
	if closed {
		return gen, 0, ErrClientClosed
	}
	if conn == nil {
		return gen, 0, errNoConnection
	}
	if wTimeout > 0 {
		if err := conn.SetWriteDeadline(time.Now().Add(wTimeout)); err != nil {
			return gen, 0, err
		}
	}
	n, err := conn.Write(b)
	return gen, n, err
}

func (h *lockedConnHolder) ReadWithGen(b []byte) (uint64, int, error) {
	conn, gen, rTimeout, _, closed := h.snapshotForIO()
	if closed {
		return gen, 0, ErrClientClosed
	}
	if conn == nil {
		return gen, 0, errNoConnection
	}
	if rTimeout > 0 {
		if err := conn.SetReadDeadline(time.Now().Add(rTimeout)); err != nil {
			return gen, 0, err
		}
	}
	n, err := conn.Read(b)
	return gen, n, err
}

func (h *lockedConnHolder) Write(b []byte) (int, error) {
	_, n, err := h.WriteWithGen(b)
	return n, err
}

func (h *lockedConnHolder) Read(b []byte) (int, error) {
	_, n, err := h.ReadWithGen(b)
	return n, err
}

// Invalidate 在发生短写或控制帧失败时立即按代次废弃并关闭连接，防止半包连接被后续帧复用。
func (h *lockedConnHolder) Invalidate(failedGen uint64) {
	h.mu.Lock()
	var old net.Conn
	if h.conn != nil && (failedGen == 0 || h.gen == failedGen) {
		old = h.conn
		h.conn = nil
	}
	h.mu.Unlock()
	if old != nil {
		_ = old.Close()
	}
}

// Close 仅关闭当前 socket 句柄（保留供 legacy reconnect() 循环使用）。
func (h *lockedConnHolder) Close() error {
	h.mu.Lock()
	conn := h.conn
	h.conn = nil
	h.mu.Unlock()
	if conn == nil {
		return nil
	}
	return conn.Close()
}

// ClosePermanent 永久标记连接已关闭并关闭现有句柄，阻止后续任何 DialContext 复活连接。
func (h *lockedConnHolder) ClosePermanent() error {
	h.mu.Lock()
	h.closed = true
	conn := h.conn
	h.conn = nil
	h.mu.Unlock()
	if conn == nil {
		return nil
	}
	return conn.Close()
}
