// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License");

package python

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	pprofprofile "github.com/google/pprof/profile"
	"golang.org/x/sys/unix"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/configs"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/tasks/active_profile/executor"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/tasks/active_profile/executor/internal/executortest"
)

// workload 的主线程一直在跑 Python 代码，另有一个 time.sleep 的空闲线程。第一个参数是运行秒数，
// 缺省一直运行。
const workload = `
import sys, threading, time

def hot():
    s = 0
    for i in range(200000):
        s += i
    return s

def sleeper():
    while True:
        time.sleep(1)

threading.Thread(target=sleeper, daemon=True).start()
end = time.time() + float(sys.argv[1]) if len(sys.argv) > 1 else None
while end is None or time.time() < end:
    hot()
`

func requirePython(t *testing.T) string {
	t.Helper()
	executortest.RequireRoot(t)
	path, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("needs python3")
	}
	return path
}

func startWorkload(t *testing.T, args ...string) int32 {
	t.Helper()
	python := requirePython(t)
	cmd := executortest.StartProcess(t, nil, python, append([]string{"-c", workload}, args...)...)
	return int32(cmd.Process.Pid)
}

func newRunFixture(t *testing.T, collectionType string, durationSec int, pids ...int32) (*configs.ActiveProfileTaskConfig, executor.Request) {
	t.Helper()
	conf := executortest.NewTaskConfig(t, pids...)
	conf.CollectionMethod = configs.ActiveProfileMethodPython
	conf.CollectionType = collectionType
	conf.CollectorConfig.DurationSec = durationSec
	if err := conf.Clean(); err != nil {
		t.Fatal(err)
	}
	runDir := filepath.Join(conf.OutputDir, "runs", "test")
	if err := os.MkdirAll(runDir, 0o750); err != nil {
		t.Fatal(err)
	}
	processes := make([]executor.PythonProcess, 0, len(pids))
	for _, pid := range pids {
		processes = append(processes, executor.PythonProcess{PID: pid, Comm: "python3"})
	}
	return conf, executor.Request{ScheduledAt: time.Now(), RunDir: runDir, IP: "10.0.0.1", PythonProcesses: processes}
}

func profileFunctions(t *testing.T, path string) map[string]int64 {
	t.Helper()
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	profile, err := pprofprofile.Parse(file)
	if err != nil {
		t.Fatal(err)
	}
	functions := make(map[string]int64)
	for _, sample := range profile.Sample {
		for _, location := range sample.Location {
			functions[location.Line[0].Function.Name] += sample.Value[0]
		}
	}
	return functions
}

// python_cpu 只采持有 GIL 的线程：time.sleep 的线程不出现。
func TestRunPythonCPUOnlyCountsTheGILHolder(t *testing.T) {
	pid := startWorkload(t)
	conf, req := newRunFixture(t, configs.ActiveProfileTypePythonCPU, 2, pid)
	result, err := RunPython(context.Background(), conf, req)
	if err != nil {
		t.Fatalf("RunPython() error = %v, message = %s", err, result.Message)
	}
	if !result.Success || result.SampleCount == 0 || result.PeriodType != "cpu" || len(result.CollectedPIDs) != 1 {
		t.Fatalf("result = %+v", result)
	}
	functions := profileFunctions(t, result.ProfilePath)
	if functions["hot"] == 0 || functions["sleeper"] != 0 {
		t.Fatalf("functions = %v, want hot and no sleeper", functions)
	}
	if _, err := os.Stat(filepath.Join(req.RunDir, "py-spy-"+strconv.Itoa(int(pid))+".txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the raw output must be removed after conversion: %v", err)
	}
}

// python_wall 采全部线程，空闲线程也出现。
func TestRunPythonWallIncludesIdleThreads(t *testing.T) {
	pid := startWorkload(t)
	conf, req := newRunFixture(t, configs.ActiveProfileTypePythonWall, 2, pid)
	result, err := RunPython(context.Background(), conf, req)
	if err != nil {
		t.Fatalf("RunPython() error = %v", err)
	}
	functions := profileFunctions(t, result.ProfilePath)
	if result.PeriodType != "wall" || functions["hot"] == 0 || functions["sleeper"] == 0 {
		t.Fatalf("period type = %s, functions = %v", result.PeriodType, functions)
	}
}

