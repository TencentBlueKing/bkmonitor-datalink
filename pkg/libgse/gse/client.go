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
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/elastic/beats/libbeat/common"
	"github.com/elastic/beats/libbeat/logp"

	bkcommon "github.com/TencentBlueKing/bkmonitor-datalink/pkg/libgse/common"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/libgse/monitoring"
)

// Config GseClient config
type Config struct {
	ReconnectTimes   uint          `config:"reconnecttimes"`
	RetryTimes       uint          `config:"retrytimes"`
	RetryInterval    time.Duration `config:"retryinterval"`
	RetryMaxInterval time.Duration `config:"retrymaxinterval"` // 断连退避上限，默认 30s
	DialTimeout      time.Duration `config:"dialtimeout"`      // 单次拨号超时，默认 5s

	// 单一可靠模式总开关（默认 false，严格兼容存量）：
	// 开启后启用断连无限退避背压、写后 ACK、退出可中断等可靠能力。
	ReliableMode bool `config:"reliable_mode"`
	// 可靠模式下启动期遇到 Agent 不可用是否可取消退避等待（reliable_mode=true 时默认 true）。
	StartupWaitAgent *bool `config:"startup_wait_agent"`

	// 保留旧版标量限速配置，确保 `flowlimit: 2097152` 解码兼容。
	LegacyFlowLimit int64 `config:"flowlimit"`
	// 新版统一流控配置，使用独立对象键名 `rate_limit`。
	RateLimit bkcommon.RateLimitConfig `config:"rate_limit"`

	MsgQueueSize uint          `config:"mqsize"`
	WriteTimeout time.Duration `config:"writetimeout"`
	ReadTimeout  time.Duration `config:"readtimeout"`
	Endpoint     string        `config:"endpoint"`
	Nonblock     bool          `config:"nonblock"` // TODO not used now
}

const (
	EINVAL int = iota
	ErrNetClosing
	ErrIOTimeout
	EPIPE
	ErrNotConnected
)

var defaultConfig = Config{
	MsgQueueSize:     1,
	WriteTimeout:     5 * time.Second,
	ReadTimeout:      60 * time.Second,
	Nonblock:         false,
	RetryTimes:       3,
	RetryInterval:    3 * time.Second,
	RetryMaxInterval: 30 * time.Second,
	DialTimeout:      5 * time.Second,
	ReconnectTimes:   3,
}

var (
	metricGseClientConnected     = monitoring.NewInt("gse_client_connected")      // 连接次数
	metricGseClientConnectRetry  = monitoring.NewInt("gse_client_connect_retry")  // 连接重试次数
	metricGseClientConnectFailed = monitoring.NewInt("gse_client_connect_failed") // 连接失败次数

	metricGseClientReceived    = monitoring.NewInt("gse_client_received")     // 接收的请求数
	metricGseClientClose       = monitoring.NewInt("gse_client_close")        // 客户端连接断开计数
	metricGseClientServerClose = monitoring.NewInt("gse_client_server_close") // 服务端连接断开计数
	metricGseClientSendTimeout = monitoring.NewInt("gse_client_send_timeout") // 采集器发送超时次数
	metricGseClientSendRetry   = monitoring.NewInt("gse_client_send_retry")   // 重试的请求数
	metricGseClientSendFailed  = monitoring.NewInt("gse_client_send_failed")  // 发送失败的数量
	metricGseClientSendTotal   = monitoring.NewInt("gse_client_send_total")   // 发送成功的数量

	metricGseClientSendBytesTotal         = monitoring.NewInt("gse_client_send_bytes_total")
	metricGseClientBlockedDurationSeconds = monitoring.NewFloat("gse_client_blocked_duration_seconds")

	metricGseAgentReceived      = monitoring.NewInt("gse_agent_received")
	metricGseAgentReceiveFailed = monitoring.NewInt("gse_agent_receive_failed")
	GseCheck                    = false
	IsContainerMode             = false
)

