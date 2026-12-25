// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License");

//go:build linux

package perf

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/tasks/active_profile/executor"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/tasks/active_profile/executor/procfs"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/utils/logger"
)

const scriptNoInlineFlag = "--no-inline"

// preflightCommandTimeout 是 preflight 中单条 perf 命令的超时。Beat 在 resource_limit
// cgroup 内且多个采集同时启动时，perf 启动会被 CPU 配额拖慢。
var preflightCommandTimeout = 10 * time.Second

// targetExitCheckInterval 是录制期间检查目标是否已全部退出的间隔，也是提前结束时退出时刻的精度。
var targetExitCheckInterval = 200 * time.Millisecond

// executePerf 在调用方提供的运行目录内完成一次采集。目录的创建与清理都由调用方
// 负责，因此这里不再自行创建临时目录，也不会在失败时删除整个目录。
func executePerf(ctx context.Context, conf perfConfig) (result executor.Result, returnErr error) {
	if err := conf.validate(); err != nil {
		result.Message = err.Error()
		return result, err
	}

	if err := os.MkdirAll(conf.OutputDir, 0o750); err != nil {
		result.Message = err.Error()
		return result, err
	}
	if conf.ResourceGuardPolicy.Enabled() {
		if conf.ResourceGuard == nil {
			conf.ResourceGuard = executor.DefaultResourceGuard
		}
		guardedCtx, cancel := context.WithCancelCause(ctx)
		unregister, err := conf.ResourceGuard.Register(
			conf.OutputDir,
			time.Now(),
			conf.ResourceGuardPolicy,
			cancel,
		)
		if err != nil {
			cancel(nil)
			result.Message = err.Error()
			return result, err
		}
		ctx = guardedCtx
		defer func() {
			unregister()
			guardErr := executor.AsResourceGuardError(context.Cause(guardedCtx))
			cancel(nil)
			if guardErr == nil {
				return
			}
			result.Success = false
			result.Message = guardErr.Error()
			returnErr = guardErr
		}()
	}

	// poll 垫片在 preflight 之前写好：探测与录制用同一份环境，带垫片的探测不通过时整次按原样
	// 录制，垫片不会成为 perf 新的失败点。
	pollFixEnv, removePollFix := preloadPollFix(conf.OutputDir)
	defer removePollFix()

	preflight, err := runPreflight(ctx, conf, pollFixEnv)
	result.Preflight = preflight
	if err != nil {
		result.Message = err.Error()
		return result, err
	}
	var recordEnv []string
	if preflight.PollFix {
		recordEnv = pollFixEnv
	}

	perfDataPath := filepath.Join(conf.OutputDir, "perf.data")
	profilePath := filepath.Join(conf.OutputDir, "profile.pprof")
	result.PerfDataPath = perfDataPath
	result.ProfilePath = profilePath

	// 容器里的进程看到的 DSO 路径在宿主上未必是同一个文件。目标的 mount namespace 必须在录制
	// 之前记下：采样窗口内退出的目标，录制结束后就读不到了。
	conf.DSOLocator = newMountNamespaceLocator(preflight.AlivePIDs)
	// 采样前后各读一次目标进程的 CPU 时间，只用于没有样本时说明原因。
	cpuBefore := readTargetCPUTimes(preflight.AlivePIDs)
	var recordStarted, targetsExitedAt time.Time
	targets, recordStderr, err := recordLiveTargets(ctx, conf, preflight.AlivePIDs, func(pids []int32) (string, error) {
		recordStarted = time.Now()
		stopWatchingTargets := watchTargetsExit(pids)
		defer func() { targetsExitedAt = stopWatchingTargets() }()
		return executor.RunCommandEnv(ctx, preflight.PerfPath, buildRecordArgs(conf, pids, perfDataPath), recordEnv, io.Discard)
	})
	removePollFix()
	cpuAfter := readTargetCPUTimes(targets)
	result.CollectedPIDs = targets
	result.RecordStderr = recordStderr
	if err != nil && targetsExitedEarly(ctx, err, targets) {
		conf.RecordDuration = targetsExitedAt.Sub(recordStarted)
		result.Notice = fmt.Sprintf(
			"all target processes exited about %s into the %ds sampling window; "+
				"the profile covers the samples taken before they exited",
			conf.RecordDuration.Round(100*time.Millisecond), conf.DurationSec,
		)
		err = nil
	}
	if err != nil {
		result.Message = executor.ErrWithOutput(err, recordStderr).Error()
		return result, err
	}
	if info, statErr := os.Stat(perfDataPath); statErr == nil {
		result.PerfDataBytes = info.Size()
	}

	// 使用 preflight 探测出的字段集，并按同一来源决定第一列语义。
	conf.OffsetMode = preflight.OffsetMode
	scriptArgs := []string{
		"script",
		"-i", perfDataPath,
		"-F", preflight.ScriptFields,
	}
	if preflight.ScriptNoInline {
		scriptArgs = append(scriptArgs, scriptNoInlineFlag)
	}
	stats, scriptStderr, scriptErr := runScriptCommand(
		ctx,
		preflight.PerfPath,
		scriptArgs,
		func(reader io.Reader) (profileStats, error) {
			return convertPerfScriptReaderSafelyContext(ctx, reader, profilePath, conf)
		},
	)
	result.ScriptStderr = scriptStderr
	if scriptErr != nil {
		if errors.Is(scriptErr, executor.ErrEmptyProfile) {
			scriptErr = emptyProfileError(scriptErr, conf, cpuBefore, cpuAfter)
		}
		result.Message = executor.ErrWithOutput(scriptErr, scriptStderr).Error()
		return result, scriptErr
	}
	result.SampleCount = stats.Samples
	result.TotalFrames = stats.TotalFrames
	result.UnknownFrames = stats.UnknownFrames
	result.UnknownDSOTop = stats.UnknownDSOTop
	result.SymbolizationStatus = stats.SymbolizationStatus
	result.SymbolizerBackend = stats.SymbolizerBackend
	result.SymbolizationCandidates = stats.SymbolizationCandidates
	result.SymbolizationAttempts = stats.SymbolizationAttempts
	result.SymbolizedLocations = stats.SymbolizedLocations
	result.InlineLocations = stats.InlineLocations
	result.SymbolizationFailures = stats.SymbolizationFailures
	result.SymbolizationSkipped = stats.SymbolizationSkipped
	result.SymbolizationUnresolved = stats.SymbolizationUnresolved
	result.SymbolizationError = stats.SymbolizationError
	if info, statErr := os.Stat(profilePath); statErr == nil {
		result.ProfileBytes = info.Size()
	}

	if !conf.KeepArtifacts {
		if removeErr := os.Remove(perfDataPath); removeErr == nil {
			result.PerfDataPath = ""
		} else {
			result.Message = fmt.Sprintf("profile complete but remove perf.data failed: %v", removeErr)
		}
	}

	result.Success = true
	return result, nil
}

