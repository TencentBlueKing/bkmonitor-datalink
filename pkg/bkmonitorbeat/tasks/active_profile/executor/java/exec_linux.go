// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License");

//go:build linux

package java

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"golang.org/x/sys/unix"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/configs"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/tasks/active_profile/executor"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/tasks/active_profile/executor/java/asyncprofiler"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/tasks/active_profile/executor/java/jfr"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/tasks/active_profile/executor/procfs"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/utils/logger"
)

const (
	// javaCommandTimeout 是单条 asprof 命令的时间预算。jattach 拉起 Attach Listener 最长
	// 轮询约 6 秒，socket 读写本身没有超时；超时只让该 JVM 失败，不拖垮整次执行。
	javaCommandTimeout = 15 * time.Second
	// javaSessionGrace 是会话自停时间在采集时长之外的余量。Beat 崩溃时 agent 通常也会在
	// duration + grace 后自己停下，但这不是硬截止：async-profiler 用 JVM 线程计时，线程没能
	// 启动时 start 照样返回成功，会话会一直录下去。Beat 的正常路径总会发 stop，不依赖它。
	javaSessionGrace = 30 * time.Second
	// javaMaxConcurrentCommands 限制同时运行的 asprof 进程数，等待采样窗口不占用名额。
	javaMaxConcurrentCommands = 8
	// maxJavaLogBytes 只截取 agent 日志的开头一段放进错误详情。
	maxJavaLogBytes = 64 << 10
	// maxJavaRecordingBytes 是单个 JFR 的体积上限，超限时该 JVM 失败，不截断数据。分配录制在
	// JDK 8 上事件最密，7 核 600 秒约 90 MiB，转换内存约为文件的 2 倍；CPU 录制随核数增长很慢，
	// 16 核满载 600 秒约 29 MiB。
	maxJavaRecordingBytes = 256 << 20
	// 转换子进程的内存预算：已映射虚拟内存之上按 JFR 总大小放大，至少 512 MiB。转换内存在单个
	// CPU 录制时约为文件的 9 倍，16 倍留出一倍余量。子进程逐个文件读取、读完即释放，多 JVM 时
	// 约为总大小的 4 到 7 倍，按总大小放大会超出实际需要，封顶后 RLIMIT_AS 才有意义。
	javaConvertBudgetFloor   = 512 << 20
	javaConvertBudgetCeiling = 2 << 30
	javaConvertBudgetFactor  = 16
	// maxJavaReasonBytes 限制每个 JVM 写进 message 的原因长度。
	maxJavaReasonBytes = 512
	// minJavaOverflowPercent 是没有调用栈的样本达到多少才写进 message。
	minJavaOverflowPercent = 5
	// selfExecutable 让转换子进程跑当前镜像，Beat 升级替换文件时也不会拉起新版本。
	selfExecutable = "/proc/self/exe"
)

// 单个 JVM 的结果。
const (
	javaRetrieved          = "retrieved"
	javaCollected          = "collected"
	javaExitedBeforeStart  = "exited_before_start"
	javaExitedDuringWindow = "exited_during_window"
	javaAttachFailed       = "attach_failed"
	javaCancelled          = "cancelled"
)

var errJavaCommandTimeout = errors.New("asprof timed out")

type javaTargetOutcome struct {
	process executor.JavaProcess
	state   string
	reason  string
	// recording 是取回到运行目录的 JFR。
	recording string
	// aliveAtFetch 是取回结束当下目标是否仍存活。"未封口"按它区分已退出与 attach 失败，
	// 不等其他 JVM 都转换完再查，避免这段时间里进程正常退出造成归类漂移。
	aliveAtFetch bool
	samples      int64
	// overflow 是 samples 里没有调用栈的样本数，见 javaCallTraceLimitMB。
	overflow int64
}

type javaSession struct {
	ctx      context.Context
	conf     *configs.ActiveProfileTaskConfig
	req      executor.Request
	bundle   asyncprofiler.Bundle
	asprof   string
	commands chan struct{}
	// fetchMu 让"配额预检 + 复制"串行，多条流水线同时取回时不会超额放行。
	fetchMu sync.Mutex
}

