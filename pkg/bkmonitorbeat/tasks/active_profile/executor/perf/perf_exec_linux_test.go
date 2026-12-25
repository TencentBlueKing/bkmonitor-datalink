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
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/tasks/active_profile/executor"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/tasks/active_profile/executor/internal/executortest"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/tasks/active_profile/executor/procfs"
)

func TestRunPerfCPUExecutesPerfDirectly(t *testing.T) {
	conf := executortest.NewTaskConfig(t, int32(os.Getpid()))
	conf.PerfPath = writeFakePerf(t)
	runDir := filepath.Join(conf.OutputDir, "run")

	result, err := RunCPU(context.Background(), conf, executor.Request{
		ScheduledAt: time.UnixMilli(conf.Schedule.ExecuteAt),
		PIDs:        []int32{int32(os.Getpid())},
		RunDir:      runDir,
	})
	if err != nil {
		t.Fatalf("RunCPU() error = %v result=%+v", err, result)
	}
	path := result.ProfilePath
	if path == "" || result.SampleCount != 1 || !result.Success {
		t.Fatalf("unexpected path=%q result=%+v", path, result)
	}
	// perf 的产物由 perf 自己写盘，必须落在调用方给的运行目录里，不进内存。
	if filepath.Dir(path) != runDir {
		t.Fatalf("profile %q was not written inside the caller run directory %q", path, runDir)
	}
	if result.ProfileData != nil {
		t.Error("perf profiles must stay on disk, not be buffered in memory")
	}
	if len(result.CollectedPIDs) != 1 || result.CollectedPIDs[0] != int32(os.Getpid()) {
		t.Fatalf("collected pids = %v", result.CollectedPIDs)
	}
}

func TestExecutePerfStreamsScriptAndCleansPerfData(t *testing.T) {
	conf := validPerfConfig()
	conf.PIDs = []int32{int32(os.Getpid())}
	conf.PerfPath = writeFakePerf(t)
	conf.OutputDir = t.TempDir()

	result, err := executePerf(context.Background(), conf)
	if err != nil {
		t.Fatalf("executePerf() error = %v result=%+v", err, result)
	}
	if !result.Success || result.SampleCount != 1 {
		t.Fatalf("unexpected result: %+v", result)
	}
	if result.PerfDataBytes <= 0 || result.ProfileBytes <= 0 {
		t.Fatalf("artifact sizes should be recorded: %+v", result)
	}
	if result.PerfDataPath != "" {
		t.Fatalf("perf.data should be removed by default: %+v", result)
	}
	if _, err := os.Stat(result.ProfilePath); err != nil {
		t.Fatalf("profile missing: %v", err)
	}
	// 运行目录由调用方负责清理，采集器只保留最终产物。
	entries, err := os.ReadDir(conf.OutputDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "profile.pprof" {
		t.Fatalf("unexpected run directory entries: %v", entries)
	}
}

func TestExecutePerfKeepsArtifactsForDebugging(t *testing.T) {
	conf := validPerfConfig()
	conf.PIDs = []int32{int32(os.Getpid())}
	conf.PerfPath = writeFakePerf(t)
	conf.OutputDir = t.TempDir()
	conf.KeepArtifacts = true

	result, err := executePerf(context.Background(), conf)
	if err != nil {
		t.Fatalf("executePerf() error = %v result=%+v", err, result)
	}
	for path, wantSize := range map[string]int64{
		result.PerfDataPath: result.PerfDataBytes,
		result.ProfilePath:  result.ProfileBytes,
	} {
		info, statErr := os.Stat(path)
		if statErr != nil {
			t.Fatalf("kept artifact %q missing: %v", path, statErr)
		}
		if info.Size() != wantSize || wantSize <= 0 {
			t.Fatalf("artifact %q size=%d, recorded=%d", path, info.Size(), wantSize)
		}
	}
}

func TestTargetsExitedEarly(t *testing.T) {
	terminated := exec.Command("sh", "-c", "kill -TERM $$").Run()
	failed := exec.Command("sh", "-c", "exit 1").Run()
	exited := exec.Command("true")
	if err := exited.Run(); err != nil {
		t.Fatal(err)
	}
	gone := []int32{int32(exited.Process.Pid)}
	alive := []int32{int32(os.Getpid())}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()

	for _, test := range []struct {
		name    string
		ctx     context.Context
		err     error
		targets []int32
		want    bool
	}{
		{name: "all targets exited and perf ended by SIGTERM", ctx: context.Background(), err: terminated, targets: gone, want: true},
		{name: "a target is still alive", ctx: context.Background(), err: terminated, targets: alive},
		{name: "perf failed on its own", ctx: context.Background(), err: failed, targets: gone},
		{name: "the execution was cancelled", ctx: cancelled, err: terminated, targets: gone},
		{name: "system wide recording has no targets", ctx: context.Background(), err: terminated},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := targetsExitedEarly(test.ctx, test.err, test.targets); got != test.want {
				t.Fatalf("targetsExitedEarly() = %t, want %t", got, test.want)
			}
		})
	}
}

