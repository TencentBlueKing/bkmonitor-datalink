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
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/elastic/beats/libbeat/beat"
	"github.com/elastic/beats/libbeat/common"
	"github.com/elastic/beats/libbeat/logp"
	"github.com/elastic/beats/libbeat/outputs"
	"github.com/elastic/beats/libbeat/publisher"

	bkcommon "github.com/TencentBlueKing/bkmonitor-datalink/pkg/libgse/common"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/libgse/gse"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/libgse/monitoring"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/libgse/monitoring/report/bkpipe"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/libgse/storage"
)

const maxSyncAgentInfoTimeout = 10 // unit: second

var (
	MetricGseTaskPublishTotal  = "gse_publish_total"  // 按任务计算发送次数
	MetricGseTaskPublishFailed = "gse_publish_failed" // 按任务计算发送失败次数
)

var (
	MetricGseAgentInfoFailed = monitoring.NewInt("gse_agent_info_failed") // 获取Agent失败次数
	MetricGseSendTotal       = monitoring.NewInt("gse_send_total")        // 发送给gse client的事件数

	MetricGsePublishReceived = monitoring.NewInt("gse_publish_received") // publish：接收事件数
	MetricGsePublishDropped  = monitoring.NewInt("gse_publish_dropped")  // publish：丢失的事件数（缺少dataid）
	MetricGsePublishTotal    = monitoring.NewInt("gse_publish_total")    // publish：发送事件数
	MetricGsePublishFailed   = monitoring.NewInt("gse_publish_failed")   // publish：发送失败数

	MetricGseReportReceived  = monitoring.NewInt("gse_report_received")   // report：接收事件数
	MetricGseReportSendTotal = monitoring.NewInt("gse_report_send_total") // report：发送事件数
	MetricGseReportFailed    = monitoring.NewInt("gse_report_failed")     // report：发送失败数
)

func init() {
	outputs.RegisterType("gse", MakeGSE)
}

var MarshalFunc = json.Marshal

// Output : gse output, for libbeat output
type Output struct {
	cli          *gse.GseClient
	aif          *AgentInfoFetcher
	fl           *bkcommon.FlowLimiter
	fastMode              bool
	concurrency           int
	reliableMode          bool
	backlogThresholdBytes int64

	closed    atomic.Bool
	closeCh   chan struct{}
	closeOnce sync.Once
	publishMu sync.Mutex
	publishWg sync.WaitGroup
}

var (
	activeOutputMu  sync.RWMutex
	activeOutput    *Output
	pendingBacklog  bkcommon.BacklogChecker
	pendingUnblock  func()
	startupCanceled atomic.Bool
)

// ResetStartupCancel 重置启动阶段取消标记，供新一轮 beat 初始化前调用。
func ResetStartupCancel() {
	startupCanceled.Store(false)
}

func setActiveOutput(out *Output) {
	activeOutputMu.Lock()
	activeOutput = out
	checker := pendingBacklog
	unblock := pendingUnblock
	canceled := startupCanceled.Load()
	activeOutputMu.Unlock()

	if out != nil && out.cli != nil {
		if checker != nil {
			out.cli.RegisterBacklogChecker(checker)
		}
		if unblock != nil {
			out.cli.SetOnUnblocked(unblock)
		}
	}
	if canceled && out != nil {
		_ = out.Close()
	}
}

func getActiveOutput() *Output {
	activeOutputMu.RLock()
	out := activeOutput
	activeOutputMu.RUnlock()
	return out
}

// IsReliableMode 返回当前生效 GSE 输出是否开启了可靠模式。
func IsReliableMode() bool {
	if out := getActiveOutput(); out != nil {
		return out.reliableMode
	}
	return false
}

// IsBlocked 返回当前 GSE 客户端是否处于断连/写阻塞保护状态。
func IsBlocked() bool {
	if out := getActiveOutput(); out != nil && out.cli != nil {
		return out.cli.IsBlocked()
	}
	return false
}