// runPreflight 检查 perf 可用性与权限，并把目标进程收敛为当前仍然可采集的集合。
// 部分进程在解析之后退出属于预期结果，只有全部目标都不可用时才失败。pollFixEnv 是预加载
// poll 垫片的环境变量，为空表示不预加载；探测通过时 PollFix 为 true，录制才带上它。
func runPreflight(ctx context.Context, conf perfConfig, pollFixEnv []string) (executor.PerfPreflight, error) {
	result := executor.PerfPreflight{
		OS:           runtime.GOOS,
		Arch:         runtime.GOARCH,
		EffectiveUID: os.Geteuid(),
		TargetPIDs:   conf.PIDs,
	}

	resolved, err := exec.LookPath(conf.PerfPath)
	if err != nil {
		return result, executor.MarkError(executor.ErrPerfUnavailable, fmt.Errorf("locate perf %q: %w", conf.PerfPath, err))
	}
	result.PerfPath = resolved

	versionCtx, cancel := context.WithTimeout(ctx, preflightCommandTimeout)
	defer cancel()
	versionOut := &executor.LimitedBuffer{Limit: executor.MaxCommandStderr}
	versionStderr, err := executor.RunCommand(versionCtx, resolved, []string{"version"}, versionOut)
	if err != nil {
		output := strings.TrimSpace(versionOut.String())
		if stderr := strings.TrimSpace(versionStderr); stderr != "" {
			if output != "" {
				output += "\n" + stderr
			} else {
				output = stderr
			}
		}
		return result, executor.MarkError(
			executor.ErrPerfUnavailable,
			fmt.Errorf("run perf version: %w: %s",
				preflightCommandError(ctx, versionCtx, err), output),
		)
	}
	result.PerfVersion = strings.TrimSpace(versionOut.String())

	if raw, readErr := os.ReadFile("/proc/sys/kernel/perf_event_paranoid"); readErr == nil {
		if value, parseErr := strconv.Atoi(strings.TrimSpace(string(raw))); parseErr == nil {
			result.PerfEventParanoid = &value
		}
	}

	if release, unameErr := kernelRelease(); unameErr == nil {
		result.KernelRelease = release
	}
	readProcessSecurityStatus(&result)

	probeFile, err := os.CreateTemp(conf.OutputDir, ".perf-preflight-*.data")
	if err != nil {
		return result, fmt.Errorf("create preflight output in %s: %w", conf.OutputDir, err)
	}
	probePath := probeFile.Name()
	if err := probeFile.Close(); err != nil {
		_ = os.Remove(probePath)
		return result, fmt.Errorf("close preflight output: %w", err)
	}
	result.OutputWritable = true
	defer os.Remove(probePath)
	// 再次录到同一个输出时，perf 会把已有内容改名为 .old。
	defer os.Remove(probePath + ".old")

	probe := func(env []string) ([]int32, string, error) {
		return recordLiveTargets(ctx, conf, conf.PIDs, func(pids []int32) (string, error) {
			return probeEvent(ctx, resolved, buildProbeArgs(conf, pids, probePath), env)
		})
	}
	alive, probeStderr, probeErr := probe(pollFixEnv)
	if probeErr == nil {
		result.PollFix = len(pollFixEnv) > 0
	} else if len(pollFixEnv) > 0 && ctx.Err() == nil && !failedForExitedTargets(probeErr) {
		// 垫片是对 perf 自身缺陷的补救，不能让它成为新的失败点：非 glibc 的 perf 加载不了它，
		// 其他未知环境也可能出问题。带垫片的探测不通过就去掉垫片再探测一次，通过则本次按原样
		// 录制，与没有垫片时完全一致，只是目标线程退出后 perf 仍会空转。
		logger.Warnf("[active_profile] perf probe with the poll fix failed, recording without it: %s",
			executor.ErrWithOutput(probeErr, probeStderr))
		alive, probeStderr, probeErr = probe(nil)
	}
	if failedForExitedTargets(probeErr) {
		return result, probeErr
	}
	if probeErr != nil {
		return result, executor.MarkError(
			executor.ErrPerfUnavailable,
			fmt.Errorf("perf event probe failed: %w: %s", probeErr, strings.TrimSpace(probeStderr)),
		)
	}
	result.EventProbe = true
	result.AlivePIDs, result.ReadableTargetPIDs = alive, len(alive)

	// 在采样之前确定 perf script 的字段集。dsoff 自 Linux 6.4 才引入，低版本 perf 会
	// 在解析选项阶段直接拒绝；不先探测的话，失败要等到整个采样窗口跑完之后才暴露。
	candidate, err := probeScriptFields(ctx, resolved, probePath)
	if err != nil {
		return result, err
	}
	result.ScriptFields = candidate.Fields
	result.OffsetMode = candidate.Mode
	result.ScriptNoInline = probeScriptNoInline(ctx, resolved, probePath, candidate.Fields)
	return result, nil
}