// GseClient : gse client
// used for send data and get agent info
type GseClient struct {
	socket       GseConnection
	agentInfo    AgentInfo
	agentInfoMu  sync.RWMutex
	quitChan     chan bool
	checkRetry   chan struct{}
	connectTimes atomic.Int64 // 用于重连计数：达到限额后，将使用原socket进行通讯
	msgChan      chan sendEnvelope
	msgQueueSize uint // msg queue szie
	cfg          Config
	silentQuit   atomic.Bool
	timeoutCount int

	// 可靠模式并发与生命周期同步原语
	sendMu          sync.Mutex
	closing         bool
	inFlightSenders sync.WaitGroup
	quitCtx         context.Context
	quitCancel      context.CancelFunc
	quitCh          chan struct{}
	senderDone      chan struct{}
	closeOnce       sync.Once

	// 控制报文独立槽位（不占用 msgChan）
	confPending  atomic.Bool
	confNotifyCh chan struct{}

	limiter          *bkcommon.AdaptiveFlowLimiter
	blocked          atomic.Bool
	blockedSinceNano atomic.Int64

	hookMu        sync.RWMutex
	onUnblockedFn func()

	logMu     sync.Mutex
	lastLogAt time.Time

	randMu sync.Mutex
	rng    *rand.Rand
}

const maxTimeoutCount = 128 // 当连续超时达到此阈值时 采集器重连

// ValidateAndNormalizeConfig 校验并填充 GseClient 配置默认值。
func ValidateAndNormalizeConfig(c *Config) error {
	if c == nil {
		return errors.New("nil gse client config")
	}
	if c.MsgQueueSize == 0 {
		c.MsgQueueSize = 1
	}
	if c.WriteTimeout <= 0 {
		c.WriteTimeout = 5 * time.Second
	}
	if c.ReadTimeout <= 0 {
		c.ReadTimeout = 60 * time.Second
	}
	if c.RetryInterval <= 0 {
		c.RetryInterval = 3 * time.Second
	}
	if c.RetryMaxInterval <= 0 {
		c.RetryMaxInterval = 30 * time.Second
	}
	if c.RetryMaxInterval < c.RetryInterval {
		logp.Warn("gse retrymaxinterval (%s) < retryinterval (%s), clamping to %s",
			c.RetryMaxInterval, c.RetryInterval, c.RetryInterval)
		c.RetryMaxInterval = c.RetryInterval
	}
	if c.DialTimeout <= 0 {
		c.DialTimeout = defaultDialTimeout
	}
	if c.StartupWaitAgent == nil {
		wait := c.ReliableMode
		c.StartupWaitAgent = &wait
	}

	if !c.ReliableMode && c.RateLimit.HasExplicitRateLimit() {
		return errors.New("rate_limit requires reliable_mode=true; use flowlimit when reliable_mode=false")
	}
	normRateLimit, err := bkcommon.ValidateAndNormalizeRateLimit(c.LegacyFlowLimit, c.RateLimit)
	if err != nil {
		return err
	}
	c.RateLimit = normRateLimit
	return nil
}

// NewGseClient create a gse client
// host set to default gse ipc path, different from linux and windows
func NewGseClient(cfg *common.Config) (*GseClient, error) {
	c := defaultConfig
	if err := cfg.Unpack(&c); err != nil {
		logp.Err("unpack config error, %v", err)
		return nil, err
	}
	return NewGseClientFromConfig(c)
}

func NewGseClientFromConfig(c Config) (*GseClient, error) {
	if err := ValidateAndNormalizeConfig(&c); err != nil {
		logp.Err("validate gse client config error, %v", err)
		return nil, err
	}
	logp.Info("gse client config: %+v", c)

	quitCtx, quitCancel := context.WithCancel(context.Background())
	cli := &GseClient{
		cfg:          c,
		msgQueueSize: c.MsgQueueSize,
		quitChan:     make(chan bool),
		quitCtx:      quitCtx,
		quitCancel:   quitCancel,
		quitCh:       make(chan struct{}),
		confNotifyCh: make(chan struct{}, 1),
		checkRetry:   make(chan struct{}, 1),
		limiter:      bkcommon.NewAdaptiveFlowLimiter(c.RateLimit),
		rng:          rand.New(rand.NewSource(time.Now().UnixNano())),
	}
	conn := NewGseConnection()
	conn.SetTimeoutTime(c.ReadTimeout, c.WriteTimeout)
	conn.SetDialTimeout(c.DialTimeout)
	if c.Endpoint != "" {
		conn.SetHost(c.Endpoint)
	}
	cli.socket = conn
	return cli, nil
}

