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
	// exitGrace 是截止（SIGINT）之后等 py-spy 写出已采部分并退出的时间，超时 SIGKILL。
	exitGrace = 5 * time.Second
	// spyNice 让 py-spy 在宿主 CPU 紧张时让给业务进程，代价是自己落后，由截止与提醒兜住。
	spyNice = 19
	// maxStdoutLineBytes 限制 py-spy stdout 单行长度，正常的提示行远小于它。
	maxStdoutLineBytes = 64 << 10
	// maxRawFileBytes 是单个进程 raw 输出的体积上限，超限该进程失败、不截断。raw 已按调用栈
	// 聚合，正常只有 KB 到 MB 级。
	maxRawFileBytes = 256 << 20
	// cpuTargetHeadroomBytes 是 python_cpu 每个目标额外要求的启动余量。它只记持有 GIL 的那个线程，内存比
	// python_wall 少得多：Python 3.6/3.11/3.12 上 10~40 个进程、最长 300 秒实测，扣掉整次执行固定的 32 MB 之后
	// 每个不到 4 MB。
	cpuTargetHeadroomBytes = 4 * executor.BytesPerMB
)

// targetHeadroomBytes 是每个目标额外要求的启动余量。
func targetHeadroomBytes(collectionType string) uint64 {
	if collectionType == configs.ActiveProfileTypePythonCPU {
		return cpuTargetHeadroomBytes
	}
	return executor.PythonTargetHeadroomBytes
}

// RunPython 对每个目标进程起一个 py-spy 录制，再在 Beat 进程内把各自的 raw 输出合成一份 pprof。
// 它不上报 Event、不发指标，也不区分常驻 Beat 与轻量 CLI。
func RunPython(ctx context.Context, conf *configs.ActiveProfileTaskConfig, req executor.Request) (result *executor.Result, returnErr error) {
	result = &executor.Result{PeriodType: periodType(conf.CollectionType), PythonTargets: len(req.PythonProcesses)}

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
			uint64(len(req.PythonProcesses))*targetHeadroomBytes(conf.CollectionType))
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

	// py-spy 在资源保护的准入之后才准备。
	spy, err := ensurePySpy(conf.OutputDir)
	if err != nil {
		return result, err
	}
	limit := rawOutputLimit(conf, req)

	// 资源保护打开时 py-spy 与 Beat 同在 resource_limit cgroup 里，采样前后各读一次限流统计。
	var throttledBefore, throttled executor.CPUThrottling
	throttleKnown := false
	if conf.ResourceGuardConfig.AutoStopOnResourcePressure {
		throttledBefore, throttleKnown = executor.ResourceLimitCPUThrottling()
	}
	windowStart := time.Now()
	outcomes := record(guardedCtx, conf, req, spy, limit)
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

// ensurePySpy 释放或复用工具目录里的 py-spy。释放是流式的，不在 Beat 进程里占整份可执行文件。
func ensurePySpy(outputDir string) (string, error) {
	path, err := pyspy.Ensure(outputDir)
	if err != nil {
		return "", executor.MarkError(executor.ErrPythonAttach, err)
	}
	return path, nil
}

// outputLimit 是 py-spy 写 raw 时单个文件的大小上限，启动后用 RLIMIT_FSIZE 设给它：超出时内核
// 拒绝写入并以 SIGXFSZ 结束 py-spy，不会先写满共享的文件系统再发现。关闭资源保护时不设上限。
type outputLimit struct {
	bytes uint64
	// quota 表示上限是剩余的磁盘配额（比单文件上限小）：单个文件写到它，整次执行必然超额，
	// 按磁盘配额收敛；否则是单文件上限，只算该进程失败。
	quota bool
	// required 表示资源保护开启：上限装不上时停掉 py-spy，不在没有限制的情况下写盘。
	required bool
}