// RunJava 对每个目标 attach 内嵌的 async-profiler 录制 JFR，再由转换子进程合成一份 pprof。
// 它不上报 Event、不发指标，也不区分常驻 Beat 与轻量 CLI。
func RunJava(ctx context.Context, conf *configs.ActiveProfileTaskConfig, req executor.Request) (result *executor.Result, returnErr error) {
	result = &executor.Result{PeriodType: javaPeriodType(conf), JavaTargets: len(req.JavaProcesses)}

	runCtx, cancel := context.WithTimeout(ctx, conf.ExecutionTimeout())
	defer cancel()
	if !conf.ResourceGuardConfig.AutoStopOnResourcePressure {
		runCtx = executor.WithOutsideResourceLimit(runCtx)
	}
	// 取消原因要在 asprof 与转换子进程读到 context 错误之前发布出来，与 perf、Go 路径一致。
	guardedCtx, cancelGuard := context.WithCancelCause(runCtx)
	defer cancelGuard(nil)
	unregister, err := executor.DefaultResourceGuard.Register(
		req.RunDir,
		time.Now(),
		executor.ResourceGuardPolicyFromConfig(conf, req.RunDir),
		cancelGuard,
	)
	if err != nil {
		result.Message = err.Error()
		return result, err
	}
	defer func() {
		unregister()
		guardErr := executor.AsResourceGuardError(context.Cause(guardedCtx))
		if guardErr == nil {
			return
		}
		result.Success = false
		result.Message = guardErr.Error()
		returnErr = guardErr
	}()

	// 内嵌包在资源保护的准入之后才解出：asprof 与库文件要在 Beat 进程里占约 0.7 MB。
	bundle, err := asyncprofiler.Load()
	if err != nil {
		return result, executor.MarkError(executor.ErrJavaAttach, err)
	}
	asprof, err := asyncprofiler.EnsureAsprof(conf.OutputDir, bundle)
	if err != nil {
		return result, executor.MarkError(executor.ErrJavaAttach, err)
	}

	session := &javaSession{
		ctx:      guardedCtx,
		conf:     conf,
		req:      req,
		bundle:   bundle,
		asprof:   asprof,
		commands: make(chan struct{}, javaMaxConcurrentCommands),
	}
	windowStart := time.Now()
	outcomes := session.collect()
	// 取消、熔断与总超时都直接丢弃已取回的 JFR，不解析、不上报半成品；目标侧文件已在各条
	// 流水线里删除。
	if guardedCtx.Err() != nil {
		return result, executor.ContextCause(guardedCtx)
	}
	if err := session.convert(outcomes, windowStart, result); err != nil {
		return result, err
	}
	return session.finish(outcomes, result)
}

func javaPeriodType(conf *configs.ActiveProfileTaskConfig) string {
	if conf.CollectionType == configs.ActiveProfileTypeJavaCPU {
		return executor.PeriodTypeCPU
	}
	return executor.PeriodTypeSpace
}

// collect 为每个目标起一条独立流水线：start、等待本 JVM 的采集时长、stop、取回。各自
// 计时，一个慢 JVM 不会拖偏其他 JVM 的采样窗口。
func (s *javaSession) collect() []javaTargetOutcome {
	outcomes := make([]javaTargetOutcome, len(s.req.JavaProcesses))
	var wg sync.WaitGroup
	for i, process := range s.req.JavaProcesses {
		wg.Add(1)
		go func(i int, process executor.JavaProcess) {
			defer wg.Done()
			outcomes[i] = s.runTarget(process)
			logger.Infof("[active_profile] java pid=%d state=%s reason=%s",
				process.PID, outcomes[i].state, outcomes[i].reason)
		}(i, process)
	}
	wg.Wait()
	return outcomes
}

// protected 表示任务开着“资源不足时停止”。关闭表示无条件采集：目标的内存与 /tmp 余量、/tmp 是否在内存里、JFR 的
// 体积都不看，转换子进程也不限制内存，可能因此把业务推到 OOM。
func (s *javaSession) protected() bool {
	return s.conf.ResourceGuardConfig.AutoStopOnResourcePressure
}