// 退出时刻取最后一个目标退出后的那次检查，而不是结束检查的时刻；目标退出的先后与列表顺序无关。
func TestWatchTargetsExitReportsWhenTheLastTargetExited(t *testing.T) {
	original := targetExitCheckInterval
	targetExitCheckInterval = 10 * time.Millisecond
	t.Cleanup(func() { targetExitCheckInterval = original })

	started := time.Now()
	first := exec.Command("sleep", "0.2")
	last := exec.Command("sleep", "0.4")
	for _, cmd := range []*exec.Cmd{first, last} {
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
	}
	stop := watchTargetsExit([]int32{int32(last.Process.Pid), int32(first.Process.Pid)})
	_ = first.Wait()
	_ = last.Wait()
	exited := time.Now()
	time.Sleep(500 * time.Millisecond)

	got := stop()
	if got.Before(started.Add(400*time.Millisecond)) || got.After(exited.Add(250*time.Millisecond)) {
		t.Fatalf("exit observed %s after start, the last target exited %s after start",
			got.Sub(started), exited.Sub(started))
	}
}

// 目标一直存活或没有目标时，取结束检查的时刻。
func TestWatchTargetsExitFallsBackToTheStopTime(t *testing.T) {
	for name, targets := range map[string][]int32{
		"target still alive": {int32(os.Getpid())},
		"no targets":         nil,
	} {
		t.Run(name, func(t *testing.T) {
			stop := watchTargetsExit(targets)
			stopping := time.Now()
			if got := stop(); got.Before(stopping) {
				t.Fatalf("stop() = %s, want the stop time %s", got, stopping)
			}
		})
	}
}

// TestPerfCommandsCoverAllTargetPIDs 覆盖多进程采集：一次 perf record 用逗号分隔
// 的 PID 列表覆盖全部目标，产出单个合并产物。
func TestPerfCommandsCoverAllTargetPIDs(t *testing.T) {
	conf := validPerfConfig()
	conf.PIDs = []int32{2341, 2342, 812}

	for _, args := range [][]string{
		buildRecordArgs(conf, conf.PIDs, "/tmp/perf.data"),
		buildProbeArgs(conf, conf.PIDs, "/tmp/preflight.data"),
	} {
		assertArgumentPair(t, args, "-p", "2341,2342,812")
		if contains(args, "-a") {
			t.Fatalf("pid scoped profiling must not request system wide: %v", args)
		}
	}
}

func TestPerfCommandsUseSystemWideOnlyForLocalDebugging(t *testing.T) {
	conf := validPerfConfig()
	conf.SystemWide = true
	conf.PIDs = nil
	args := buildRecordArgs(conf, nil, "/tmp/perf.data")
	if !contains(args, "-a") {
		t.Fatalf("system wide profiling must pass -a: %v", args)
	}
	if contains(args, "-p") {
		t.Fatalf("system wide profiling must not pass -p: %v", args)
	}
}