// 目标在采样窗口内退出：保留退出前的样本，成功终态带提醒。
func TestRunPythonTargetExitsDuringWindow(t *testing.T) {
	pid := startWorkload(t, "1")
	conf, req := newRunFixture(t, configs.ActiveProfileTypePythonCPU, 5, pid)
	started := time.Now()
	result, err := RunPython(context.Background(), conf, req)
	if err != nil {
		t.Fatalf("RunPython() error = %v", err)
	}
	if elapsed := time.Since(started); elapsed > 4*time.Second {
		t.Fatalf("RunPython() took %s, it must end soon after the target exits", elapsed)
	}
	if !result.Success || result.SampleCount == 0 ||
		!strings.Contains(result.Notice, "exited during the 5s sampling window") {
		t.Fatalf("result = %+v", result)
	}
}

// gilBlocker 通过 ctypes.PyDLL 调 usleep：PyDLL 调用期间不释放 GIL，线程持锁睡眠、几乎不占 CPU。
const gilBlocker = `
import ctypes
libc = ctypes.PyDLL(None)
def hold_gil_and_sleep():
    while True:
        libc.usleep(100000)
hold_gil_and_sleep()
`

// 持锁阻塞的栈会被 python_cpu 当成 CPU 样本，与目标实际用掉的 CPU 对比后提醒。
func TestRunPythonFlagsGILHeldWithoutCPU(t *testing.T) {
	python := requirePython(t)
	cmd := executortest.StartProcess(t, nil, python, "-c", gilBlocker)
	pid := int32(cmd.Process.Pid)
	conf, req := newRunFixture(t, configs.ActiveProfileTypePythonCPU, 3, pid)
	result, err := RunPython(context.Background(), conf, req)
	if errors.Is(err, executor.ErrEmptyProfile) {
		t.Skip("py-spy treats the blocked GIL holder as idle with this Python")
	}
	if err != nil {
		t.Fatalf("RunPython() error = %v, message = %s", err, result.Message)
	}
	for _, want := range []string{
		"part of these GIL samples is not CPU time",
		fmt.Sprintf("pid %d (python3) ", pid),
	} {
		if !strings.Contains(result.Notice, want) {
			t.Errorf("notice %q lacks %q", result.Notice, want)
		}
	}
	if functions := profileFunctions(t, result.ProfilePath); functions["hold_gil_and_sleep"] == 0 {
		t.Fatalf("functions = %v, want the blocked frame", functions)
	}
}

// 进程在采集开始前就没了：按采集开始前已退出失败。
func TestRunPythonTargetGoneBeforeStart(t *testing.T) {
	pid := startWorkload(t)
	conf, req := newRunFixture(t, configs.ActiveProfileTypePythonCPU, 1, pid)
	req.PythonProcesses[0].PID = 1 << 22 // 不存在的 PID
	_, err := RunPython(context.Background(), conf, req)
	if !errors.Is(err, executor.ErrNoTargetProcess) {
		t.Fatalf("RunPython() error = %v, want ErrNoTargetProcess", err)
	}
}

// 取消时回收 py-spy，不上报半成品。
func TestRunPythonCancel(t *testing.T) {
	pid := startWorkload(t)
	conf, req := newRunFixture(t, configs.ActiveProfileTypePythonCPU, 30, pid)
	ctx, cancel := context.WithCancelCause(context.Background())
	cause := errors.New("cancelled by test")
	time.AfterFunc(time.Second, func() { cancel(cause) })
	started := time.Now()
	result, err := RunPython(ctx, conf, req)
	if !errors.Is(err, cause) || result.ProfilePath != "" {
		t.Fatalf("RunPython() = %+v, %v; want the cancellation cause and no profile", result, err)
	}
	if elapsed := time.Since(started); elapsed > 5*time.Second {
		t.Fatalf("cancellation took %s", elapsed)
	}
}