func (s *javaSession) runTarget(process executor.JavaProcess) javaTargetOutcome {
	outcome := javaTargetOutcome{process: process}
	identity, err := procfs.Inspect(process.PID)
	if err != nil {
		return failedBeforeStart(outcome, err)
	}
	tmp, err := procfs.OpenTmp(process.PID)
	if err != nil {
		return failedBeforeStart(outcome, err)
	}
	defer unix.Close(tmp)
	library, loaded, err := checkJavaAttachSafety(process.PID, identity, javaLibraryPath(s.bundle))
	if err != nil {
		return failedBeforeStart(outcome, err)
	}
	var memory memoryReader
	if s.protected() {
		reader, release, err := reserveTargetMemory(process.PID, identity, loaded)
		if err != nil {
			return failedBeforeStart(outcome, err)
		}
		defer release()
		memory = reader
		releaseTmpSpace, err := reserveTargetTmpSpace(tmp, s.conf.CollectorConfig.DurationSec)
		if err != nil {
			return failedBeforeStart(outcome, err)
		}
		// 先于下面删除 JFR 的 defer 注册，因此在 JFR 从目标 /tmp 删除之后才释放预留。
		defer releaseTmpSpace()
	}
	if library == "" {
		if err := placeAsyncProfilerLibrary(tmp, s.bundle); err != nil {
			return failedBeforeStart(outcome, err)
		}
		library = javaLibraryPath(s.bundle)
	}
	suffix, err := randomSuffix()
	if err != nil {
		return failedBeforeStart(outcome, err)
	}
	recording := javaRecordingPrefix + suffix + ".jfr"
	// 无论成败都删除目标 /tmp 里的本轮 JFR，避免占满业务容器的 /tmp。
	defer procfs.Remove(tmp, recording)

	if !procfs.Same(process.PID, identity) {
		outcome.state = javaExitedBeforeStart
		return outcome
	}
	if err := s.load(s.ctx, process.PID, identity, tmp, library, s.startOptions(recording)); err != nil {
		return s.afterFailedStart(outcome, identity, tmp, library, recording, err)
	}

	if err := s.waitWindow(tmp, recording, memory); err != nil {
		// stop 失败时会话可能继续录制（见 javaSessionGrace），本轮 JFR 即使删了文件名也还占着
		// 空间，单独记一条，不让它淹没在提前停录的原因里。
		if stopErr := s.stop(process.PID, identity, tmp, library, recording); stopErr != nil && !errors.Is(stopErr, procfs.ErrExited) {
			logger.Warnf("[active_profile] java pid=%d stop after %q failed, the session may keep recording "+
				"(async-profiler stops it after %ds only if its timer thread is running): %v",
				process.PID, err.Error(), s.conf.CollectorConfig.DurationSec+int(javaSessionGrace/time.Second), stopErr)
		}
		switch {
		case s.ctx.Err() != nil:
			outcome.state = javaCancelled
		case !procfs.Same(process.PID, identity):
			outcome.state = javaExitedDuringWindow
		default:
			outcome.state, outcome.reason = javaAttachFailed, err.Error()
		}
		return outcome
	}

	if err := s.stop(process.PID, identity, tmp, library, recording); err != nil {
		if !procfs.Same(process.PID, identity) {
			outcome.state = javaExitedDuringWindow
			return outcome
		}
		outcome.state, outcome.reason = javaAttachFailed, err.Error()
		return outcome
	}
	outcome.aliveAtFetch = procfs.Same(process.PID, identity)
	path, err := s.fetch(process.PID, identity, tmp, recording)
	switch {
	case err == nil:
		outcome.state, outcome.recording = javaRetrieved, path
	case s.ctx.Err() != nil:
		outcome.state = javaCancelled
	case errors.Is(err, unix.ENOENT) && !outcome.aliveAtFetch:
		outcome.state = javaExitedDuringWindow
	default:
		outcome.state, outcome.reason = javaAttachFailed, err.Error()
	}
	return outcome
}