// rawOutputLimit 取单文件上限与剩余磁盘配额中较小的一个。配额限制的是整次执行的总量，不按目标
// 数均分：均分会把开始前就退出的目标也算进去，让活跃目标在总量远没超时就被卡住。几个 py-spy
// 同时写盘时总量可能短暂超出配额，由写出后的同步检查按实际用量收敛。读不到占用时只用单文件
// 上限，同样交给写出后的检查与定时复查。
func rawOutputLimit(conf *configs.ActiveProfileTaskConfig, req executor.Request) outputLimit {
	if !conf.ResourceGuardConfig.AutoStopOnResourcePressure {
		return outputLimit{bytes: unix.RLIM_INFINITY}
	}
	limit := outputLimit{bytes: maxRawFileBytes, required: true}
	remaining, limited, err := executor.DefaultResourceGuard.DiskQuotaRemaining(req.RunDir)
	if err != nil || !limited {
		return limit
	}
	if remaining < limit.bytes {
		limit.bytes, limit.quota = remaining, true
	}
	return limit
}

// setOutputLimit 是给 py-spy 设写入上限的外部依赖，测试里替换。
var setOutputLimit = limitOutput

// limitOutput 给 py-spy 设单个文件的大小上限（RLIMIT_FSIZE），并尽量关掉 core 转储，返回实际
// 生效的文件大小上限。py-spy 只在结束时一次写出 raw，启动后立刻设置来得及。
//
// 两项互相独立、都只往低调：调低不需要 CAP_SYS_RESOURCE，服务继承下来的硬上限更低时沿用它。
// 返回的错误只来自文件大小上限；core 只影响 SIGXFSZ 结束 py-spy 时是否转储，设不上只记告警。
func limitOutput(pid int, bytes uint64) (uint64, error) {
	applied, err := lowerLimit(pid, unix.RLIMIT_FSIZE, bytes)
	if err != nil {
		return 0, fmt.Errorf("set RLIMIT_FSIZE: %w", err)
	}
	// SIGXFSZ 默认转储 core。core 上限 1 字节既让文件型 core 写不出来，也让管道型 core_pattern
	// （如 systemd-coredump）直接跳过；继承下来的硬上限已经是 0 时保持 0，文件型同样写不出。
	if _, err := lowerLimit(pid, unix.RLIMIT_CORE, 1); err != nil {
		logger.Warnf("[active_profile] py-spy pid=%d keeps its core dump limit: %v", pid, err)
	}
	return applied, nil
}

// lowerLimit 把 pid 的 resource 软硬上限都设为 value 与当前硬上限中较小的一个，返回设置的值。
func lowerLimit(pid, resource int, value uint64) (uint64, error) {
	var current unix.Rlimit
	if err := unix.Prlimit(pid, resource, nil, &current); err != nil {
		return 0, err
	}
	value = min(value, current.Max)
	if err := unix.Prlimit(pid, resource, &unix.Rlimit{Cur: value, Max: value}, nil); err != nil {
		return 0, err
	}
	return value, nil
}

// killedBy 判断子进程是否被 signal 结束。
func killedBy(err error, signal syscall.Signal) bool {
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		return false
	}
	status, ok := exitErr.Sys().(syscall.WaitStatus)
	return ok && status.Signaled() && status.Signal() == signal
}