// probeScriptNoInline 判断本机 perf script 是否接受 --no-inline。perf >= 4.18 默认把内联帧
// 打印成同地址、不带 DSO 的 (inlined) 行，会与 Beat 自己的内联符号化重复；更早的版本
// 没有这个选项，也不输出内联帧，被拒绝时不带即可。
func probeScriptNoInline(ctx context.Context, perfPath, probePath, fields string) bool {
	probeCtx, cancel := context.WithTimeout(ctx, preflightCommandTimeout)
	defer cancel()
	_, err := executor.RunCommand(
		probeCtx,
		perfPath,
		[]string{"script", "-i", probePath, "-F", fields, scriptNoInlineFlag},
		io.Discard,
	)
	return err == nil
}

// probeScriptFields 依次尝试候选字段集，返回第一个被本机 perf 接受的。perf 在解析
// 选项阶段就会拒绝无效字段，因此 probe 数据里有没有样本都不影响判定。
func probeScriptFields(ctx context.Context, perfPath, probePath string) (scriptFieldCandidate, error) {
	var lastErr error
	for _, candidate := range scriptFieldCandidates {
		probeCtx, cancel := context.WithTimeout(ctx, preflightCommandTimeout)
		stderr, err := executor.RunCommand(
			probeCtx,
			perfPath,
			[]string{"script", "-i", probePath, "-F", candidate.Fields},
			io.Discard,
		)
		err = preflightCommandError(ctx, probeCtx, err)
		cancel()
		if err == nil {
			return candidate, nil
		}
		lastErr = fmt.Errorf("perf script rejected fields %q: %w: %s",
			candidate.Fields, err, strings.TrimSpace(stderr))
	}
	return scriptFieldCandidate{}, executor.MarkError(
		executor.ErrPerfUnavailable,
		fmt.Errorf("no supported perf script field set: %w", lastErr),
	)
}