// Start : start client
// start to recv msg and get agent info
// run as goroutine
func (c *GseClient) Start() error {
	c.sendMu.Lock()
	closing := c.closing
	c.sendMu.Unlock()
	if closing {
		return ErrClientClosed
	}

	var err error
	if c.cfg.ReliableMode {
		err = c.connectReliable(c.quitCtx)
	} else {
		err = c.connect()
	}
	if err != nil {
		c.CloseSilent()
		return err
	}

	c.sendMu.Lock()
	if c.closing {
		c.sendMu.Unlock()
		return ErrClientClosed
	}
	c.msgChan = make(chan sendEnvelope, c.msgQueueSize)
	c.senderDone = make(chan struct{})
	c.sendMu.Unlock()

	go c.recvMsgFromAgent()
	// default request agent info evry 31s
	go c.updateAgentInfo(time.Second * 31)
	go c.msgSender()
	logp.Info("gse client start")
	return nil
}

// StartWithoutCheckConn : start client without check connection
func (c *GseClient) StartWithoutCheckConn() {
	c.sendMu.Lock()
	if c.closing {
		c.sendMu.Unlock()
		return
	}
	c.msgChan = make(chan sendEnvelope, c.msgQueueSize)
	c.senderDone = make(chan struct{})
	c.sendMu.Unlock()

	go c.recvMsgFromAgent()
	// default request agent info evry 31s
	go c.updateAgentInfo(time.Second * 31)
	go c.msgSender()
	logp.Info("gse client start no check")
}

// Close : release resources
func (c *GseClient) Close() {
	c.closeInternal(false)
}

// CloseSilent : release resources silently
// 静默关闭 不打印 Err 日志
func (c *GseClient) CloseSilent() {
	c.closeInternal(true)
}

func (c *GseClient) closeInternal(silent bool) {
	c.closeOnce.Do(func() {
		if silent {
			c.silentQuit.Store(true)
		} else {
			logp.Err("gse client closed")
		}

		c.sendMu.Lock()
		c.closing = true
		cancel := c.quitCancel
		quitCh := c.quitCh
		legacyQuit := c.quitChan
		senderDone := c.senderDone
		msgChan := c.msgChan
		c.sendMu.Unlock()

		if cancel != nil {
			cancel()
		}
		if quitCh != nil {
			close(quitCh)
		}
		if legacyQuit != nil {
			close(legacyQuit)
		}

		if rc, ok := c.socket.(reliableConnection); ok {
			_ = rc.ClosePermanent()
		} else if c.socket != nil {
			_ = c.socket.Close()
		}

		// 等待所有已通过 closing 检查的 Send/TrySend 退出，此后 msgChan 绝无新写入。
		c.inFlightSenders.Wait()

		// 可靠模式下所有等待均可被 quitCtx 打断，必须等 msgSender 彻底退出后再唯一排空 msgChan。
		if c.cfg.ReliableMode && senderDone != nil {
			<-senderDone
		}

		if msgChan != nil {
			for {
				select {
				case env := <-msgChan:
					completeEnvelope(env, ErrClientClosed)
				default:
					return
				}
			}
		}
	})
}

// ==========================================

// GetAgentInfo : get agent info
// client will update info from gse agent every 1min
// request from agent first time when client start
func (c *GseClient) GetAgentInfo() (AgentInfo, error) {
	c.agentInfoMu.RLock()
	info := c.agentInfo
	c.agentInfoMu.RUnlock()
	return info, nil
}

