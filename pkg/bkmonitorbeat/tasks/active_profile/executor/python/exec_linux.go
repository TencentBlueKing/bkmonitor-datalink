// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License");

package python

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/configs"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/tasks/active_profile/executor"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/tasks/active_profile/executor/procfs"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/tasks/active_profile/executor/python/pyspy"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/utils/logger"
)

const (
	// stopGrace 是采样窗口结束后还等 py-spy 自己结束的时间。py-spy 的 --duration 按采样次数计，
	// 落后时会补采、把录制拖长，超过这个时间就截止。
	stopGrace = 2 * time.Second
	// exitGrace 是截止（SIGINT）之后等 py-spy 写出已采部分并退出的时间，超时 SIGKILL。
	exitGrace = 5 * time.Second
	// spyNice 让 py-spy 在宿主 CPU 紧张时让给业务进程，代价是自己落后，由截止与提醒兜住。
	spyNice = 19
	// maxStdoutLineBytes 限制 py-spy stdout 单行长度，正常的提示行远小于它。
	maxStdoutLineBytes = 64 << 10
	// maxRawFileBytes 是单个进程 raw 输出的体积上限，超限该进程失败、不截断。raw 已按调用栈
	// 聚合，正常只有 KB 到 MB 级。
	maxRawFileBytes = 256 << 20
)

// RunPython 对每个目标进程起一个 py-spy 录制，再在 Beat 进程内把各自的 raw 输出合成一份 pprof。
// 它不上报 Event、不发指标，也不区分常驻 Beat 与轻量 CLI。
func RunPython(ctx context.Context, conf *configs.ActiveProfileTaskConfig, req executor.Request) (result *executor.Result, returnErr error) {
	result = &executor.Result{PeriodType: periodType(conf.CollectionType), PythonTargets: len(req.PythonProcesses)}
	spy, err := ensurePySpy(conf.OutputDir)
	if err != nil {
		return result, err
	}

	// 执行预算从目标解析开始算，目标解析里的探测已经用掉了一部分。
	var runCtx context.Context
	var cancel context.CancelFunc
	if req.Deadline.IsZero() {
		runCtx, cancel = context.WithTimeout(ctx, conf.ExecutionTimeout())
	} else {
		runCtx, cancel = context.WithDeadline(ctx, req.Deadline)
	}
	defer cancel()
	if !conf.ResourceGuardConfig.AutoStopOnResourcePressure {
		runCtx = executor.WithOutsideResourceLimit(runCtx)
	}
	guardedCtx, cancelGuard := context.WithCancelCause(runCtx)
	defer cancelGuard(nil)
	policy := executor.ResourceGuardPolicyFromConfig(conf, req.RunDir)
	if policy.StartHeadroomBytes > 0 {
		policy.StartHeadroomBytes = executor.SaturatingAdd(policy.StartHeadroomBytes,
			uint64(len(req.PythonProcesses))*executor.PythonTargetHeadroomBytes)
	}
	unregister, err := executor.DefaultResourceGuard.Register(req.RunDir, time.Now(), policy, cancelGuard)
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

	// 资源保护打开时 py-spy 与 Beat 同在 resource_limit cgroup 里，采样前后各读一次限流统计。
	var throttledBefore, throttled executor.CPUThrottling
	throttleKnown := false
	if conf.ResourceGuardConfig.AutoStopOnResourcePressure {
		throttledBefore, throttleKnown = executor.ResourceLimitCPUThrottling()
	}
	windowStart := time.Now()
	outcomes := record(guardedCtx, conf, req, spy)
	if throttleKnown {
		if after, ok := executor.ResourceLimitCPUThrottling(); ok {
			throttled = after.Since(throttledBefore)
		}
	}
	// 取消、熔断与总超时都直接丢弃已采部分，不解析、不上报半成品。
	if guardedCtx.Err() != nil {
		return result, executor.ContextCause(guardedCtx)
	}
	if err := convert(guardedCtx, conf, req, outcomes, windowStart, result); err != nil {
		return result, err
	}
	logger.Infof("[active_profile] python targets=%d samples=%d throttled_periods=%d/%d",
		len(outcomes), result.SampleCount, throttled.ThrottledPeriods, throttled.Periods)
	return finish(outcomes, result, conf, throttled)
}

func ensurePySpy(outputDir string) (string, error) {
	bin, err := pyspy.Load()
	if err != nil {
		return "", executor.MarkError(executor.ErrPythonAttach, err)
	}
	path, err := pyspy.Ensure(outputDir, bin)
	if err != nil {
		return "", executor.MarkError(executor.ErrPythonAttach, err)
	}
	return path, nil
}