// preflightCommandError 区分 preflight 命令自身超时与整次执行被取消或超时。前者只说明
// perf 在本机启动过慢，按 perf 不可用失败，不能带出 DeadlineExceeded 被报成整次执行 timeout。
func preflightCommandError(parent, command context.Context, err error) error {
	if err != nil && parent.Err() == nil && errors.Is(command.Err(), context.DeadlineExceeded) {
		return fmt.Errorf("timed out after %s", preflightCommandTimeout)
	}
	return err
}

// probeEvent 用一次极短的 perf record 探测事件是否可用，env 是追加给 perf 的环境变量，
// 为空时原样继承。返回 perf 的 stderr 与归一化后的错误。
func probeEvent(ctx context.Context, perfPath string, args, env []string) (string, error) {
	probeCtx, cancel := context.WithTimeout(ctx, preflightCommandTimeout)
	defer cancel()
	stderr, err := executor.RunCommandEnv(probeCtx, perfPath, args, env, io.Discard)
	return stderr, preflightCommandError(ctx, probeCtx, err)
}

// targetsExitedEarly 判断 perf record 是否因为目标全部退出而提前结束：perf 停止录制后用 SIGTERM
// 结束计时用的 sleep，再把同一个信号转给自己，所以表现为被 SIGTERM 终止，但 perf.data 已经完整
// 写好。本次执行被取消、超时或熔断时 ctx 已经结束，不属于这种情况；僵尸进程按已退出算，perf
// 在目标变成僵尸时就已结束录制。
func targetsExitedEarly(ctx context.Context, err error, targets []int32) bool {
	var exitErr *exec.ExitError
	if ctx.Err() != nil || len(targets) == 0 || !errors.As(err, &exitErr) {
		return false
	}
	status, ok := exitErr.Sys().(syscall.WaitStatus)
	if !ok || !status.Signaled() || status.Signal() != syscall.SIGTERM {
		return false
	}
	for _, pid := range targets {
		if _, err := procfs.Inspect(pid); !errors.Is(err, procfs.ErrExited) {
			return false
		}
	}
	return true
}

// watchTargetsExit 在录制期间按 targetExitCheckInterval 检查目标是否已全部退出。返回的函数结束
// 检查并给出第一次看到全部退出的时刻，到结束时还没看到的取结束检查的时刻。perf 在最后一个目标
// 退出后还要等 sideband 线程最多 1 秒的 poll 超时才退出，录制耗时不能代表退出时刻。已确认退出的
// 目标不再检查，平时每次只读排在最前、还活着的那个目标。
func watchTargetsExit(targets []int32) (stop func() time.Time) {
	done := make(chan struct{})
	finished := make(chan struct{})
	var exitedAt time.Time
	go func() {
		defer close(finished)
		ticker := time.NewTicker(targetExitCheckInterval)
		defer ticker.Stop()
		remaining := targets
		for len(remaining) > 0 {
			select {
			case <-done:
				return
			case <-ticker.C:
				for len(remaining) > 0 {
					if _, err := procfs.Inspect(remaining[0]); !errors.Is(err, procfs.ErrExited) {
						break
					}
					remaining = remaining[1:]
				}
				if len(remaining) == 0 {
					exitedAt = time.Now()
				}
			}
		}
	}()
	return func() time.Time {
		close(done)
		<-finished
		if exitedAt.IsZero() {
			return time.Now()
		}
		return exitedAt
	}
}

const (
	// maxRecordRetries 是目标在 perf 启动期间退出时最多重试几次。
	maxRecordRetries = 3
	// maxListedPIDs 是错误信息里逐个列出的 PID 数，其余只给个数。
	maxListedPIDs = 5
)