// RecoveryBacklogThresholdBytes 返回当前生效 GSE 输出配置的积压低水位阈值。
func RecoveryBacklogThresholdBytes() int64 {
	if out := getActiveOutput(); out != nil && out.backlogThresholdBytes > 0 {
		return out.backlogThresholdBytes
	}
	return bkcommon.DefaultRecoveryBacklogThresholdBytes
}

// RegisterBacklogChecker 注入上游磁盘与队列积压检测回调。
func RegisterBacklogChecker(fn bkcommon.BacklogChecker) {
	activeOutputMu.Lock()
	pendingBacklog = fn
	out := activeOutput
	activeOutputMu.Unlock()
	if out != nil && out.cli != nil {
		out.cli.RegisterBacklogChecker(fn)
	}
}

// SetOnUnblocked 注入链路恢复可写通知回调。
func SetOnUnblocked(fn func()) {
	activeOutputMu.Lock()
	pendingUnblock = fn
	out := activeOutput
	activeOutputMu.Unlock()
	if out != nil && out.cli != nil {
		out.cli.SetOnUnblocked(fn)
	}
}

// WaitPublishDone 在停机 Stage 2 有界等待在途 Output.Publish 完成，确保不再产生新 ACK。
func WaitPublishDone(timeout time.Duration) error {
	out := getActiveOutput()
	if out == nil {
		return nil
	}
	return out.WaitPublishDone(timeout)
}

// CancelStartup 通知可能卡在启动期等待连接或 agentInfo 的 GSE 输出退出。
func CancelStartup() {
	startupCanceled.Store(true)
	if out := getActiveOutput(); out != nil {
		_ = out.Close()
	}
}

// SetActiveReliableForTest 仅用于单元测试注入可靠模式激活状态并返回还原函数。
func SetActiveReliableForTest(reliable bool) func() {
	activeOutputMu.Lock()
	prevOut := activeOutput
	if reliable {
		activeOutput = &Output{
			reliableMode: true,
			closeCh:      make(chan struct{}),
		}
	} else {
		activeOutput = nil
	}
	activeOutputMu.Unlock()

	return func() {
		activeOutputMu.Lock()
		activeOutput = prevOut
		activeOutputMu.Unlock()
	}
}

// agentInfoLoader 全局 agentInfo 加载器
type agentInfoLoader struct {
	once  sync.Once
	fetch func() (gse.AgentInfo, error)
}

// Init 初始化 fetch 实现 只初始一次
func (ail *agentInfoLoader) Init(fn func() (gse.AgentInfo, error)) {
	ail.once.Do(func() {
		ail.fetch = fn
	})
}

// Fetch 获取 AgentInfo 如果 fetch 实例为空则返回空对象
func (ail *agentInfoLoader) Fetch() (gse.AgentInfo, error) {
	if ail.fetch != nil {
		return ail.fetch()
	}
	return gse.AgentInfo{}, errors.New("no agentInfo fetcher found")
}

var ail = &agentInfoLoader{}

func GetAgentInfo() (gse.AgentInfo, error) {
	return ail.Fetch()
}