// build-id 缓存在运行目录之外，不受磁盘配额约束也不会被清理，两条 record 都不能写它。
func TestPerfRecordSkipsBuildIDCache(t *testing.T) {
	conf := validPerfConfig()
	for _, args := range [][]string{
		buildRecordArgs(conf, conf.PIDs, "/tmp/perf.data"),
		buildProbeArgs(conf, conf.PIDs, "/tmp/preflight.data"),
	} {
		if !contains(args, "-N") {
			t.Fatalf("perf record must not update the build-id cache: %v", args)
		}
	}
}

func TestPerfCommandsUseConfiguredStackUnwind(t *testing.T) {
	conf := validPerfConfig()
	conf.CallGraph = callGraphDWARF

	assertArgumentPair(t, buildProbeArgs(conf, conf.PIDs, "/tmp/preflight.data"), "--call-graph", "dwarf")
	assertArgumentPair(t, buildRecordArgs(conf, conf.PIDs, "/tmp/perf.data"), "--call-graph", "dwarf")
}

// TestPreflightDropsUnavailablePIDs 覆盖"解析之后进程退出"的预期结果：只要还有一个
// 目标可用就继续采集，收敛后的目标进入 CollectedPIDs。
// victimProcess 是一个可以随时杀掉的目标；杀掉之后不回收，和业务父进程还没 wait 的 worker 一样是僵尸进程。
func victimProcess(t *testing.T) (pid int32, kill func()) {
	t.Helper()
	pid = int32(executortest.StartProcess(t, nil, "sleep", "60").Process.Pid)
	return pid, func() {
		_ = syscall.Kill(int(pid), syscall.SIGKILL)
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
			if _, err := procfs.Inspect(pid); errors.Is(err, procfs.ErrExited) {
				return
			}
		}
		t.Errorf("pid %d is still alive after SIGKILL", pid)
	}
}

// perf 启动期间有目标退出时整个启动失败：剔除后重试，最多 3 次，仍失败时写明退出了哪些进程。其他失败不重试。
func TestRecordLiveTargets(t *testing.T) {
	self := int32(os.Getpid())
	failure := errors.New("exit status 129")
	run := func(t *testing.T, victims int, record func(call int, kill []func()) error) ([]int32, []int32, int, error) {
		t.Helper()
		targets, kill := []int32{self}, make([]func(), victims)
		for i := range kill {
			var pid int32
			pid, kill[i] = victimProcess(t)
			targets = append(targets, pid)
		}
		calls := 0
		live, _, err := recordLiveTargets(context.Background(), validPerfConfig(), targets, func([]int32) (string, error) {
			calls++
			return "", record(calls, kill)
		})
		return targets, live, calls, err
	}

	t.Run("retries without the exited targets", func(t *testing.T) {
		_, live, calls, err := run(t, 3, func(call int, kill []func()) error {
			if call <= len(kill) {
				kill[call-1]()
				return failure
			}
			return nil
		})
		if err != nil || calls != 4 || !slices.Equal(live, []int32{self}) {
			t.Fatalf("live = %v after %d calls, %v, want only the surviving target", live, calls, err)
		}
	})
	t.Run("gives up and names the exited targets", func(t *testing.T) {
		targets, _, calls, err := run(t, 7, func(call int, kill []func()) error {
			kill[2*(call-1)%7]()
			kill[(2*(call-1)+1)%7]()
			return failure
		})
		want := fmt.Sprintf("(pid %d, %d, %d, %d, %d and 2 more), gave up after 3 retries", targets[1], targets[2], targets[3], targets[4], targets[5])
		if calls != 4 || !errors.Is(err, failure) || !strings.Contains(err.Error(), want) {
			t.Fatalf("error after %d calls = %v, want %q", calls, err, want)
		}
	})
	t.Run("does not retry other failures", func(t *testing.T) {
		if _, _, calls, err := run(t, 1, func(int, []func()) error { return failure }); calls != 1 || !errors.Is(err, failure) {
			t.Fatalf("error after %d calls = %v, want the original failure at once", calls, err)
		}
	})
	t.Run("does not retry once sampling has started", func(t *testing.T) {
		original := recordStartupLimit
		recordStartupLimit = 0
		t.Cleanup(func() { recordStartupLimit = original })
		_, _, calls, err := run(t, 1, func(_ int, kill []func()) error { kill[0](); return failure })
		if calls != 1 || !errors.Is(err, failure) {
			t.Fatalf("error after %d calls = %v, want the original failure at once", calls, err)
		}
	})
	t.Run("fails when no target is left", func(t *testing.T) {
		pid, kill := victimProcess(t)
		_, _, err := recordLiveTargets(context.Background(), validPerfConfig(), []int32{pid}, func([]int32) (string, error) {
			kill()
			return "", failure
		})
		if !errors.Is(err, executor.ErrNoTargetProcess) {
			t.Fatalf("error = %v, want ErrNoTargetProcess", err)
		}
	})
}