// record 为每个目标同时起一个 py-spy：采样窗口要对齐，不能排队。
func record(ctx context.Context, conf *configs.ActiveProfileTaskConfig, req executor.Request, spy string, limit outputLimit) []targetOutcome {
	outcomes := make([]targetOutcome, len(req.PythonProcesses))
	var wg sync.WaitGroup
	for i, process := range req.PythonProcesses {
		wg.Add(1)
		go func(i int, process executor.PythonProcess) {
			defer wg.Done()
			outcomes[i] = recordTarget(ctx, conf, req.RunDir, spy, process, limit)
			outcome := outcomes[i]
			logger.Infof("[active_profile] python pid=%d state=%s elapsed=%s samples=%d errors=%d lag_lines=%d max_lag=%s "+
				"stopped_at_deadline=%t cpu_known=%t cpu=%s reason=%s",
				process.PID, outcome.state, outcome.elapsed.Round(time.Millisecond), outcome.report.samples, outcome.report.errors,
				outcome.report.lagLines, outcome.report.maxLag, outcome.stoppedAtDeadline, outcome.usage.known,
				outcome.usage.cpu.Round(time.Millisecond), outcome.reason)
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
	limit outputLimit,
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
	// python_cpu 在 py-spy 启动前后各读一次目标的 CPU 用量，核对 GIL 样本与实际 CPU。读的同时复核
	// 身份：目标已经退出或 PID 被复用就不再启动 py-spy；其他读错只跳过核对。
	checkCPU := conf.CollectionType == configs.ActiveProfileTypePythonCPU
	var usageBefore procfs.CPUUsage
	var usageErr error
	if checkCPU {
		usageBefore, usageErr = procfs.ReadCPUUsage(process.PID, identity)
		if errors.Is(usageErr, procfs.ErrExited) {
			outcome.state = stateExitedBeforeStart
			return outcome
		}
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
	// 取消检查紧挨着启动，中间不再读 /proc。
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
	var applied uint64
	if limit.required {
		applied, err = setOutputLimit(pid, limit.bytes)
		if err != nil {
			// 资源保护开着，不能让 py-spy 在没有写入上限的情况下继续采：停掉它，按设置失败如实上报。
			_ = executor.SignalProcessGroup(pid, syscall.SIGKILL)
			_ = cmd.Wait()
			_ = os.Remove(outcome.output)
			outcome.elapsed = time.Since(started)
			outcome.state, outcome.reason = stateAttachFailed, fmt.Sprintf(
				"resource protection requires a %d MB limit on the py-spy output but it could not be applied: %v",
				limit.bytes>>20, err)
			return outcome
		}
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

	deadline := time.NewTimer(stopAfter(conf.CollectorConfig.DurationSec))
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
	case killedBy(waitErr, syscall.SIGXFSZ):
		// 写 raw 时触达 RLIMIT_FSIZE：内核已经拦下超出的部分，写了一半的文件不转换。
		_ = os.Remove(outcome.output)
		switch {
		case applied < limit.bytes:
			// 上限没设上，或者服务继承下来的上限更低：触达的是 Beat 运行环境自带的限制。
			outcome.state, outcome.reason = stateAttachFailed,
				"the py-spy output reached the file size limit (RLIMIT_FSIZE) bkmonitorbeat runs with"
		case limit.quota:
			outcome.state, outcome.reason = stateAttachFailed, "the py-spy output reached the remaining disk quota"
			if err := executor.DefaultResourceGuard.StopOnDiskQuota(runDir); err != nil {
				outcome.state, outcome.reason = stateCancelled, err.Error()
			}
		default:
			outcome.state, outcome.reason = stateAttachFailed, fmt.Sprintf(
				"the py-spy output reached the %d MB per-process limit", limit.bytes>>20)
		}
	case waitErr == nil:
		outcome.state = stateRecorded
		if checkCPU && usageErr == nil {
			outcome.usage = usageSince(process.PID, identity, usageBefore)
		}
		checkOutput(&outcome, runDir, limit)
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

// usageSince 读取 py-spy 退出后目标的 CPU 用量，减去启动前的读数。目标已经退出或 PID 被复用时
// 不核对。
func usageSince(pid int32, identity procfs.Identity, before procfs.CPUUsage) cpuUsage {
	after, err := procfs.ReadCPUUsage(pid, identity)
	if err != nil {
		return cpuUsage{}
	}
	return cpuUsage{known: true, cpu: max(after.CPU-before.CPU, 0)}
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
	if !conf.ResourceGuardConfig.AutoStopOnResourcePressure {
		builder.limits = executor.UnlimitedProfileBuildLimits()
	}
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
	// 写出前按估算占住内存：编码整份 pprof 的峰值在读 raw 时的定期复查之后，管不到。
	estimate := builder.writeEstimate()
	release, err := executor.DefaultResourceGuard.ReserveMemory(req.RunDir, estimate)
	if err != nil {
		return fmt.Errorf("writing the python profile needs about %d MB: %w", estimate/executor.BytesPerMB, err)
	}
	size, err := builder.write(ctx, profilePath)
	release()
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
// 收敛、不上报产物。单个文件超过上限时该进程失败、不截断；关闭资源保护时都不检查。
func checkOutput(outcome *targetOutcome, runDir string, limit outputLimit) {
	if !limit.required {
		return
	}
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