func (c *GseClient) getAgentInfoCopy() AgentInfo {
	c.agentInfoMu.RLock()
	info := c.agentInfo
	c.agentInfoMu.RUnlock()
	return info
}

func (c *GseClient) isAgentInfoEmpty() bool {
	info := c.getAgentInfoCopy()
	return info.IsEmpty()
}

// Send : send msg to client
// will bolck when queue is full
func (c *GseClient) Send(msg GseMsg) error {
	return c.enqueueEnvelope(msg, false)
}

// SendSync : send msg to client synchronously
func (c *GseClient) SendSync(msg GseMsg) error {
	metricGseClientReceived.Add(1)
	err := c.sendRawData(msg.ToBytes())
	if err != nil {
		metricGseClientSendFailed.Add(1)
		return err
	}
	metricGseClientSendTotal.Add(1)
	return nil
}

// SendWithNewConnection : send msg to client with new connection every time
func (c *GseClient) SendWithNewConnection(msg GseMsg) error {
	// new connection
	socket := NewGseConnection()
	err := socket.Dial()
	if err != nil {
		return err
	}
	defer socket.Close()

	retry := 3
	var n int
	for retry > 0 {
		n, err = socket.Write(msg.ToBytes())
		if err == nil {
			logp.Debug("gse", "send size: %d", n)
			break
		} else {
			logp.Err("gse client sendRawData failed, %v", err)
			c.reconnect()
			retry--
		}
	}

	logp.Debug("gse", "send with new conneciton")
	return nil
}

// connect : connect to agent
// try to connect again several times until connected
// program will quit if failed finaly
func (c *GseClient) connect() error {
	retry := c.cfg.RetryTimes
	var err error
	retryTimes := 1

	// 判断连接时间间隔，默认 30s
	var intervalTime time.Duration
	if c.cfg.RetryInterval == 0 {
		intervalTime = time.Second * 30
	} else {
		intervalTime = c.cfg.RetryInterval
	}

	// 判断连接次数，默认为 1
	if retry == 0 {
		retry = 1
	}

	t0 := time.Now()
	// 连接 gse 的前置校验
	for GseCheck {
		// 检查 socket 是否能连接
		if err := c.socket.Dial(); err != nil {
			logp.Err("try connect gse socket %d times, err: %v", retryTimes, err)
			time.Sleep(intervalTime)
			retryTimes++
			continue
		}

		// 检查 socket 能否写数据 agentinfo 接口
		msg := NewGseRequestConfMsg()
		if err := c.sendRawData(msg.ToBytes()); err != nil {
			logp.Err("try send data to socket %d times, err: %v", retryTimes, err)
			time.Sleep(intervalTime)
			retryTimes++

			// 写失败 关闭链接 下次循环重新建链
			_ = c.socket.Close()
			continue
		}

		// 等待数据读取
		go c.recvMsgFromAgent()

		n := 0
		var recv bool

		// 持续 10s 钟未收到数据则判定异常
		for n <= 10 {
			n++
			if c.isAgentInfoEmpty() {
				time.Sleep(time.Second)
			} else {
				recv = true
				break
			}
		}

		if !recv {
			// 未收到数据通知 recv goroutine 退出
			select {
			case c.checkRetry <- struct{}{}:
			default:
			}
			logp.Err("try recv data from socket %d times, agentInfo: %+v", retryTimes, c.getAgentInfoCopy())
			time.Sleep(intervalTime)
			retryTimes++

			// 读失败 关闭链接 下次循环重新建链
			_ = c.socket.Close()
			continue
		}

		fmt.Printf("%s [Bingo]: gse check success, take: %v, program exit, agentInfo: %+v\n", time.Now().Format(time.RFC3339), time.Since(t0), c.getAgentInfoCopy())
		c.CloseSilent()
		os.Exit(0) // 链接成功 退出检查
	}

	for retry > 0 {
		err = c.socket.Dial()
		if err == nil {
			metricGseClientConnected.Add(1)
			logp.Info("gse client socket connected")
			return nil
		}

		// 针对不同 error 需要单独处理
		// 如果 socket 文件不存在 那就不用尝试了（容器模式下）直接退出
		if strings.Contains(err.Error(), "no such file or directory") && IsContainerMode {
			logp.Err("no socket found, exit program")
			time.Sleep(3 * time.Second) // 避免频繁重启
			os.Exit(1)
		}

		metricGseClientConnectRetry.Add(1)
		logp.Err("try %d times", c.cfg.RetryTimes-retry)
		time.Sleep(intervalTime)
		retry--
	}
	metricGseClientConnectFailed.Add(1)
	return err
}