// 探测与录制各遇到一个目标在 perf 启动时退出：照常产出，终态按实际交给 perf 的目标计算。
func TestExecutePerfSurvivesTargetsExitingDuringStartup(t *testing.T) {
	first, _ := victimProcess(t)
	second, _ := victimProcess(t)
	self := int32(os.Getpid())
	fake := writeFakePerf(t)
	perfPath := filepath.Join(t.TempDir(), "perf")
	script := fmt.Sprintf(`#!/bin/sh
case "$*" in
  record*sleep\ 0.05) victim=%d ;;
  record*) victim=%d ;;
  *) exec %q "$@" ;;
esac
case ",$(echo "$*" | sed -n 's/.* -p \([0-9,]*\) .*/\1/p')," in
  *,$victim,*) kill -9 $victim; sleep 0.1; echo "No such process" >&2; exit 129 ;;
esac
exec %q "$@"
`, first, second, fake, fake)
	if err := os.WriteFile(perfPath, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	conf := validPerfConfig()
	conf.PerfPath = perfPath
	conf.OutputDir = t.TempDir()
	conf.PIDs = []int32{self, first, second}
	conf.InlineSymbolization = inlineSymbolizationOff
	result, err := executePerf(context.Background(), conf)
	if err != nil || !result.Success || !slices.Equal(result.CollectedPIDs, []int32{self}) {
		t.Fatalf("executePerf() = %+v, %v, want a profile of the surviving target", result, err)
	}
}

func TestPreflightDropsUnavailablePIDs(t *testing.T) {
	conf := validPerfConfig()
	conf.PIDs = []int32{int32(os.Getpid()), 1 << 30}
	conf.PerfPath = writeFakePerf(t)
	conf.OutputDir = t.TempDir()

	result, err := executePerf(context.Background(), conf)
	if err != nil {
		t.Fatalf("executePerf() error = %v result=%+v", err, result)
	}
	if len(result.CollectedPIDs) != 1 || result.CollectedPIDs[0] != int32(os.Getpid()) {
		t.Fatalf("collected pids = %v", result.CollectedPIDs)
	}
}

func TestPreflightFailsWhenNoTargetIsAvailable(t *testing.T) {
	conf := validPerfConfig()
	conf.PIDs = []int32{1 << 30}
	conf.PerfPath = writeFakePerf(t)
	conf.OutputDir = t.TempDir()

	result, err := executePerf(context.Background(), conf)
	if err == nil {
		t.Fatalf("expected preflight failure, result = %+v", result)
	}
	if !strings.Contains(result.Message, "no target process is available") {
		t.Fatalf("unexpected message: %q", result.Message)
	}
}

func TestExecutePerfResourceGuardRejectsBeforePerf(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "perf-started")
	perfPath := filepath.Join(t.TempDir(), "perf")
	if err := os.WriteFile(perfPath, []byte(fmt.Sprintf("#!/bin/sh\ntouch %q\n", marker)), 0o700); err != nil {
		t.Fatal(err)
	}
	probe := &executortest.FakeResourceProbe{MemoryAvailable: 512}
	guard := executor.NewResourceGuardWithProbe(probe, time.Hour)
	defer guard.Close()
	conf := validPerfConfig()
	conf.PIDs = []int32{int32(os.Getpid())}
	conf.PerfPath = perfPath
	conf.OutputDir = t.TempDir()
	conf.ResourceGuard = guard
	conf.ResourceGuardPolicy = executor.ResourceGuardPolicy{
		RunDir:             conf.OutputDir,
		MinFreeMemoryBytes: 512,
		MaxDiskUsageBytes:  1024,
	}

	result, err := executePerf(context.Background(), conf)
	if !errors.Is(err, executor.ErrMemoryLimit) {
		t.Fatalf("executePerf() error=%v result=%+v", err, result)
	}
	if _, statErr := os.Stat(marker); !os.IsNotExist(statErr) {
		t.Fatalf("perf should not start after admission rejection: %v", statErr)
	}
}