// shell 包装与 sleep 不是 Python，被剔除；Python 进程保留。
func TestResolveTargetsDropsNonPython(t *testing.T) {
	pythonPID := startWorkload(t)
	sleeper := executortest.StartProcess(t, nil, "sleep", "30")
	outputDir := t.TempDir()
	targets, err := ResolveTargets(context.Background(), outputDir, executor.ResourceGuardPolicy{}, []executor.PythonProcess{
		{PID: pythonPID, Comm: "python3"},
		{PID: int32(sleeper.Process.Pid), Comm: "sleep"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(targets) != 1 || targets[0].PID != pythonPID {
		t.Fatalf("targets = %+v, want only the python process", targets)
	}
}

func stubProbe(t *testing.T, probe func(ctx context.Context, spy string, pid int32) bool) *int {
	t.Helper()
	calls := 0
	original := probeNotPython
	probeNotPython = func(ctx context.Context, spy string, pid int32) bool {
		calls++
		return probe(ctx, spy, pid)
	}
	t.Cleanup(func() { probeNotPython = original })
	return &calls
}

// 被取消后不再拉起任何探测：已取消时直接返回，探测途中被取消时不再探测下一个。
func TestResolveTargetsStopsAfterCancel(t *testing.T) {
	executortest.RequireRoot(t)
	first := executortest.StartProcess(t, nil, "sleep", "30")
	second := executortest.StartProcess(t, nil, "sleep", "30")
	candidates := []executor.PythonProcess{
		{PID: int32(first.Process.Pid), Comm: "sleep"},
		{PID: int32(second.Process.Pid), Comm: "sleep"},
	}
	cause := errors.New("cancelled by test")

	calls := stubProbe(t, func(context.Context, string, int32) bool { return true })
	ctx, cancel := context.WithCancelCause(context.Background())
	cancel(cause)
	if _, err := ResolveTargets(ctx, t.TempDir(), executor.ResourceGuardPolicy{}, candidates); !errors.Is(err, cause) || *calls != 0 {
		t.Fatalf("ResolveTargets() error = %v after %d probes, want the cause and no probe", err, *calls)
	}

	ctx, cancel = context.WithCancelCause(context.Background())
	calls = stubProbe(t, func(context.Context, string, int32) bool {
		cancel(cause)
		return true
	})
	if _, err := ResolveTargets(ctx, t.TempDir(), executor.ResourceGuardPolicy{}, candidates); !errors.Is(err, cause) || *calls != 1 {
		t.Fatalf("ResolveTargets() error = %v after %d probes, want the cause after the first probe", err, *calls)
	}
}

// 探测预算用完后剩下的进程不再探测、直接算目标，不挤占采集的预算。
func TestResolveTargetsKeepsUnprobedAfterBudget(t *testing.T) {
	executortest.RequireRoot(t)
	original := probeBudget
	probeBudget = 50 * time.Millisecond
	t.Cleanup(func() { probeBudget = original })
	first := executortest.StartProcess(t, nil, "sleep", "30")
	second := executortest.StartProcess(t, nil, "sleep", "30")
	calls := stubProbe(t, func(context.Context, string, int32) bool {
		time.Sleep(100 * time.Millisecond)
		return true
	})
	targets, err := ResolveTargets(context.Background(), t.TempDir(), executor.ResourceGuardPolicy{}, []executor.PythonProcess{
		{PID: int32(first.Process.Pid), Comm: "sleep"},
		{PID: int32(second.Process.Pid), Comm: "sleep"},
	})
	if err != nil || *calls != 1 || len(targets) != 1 || targets[0].PID != int32(second.Process.Pid) {
		t.Fatalf("ResolveTargets() = %+v, %v after %d probes; want only the unprobed process kept", targets, err, *calls)
	}
}

// 选中时记下进程身份，启动 py-spy 前据此复核。
func TestResolveTargetsRecordsIdentity(t *testing.T) {
	pid := startWorkload(t)
	targets, err := ResolveTargets(context.Background(), t.TempDir(), executor.ResourceGuardPolicy{}, []executor.PythonProcess{{PID: pid, Comm: "python3"}})
	if err != nil || len(targets) != 1 || targets[0].Starttime == "" {
		t.Fatalf("ResolveTargets() = %+v, %v; want the target with its starttime", targets, err)
	}
}

// 已取消时不启动 py-spy。
func TestRecordTargetDoesNotStartAfterCancel(t *testing.T) {
	pid := startWorkload(t)
	conf, req := newRunFixture(t, configs.ActiveProfileTypePythonCPU, 1, pid)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	outcome := recordTarget(ctx, conf, req.RunDir, "/nonexistent/py-spy", req.PythonProcesses[0], outputLimit{bytes: maxRawFileBytes})
	if outcome.state != stateCancelled || outcome.elapsed != 0 {
		t.Fatalf("outcome = %+v, want cancelled before py-spy starts", outcome)
	}
}

// 选中之后 PID 被复用：按采集开始前已退出处理，不启动 py-spy、不把新进程的栈归到原目标。
func TestRecordTargetRejectsAReusedPID(t *testing.T) {
	pid := startWorkload(t)
	conf, req := newRunFixture(t, configs.ActiveProfileTypePythonCPU, 1, pid)
	process := req.PythonProcesses[0]
	process.Starttime = "1"
	outcome := recordTarget(context.Background(), conf, req.RunDir, "/nonexistent/py-spy", process, outputLimit{bytes: maxRawFileBytes})
	if outcome.state != stateExitedBeforeStart || outcome.elapsed != 0 {
		t.Fatalf("outcome = %+v, want exited before start without running py-spy", outcome)
	}
}

// py-spy 在结束时一次性写出 raw，资源保护的定时巡检可能错过；写出之后同步检查配额，超额以
// disk_limit 收敛、不输出产物。巡检间隔设成 1 小时，只有同步检查能发现。
func TestRunPythonChecksDiskQuotaAfterRawIsWritten(t *testing.T) {
	pid := startWorkload(t)
	probe := &executortest.FakeResourceProbe{MemoryAvailable: 64 << 30}
	original := executor.DefaultResourceGuard
	executor.DefaultResourceGuard = executor.NewResourceGuardWithProbe(probe, time.Hour)
	t.Cleanup(func() {
		executor.DefaultResourceGuard.Close()
		executor.DefaultResourceGuard = original
	})
	conf, req := newRunFixture(t, configs.ActiveProfileTypePythonCPU, 1, pid)
	conf.ResourceGuardConfig = configs.ActiveProfileResourceGuardConfig{
		AutoStopOnResourcePressure: true, MaxDiskUsage: 1, MinMemLevel: 1,
	}
	time.AfterFunc(300*time.Millisecond, func() { probe.Set(64<<30, 2<<20) })
	result, err := RunPython(context.Background(), conf, req)
	if !errors.Is(err, executor.ErrDiskLimit) || result.Success || result.ProfilePath != "" {
		t.Fatalf("RunPython() = %+v, %v; want disk_limit without a profile", result, err)
	}
}

// dirUsageProbe 按运行目录的实际占用回答磁盘用量，内存始终充足。
type dirUsageProbe struct{}

func (dirUsageProbe) MemoryAvailableBytes() (uint64, error) { return 64 << 30, nil }

func (dirUsageProbe) MemoryLimitBytes() uint64 { return 0 }

func (dirUsageProbe) DirectoryUsageBytes(path string) (uint64, error) {
	var total uint64
	err := filepath.WalkDir(path, func(_ string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		info, err := entry.Info()
		if err == nil {
			total += uint64(info.Size())
		}
		return err
	})
	return total, err
}

// raw 在配额以内、转换出的 pprof 超额：写出 pprof 之后同步复查，以 disk_limit 收敛、不留产物。
// 巡检间隔设成 1 小时，只有同步复查能发现。
func TestConvertChecksDiskQuotaAfterProfileIsWritten(t *testing.T) {
	original := executor.DefaultResourceGuard
	executor.DefaultResourceGuard = executor.NewResourceGuardWithProbe(dirUsageProbe{}, time.Hour)
	t.Cleanup(func() {
		executor.DefaultResourceGuard.Close()
		executor.DefaultResourceGuard = original
	})
	conf, req := newRunFixture(t, configs.ActiveProfileTypePythonCPU, 1, int32(os.Getpid()))
	conf.ResourceGuardConfig = configs.ActiveProfileResourceGuardConfig{AutoStopOnResourcePressure: true, MaxDiskUsage: 1}

	// 每行一个不同的函数，raw 约 0.5 MiB，转换出的 pprof 每个样本都带标签，远超 1 MiB。
	var raw strings.Builder
	for i := 0; raw.Len() < 500<<10; i++ {
		fmt.Fprintf(&raw, "f%d (/a.py:%d) 1\n", i, i)
	}
	output := filepath.Join(req.RunDir, "py-spy-1.txt")
	if err := os.WriteFile(output, []byte(raw.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	unregister, err := executor.DefaultResourceGuard.Register(req.RunDir, time.Now(),
		executor.ResourceGuardPolicyFromConfig(conf, req.RunDir), cancel)
	if err != nil {
		t.Fatal(err)
	}
	defer unregister()
	if err := executor.DefaultResourceGuard.CheckDiskQuota(req.RunDir, 0); err != nil {
		t.Fatalf("the raw output alone must fit the quota: %v", err)
	}

	result := &executor.Result{}
	outcomes := []targetOutcome{{process: executor.PythonProcess{PID: 1, Comm: "python3"}, state: stateRecorded, output: output}}
	err = convert(ctx, conf, req, outcomes, time.Now(), result)
	if !errors.Is(err, executor.ErrDiskLimit) || result.ProfilePath != "" {
		t.Fatalf("convert() = %v, profile %q; want disk_limit without a profile", err, result.ProfilePath)
	}
	if _, err := os.Stat(filepath.Join(req.RunDir, "profile.pprof")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the oversized profile must be removed: %v", err)
	}
	if !errors.Is(context.Cause(ctx), executor.ErrDiskLimit) {
		t.Fatalf("the run must be cancelled by the resource guard, cause = %v", context.Cause(ctx))
	}
}

// useResourceGuard 把资源保护换成给定探针、巡检间隔 1 小时，测试结束后还原。
func useResourceGuard(t *testing.T, probe executor.ResourceProbe) {
	t.Helper()
	original := executor.DefaultResourceGuard
	executor.DefaultResourceGuard = executor.NewResourceGuardWithProbe(probe, time.Hour)
	t.Cleanup(func() {
		executor.DefaultResourceGuard.Close()
		executor.DefaultResourceGuard = original
	})
}

// 探测之前先过内存准入：可用内存不够时以 memory_limit 失败，不释放 py-spy、不拉起探测。已知是
// Python 的目标不用探测，也就不需要准入。
func TestResolveTargetsChecksMemoryBeforeProbing(t *testing.T) {
	executortest.RequireRoot(t)
	useResourceGuard(t, &executortest.FakeResourceProbe{MemoryAvailable: 1 << 20})
	sleeper := executortest.StartProcess(t, nil, "sleep", "30")
	calls := stubProbe(t, func(context.Context, string, int32) bool { return true })
	outputDir := t.TempDir()
	policy := executor.ResourceGuardPolicy{ProtectBeat: true}

	_, err := ResolveTargets(context.Background(), outputDir, policy,
		[]executor.PythonProcess{{PID: int32(sleeper.Process.Pid), Comm: "sleep"}})
	if !errors.Is(err, executor.ErrMemoryLimit) || *calls != 0 {
		t.Fatalf("ResolveTargets() error = %v after %d probes, want memory_limit before probing", err, *calls)
	}
	if _, err := os.Stat(filepath.Join(outputDir, "tools")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("py-spy must not be released before admission: %v", err)
	}

	pid := startWorkload(t)
	targets, err := ResolveTargets(context.Background(), outputDir, policy, []executor.PythonProcess{{PID: pid, Comm: "python3"}})
	if err != nil || len(targets) != 1 {
		t.Fatalf("ResolveTargets() = %+v, %v; a known Python process needs no probe and no admission", targets, err)
	}
}

// 执行先过资源保护的准入，再准备 py-spy：内存不够时以 memory_limit 失败，工具目录里什么也不写。
func TestRunPythonChecksMemoryBeforeReleasingPySpy(t *testing.T) {
	pid := startWorkload(t)
	useResourceGuard(t, &executortest.FakeResourceProbe{MemoryAvailable: 1 << 20})
	conf, req := newRunFixture(t, configs.ActiveProfileTypePythonCPU, 1, pid)
	conf.ResourceGuardConfig = configs.ActiveProfileResourceGuardConfig{AutoStopOnResourcePressure: true}

	result, err := RunPython(context.Background(), conf, req)
	if !errors.Is(err, executor.ErrMemoryLimit) || result.Success || result.ProfilePath != "" {
		t.Fatalf("RunPython() = %+v, %v; want memory_limit without a profile", result, err)
	}
	if _, err := os.Stat(filepath.Join(conf.OutputDir, "tools")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("py-spy must not be released before admission: %v", err)
	}
}

// 写 raw 时触达 RLIMIT_FSIZE：内核拦下超出的部分，写了一半的文件删掉。单文件上限只算这个进程
// 失败；按配额均分的上限让整次执行以 disk_limit 收敛。
func TestRecordTargetStopsAtTheOutputLimit(t *testing.T) {
	pid := startWorkload(t)
	spy, err := ensurePySpy(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	useResourceGuard(t, dirUsageProbe{})
	conf, req := newRunFixture(t, configs.ActiveProfileTypePythonCPU, 1, pid)
	conf.ResourceGuardConfig = configs.ActiveProfileResourceGuardConfig{AutoStopOnResourcePressure: true, MaxDiskUsage: 1}
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	unregister, err := executor.DefaultResourceGuard.Register(req.RunDir, time.Now(),
		executor.ResourceGuardPolicyFromConfig(conf, req.RunDir), cancel)
	if err != nil {
		t.Fatal(err)
	}
	defer unregister()

	outcome := recordTarget(ctx, conf, req.RunDir, spy, req.PythonProcesses[0], outputLimit{bytes: 16, required: true})
	if outcome.state != stateAttachFailed || !strings.Contains(outcome.reason, "per-process limit") || ctx.Err() != nil {
		t.Fatalf("outcome = %+v, ctx = %v; want only this process failed at the file size limit", outcome, ctx.Err())
	}
	if _, err := os.Stat(outcome.output); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the truncated raw output must be removed: %v", err)
	}

	outcome = recordTarget(ctx, conf, req.RunDir, spy, req.PythonProcesses[0], outputLimit{bytes: 16, quota: true, required: true})
	if outcome.state != stateCancelled || !errors.Is(context.Cause(ctx), executor.ErrDiskLimit) {
		t.Fatalf("outcome = %+v, cause = %v; want the run stopped by the disk quota", outcome, context.Cause(ctx))
	}
	if _, err := os.Stat(outcome.output); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the truncated raw output must be removed: %v", err)
	}
}

// 有磁盘配额时，每个 py-spy 的写入上限是剩余配额，不按目标数均分，且不超过单文件上限。上限只在资源保护
// 开启时有，并且必须装上。
func TestRawOutputLimitFollowsTheRemainingQuota(t *testing.T) {
	useResourceGuard(t, &executortest.FakeResourceProbe{MemoryAvailable: 1 << 40, DiskUsage: 1 << 20})
	conf := configs.NewActiveProfileTaskConfig()
	conf.ResourceGuardConfig.AutoStopOnResourcePressure = false
	req := executor.Request{RunDir: t.TempDir(), PythonProcesses: make([]executor.PythonProcess, 4)}
	if got := rawOutputLimit(conf, req); got != (outputLimit{bytes: unix.RLIM_INFINITY}) {
		t.Fatalf("rawOutputLimit() with the guard off = %+v, want no limit", got)
	}

	register := func(runDir string, quota uint64) {
		t.Helper()
		unregister, err := executor.DefaultResourceGuard.Register(runDir, time.Now(),
			executor.ResourceGuardPolicy{RunDir: runDir, MaxDiskUsageBytes: quota}, func(error) {})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(unregister)
	}
	conf.ResourceGuardConfig.AutoStopOnResourcePressure = true
	register(req.RunDir, 9<<20)
	if got := rawOutputLimit(conf, req); got != (outputLimit{bytes: 8 << 20, quota: true, required: true}) {
		t.Fatalf("rawOutputLimit() = %+v, want the 8 MB left of the quota for every target", got)
	}

	large := executor.Request{RunDir: t.TempDir(), PythonProcesses: req.PythonProcesses}
	register(large.RunDir, 64<<30)
	if got := rawOutputLimit(conf, large); got != (outputLimit{bytes: maxRawFileBytes, required: true}) {
		t.Fatalf("rawOutputLimit() with a large quota = %+v, want the per-file cap", got)
	}
}

// 上限只往低调：服务继承下来的硬上限更低时沿用它，core 硬上限是 0 时保持 0，都不需要
// CAP_SYS_RESOURCE，也不报错。
func TestLowerLimitKeepsAStricterInheritedLimit(t *testing.T) {
	executortest.RequireRoot(t)
	sleeper := executortest.StartProcess(t, nil, "sleep", "30")
	pid := sleeper.Process.Pid
	for resource, value := range map[int]uint64{unix.RLIMIT_FSIZE: 1000, unix.RLIMIT_CORE: 0} {
		if err := unix.Prlimit(pid, resource, &unix.Rlimit{Cur: value, Max: value}, nil); err != nil {
			t.Fatal(err)
		}
	}
	if applied, err := lowerLimit(pid, unix.RLIMIT_FSIZE, 4096); err != nil || applied != 1000 {
		t.Fatalf("lowerLimit(RLIMIT_FSIZE) = %d, %v; want the inherited 1000", applied, err)
	}
	if applied, err := lowerLimit(pid, unix.RLIMIT_CORE, 1); err != nil || applied != 0 {
		t.Fatalf("lowerLimit(RLIMIT_CORE) = %d, %v; want the inherited 0", applied, err)
	}
	if applied, err := limitOutput(pid, 4096); err != nil || applied != 1000 {
		t.Fatalf("limitOutput() = %d, %v; want the inherited file size limit", applied, err)
	}
}

// 写入上限装不上时停掉 py-spy，按设置失败上报，不报成磁盘超额；资源保护关着时不设上限，照常采集。
func TestRecordTargetStopsWhenTheOutputLimitCannotBeApplied(t *testing.T) {
	pid := startWorkload(t)
	spy, err := ensurePySpy(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	original := setOutputLimit
	setOutputLimit = func(int, uint64) (uint64, error) { return 0, errors.New("operation not permitted") }
	t.Cleanup(func() { setOutputLimit = original })
	conf, req := newRunFixture(t, configs.ActiveProfileTypePythonCPU, 2, pid)

	outcome := recordTarget(context.Background(), conf, req.RunDir, spy, req.PythonProcesses[0],
		outputLimit{bytes: maxRawFileBytes, required: true})
	if outcome.state != stateAttachFailed || !strings.Contains(outcome.reason, "could not be applied") ||
		strings.Contains(outcome.reason, "disk") || outcome.elapsed > time.Second {
		t.Fatalf("outcome = %+v; want py-spy stopped at once with the setup failure", outcome)
	}
	if _, err := os.Stat(outcome.output); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a stopped py-spy must leave no raw output: %v", err)
	}

	outcome = recordTarget(context.Background(), conf, req.RunDir, spy, req.PythonProcesses[0], rawOutputLimit(conf, req))
	if outcome.state != stateRecorded {
		t.Fatalf("outcome = %+v; without resource protection the run goes on", outcome)
	}
}

func TestCheckOutputLimitsTheFileOnlyWithTheGuardOn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "py-spy.txt")
	for _, protected := range []bool{false, true} {
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Truncate(path, maxRawFileBytes+1); err != nil {
			t.Fatal(err)
		}
		outcome := targetOutcome{state: stateRecorded, output: path}
		checkOutput(&outcome, filepath.Dir(path), outputLimit{bytes: maxRawFileBytes, required: protected})
		if (outcome.state == stateAttachFailed) != protected {
			t.Errorf("checkOutput() of an oversized file with the guard on=%t: %+v", protected, outcome)
		}
	}
}

// python_cpu 每个目标只要 4 MB 启动余量，预派生几十个进程的服务在默认配额下也采得到；python_wall 仍按 16 MB。
func TestStartHeadroomDependsOnTheCollectionType(t *testing.T) {
	// 低水位 64 MB、固定余量 32 MB，20 个目标各要 4 MB 时合计 176 MB，各要 16 MB 时合计 416 MB。
	useResourceGuard(t, &executortest.FakeResourceProbe{MemoryAvailable: 200 << 20})
	pids := make([]int32, 20)
	for i := range pids {
		// 超出 pid_max，采集开始前就按已退出处理。
		pids[i] = 1<<23 + int32(i)
	}
	for collectionType, admitted := range map[string]bool{
		configs.ActiveProfileTypePythonCPU:  true,
		configs.ActiveProfileTypePythonWall: false,
	} {
		conf, req := newRunFixture(t, collectionType, 1, pids...)
		conf.ResourceGuardConfig = configs.ActiveProfileResourceGuardConfig{AutoStopOnResourcePressure: true}
		_, err := RunPython(context.Background(), conf, req)
		if errors.Is(err, executor.ErrMemoryLimit) == admitted {
			t.Errorf("RunPython(%s) with 20 targets and 200 MB = %v, want admitted=%t", collectionType, err, admitted)
		}
	}
}