// reconnect: reconnect to agent
func (c *GseClient) reconnect() {
	logp.Err("gse client reconnecting...")

	// close quitChan will stop updateAgentInfo and msgSender goroutine
	// close(c.quitChan)
	c.socket.Close()
	time.Sleep(time.Second)

	err := c.connect()
	if err != nil {
		logp.Err("connect failed, %v", err)
		return
	}
}

// request agent info every interval time
func (c *GseClient) updateAgentInfo(interval time.Duration) {
	logp.Info("gse client start update agent info")
	if err := c.requestAgentInfo(); err != nil && !errors.Is(err, ErrClientClosed) {
		logp.Err("gse client send sync cfg command failed, %v", err)
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			logp.Debug("gse", "send sync cfg command")
			if err := c.requestAgentInfo(); err != nil && !errors.Is(err, ErrClientClosed) {
				logp.Err("gse client send sync cfg command failed, error %v", err)
				continue
			}
		case <-c.quitCh:
			if !c.silentQuit.Load() {
				logp.Err("gse client updateAgentInfo quit")
			}
			return
		}
	}
}

// msgSender : get msg from queue, send it to agent
func (c *GseClient) msgSender() {
	if c.senderDone != nil {
		defer close(c.senderDone)
	}
	logp.Info("gse client start send msg")
	for {
		if c.isClosed() {
			return
		}
		if c.cfg.ReliableMode {
			c.flushPendingControl()
		}

		select {
		case <-c.confNotifyCh:
			if c.cfg.ReliableMode {
				c.flushPendingControl()
			}
		case env := <-c.msgChan:
			err := c.sendRawData(env.msg.ToBytes())
			completeEnvelope(env, err)
			if err != nil {
				metricGseClientSendFailed.Add(1)
				if errors.Is(err, ErrClientClosed) {
					if !c.silentQuit.Load() {
						logp.Err("gse client msgSender quit")
					}
					return
				}
				logp.Err("gse client send failed: %v", err)
				continue
			}
			metricGseClientSendTotal.Add(1)
		case <-c.quitCh:
			if !c.silentQuit.Load() {
				logp.Err("gse client msgSender quit")
			}
			return
		}
	}
}

// sendRawData : send binary data
func (c *GseClient) sendRawData(data []byte) error {
	if c.cfg.ReliableMode {
		return c.sendRawDataReliable(data)
	}
	return c.sendRawDataLegacy(data)
}

func (c *GseClient) sendRawDataLegacy(data []byte) error {
	retry := c.cfg.RetryTimes
	var err error
	var n int
	for retry > 0 {
		if c.isClosed() {
			return ErrClientClosed
		}
		n, err = c.socket.Write(data)
		if err == nil {
			logp.Debug("gse", "send size: %d", n)
			c.onWriteSuccess()
			c.timeoutCount = 0 // 一旦有一次发送成功则重置 timeout 次数
			break
		}

		// 发送重试: 根据连接状态及全局连接次数判断是否需要重连
		metricGseClientSendRetry.Add(1)
		opErrno := c.getOpErrno(err)
		isReconnect := c.isReconnectable(opErrno)

		// 当判断需要重连 或者超时次数达到阈值时重连
		if isReconnect || c.timeoutCount >= maxTimeoutCount {
			c.reconnect()
			c.onReconnectSuccess()
			c.timeoutCount = 0 // 发送重连 timeout 次数重置（无论是因超时而重连 避免持续陷入此逻辑）
		}
		logp.Err(
			"gse client sendRawDat failed: isReconnect=>%t, connectTimes=>%d, Err=>%v",
			isReconnect, c.connectTimes.Load(), err)
		time.Sleep(c.cfg.RetryInterval)

		// 如果写超时则持续写入，避免数据丢失
		if opErrno == ErrIOTimeout {
			continue
		}
		retry--
	}
	return err
}