func TestExecutePerfResourceGuardStopsRunningPerf(t *testing.T) {
	started := filepath.Join(t.TempDir(), "record-started")
	perfPath := writeBlockingFakePerf(t, started)
	probe := &executortest.FakeResourceProbe{MemoryAvailable: 4096}
	guard := executor.NewResourceGuardWithProbe(probe, 10*time.Millisecond)
	defer guard.Close()
	conf := validPerfConfig()
	conf.PIDs = []int32{int32(os.Getpid())}
	conf.PerfPath = perfPath
	conf.OutputDir = t.TempDir()
	conf.ResourceGuard = guard
	conf.ResourceGuardPolicy = executor.ResourceGuardPolicy{
		RunDir:             conf.OutputDir,
		MinFreeMemoryBytes: 1024,
	}

	type response struct {
		result executor.Result
		err    error
	}
	done := make(chan response, 1)
	go func() {
		result, err := executePerf(context.Background(), conf)
		done <- response{result: result, err: err}
	}()
	waitForFile(t, started)
	probe.Set(512, 0)
	select {
	case response := <-done:
		if !errors.Is(response.err, executor.ErrMemoryLimit) {
			t.Fatalf("executePerf() error=%v result=%+v", response.err, response.result)
		}
		if response.result.Success {
			t.Fatalf("guarded run must not report success: %+v", response.result)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("resource guard did not stop perf")
	}
}

func TestExecutePerfStopsPerfScriptOnConversionLimit(t *testing.T) {
	conf := validPerfConfig()
	conf.PIDs = []int32{int32(os.Getpid())}
	conf.PerfPath = writeBlockingScriptFakePerf(t)
	conf.OutputDir = t.TempDir()
	conf.ProfileBuildLimits = executor.ProfileBuildLimits{MaxUniqueSamples: 1}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	result, err := executePerf(ctx, conf)
	if err == nil || !executor.IsProfileConversionLimitError(err) {
		t.Fatalf("executePerf() error=%v result=%+v", err, result)
	}
	if _, statErr := os.Stat(result.ProfilePath); !os.IsNotExist(statErr) {
		t.Fatalf("conversion limit left a partial pprof: %v", statErr)
	}
}

// TestPreflightSelectsDSOFFWhenSupported 覆盖 perf >= 6.4：首选字段集被接受。
func TestPreflightSelectsDSOFFWhenSupported(t *testing.T) {
	conf := validPerfConfig()
	conf.PIDs = []int32{int32(os.Getpid())}
	conf.PerfPath = writeFakePerf(t)
	conf.OutputDir = t.TempDir()

	result, err := executePerf(context.Background(), conf)
	if err != nil {
		t.Fatalf("executePerf() error = %v result=%+v", err, result)
	}
	if !strings.Contains(result.Preflight.ScriptFields, "dsoff") ||
		result.Preflight.OffsetMode != executor.OffsetModeDSOFF {
		t.Fatalf("unexpected field probe result: %+v", result.Preflight)
	}
}

// TestPreflightFallsBackWhenDSOFFRejected 覆盖 perf < 6.4：首选字段集被拒后降级到
// legacy 字段集，并且照样完成采集与符号化——低版本不是降级方案，偏移信息一直都在。
func TestPreflightFallsBackWhenDSOFFRejected(t *testing.T) {
	conf := validPerfConfig()
	conf.PIDs = []int32{int32(os.Getpid())}
	conf.PerfPath = writeLegacyFakePerf(t)
	conf.OutputDir = t.TempDir()

	result, err := executePerf(context.Background(), conf)
	if err != nil {
		t.Fatalf("executePerf() error = %v result=%+v", err, result)
	}
	if strings.Contains(result.Preflight.ScriptFields, "dsoff") {
		t.Fatalf("legacy perf must not keep the dsoff field: %q", result.Preflight.ScriptFields)
	}
	if result.Preflight.OffsetMode != executor.OffsetModeLegacyIP {
		t.Fatalf("legacy perf must read the first column as an offset: %+v", result.Preflight)
	}
	if !result.Success || result.SampleCount != 1 {
		t.Fatalf("legacy perf should still produce a profile: %+v", result)
	}
}

// TestPreflightFailsWhenNoFieldSetIsAccepted 覆盖两级都被拒的情况：必须在采样之前
// 就失败，而不是跑完整个采样窗口再报错。
func TestPreflightFailsWhenNoFieldSetIsAccepted(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "record-invoked")
	conf := validPerfConfig()
	conf.PIDs = []int32{int32(os.Getpid())}
	conf.PerfPath = writeScriptRejectingFakePerf(t, marker)
	conf.OutputDir = t.TempDir()

	result, err := executePerf(context.Background(), conf)
	if err == nil {
		t.Fatalf("expected a preflight failure, result = %+v", result)
	}
	if !strings.Contains(result.Message, "no supported perf script field set") {
		t.Fatalf("unexpected message: %q", result.Message)
	}
	// preflight 的 record 探针会跑，但真正的采样不应该开始。
	data, readErr := os.ReadFile(marker)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if strings.Count(string(data), "sample\n") != 0 {
		t.Fatalf("the sampling window must not start: %q", data)
	}
}