// waitWindow 等待本 JVM 的采集时长，期间每隔 javaRecordingCheckInterval 复查本轮 JFR、目标 /tmp 与
// 目标内存：预检只按估算放行，JFR 的实际增长与业务自己的内存取决于负载。JFR 超出为它预留的体积、
// /tmp 或内存余量见底时返回错误，调用方提前 stop，本轮 JFR 随后删除，把空间还给业务。关闭资源保护时
// （memory 为 nil）不复查，录满整个时长。取消时返回取消原因。
func (s *javaSession) waitWindow(tmp int, recording string, memory memoryReader) error {
	budget := estimateRecordingBytes(s.conf.CollectorConfig.DurationSec)
	timer := time.NewTimer(time.Duration(s.conf.CollectorConfig.DurationSec) * time.Second)
	defer timer.Stop()
	var check <-chan time.Time
	if memory != nil {
		ticker := time.NewTicker(javaRecordingCheckInterval)
		defer ticker.Stop()
		check = ticker.C
	}
	for {
		select {
		case <-timer.C:
			return nil
		case <-s.ctx.Done():
			return executor.ContextCause(s.ctx)
		case <-check:
			if err := checkRecordingGrowth(tmp, recording, budget); err != nil {
				return err
			}
			if err := checkTargetMemory(memory); err != nil {
				return err
			}
		}
	}
}

func failedBeforeStart(outcome javaTargetOutcome, err error) javaTargetOutcome {
	if errors.Is(err, procfs.ErrExited) {
		outcome.state = javaExitedBeforeStart
		return outcome
	}
	outcome.state, outcome.reason = javaAttachFailed, err.Error()
	return outcome
}

// afterFailedStart 归类 start 失败。本轮的随机 JFR 已经出现，说明会话属于本轮，必须
// stop，否则它会一直录下去；其他任务或人工的会话（"Profiler already started"）不会生成
// 本轮文件，因此绝不会被停掉。命令执行期间进程退出的，归为已退出而不是 attach 失败。
func (s *javaSession) afterFailedStart(
	outcome javaTargetOutcome,
	identity procfs.Identity,
	tmp int,
	library string,
	recording string,
	startErr error,
) javaTargetOutcome {
	started := procfs.Exists(tmp, recording)
	if started {
		_ = s.stop(outcome.process.PID, identity, tmp, library, recording)
	}
	switch {
	case !procfs.Same(outcome.process.PID, identity):
		outcome.state = javaExitedBeforeStart
		if started {
			outcome.state = javaExitedDuringWindow
		}
	case s.ctx.Err() != nil:
		outcome.state = javaCancelled
	default:
		outcome.state, outcome.reason = javaAttachFailed, startErr.Error()
	}
	return outcome
}

// startOptions 生成 start 命令的 agent 选项。CPU 用 ctimer：每个线程一个 CPU 时间定时器
// （timer_create + CLOCK_THREAD_CPUTIME_ID），按线程实际消耗的 CPU 采样，与 perf_events 的
// cpu 事件口径相同。cpu 事件在拿得到 perf_events 时每个线程要占 JVM 一个 fd，线程多、
// ulimit -n 小的业务 JVM 会被挤到 "Too many open files"；拿不到时（容器 seccomp、
// perf_event_paranoid 过高）async-profiler 4.x 本来也退到 ctimer。固定用 ctimer，宿主与容器、
// 各内核版本行为一致，代价是没有内核栈帧。开启资源保护时用 memlimit 限制它在 JVM 里保存调用栈的内存，
// 复用的旧版本不认识这个选项时只打一条告警，由录制期间的内存复查兜底。
func (s *javaSession) startOptions(recording string) string {
	event := "event=ctimer,interval=" + strconv.FormatInt(jfr.CPUInterval.Milliseconds(), 10) + "ms"
	if s.conf.CollectionType == configs.ActiveProfileTypeJavaAllocation {
		event = "event=alloc,alloc=" + strconv.Itoa(jfr.AllocInterval)
	}
	timeout := s.conf.CollectorConfig.DurationSec + int(javaSessionGrace/time.Second)
	options := fmt.Sprintf("start,%s,jfr,file=/tmp/%s,timeout=%d", event, recording, timeout)
	if s.protected() {
		options += fmt.Sprintf(",memlimit=%dm", javaCallTraceLimitMB)
	}
	return options
}