// MakeGSE create a gse client
func MakeGSE(im outputs.IndexManager, beat beat.Info, stats outputs.Observer, cfg *common.Config) (outputs.Group, error) {
	c := defaultConfig
	err := cfg.Unpack(&c)
	if err != nil {
		logp.Err("unpack config error, %v", err)
		return outputs.Fail(err)
	}
	if err := c.Validate(); err != nil {
		logp.Err("validate config error, %v", err)
		return outputs.Fail(err)
	}
	logp.Info("gse config: %+v", c)

	// create gse client
	cli, err := gse.NewGseClient(cfg)
	if err != nil {
		return outputs.Fail(err)
	}
	fetcher := NewAgentInfoFetcher(c, cli)
	ail.Init(fetcher.Fetch)
	backlogThreshold := c.RateLimit.RecoveryBacklogThresholdBytes
	if backlogThreshold <= 0 {
		backlogThreshold = bkcommon.DefaultRecoveryBacklogThresholdBytes
	}
	output := &Output{
		cli:                   cli,
		aif:                   fetcher,
		fastMode:              c.FastMode,
		concurrency:           c.Concurrency,
		reliableMode:          cli.IsReliableMode(),
		backlogThresholdBytes: backlogThreshold,
		closeCh:               make(chan struct{}),
	}
	setActiveOutput(output)
	if startupCanceled.Load() {
		_ = output.Close()
		return outputs.Fail(gse.ErrClientClosed)
	}

	// 非可靠模式仍走旧版 flowlimit 限流；可靠模式统一收口到 GseClient.limiter，禁止重复限流。
	if !output.reliableMode && c.FlowLimit > 0 {
		output.fl = bkcommon.NewFlowLimiter(c.FlowLimit)
		logp.Info("enable flowlimit, rate: %d", c.FlowLimit)
	}

	// start gse client
	err = output.cli.Start()
	if err != nil {
		logp.Err("init output failed, %v", err)
		return outputs.Fail(err)
	}
	logp.Info("start gse output")

	// wait to get agent info
	if err := output.waitForInitialAgentInfo(c); err != nil {
		_ = output.Close()
		return outputs.Fail(err)
	}

	// init bkmonitoring
	agentInfo, _ := output.aif.Fetch()
	bkpipe.InitSender(output, agentInfo)

	return outputs.Success(int(c.EventBufferMax), 0, output)
}

func (c *Output) waitForInitialAgentInfo(cfg Config) error {
	waitInfinite := c.reliableMode
	if cfg.StartupWaitAgent != nil {
		waitInfinite = c.reliableMode && *cfg.StartupWaitAgent
	}

	if !waitInfinite {
		agentInfo, _ := c.cli.GetAgentInfo()
		count := maxSyncAgentInfoTimeout
		for {
			if count <= 0 {
				return fmt.Errorf("get agent info timeout")
			}
			if !agentInfo.IsEmpty() {
				return nil
			}
			count--
			time.Sleep(1 * time.Second)
			agentInfo, _ = c.cli.GetAgentInfo()
		}
	}

	backoff := 1 * time.Second
	maxBackoff := cfg.RetryMaxInterval
	if maxBackoff <= 0 {
		maxBackoff = 30 * time.Second
	}
	for {
		if c.closed.Load() {
			return gse.ErrClientClosed
		}
		agentInfo, _ := c.cli.GetAgentInfo()
		if !agentInfo.IsEmpty() {
			return nil
		}
		c.cli.RequestAgentInfoAsync()
		timer := time.NewTimer(backoff)
		select {
		case <-c.closeCh:
			timer.Stop()
			return gse.ErrClientClosed
		case <-timer.C:
		}
		backoff *= 2
		if backoff > maxBackoff {
			backoff = maxBackoff
		}
	}
}

// MakeGSEWithoutCheckConn create a gse client without check connection
func MakeGSEWithoutCheckConn(im outputs.IndexManager, beat beat.Info, stats outputs.Observer, cfg *common.Config) (outputs.Group, error) {
	c := defaultConfig
	err := cfg.Unpack(&c)
	if err != nil {
		logp.Err("unpack config error, %v", err)
		return outputs.Fail(err)
	}
	if err := c.Validate(); err != nil {
		logp.Err("validate config error, %v", err)
		return outputs.Fail(err)
	}
	logp.Info("gse config: %+v", c)

	// create gse client
	cli, err := gse.NewGseClient(cfg)
	if err != nil {
		return outputs.Fail(err)
	}
	fetcher := NewAgentInfoFetcher(c, cli)
	ail.Init(fetcher.Fetch)
	backlogThreshold := c.RateLimit.RecoveryBacklogThresholdBytes
	if backlogThreshold <= 0 {
		backlogThreshold = bkcommon.DefaultRecoveryBacklogThresholdBytes
	}
	output := &Output{
		cli:                   cli,
		aif:                   fetcher,
		fastMode:              c.FastMode,
		concurrency:           c.Concurrency,
		reliableMode:          cli.IsReliableMode(),
		backlogThresholdBytes: backlogThreshold,
		closeCh:               make(chan struct{}),
	}
	setActiveOutput(output)

	go func() {
		// start gse client
		output.cli.StartWithoutCheckConn()
		logp.Info("start gse output")

		// wait to get agent info
		var agentInfo gse.AgentInfo
		for {
			if output.closed.Load() {
				return
			}
			agentInfo, _ = output.cli.GetAgentInfo()
			if !agentInfo.IsEmpty() {
				break
			}
			timer := time.NewTimer(1 * time.Second)
			select {
			case <-output.closeCh:
				timer.Stop()
				return
			case <-timer.C:
			}
		}

		// init bkmonitoring
		agentInfo, _ = output.aif.Fetch()
		bkpipe.InitSender(output, agentInfo)
	}()

	return outputs.Success(int(c.EventBufferMax), 0, output)
}