// record 为每个目标同时起一个 py-spy：采样窗口要对齐，不能排队。
func record(ctx context.Context, conf *configs.ActiveProfileTaskConfig, req executor.Request, spy string) []targetOutcome {
	outcomes := make([]targetOutcome, len(req.PythonProcesses))
	var wg sync.WaitGroup
	for i, process := range req.PythonProcesses {
		wg.Add(1)
		go func(i int, process executor.PythonProcess) {
			defer wg.Done()
			outcomes[i] = recordTarget(ctx, conf, req.RunDir, spy, process)
			outcome := outcomes[i]
			logger.Infof("[active_profile] python pid=%d state=%s elapsed=%s samples=%d errors=%d lag_lines=%d max_lag=%s "+
				"stopped_at_deadline=%t reason=%s",
				process.PID, outcome.state, outcome.elapsed.Round(time.Millisecond), outcome.report.samples, outcome.report.errors,
				outcome.report.lagLines, outcome.report.maxLag, outcome.stoppedAtDeadline, outcome.reason)
		}(i, process)
	}
	wg.Wait()
	return outcomes
}

// recordArgs 生成 py-spy record 的参数。固定非阻塞：默认的阻塞模式每个样本都要暂停目标的全部
// 线程。python_cpu 只采持有 GIL 的线程：py-spy 按 OS 线程状态判断空闲的做法在容器里（线程号
// 属于容器的 PID namespace）和 Python 3.11 以下（非阻塞模式拿不到线程号）都会把空闲线程算进去，
// GIL 判断只比较 Python 线程 id，不受影响。
func recordArgs(conf *configs.ActiveProfileTaskConfig, pid int32, output string) []string {
	mode := "--gil"
	if conf.CollectionType == configs.ActiveProfileTypePythonWall {
		mode = "--idle"
	}
	return []string{
		"record",
		"--pid", strconv.FormatInt(int64(pid), 10),
		"--duration", strconv.Itoa(conf.CollectorConfig.DurationSec),
		"--rate", strconv.Itoa(SampleRate),
		"--nonblocking",
		mode,
		"--format", "raw",
		"--full-filenames",
		"--output", output,
	}
}

func recordTarget(
	ctx context.Context,
	conf *configs.ActiveProfileTaskConfig,
	runDir, spy string,
	process executor.PythonProcess,
) targetOutcome {
	outcome := targetOutcome{process: process}
	if ctx.Err() != nil {
		outcome.state = stateCancelled
		return outcome
	}
	identity, err := procfs.Inspect(process.PID)
	if err != nil {
		if errors.Is(err, procfs.ErrExited) {
			outcome.state = stateExitedBeforeStart
			return outcome
		}
		outcome.state, outcome.reason = stateAttachFailed, err.Error()
		return outcome
	}
	// 选中之后 PID 被回收、又分给了别的进程：选中的那个进程已经不在了，不能把新进程的栈归到它名下。
	if process.Starttime != "" && identity.Starttime != process.Starttime {
		outcome.state = stateExitedBeforeStart
		return outcome
	}
	outcome.output = filepath.Join(runDir, "py-spy-"+strconv.FormatInt(int64(process.PID), 10)+".txt")

	cmd := exec.Command(spy, recordArgs(conf, process.PID, outcome.output)...)
	stderr := &executor.LimitedBuffer{Limit: executor.MaxCommandStderr}
	cmd.Stderr = stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		outcome.state, outcome.reason = stateAttachFailed, err.Error()
		return outcome
	}
	if ctx.Err() != nil {
		outcome.state = stateCancelled
		return outcome
	}
	if err := cmd.Start(); err != nil {
		outcome.state, outcome.reason = stateAttachFailed, fmt.Sprintf("start py-spy: %v", err)
		return outcome
	}
	started := time.Now()
	pid := cmd.Process.Pid
	executor.LeaveResourceLimit(ctx, pid)
	executor.PreferChildOOMKill(ctx, pid)
	if err := unix.Setpriority(unix.PRIO_PROCESS, pid, spyNice); err != nil {
		logger.Warnf("[active_profile] py-spy pid=%d keeps its scheduling priority: %v", pid, err)
	}

	// stdout 只有提示与汇总，逐行解析；读完 stdout 之后才能 Wait。
	var reportMu sync.Mutex
	var tail []string
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		scanner := bufio.NewScanner(stdout)
		scanner.Buffer(make([]byte, 4096), maxStdoutLineBytes)
		for scanner.Scan() {
			line := scanner.Text()
			reportMu.Lock()
			outcome.report.observe(line, time.Since(started))
			if len(tail) == 4 {
				tail = tail[1:]
			}
			tail = append(tail, line)
			reportMu.Unlock()
		}
	}()
	done := make(chan error, 1)
	go func() {
		<-readDone
		done <- cmd.Wait()
	}()

	deadline := time.NewTimer(time.Duration(conf.CollectorConfig.DurationSec)*time.Second + stopGrace)
	defer deadline.Stop()
	var kill <-chan time.Time
	var killed bool
	var waitErr error