// stop 停掉本轮的会话。复核身份不一致时绝不执行：PID 可能已被复用，root 的 attach 落到
// 无关进程上影响面更大；这里先查一次免得排队，拿到执行名额后 load 还会再查。stop 不受取消
// 影响，带上 jfr 选项只给录制封口，不会退化成文本 dump。
func (s *javaSession) stop(pid int32, identity procfs.Identity, tmp int, library, recording string) error {
	if !procfs.Same(pid, identity) {
		return fmt.Errorf("pid %d: %w", pid, procfs.ErrExited)
	}
	// 录制期间加载的库会被立即读入符号，停止之后加载的不会，所以在停止之前统计。
	symbols, symbolsErr := nativeSymbolBytes(pid)
	if err := s.load(context.WithoutCancel(s.ctx), pid, identity, tmp, library, "stop,jfr,file=/tmp/"+recording); err != nil {
		return err
	}
	if symbolsErr == nil {
		symbolsRead.set(pid, identity, symbols)
	}
	return nil
}

// load 用内嵌 asprof 的 load 子命令把 agent 选项直接交给内嵌的 jattach，绕过 asprof 自己
// 在可预测路径上的临时文件读写。library 是库在 JVM 里的路径：内嵌库，或 JVM 里已加载的那份。
// 日志每次用随机名、返回后立即读取并删除；失败时日志、stderr 与 stdout 都进入错误详情：
// 库加载失败时 agent 不会执行、日志不会生成，详情只在 stdout 里。
func (s *javaSession) load(parent context.Context, pid int32, identity procfs.Identity, tmp int, library, options string) error {
	suffix, err := randomSuffix()
	if err != nil {
		return err
	}
	logName := javaLogPrefix + suffix
	select {
	case s.commands <- struct{}{}:
	case <-parent.Done():
		return executor.ContextCause(parent)
	}
	defer func() { <-s.commands }()
	// 排队期间 PID 可能被复用：启动 asprof 之前再核对，jattach 的 SIGQUIT 握手只会落在预检过、
	// 捕获 SIGQUIT 的那个 JVM 上。
	if err := checkSignalSafety(pid, identity); err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(parent, javaCommandTimeout)
	defer cancel()
	stdout := &executor.LimitedBuffer{Limit: executor.MaxCommandStderr}
	args := []string{"load", strconv.FormatInt(int64(pid), 10), library, "true", options + ",log=/tmp/" + logName}
	stderr, err := executor.RunCommand(ctx, s.asprof, args, stdout)
	agentLog := readTargetLog(tmp, logName, identity.EUID)
	if err == nil {
		return nil
	}
	if parent.Err() == nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		err = fmt.Errorf("%w after %s", errJavaCommandTimeout, javaCommandTimeout)
	}
	var details []string
	for _, detail := range []string{agentLog, stderr, stdout.String()} {
		if detail = strings.TrimSpace(detail); detail != "" {
			details = append(details, detail)
		}
	}
	if len(details) == 0 {
		return err
	}
	return fmt.Errorf("%w: %s", err, strings.Join(details, " | "))
}

// fetch 把目标侧的 JFR 复制到运行目录。体积超限时该 JVM 失败，关闭资源保护时不限体积；超过磁盘配额时
// 由资源保护广播取消，让其他在途流水线也立即停下。
func (s *javaSession) fetch(pid int32, identity procfs.Identity, tmp int, recording string) (string, error) {
	file, size, err := procfs.OpenOwnedFile(tmp, recording, identity.EUID)
	if err != nil {
		return "", err
	}
	defer file.Close()
	limit := int64(maxJavaRecordingBytes)
	if !s.protected() {
		limit = math.MaxInt64 - 1
	}
	if size > limit {
		return "", fmt.Errorf("the JFR recording is %d MB, larger than the %d MB limit", size>>20, limit>>20)
	}

	s.fetchMu.Lock()
	defer s.fetchMu.Unlock()
	if err := executor.DefaultResourceGuard.CheckDiskQuota(s.req.RunDir, uint64(size)); err != nil {
		return "", err
	}
	path := filepath.Join(s.req.RunDir, strconv.FormatInt(int64(pid), 10)+".jfr")
	out, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return "", fmt.Errorf("create %s: %w", path, err)
	}
	written, err := io.Copy(out, io.LimitReader(file, limit+1))
	closeErr := out.Close()
	if err == nil && written > limit {
		err = fmt.Errorf("the JFR recording grew beyond the %d MB limit while being fetched", limit>>20)
	}
	if err == nil {
		err = closeErr
	}
	if err != nil {
		_ = os.Remove(path)
		return "", err
	}
	return path, nil
}