// TestPreflightProbesScriptNoInline 覆盖 --no-inline 探测：perf 接受时转换阶段带上它，
// 内联帧只由 Beat 展开；老版本 perf 不认识该选项时不带，照样完成采集。
func TestPreflightProbesScriptNoInline(t *testing.T) {
	for _, test := range []struct {
		name   string
		accept bool
	}{
		{name: "accepted", accept: true},
		{name: "rejected by older perf", accept: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			argsLog := filepath.Join(t.TempDir(), "script-args")
			conf := validPerfConfig()
			conf.PIDs = []int32{int32(os.Getpid())}
			conf.PerfPath = writeInlineProbeFakePerf(t, argsLog, test.accept)
			conf.OutputDir = t.TempDir()

			result, err := executePerf(context.Background(), conf)
			if err != nil {
				t.Fatalf("executePerf() error = %v result=%+v", err, result)
			}
			if result.Preflight.ScriptNoInline != test.accept {
				t.Fatalf("ScriptNoInline = %t, want %t", result.Preflight.ScriptNoInline, test.accept)
			}
			if !result.Success || result.SampleCount != 1 {
				t.Fatalf("unexpected result: %+v", result)
			}
			raw, err := os.ReadFile(argsLog)
			if err != nil {
				t.Fatal(err)
			}
			conversion := ""
			for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
				if !strings.Contains(line, ".perf-preflight-") {
					conversion = line
				}
			}
			if conversion == "" {
				t.Fatalf("no conversion invocation recorded: %q", raw)
			}
			if contains(strings.Fields(conversion), scriptNoInlineFlag) != test.accept {
				t.Fatalf("conversion args %q, want --no-inline=%t", conversion, test.accept)
			}
		})
	}
}

