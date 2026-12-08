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
	targets, err := ResolveTargets(context.Background(), outputDir, []executor.PythonProcess{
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
	if _, err := ResolveTargets(ctx, t.TempDir(), candidates); !errors.Is(err, cause) || *calls != 0 {
		t.Fatalf("ResolveTargets() error = %v after %d probes, want the cause and no probe", err, *calls)
	}

	ctx, cancel = context.WithCancelCause(context.Background())
	calls = stubProbe(t, func(context.Context, string, int32) bool {
		cancel(cause)
		return true
	})
	if _, err := ResolveTargets(ctx, t.TempDir(), candidates); !errors.Is(err, cause) || *calls != 1 {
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
	targets, err := ResolveTargets(context.Background(), t.TempDir(), []executor.PythonProcess{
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
	targets, err := ResolveTargets(context.Background(), t.TempDir(), []executor.PythonProcess{{PID: pid, Comm: "python3"}})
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
	outcome := recordTarget(ctx, conf, req.RunDir, "/nonexistent/py-spy", req.PythonProcesses[0])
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
	outcome := recordTarget(context.Background(), conf, req.RunDir, "/nonexistent/py-spy", process)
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