// convert 拉起转换子进程解析已取回的 JFR，按摘要逐 JVM 归类。子进程失败时已取回的 JVM
// 都记为 attach 失败；触达节点保命上限时整次执行失败，与 perf 相同。
func (s *javaSession) convert(outcomes []javaTargetOutcome, windowStart time.Time, result *executor.Result) error {
	index := make(map[int32]int, len(outcomes))
	var inputs []jfr.Input
	var total int64
	for i, outcome := range outcomes {
		if outcome.state != javaRetrieved {
			continue
		}
		if info, err := os.Stat(outcome.recording); err == nil {
			total += info.Size()
		}
		index[outcome.process.PID] = i
		inputs = append(inputs, jfr.Input{Path: outcome.recording, PID: outcome.process.PID, Comm: outcome.process.Comm})
	}
	if len(inputs) == 0 {
		return nil
	}
	var budget uint64
	if s.protected() {
		budget = javaConvertBudget(total)
	}
	profilePath := filepath.Join(s.req.RunDir, "profile.pprof")
	payload, err := json.Marshal(jfr.Request{
		CollectionType: s.conf.CollectionType,
		Files:          inputs,
		Labels: executor.SampleLabels{
			BizID:       s.conf.GetBizID(),
			TaskID:      s.conf.GetTaskID(),
			ScheduledAt: s.req.ScheduledAt.UnixMilli(),
			BKHostID:    s.conf.BKHostID,
			IP:          s.req.IP,
		},
		OutputPath:    profilePath,
		TimeNanos:     windowStart.UnixNano(),
		DurationNanos: int64(time.Duration(s.conf.CollectorConfig.DurationSec) * time.Second),
		MemoryBudget:  budget,
		RemoveInputs:  !s.conf.KeepArtifacts,
	})
	if err != nil {
		return fmt.Errorf("encode jfr convert request: %w", err)
	}

	stdout := &executor.LimitedBuffer{Limit: jfr.MaxPayloadBytes}
	stderr, err := executor.RunCommandIO(s.ctx, selfExecutable, []string{jfr.ConvertFlag}, bytes.NewReader(payload), stdout)
	if s.ctx.Err() != nil {
		return executor.ContextCause(s.ctx)
	}
	var summary jfr.Summary
	if err == nil && stdout.Truncated() {
		err = fmt.Errorf("the conversion summary exceeds %d bytes", jfr.MaxPayloadBytes)
	}
	if err == nil {
		err = json.Unmarshal(stdout.Bytes(), &summary)
	}
	if err != nil {
		reason := fmt.Sprintf("JFR conversion failed: %v", executor.ErrWithOutput(err, stderr))
		for i := range outcomes {
			if outcomes[i].state == javaRetrieved {
				outcomes[i].state, outcomes[i].reason = javaAttachFailed, reason
			}
		}
		return nil
	}
	if summary.LimitError != "" {
		return errors.New(summary.LimitError)
	}
	for _, file := range summary.Files {
		i, ok := index[file.PID]
		if !ok {
			continue
		}
		switch {
		case file.Status == jfr.StatusParsed:
			outcomes[i].state, outcomes[i].samples, outcomes[i].overflow = javaCollected, file.Samples, file.OverflowSamples
		case outcomes[i].aliveAtFetch:
			outcomes[i].state = javaAttachFailed
			outcomes[i].reason = fmt.Sprintf("the JFR recording is %s: %s", file.Status, file.Reason)
		default:
			outcomes[i].state = javaExitedDuringWindow
		}
	}
	if summary.Samples > 0 {
		// 最终产物同样计入本次采集的磁盘配额：子进程边转换边删 JFR，pprof 写出只要一瞬间，资源
		// 保护每秒一次的巡检可能错过。超额时资源保护取消整次执行，以 disk_limit 收敛、不上报产物。
		if err := executor.DefaultResourceGuard.CheckDiskQuota(s.req.RunDir, 0); err != nil {
			_ = os.Remove(profilePath)
			return err
		}
		result.ProfilePath = profilePath
		result.ProfileBytes = summary.ProfileBytes
		result.SampleCount = summary.Samples
	}
	return nil
}