func (c *Output) Publish(batch publisher.Batch) error {
	if c.reliableMode {
		return c.ReliablePublishBatch(batch, true)
	}
	if c.fastMode {
		return c.fastPublish(batch)
	}
	return c.slowPublish(batch)
}

// IsReliableMode 返回该 Output 是否运行在可靠模式。
func (c *Output) IsReliableMode() bool {
	return c != nil && c.reliableMode
}

// IsClosed 返回该 Output 是否进入关闭终态。
func (c *Output) IsClosed() bool {
	return c == nil || c.closed.Load()
}

// WaitPublishDone 等待全部在途 ReliablePublishBatch 调用退出，超时返回错误。
func (c *Output) WaitPublishDone(timeout time.Duration) error {
	if c == nil {
		return nil
	}
	// 与 ReliablePublishBatch/Close 串行同步一次，确保已通过关闭检查的调用已完成 Add(1) 再执行 Wait。
	c.publishMu.Lock()
	c.publishMu.Unlock()

	done := make(chan struct{})
	go func() {
		c.publishWg.Wait()
		close(done)
	}()
	if timeout <= 0 {
		select {
		case <-done:
			return nil
		default:
			return fmt.Errorf("timed out waiting for in-flight gse publish calls")
		}
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
		return nil
	case <-timer.C:
		return fmt.Errorf("timed out waiting for in-flight gse publish calls after %s", timeout)
	}
}

type frameWaiter struct {
	ch     <-chan error
	dataid int32
}

// ReliablePublishBatch 严格执行“完整写入 socket 后再 batch.ACK()”；
// 关闭终态直接返回 gse.ErrClientClosed，绝不调用 batch.ACK() 或 batch.Cancelled()。
func (c *Output) ReliablePublishBatch(batch publisher.Batch, includeMeta bool) error {
	c.publishMu.Lock()
	if c.closed.Load() {
		c.publishMu.Unlock()
		return gse.ErrClientClosed
	}
	c.publishWg.Add(1)
	c.publishMu.Unlock()
	defer c.publishWg.Done()

	events := batch.Events()
	waiters := make([]frameWaiter, 0, len(events))

	for i := range events {
		if c.closed.Load() {
			return gse.ErrClientClosed
		}
		if events[i].Content.Fields == nil {
			MetricGsePublishDropped.Add(1)
			continue
		}

		MetricGsePublishReceived.Add(1)
		msg, dataid, retryWaitAgent, err := c.prepareDynamicMsg(&events[i], includeMeta)
		if retryWaitAgent {
			if waitErr := c.waitAgentInfoReady(); waitErr != nil {
				return waitErr
			}
			msg, dataid, _, err = c.prepareDynamicMsg(&events[i], includeMeta)
		}
		if err != nil {
			// 本地畸形数据/缺失 dataid/Marshal 失败按 §1.4 边界跳过，不阻塞全机采集。
			logp.Err("prepare gse event failed (skipping malformed event): %v", err)
			MetricGsePublishDropped.Add(1)
			MetricGsePublishFailed.Add(1)
			if dataid > 0 {
				monitoring.NewIntWithDataID(int(dataid), MetricGseTaskPublishFailed).Add(1)
			}
			continue
		}
		if msg == nil {
			continue
		}

		ch, err := c.cli.SendWithConfirm(msg)
		if err != nil {
			return gse.ErrClientClosed
		}
		waiters = append(waiters, frameWaiter{ch: ch, dataid: dataid})
	}

	for _, w := range waiters {
		select {
		case err := <-w.ch:
			if err != nil {
				MetricGsePublishFailed.Add(1)
				monitoring.NewIntWithDataID(int(w.dataid), MetricGseTaskPublishFailed).Add(1)
				return gse.ErrClientClosed
			}
			MetricGseSendTotal.Add(1)
			MetricGsePublishTotal.Add(1)
			monitoring.NewIntWithDataID(int(w.dataid), MetricGseTaskPublishTotal).Add(1)
		case <-c.closeCh:
			return gse.ErrClientClosed
		}
	}

	if c.closed.Load() {
		return gse.ErrClientClosed
	}
	batch.ACK()
	return nil
}