// TestPreflightCommandTimeoutIsPerfUnavailable 覆盖 CPU 配额下 perf 探测过慢：preflight
// 命令超时按 perf 不可用失败，不能带出 DeadlineExceeded 被归为整次执行 timeout。
func TestPreflightCommandTimeoutIsPerfUnavailable(t *testing.T) {
	original := preflightCommandTimeout
	preflightCommandTimeout = 200 * time.Millisecond
	t.Cleanup(func() { preflightCommandTimeout = original })

	conf := validPerfConfig()
	conf.PIDs = []int32{int32(os.Getpid())}
	conf.PerfPath = writeSlowProbeFakePerf(t)
	conf.OutputDir = t.TempDir()

	_, err := executePerf(context.Background(), conf)
	if !errors.Is(err, executor.ErrPerfUnavailable) || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("executePerf() error = %v, want perf unavailable without deadline exceeded", err)
	}
	if !strings.Contains(err.Error(), "perf event probe failed: timed out after 200ms") {
		t.Fatalf("error does not name the timed out probe: %v", err)
	}
}

// TestPreflightKeepsExecutionDeadline 保证整次执行预算耗尽时仍然报 timeout。
func TestPreflightKeepsExecutionDeadline(t *testing.T) {
	conf := validPerfConfig()
	conf.PIDs = []int32{int32(os.Getpid())}
	conf.PerfPath = writeSlowProbeFakePerf(t)
	conf.OutputDir = t.TempDir()

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	_, err := executePerf(ctx, conf)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("executePerf() error = %v, want the execution deadline", err)
	}
}

func contains(args []string, value string) bool {
	for _, arg := range args {
		if arg == value {
			return true
		}
	}
	return false
}

// writeLegacyFakePerf 模拟 perf < 6.4：script 拒绝含 dsoff 的字段集，输出里也没有
// dsoff，非内核帧的第一列本身就是文件偏移。
func writeLegacyFakePerf(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "perf")
	script := fmt.Sprintf(`#!/bin/sh
set -eu
case "$1" in
  version)
    echo "perf version 4.19.90"
    ;;
  record)
    shift
    output=""
    while [ "$#" -gt 0 ]; do
      if [ "$1" = "-o" ]; then output="$2"; break; fi
      shift
    done
    printf 'fake perf data' >"$output"
    ;;
  script)
    for arg in "$@"; do
      case "$arg" in
        *dsoff*)
          echo "Invalid field requested: dsoff" >&2
          exit 129
          ;;
      esac
    done
    cat <<'EOF'
perf-busy %d 1.000: 10101010 cpu-clock:
                  40040f busy3+0xf (/tmp/perf-busy)

EOF
    ;;
  *)
    exit 2
    ;;
esac
`, os.Getpid())
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