var errTargetsKeptExiting = errors.New("target processes kept exiting while perf was starting")

// failedForExitedTargets 判断 perf 没能启动是不是因为目标退出，与 perf 本身能不能用无关。
func failedForExitedTargets(err error) bool {
	return errors.Is(err, executor.ErrNoTargetProcess) || errors.Is(err, errTargetsKeptExiting)
}

// recordStartupLimit 之后才失败的 perf record 已经在采样，不是启动问题，不重试；测试里调小。
var recordStartupLimit = 10 * time.Second

// recordLiveTargets 对仍然存活的目标启动 perf record，返回实际交给它的目标。perf 启动时要逐个读取线程、打开事件、整理
// 进程信息，期间只要有一个目标退出就可能整个失败，而会回收 worker 的服务随时有进程退出，所以启动前先剔除已退出的
// 目标，因此失败时剔除后重试。开始采样之后退出的目标不影响 perf。
func recordLiveTargets(
	ctx context.Context, conf perfConfig, targets []int32, record func(pids []int32) (string, error),
) ([]int32, string, error) {
	if conf.SystemWide {
		stderr, err := record(nil)
		return nil, stderr, err
	}
	live, err := liveTargets(targets)
	if err != nil {
		return nil, "", err
	}
	for retries := 0; ; retries++ {
		started := time.Now()
		stderr, recordErr := record(live)
		if recordErr == nil || ctx.Err() != nil || time.Since(started) > recordStartupLimit || targetsExitedEarly(ctx, recordErr, live) {
			return live, stderr, recordErr
		}
		remaining, err := liveTargets(live)
		if err != nil {
			return nil, "", err
		}
		if len(remaining) == len(live) {
			return live, stderr, recordErr
		}
		if retries == maxRecordRetries {
			exited := slices.DeleteFunc(slices.Clone(targets), func(pid int32) bool { return slices.Contains(remaining, pid) })
			return live, stderr, fmt.Errorf("%w (%s), gave up after %d retries: %w",
				errTargetsKeptExiting, listPIDs(exited), maxRecordRetries, recordErr)
		}
		live = remaining
	}
}

// liveTargets 返回 pids 里仍然可采集的进程，一个都没有时返回错误。
func liveTargets(pids []int32) ([]int32, error) {
	live := make([]int32, 0, len(pids))
	var lastErr error
	for _, pid := range pids {
		if err := checkTargetProcess(pid); err != nil {
			lastErr = err
			continue
		}
		live = append(live, pid)
	}
	if len(live) == 0 {
		return nil, executor.MarkError(executor.ErrNoTargetProcess, fmt.Errorf("no target process is available: %w", lastErr))
	}
	return live, nil
}

func listPIDs(pids []int32) string {
	listed := "pid " + strings.ReplaceAll(joinPIDs(pids[:min(len(pids), maxListedPIDs)]), ",", ", ")
	if more := len(pids) - maxListedPIDs; more > 0 {
		listed += fmt.Sprintf(" and %d more", more)
	}
	return listed
}

func checkTargetProcess(pid int32) error {
	procDir := filepath.Join("/proc", strconv.FormatInt(int64(pid), 10))
	if _, err := os.Stat(procDir); err != nil {
		return fmt.Errorf("target pid %d is unavailable: %w", pid, err)
	}
	// 僵尸进程的 /proc 目录还在，perf 已经打不开它。
	if _, err := procfs.Inspect(pid); errors.Is(err, procfs.ErrExited) {
		return fmt.Errorf("target pid %d is unavailable: %w", pid, err)
	}
	maps, err := os.Open(filepath.Join(procDir, "maps"))
	if err != nil {
		return fmt.Errorf("read target pid %d maps: %w", pid, err)
	}
	_ = maps.Close()
	return nil
}

// 两条 record 命令都带 -N：perf 默认会把命中的 DSO 存进运行用户的 build-id 缓存
// （root 即 ~/.debug），那份数据不在运行目录里，既不受磁盘配额约束也不会被清理。
func buildProbeArgs(conf perfConfig, pids []int32, outputPath string) []string {
	args := []string{
		"record",
		"-N",
		"-e", conf.Event,
		"-g",
		"--call-graph", conf.CallGraph,
		"-o", outputPath,
	}
	args = appendTargetArgs(args, conf, pids)
	return append(args, "--", "sleep", "0.05")
}