func javaConvertBudget(total int64) uint64 {
	budget := uint64(total) * javaConvertBudgetFactor
	if budget < javaConvertBudgetFloor {
		return javaConvertBudgetFloor
	}
	if budget > javaConvertBudgetCeiling {
		return javaConvertBudgetCeiling
	}
	return budget
}

// finish 按逐 JVM 的结果收敛主机结果：有样本即成功，未采到的 JVM 写进 Message，由上层
// 判定部分成功；没有样本时，有 attach 失败优先报 attach 失败，其次是空产物与进程退出。
func (s *javaSession) finish(outcomes []javaTargetOutcome, result *executor.Result) (*executor.Result, error) {
	var collected []int32
	var attachFailures, exitedDuringWindow int
	var notes, overflowed []string
	for _, outcome := range outcomes {
		label := fmt.Sprintf("pid %d (%s)", outcome.process.PID, outcome.process.Comm)
		switch outcome.state {
		case javaCollected:
			collected = append(collected, outcome.process.PID)
			if outcome.overflow > 0 && outcome.overflow*100 >= outcome.samples*minJavaOverflowPercent {
				overflowed = append(overflowed, fmt.Sprintf("%s %d%%", label, outcome.overflow*100/outcome.samples))
			}
		case javaAttachFailed:
			attachFailures++
			notes = append(notes, label+": "+truncateReason(outcome.reason))
		case javaExitedBeforeStart:
			notes = append(notes, label+": exited before profiling started")
		case javaExitedDuringWindow:
			exitedDuringWindow++
			notes = append(notes, fmt.Sprintf("%s: exited during the %ds sampling window", label, s.conf.CollectorConfig.DurationSec))
		}
	}
	result.JavaAttachFailed = attachFailures > 0
	result.CollectedPIDs = collected
	if result.SampleCount > 0 {
		if len(overflowed) > 0 {
			result.Notice = fmt.Sprintf("async-profiler reached the %d MB it may use for call stacks inside the JVM, so some samples "+
				"have no stack and are shown as storage_overflow (%s); use a shorter duration for complete stacks",
				javaCallTraceLimitMB, strings.Join(overflowed, ", "))
			notes = append(notes, result.Notice)
		}
		result.Success = true
		result.Message = strings.Join(notes, "; ")
		return result, nil
	}

	message := strings.Join(notes, "; ")
	var err error
	switch {
	case attachFailures > 0:
		if len(collected) > 0 {
			message += fmt.Sprintf("; %d attached JVMs produced no samples", len(collected))
		}
		err = executor.MarkError(executor.ErrJavaAttach, errors.New(message))
	case len(collected) > 0:
		err = fmt.Errorf("%w: target JVMs produced no samples during the %ds sampling window",
			executor.ErrEmptyProfile, s.conf.CollectorConfig.DurationSec)
	case exitedDuringWindow > 0:
		err = fmt.Errorf("%w: target processes exited during the %ds sampling window",
			executor.ErrEmptyProfile, s.conf.CollectorConfig.DurationSec)
	default:
		err = executor.MarkError(executor.ErrNoTargetProcess, errors.New("all target processes exited before profiling started"))
	}
	result.Message = err.Error()
	return result, err
}

func truncateReason(reason string) string {
	if len(reason) <= maxJavaReasonBytes {
		return reason
	}
	end := maxJavaReasonBytes
	for end > 0 && !utf8.RuneStart(reason[end]) {
		end--
	}
	return reason[:end] + "...[truncated]"
}