// writeInlineProbeFakePerf 记录每次 perf script 的参数；accept 为 false 时模拟没有
// --no-inline 选项的老版本 perf。
func writeInlineProbeFakePerf(t *testing.T, argsLog string, accept bool) string {
	t.Helper()
	reject := 1
	if accept {
		reject = 0
	}
	path := filepath.Join(t.TempDir(), "perf")
	script := fmt.Sprintf(`#!/bin/sh
set -eu
case "$1" in
  version)
    echo "perf version fake"
    ;;
  record)
    shift
    output=""
    while [ "$#" -gt 0 ]; do
      if [ "$1" = "-o" ]; then output="$2"; break; fi
      shift
    done
    printf 'fake perf data' >"$output"
    ;;
  script)
    echo "$*" >>%q
    for arg in "$@"; do
      if [ "$arg" = "--no-inline" ] && [ %d -eq 1 ]; then
        echo "Error: unknown option no-inline" >&2
        exit 129
      fi
    done
    cat <<'EOF'
perf-busy %d 1.000: 10101010 cpu-clock:
                  40040f busy3+0xf (/tmp/perf-busy+0x40f)

EOF
    ;;
  *)
    exit 2
    ;;
esac
`, argsLog, reject, os.Getpid())
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

// writeScriptRejectingFakePerf 模拟所有候选字段集都不被接受的 perf，并记录 record
// 的调用方式，用于断言真正的采样窗口没有开始。
func writeScriptRejectingFakePerf(t *testing.T, marker string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "perf")
	script := fmt.Sprintf(`#!/bin/sh
set -eu
case "$1" in
  version)
    echo "perf version 3.10.0"
    ;;
  record)
    shift
    output=""
    is_probe=0
    while [ "$#" -gt 0 ]; do
      if [ "$1" = "-o" ]; then output="$2"; fi
      if [ "$1" = "0.05" ]; then is_probe=1; fi
      shift
    done
    if [ "$is_probe" -eq 1 ]; then
      echo "probe" >>%q
    else
      echo "sample" >>%q
    fi
    printf 'fake perf data' >"$output"
    ;;
  script)
    echo "Invalid field requested" >&2
    exit 129
    ;;
  *)
    exit 2
    ;;
esac
`, marker, marker)
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

func writeBlockingFakePerf(t *testing.T, started string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "perf")
	script := fmt.Sprintf(`#!/bin/sh
set -eu
case "$1" in
  version)
    echo "perf version fake"
    ;;
  record)
    shift
    output=""
    is_probe=0
    while [ "$#" -gt 0 ]; do
      if [ "$1" = "-o" ]; then output="$2"; fi
      if [ "$1" = "0.05" ]; then is_probe=1; fi
      shift
    done
    if [ "$is_probe" -eq 1 ]; then
      printf 'probe' >"$output"
      exit 0
    fi
    touch %q
    trap 'exit 130' INT
    while :; do sleep 1; done
    ;;
  script)
    exit 0
    ;;
esac
`, started)
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

func writeBlockingScriptFakePerf(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "perf")
	script := `#!/bin/sh
set -eu
case "$1" in
  version)
    echo "perf version fake"
    ;;
  record)
    shift
    output=""
    while [ "$#" -gt 0 ]; do
      if [ "$1" = "-o" ]; then output="$2"; break; fi
      shift
    done
    printf 'fake perf data' >"$output"
    ;;
  script)
    case "$*" in
      *.perf-preflight-*) exit 0 ;;
    esac
    cat <<'EOF'
cpu 1 1.000: 10 cpu-clock:
  1 first (/tmp/a)

cpu 2 1.100: 10 cpu-clock:
  1 first (/tmp/a)

EOF
    while :; do sleep 1; done
    ;;
esac
`
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

func writeSlowProbeFakePerf(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "perf")
	script := `#!/bin/sh
case "$1" in
  version)
    echo "perf version fake"
    ;;
  record)
    exec sleep 30
    ;;
esac
`
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

func waitForFile(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", path)
}

func assertArgumentPair(t *testing.T, args []string, key, value string) {
	t.Helper()
	for i := 0; i+1 < len(args); i++ {
		if args[i] == key && args[i+1] == value {
			return
		}
	}
	t.Fatalf("arguments %q do not contain %q %q", args, key, value)
}

func writeFakePerf(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "perf")
	script := fmt.Sprintf(`#!/bin/sh
set -eu
case "$1" in
  version)
    echo "perf version fake"
    ;;
  record)
    shift
    output=""
    while [ "$#" -gt 0 ]; do
      if [ "$1" = "-o" ]; then
        output="$2"
        break
      fi
      shift
    done
    printf 'fake perf data' >"$output"
    echo "[ perf record: Captured and wrote data (1 samples) ]" >&2
    ;;
  script)
    cat <<'EOF'
perf-busy %d 1.000: 10101010 cpu-clock:
                  40040f busy3+0xf (/tmp/perf-busy+0x40f)

EOF
    ;;
  *)
    exit 2
    ;;
esac
`, os.Getpid())
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}