// 获取unix连接异常信息（无 unsafe.Pointer，使用标准 errors.Is/As 判定）
func (c *GseClient) getOpErrno(err error) int {
	if err == nil {
		return EINVAL
	}
	if errors.Is(err, syscall.EINVAL) {
		return EINVAL
	}
	if errors.Is(err, errNoConnection) || errors.Is(err, ErrClientClosed) {
		return ErrNotConnected
	}
	if errors.Is(err, net.ErrClosed) || strings.Contains(err.Error(), "use of closed network connection") {
		return ErrNetClosing
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return ErrIOTimeout
	}
	if os.IsTimeout(err) || strings.Contains(err.Error(), "i/o timeout") {
		return ErrIOTimeout
	}
	if errors.Is(err, syscall.EPIPE) || strings.Contains(err.Error(), "broken pipe") || strings.Contains(err.Error(), "pipe") {
		return EPIPE
	}
	return EINVAL
}

// isReconnectable： 用于写失败的重连判断
func (c *GseClient) isReconnectable(opErrno int) bool {
	// 写超时使用原连接进行重试
	if opErrno == ErrIOTimeout {
		metricGseClientSendTimeout.Add(1)
		c.timeoutCount++
		return false
	}
	// 连接关闭后，直接进行重连
	if opErrno == ErrNetClosing || opErrno == ErrNotConnected {
		metricGseClientClose.Add(1)
		return true
	}

	// 当连接次数超过重连次数限制，使用原socket进行通讯
	return int64(c.cfg.ReconnectTimes) >= c.connectTimes.Load()
}

// 如果是服务端关闭，则重设连接次数
func (c *GseClient) onServerClose() {
	c.connectTimes.Store(0)
}

// 向gse agent写入成功时减少重连次数
func (c *GseClient) onReconnectSuccess() {
	c.connectTimes.Add(1)
}

// 向gse agent写入失败的处理操作
func (c *GseClient) onWriteSuccess() {
	for {
		cur := c.connectTimes.Load()
		if cur <= 0 {
			return
		}
		if c.connectTimes.CompareAndSwap(cur, cur-1) {
			return
		}
	}
}

// RequestAgentInfo : request agent info
func (c *GseClient) requestAgentInfo() error {
	logp.Debug("gse", "request agent info")
	if c.cfg.ReliableMode {
		c.RequestAgentInfoAsync()
		return nil
	}
	msg := NewGseRequestConfMsg()
	return c.Send(msg)
}

// agentInfoMsgHandler: parse to agent info
func (c *GseClient) agentInfoMsgHandler(buf []byte) bool {
	var parsed AgentInfo
	if err := json.Unmarshal(buf, &parsed); err != nil {
		logp.Err("gse client data is not json, %s", string(buf))
		return false
	}
	hostname, err := os.Hostname()
	if err != nil {
		hostname = ""
	}
	parsed.Hostname = hostname

	c.agentInfoMu.Lock()
	c.agentInfo = parsed
	c.agentInfoMu.Unlock()
	logp.Debug("gse", "update agent info, %+v", parsed)
	return true
}