func (c *Output) waitAgentInfoReady() error {
	c.cli.RequestAgentInfoAsync()
	backoff := 200 * time.Millisecond
	for {
		if c.closed.Load() {
			return gse.ErrClientClosed
		}
		info, _ := c.aif.Fetch()
		if !info.IsEmpty() {
			return nil
		}
		timer := time.NewTimer(backoff)
		select {
		case <-c.closeCh:
			timer.Stop()
			return gse.ErrClientClosed
		case <-timer.C:
		}
		if backoff < 5*time.Second {
			backoff *= 2
		}
	}
}

func (c *Output) prepareDynamicMsg(event *publisher.Event, includeMeta bool) (gse.GseMsg, int32, bool, error) {
	content := event.Content
	data := content.Fields
	val, err := data.GetValue("dataid")
	if err != nil {
		return nil, 0, false, fmt.Errorf("event lost dataid field: %w", err)
	}
	dataid := c.GetDataID(val)
	if dataid <= 0 {
		return nil, dataid, false, fmt.Errorf("invalid dataid %d", dataid)
	}

	if includeMeta && content.Meta != nil {
		data.Put("@meta", content.Meta)
	}

	info, _ := c.aif.Fetch()
	if info.IsEmpty() {
		MetricGseAgentInfoFailed.Add(1)
		return nil, dataid, true, errors.New("agent info is empty")
	}

	data, err = c.AddEventAttachInfo(dataid, data)
	if err != nil {
		return nil, dataid, false, err
	}

	buf, err := MarshalFunc(data)
	if err != nil {
		return nil, dataid, false, err
	}
	if sendHook != nil && !sendHook(dataid, float64(len(buf))) {
		return nil, dataid, false, nil
	}
	return gse.NewGseDynamicMsg(buf, dataid, 0, 0), dataid, false, nil
}

func (c *Output) slowPublish(batch publisher.Batch) error {
	events := batch.Events()
	for i := range events {
		if events[i].Content.Fields == nil {
			MetricGsePublishDropped.Add(1)
			continue
		}
		MetricGsePublishReceived.Add(1)
		err := c.PublishEvent(&events[i])
		if err != nil {
			logp.Err("publish event failed: %v", err)
			MetricGsePublishFailed.Add(1)
		} else {
			MetricGsePublishTotal.Add(1)
		}
	}

	batch.ACK()
	return nil
}

func (c *Output) fastPublish(batch publisher.Batch) error {
	events := batch.Events()

	workers := c.concurrency
	if workers <= 0 {
		workers = 4 // 4 个并发足以让 gse 嗷嗷叫了
	}

	ch := make(chan struct{}, workers)
	wg := sync.WaitGroup{}
	for i := range events {
		if events[i].Content.Fields == nil {
			MetricGsePublishDropped.Add(1)
			continue
		}

		wg.Add(1)
		ch <- struct{}{}
		go func(evt *publisher.Event) {
			defer func() {
				wg.Done()
				<-ch
			}()
			MetricGsePublishReceived.Add(1)
			err := c.PublishEvent(evt)
			if err != nil {
				logp.Err("publish event failed: %v", err)
				MetricGsePublishFailed.Add(1)
			} else {
				MetricGsePublishTotal.Add(1)
			}
		}(&events[i])
	}

	wg.Wait()
	batch.ACK()
	return nil
}

// String returns the name of the output client
func (c *Output) String() string {
	return "gse"
}