func buildRecordArgs(conf perfConfig, pids []int32, outputPath string) []string {
	args := []string{
		"record",
		"-N",
		"-e", conf.Event,
		"-g",
		"--call-graph", conf.CallGraph,
		"-F", strconv.Itoa(conf.FrequencyHz),
		"-o", outputPath,
	}
	args = appendTargetArgs(args, conf, pids)
	return append(args, "--", "sleep", strconv.Itoa(conf.DurationSec))
}

// appendTargetArgs 用一次 perf record 覆盖全部目标进程，产出单个合并产物。
func appendTargetArgs(args []string, conf perfConfig, pids []int32) []string {
	if conf.SystemWide {
		return append(args, "-a")
	}
	return append(args, "-p", joinPIDs(pids))
}

func joinPIDs(pids []int32) string {
	values := make([]string, 0, len(pids))
	for _, pid := range pids {
		values = append(values, strconv.FormatInt(int64(pid), 10))
	}
	return strings.Join(values, ",")
}

func kernelRelease() (string, error) {
	var info unix.Utsname
	if err := unix.Uname(&info); err != nil {
		return "", err
	}
	value := make([]byte, 0, len(info.Release))
	for _, char := range info.Release {
		if char == 0 {
			break
		}
		value = append(value, byte(char))
	}
	return string(value), nil
}

func readProcessSecurityStatus(result *executor.PerfPreflight) {
	raw, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return
	}
	for _, line := range strings.Split(string(raw), "\n") {
		key, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		value = strings.TrimSpace(value)
		switch key {
		case "CapEff":
			result.CapabilityEffective = value
			capabilities, parseErr := strconv.ParseUint(value, 16, 64)
			if parseErr == nil {
				result.CapSysPtrace = hasCapability(capabilities, 19)
				result.CapSysAdmin = hasCapability(capabilities, 21)
				result.CapPerfmon = hasCapability(capabilities, 38)
			}
		case "Seccomp":
			result.SeccompMode, _ = strconv.Atoi(value)
		}
	}
}

func hasCapability(capabilities uint64, capability uint) bool {
	return capabilities&(uint64(1)<<capability) != 0
}

func runScriptCommand(
	ctx context.Context,
	path string,
	args []string,
	consume func(io.Reader) (profileStats, error),
) (profileStats, string, error) {
	stderr := &executor.LimitedBuffer{Limit: executor.MaxCommandStderr}
	cmd := exec.Command(path, args...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return profileStats{}, stderr.String(), err
	}
	cmd.Stderr = stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return profileStats{}, stderr.String(), err
	}
	executor.LeaveResourceLimit(ctx, cmd.Process.Pid)
	executor.PreferChildOOMKill(ctx, cmd.Process.Pid)

	stopWatch := make(chan struct{})
	watchExited := make(chan struct{})
	go func() {
		defer close(watchExited)
		select {
		case <-ctx.Done():
			_ = executor.SignalProcessGroup(cmd.Process.Pid, syscall.SIGINT)
			timer := time.NewTimer(executor.ProcessInterruptGrace)
			defer timer.Stop()
			select {
			case <-stopWatch:
			case <-timer.C:
				_ = executor.SignalProcessGroup(cmd.Process.Pid, syscall.SIGKILL)
			}
		case <-stopWatch:
		}
	}()

	stats, parseErr := consume(stdout)
	if parseErr != nil && ctx.Err() == nil {
		_ = executor.SignalProcessGroup(cmd.Process.Pid, syscall.SIGKILL)
	}
	// 先停掉 watcher 再回收子进程，避免 cmd.Wait() 释放 PID 后 watcher 向复用 PID 发信号。
	close(stopWatch)
	<-watchExited

	waitDone := make(chan error, 1)
	go func() {
		waitDone <- cmd.Wait()
	}()
	var waitErr error
	select {
	case waitErr = <-waitDone:
	case <-ctx.Done():
		_ = executor.StopProcessGroup(cmd.Process.Pid, waitDone, executor.ProcessInterruptGrace)
		waitErr = executor.ContextCause(ctx)
	}

	if ctx.Err() != nil {
		return stats, stderr.String(), executor.ContextCause(ctx)
	}
	if parseErr != nil {
		return stats, stderr.String(), parseErr
	}
	return stats, stderr.String(), waitErr
}