func (c *GseClient) recvMsgFromAgent() {
	logp.Info("gse client start recv msg")
	eofBackoff := c.cfg.RetryInterval
	maxBackoff := c.cfg.RetryMaxInterval
	var eofAttempt uint64
	for {
		select {
		case <-c.checkRetry:
			return
		case <-c.quitCh:
			if !c.silentQuit.Load() {
				logp.Err("gse client recvMsgFromAgent quit")
			}
			return
		default:
			headbufLen := 8 // GseLocalCommandMsg size
			headbuf := make([]byte, headbufLen)
			gen, n, err := c.readWithConnSnapshot(headbuf)

			if err == io.EOF {
				metricGseClientServerClose.Add(1)
				if c.cfg.ReliableMode {
					eofAttempt++
					if !c.silentQuit.Load() {
						c.logRetryThrottled(eofAttempt, "socket closed by remote (attempt=%d, backoff=%s)", eofAttempt, eofBackoff)
					}
					c.onWriteBlockedReliable()
					reconnErr := c.reconnectWithGen(gen)
					c.onServerClose()
					if reconnErr != nil {
						if errors.Is(reconnErr, ErrClientClosed) || c.isClosed() {
							return
						}
						metricGseClientConnectRetry.Add(1)
						if !c.sleepWithQuit(c.jitteredBackoff(eofBackoff)) {
							return
						}
						eofBackoff = nextBackoff(eofBackoff, maxBackoff)
						continue
					}
					// 首次 EOF 允许立即重连；连续 EOF 即使重连成功也复用退避，防止 accept-close 循环触发高频重连。
					if eofAttempt == 1 {
						continue
					}
					if !c.sleepWithQuit(c.jitteredBackoff(eofBackoff)) {
						return
					}
					eofBackoff = nextBackoff(eofBackoff, maxBackoff)
					continue
				}
				if !c.silentQuit.Load() {
					logp.Err("socket closed by remote")
				}
				c.reconnect()
				c.onServerClose()
				continue
			} else if err != nil {
				if errors.Is(err, ErrClientClosed) || c.isClosed() {
					return
				}
				metricGseAgentReceiveFailed.Add(1)
				if c.cfg.ReliableMode {
					op := c.getOpErrno(err)
					if op == ErrIOTimeout {
						continue
					}
					eofAttempt++
					if !c.silentQuit.Load() {
						c.logRetryThrottled(eofAttempt, "gse client recv err (attempt=%d, backoff=%s): %v", eofAttempt, eofBackoff, err)
					}
					c.onWriteBlockedReliable()
					if reconnErr := c.reconnectWithGen(gen); errors.Is(reconnErr, ErrClientClosed) || c.isClosed() {
						return
					}
					if !c.sleepWithQuit(c.jitteredBackoff(eofBackoff)) {
						return
					}
					eofBackoff = nextBackoff(eofBackoff, maxBackoff)
					continue
				}
				if !c.silentQuit.Load() {
					logp.Err("gse client recv err %v", err)
				}
				time.Sleep(time.Second)
				continue
			} else if n != headbufLen {
				metricGseAgentReceiveFailed.Add(1)
				if !c.silentQuit.Load() {
					logp.Err("gse client recv only %d bytes", n)
				}
				continue
			}
			metricGseAgentReceived.Add(1)

			logp.Debug("gse", "recv len : %d", n)

			var msg GseLocalCommandMsg
			msg.MsgType = binary.BigEndian.Uint32(headbuf[:4])
			msg.BodyLen = binary.BigEndian.Uint32(headbuf[4:])
			logp.Debug("gse", "msg type=%d, len=%d", msg.MsgType, msg.BodyLen)

			if msg.MsgType == GSE_TYPE_GET_CONF {
				if msg.BodyLen > 16*1024*1024 {
					logp.Err("gse client invalid agent info len %d", msg.BodyLen)
					continue
				}
				databuf := make([]byte, msg.BodyLen)
				_, bodyN, bodyErr := c.readWithConnSnapshot(databuf)
				if bodyErr != nil || bodyN != int(msg.BodyLen) {
					if errors.Is(bodyErr, ErrClientClosed) || c.isClosed() {
						return
					}
					logp.Err("gse client read err, n=%d/%d err=%v", bodyN, msg.BodyLen, bodyErr)
					continue
				}
				if c.agentInfoMsgHandler(databuf) {
					eofAttempt = 0
					eofBackoff = c.cfg.RetryInterval
				}
			} else {
				eofAttempt = 0
				eofBackoff = c.cfg.RetryInterval
			}
		}
	}
}