// PublishEvent implement output interface
// data is event, must contain 'dataid' filed
// data will attach agent info, see publishEventAttachInfo
func (c *Output) PublishEvent(event *publisher.Event) error {
	// get dataid from event
	content := event.Content
	data := content.Fields
	val, err := data.GetValue("dataid")
	if err != nil {
		logp.Err("event lost dataid field, %v", err)
		return fmt.Errorf("event lost dataid")
	}

	dataid := c.GetDataID(val)
	if dataid <= 0 {
		return fmt.Errorf("dataid %d <= 0", dataid)
	}

	if content.Meta != nil {
		data.Put("@meta", content.Meta)
	}

	data, err = c.AddEventAttachInfo(dataid, data)
	if err != nil {
		return err
	}

	return c.ReportCommonData(dataid, data)
}

// Close : close gse out put
func (c *Output) Close() error {
	logp.Err("gse output close")
	c.publishMu.Lock()
	c.closed.Store(true)
	c.closeOnce.Do(func() {
		if c.closeCh != nil {
			close(c.closeCh)
		}
	})
	c.publishMu.Unlock()
	if c.cli != nil {
		c.cli.Close()
	}
	return nil
}

// publishEventAttachInfo attach agentinfo and gseindex
// will add bizid, cloudid, ip, gseindex
func (c *Output) AddEventAttachInfo(dataid int32, data common.MapStr) (common.MapStr, error) {
	// 是否兼容原采集器输出
	isStandardFormat := true
	if _, ok := data["_time_"]; ok {
		isStandardFormat = false
	}

	// add gseindex
	var gseIndex uint64
	var overwriteIndex bool
	if ok, _ := data.HasKey("gseindex"); !ok {
		gseIndex = GetGseIndex(dataid)
		overwriteIndex = true
	}

	// add bizid, cloudid, ip
	info, _ := c.aif.Fetch()
	if info.IsEmpty() {
		MetricGseAgentInfoFailed.Add(1)
		return data, fmt.Errorf("agent info is empty")
	}

	if isStandardFormat {
		data["bizid"] = info.Bizid
		// 按需补充 避免覆盖拨测 bk_biz_id 字段
		if _, ok := data["bk_biz_id"]; !ok {
			data["bk_biz_id"] = info.BKBizID
		}
		if overwriteIndex {
			data["gseindex"] = gseIndex
		}
		data["cloudid"] = info.Cloudid
		data["ip"] = info.IP
		data["hostname"] = info.Hostname
		data["bk_agent_id"] = info.BKAgentID
		data["bk_host_id"] = info.HostID
	} else {
		data["_bizid_"] = info.Bizid
		data["_cloudid_"] = info.Cloudid
		data["_server_"] = info.IP
		if overwriteIndex {
			data["_gseindex_"] = gseIndex
		}
		data["_agentid_"] = info.BKAgentID
		data["_hostid_"] = info.HostID
		data.Delete("time")
	}

	return data, nil
}

func GetGseIndex(dataid int32) uint64 {
	index := uint64(0)
	gseIndexKey := fmt.Sprintf("gseindex_%s", String(dataid))
	if indexStr, err := storage.Get(gseIndexKey); nil == err {
		if index, err = strconv.ParseUint(indexStr, 10, 64); nil != err {
			logp.Err("fail to get gseindex %v", err)
			index = 0
		}
	}
	index++
	storage.Set(gseIndexKey, fmt.Sprintf("%v", index), 0)
	return index
}

// Report implement interface for bkmonitor
func (c *Output) Report(dataid int32, data common.MapStr) error {
	if dataid <= 0 {
		return fmt.Errorf("dataid %d <= 0", dataid)
	}
	MetricGseReportReceived.Add(1)
	var err error
	if c.reliableMode {
		err = c.ReportCommonDataNonBlock(dataid, data)
	} else {
		err = c.ReportCommonData(dataid, data)
	}
	if err != nil {
		MetricGseReportFailed.Add(1)
		return err
	}
	MetricGseReportSendTotal.Add(1)
	return nil
}