wait:
	for {
		select {
		case waitErr = <-done:
			break wait
		case <-ctx.Done():
			_ = executor.StopProcessGroup(pid, done, executor.ProcessInterruptGrace)
			outcome.elapsed = time.Since(started)
			outcome.state = stateCancelled
			return outcome
		case <-deadline.C:
			// 落后截止：py-spy 收到 SIGINT 后写出已采部分并退出，这一部分照常转换上报。
			outcome.stoppedAtDeadline = true
			if err := executor.SignalProcessGroup(pid, syscall.SIGINT); err != nil {
				logger.Warnf("[active_profile] stop py-spy pid=%d: %v", pid, err)
			}
			timer := time.NewTimer(exitGrace)
			defer timer.Stop()
			kill = timer.C
		case <-kill:
			killed = true
			_ = executor.SignalProcessGroup(pid, syscall.SIGKILL)
			kill = nil
		}
	}
	outcome.elapsed = time.Since(started)

	reportMu.Lock()
	diagnostics := strings.TrimSpace(stderr.String() + "\n" + strings.Join(tail, "\n"))
	reportMu.Unlock()
	switch {
	case killed:
		outcome.state = stateAttachFailed
		outcome.reason = fmt.Sprintf("py-spy did not exit within %s after being stopped at the end of the sampling window", exitGrace)
	case waitErr == nil:
		outcome.state = stateRecorded
		checkOutput(&outcome, runDir)
	case strings.Contains(diagnostics, notPythonMessage), strings.Contains(diagnostics, processGoneMessage),
		!procfs.Same(process.PID, identity):
		// 解析之后 PID 被回收或换成了非 Python 进程，都按采集开始前已退出处理。
		outcome.state = stateExitedBeforeStart
	default:
		outcome.state = stateAttachFailed
		outcome.reason = executor.ErrWithOutput(waitErr, diagnostics).Error()
	}
	return outcome
}

// convert 把各个进程的 raw 输出合成一份 pprof。单个进程没有产出文件时记为 attach 失败；触达
// 节点保命上限时整次执行失败，不输出部分产物，与 perf、Java 相同。
func convert(
	ctx context.Context,
	conf *configs.ActiveProfileTaskConfig,
	req executor.Request,
	outcomes []targetOutcome,
	windowStart time.Time,
	result *executor.Result,
) error {
	builder := newProfileBuilder(conf.CollectionType, executor.SampleLabels{
		BizID:       conf.GetBizID(),
		TaskID:      conf.GetTaskID(),
		ScheduledAt: req.ScheduledAt.UnixMilli(),
		BKHostID:    conf.BKHostID,
		IP:          req.IP,
	}, windowStart, time.Duration(conf.CollectorConfig.DurationSec)*time.Second)
	if executor.ResourceGuardPolicyFromConfig(conf, req.RunDir).MemoryEnabled() {
		runID := req.RunDir
		builder.checkMemory = func() error { return executor.DefaultResourceGuard.CheckMemory(runID) }
	}
	for i := range outcomes {
		outcome := &outcomes[i]
		if outcome.state != stateRecorded {
			continue
		}
		stats, err := builder.addFile(ctx, outcome.output, outcome.process)
		if !conf.KeepArtifacts {
			_ = os.Remove(outcome.output)
		}
		if errors.Is(err, os.ErrNotExist) {
			outcome.state, outcome.reason = stateAttachFailed, "py-spy exited without writing its output"
			continue
		}
		if err != nil {
			return err
		}
		outcome.samples, outcome.malformed = stats.samples, stats.malformed
		if stats.malformed > 0 {
			logger.Warnf("[active_profile] python pid=%d dropped %d malformed py-spy lines", outcome.process.PID, stats.malformed)
		}
		if stats.samples == 0 && outcome.report.processExited {
			outcome.state = stateExitedDuringWindow
			continue
		}
		outcome.state = stateCollected
	}
	if builder.sampleCount == 0 {
		return nil
	}
	profilePath := filepath.Join(req.RunDir, "profile.pprof")
	size, err := builder.write(ctx, profilePath)
	if err != nil {
		return err
	}
	// 最终产物同样计入本次采集的磁盘配额：pprof 是未压缩 protobuf，每个样本都带一组标签，可能比
	// raw 大好几倍，写出只要一瞬间，资源保护每秒一次的巡检可能错过。超额时资源保护取消整次执行，
	// 以 disk_limit 收敛、不上报产物。
	if err := executor.DefaultResourceGuard.CheckDiskQuota(req.RunDir, 0); err != nil {
		_ = os.Remove(profilePath)
		return err
	}
	result.ProfilePath = profilePath
	result.ProfileBytes = size
	result.SampleCount = builder.sampleCount
	return nil
}

// checkOutput 在 py-spy 写出 raw 之后、转换之前检查体积。py-spy 在结束时一次性写出，资源保护
// 每秒一次的巡检可能错过，所以这里同步检查磁盘配额：超额时资源保护取消整次执行，以 disk_limit
// 收敛、不上报产物。单个文件超过上限时该进程失败、不截断。
func checkOutput(outcome *targetOutcome, runDir string) {
	info, err := os.Stat(outcome.output)
	if err != nil {
		return
	}
	if info.Size() > maxRawFileBytes {
		outcome.state = stateAttachFailed
		outcome.reason = fmt.Sprintf("the py-spy output is %d MB, larger than the %d MB limit", info.Size()>>20, maxRawFileBytes>>20)
		_ = os.Remove(outcome.output)
		return
	}
	if err := executor.DefaultResourceGuard.CheckDiskQuota(runDir, 0); err != nil {
		outcome.state, outcome.reason = stateCancelled, err.Error()
	}
}