// ReportCommonDataNonBlock 通过非阻塞 TrySend 上报自监控数据，防止停机期间 reporter.Stop() 阻塞在满队列上。
func (c *Output) ReportCommonDataNonBlock(dataid int32, data common.MapStr) error {
	buf, err := MarshalFunc(data)
	if err != nil {
		monitoring.NewIntWithDataID(int(dataid), MetricGseTaskPublishFailed).Add(1)
		logp.Err("json marshal failed, content: %+v, err: %+v", data, err)
		return err
	}
	if sendHook != nil {
		if !sendHook(dataid, float64(len(buf))) {
			return nil
		}
	}

	msg := gse.NewGseDynamicMsg(buf, dataid, 0, 0)
	if err := c.cli.TrySend(msg); err != nil {
		return err
	}

	MetricGseSendTotal.Add(1)
	monitoring.NewIntWithDataID(int(dataid), MetricGseTaskPublishTotal).Add(1)
	return nil
}

// ReportRaw implement interface for monitor
// send op raw data, without attach anything
func (c *Output) ReportRaw(dataid int32, data interface{}) error {
	if dataid <= 0 {
		return fmt.Errorf("dataid %d <= 0", dataid)
	}

	buf, err := MarshalFunc(data)
	if err != nil {
		logp.Err("convert to json failed: %v", err)
		return err
	}

	logp.Debug("gse", "report data to %d", dataid)
	// report op data

	msg := gse.NewGseOpMsg(buf, dataid, 0, 0, 0)
	logp.Debug("gse", "report data : %s", string(buf))
	// TODO compatible op data bug fixed after agent D48
	// send every op data with new connection
	c.cli.SendWithNewConnection(msg)
	// c.cli.Send(msg)

	return nil
}

// 返回 false 则表示此 msg 不会被投递到 gse 管道
var sendHook func(int32, float64) bool

func RegisterSendHook(f func(int32, float64) bool) { sendHook = f }

// ReportCommonData send common data
// fastMode 使得调度器有机会并发执行 Marshal 函数（CPU 热点）
// 但是发送给 gse 的逻辑必须串行 否则数据会串流
func (c *Output) ReportCommonData(dataid int32, data common.MapStr) error {
	// change data to json format
	buf, err := MarshalFunc(data)
	if err != nil {
		monitoring.NewIntWithDataID(int(dataid), MetricGseTaskPublishFailed).Add(1)
		logp.Err("json marshal failed, content: %+v, err: %+v", data, err)
		return err
	}
	if sendHook != nil {
		if !sendHook(dataid, float64(len(buf))) {
			return nil
		}
	}

	if c.fl != nil {
		c.fl.Consume(len(buf))
	}

	// new dynamic msg
	msg := gse.NewGseDynamicMsg(buf, dataid, 0, 0)

	// send data
	c.cli.Send(msg)

	// 发包计数
	MetricGseSendTotal.Add(1)
	monitoring.NewIntWithDataID(int(dataid), MetricGseTaskPublishTotal).Add(1)

	return nil
}

func (c *Output) GetDataID(dataID interface{}) int32 {
	switch dataID.(type) {
	case int, int8, int16, int32, int64:
		return int32(reflect.ValueOf(dataID).Int())
	case uint, uint8, uint16, uint32, uint64:
		return int32(reflect.ValueOf(dataID).Uint())
	case float64, float32:
		return int32(reflect.ValueOf(dataID).Float())
	case string:
		dataid, err := strconv.ParseInt(dataID.(string), 10, 32)
		if err != nil {
			logp.Err("can not get dataid, %s", dataID.(string))
			return -1
		}
		return int32(dataid)
	default:
		logp.Err("unexpected type %T for the dataid ", dataID)
		return 0
	}
}

func String(n int32) string {
	buf := [11]byte{}
	pos := len(buf)
	i := int64(n)
	signed := i < 0
	if signed {
		i = -i
	}
	for {
		pos--
		buf[pos], i = '0'+byte(i%10), i/10
		if i == 0 {
			if signed {
				pos--
				buf[pos] = '-'
			}
			return string(buf[pos:])
		}
	}
}
