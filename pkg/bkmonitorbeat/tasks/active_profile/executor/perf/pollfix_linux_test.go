// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License");

//go:build linux

package perf

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/tasks/active_profile/executor"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/tasks/active_profile/executor/internal/executortest"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/tasks/active_profile/executor/procfs"
)

func TestPreloadPollFixWritesTheEmbeddedLibrary(t *testing.T) {
	requirePollFix(t)
	t.Setenv("LD_PRELOAD", "")
	dir := t.TempDir()
	path := filepath.Join(dir, pollFixLibraryName)

	env, remove := preloadPollFix(dir)
	if len(env) != 1 || env[0] != "LD_PRELOAD="+path {
		t.Fatalf("env = %q, want LD_PRELOAD=%s", env, path)
	}
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(content, pollFixLibrary) {
		t.Fatal("the preloaded library must be the embedded one")
	}
	remove()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("the library must be removed after recording: %v", err)
	}
}

// Beat 环境里已有的 LD_PRELOAD 原本就会被 perf 继承，追加垫片时不能覆盖它们。
func TestPreloadPollFixKeepsTheInheritedPreloads(t *testing.T) {
	requirePollFix(t)
	t.Setenv("LD_PRELOAD", "/opt/agent/libhook.so")
	dir := t.TempDir()
	env, remove := preloadPollFix(dir)
	defer remove()
	want := "LD_PRELOAD=" + filepath.Join(dir, pollFixLibraryName) + ":/opt/agent/libhook.so"
	if len(env) != 1 || env[0] != want {
		t.Fatalf("env = %q, want %q", env, want)
	}
}

// 垫片写不进去时不预加载，perf 照常录制。
func TestPreloadPollFixSkipsWhenTheLibraryCannotBeWritten(t *testing.T) {
	requirePollFix(t)
	env, remove := preloadPollFix(filepath.Join(t.TempDir(), "missing"))
	remove()
	if env != nil {
		t.Fatalf("env = %q, want no preload", env)
	}
}

// 探测与采样的 perf record 都预加载垫片，且垫片确实被加载进了进程；perf version 与 perf
// script 不带。录制一结束垫片即被删除，不留在运行目录里。
func TestExecutePerfPreloadsPollFixForProbeAndRecording(t *testing.T) {
	requirePollFix(t)
	t.Setenv("LD_PRELOAD", "")
	invocations := filepath.Join(t.TempDir(), "invocations")
	conf := validPerfConfig()
	conf.PIDs = []int32{int32(os.Getpid())}
	conf.PerfPath = writePreloadLoggingFakePerf(t, invocations)
	conf.OutputDir = t.TempDir()
	library := filepath.Join(conf.OutputDir, pollFixLibraryName)

	result, err := executePerf(context.Background(), conf)
	if err != nil {
		t.Fatalf("executePerf() error = %v result=%+v", err, result)
	}
	if !result.Preflight.PollFix {
		t.Fatal("the probe passed with the poll fix, the recording must use it")
	}
	var probed, recorded bool
	for _, call := range readFakePerfInvocations(t, invocations) {
		if call.subcommand != "record" {
			if call.preload != "-" {
				t.Fatalf("invocation %+v must not preload the poll fix", call)
			}
			continue
		}
		if call.preload != library || call.mapped == "0" {
			t.Fatalf("record %+v must preload and map %s", call, library)
		}
		if call.last == "0.05" {
			probed = true
		} else {
			recorded = true
		}
	}
	if !probed || !recorded {
		t.Fatalf("probe logged = %t, recording logged = %t", probed, recorded)
	}
	if _, err := os.Stat(library); !os.IsNotExist(err) {
		t.Fatalf("the poll fix must not stay in the run directory: %v", err)
	}
}

// 带垫片的探测不通过（如 musl 的 perf 找不到 __poll）时去掉垫片再探测，通过则本次录制按原样
// 执行，与没有垫片时完全一致，不会因为垫片让 perf 采集失败。
func TestExecutePerfRecordsWithoutPollFixWhenTheProbeRejectsIt(t *testing.T) {
	requirePollFix(t)
	t.Setenv("LD_PRELOAD", "")
	t.Setenv("FAKE_PERF_REJECT_PRELOAD", "1")
	invocations := filepath.Join(t.TempDir(), "invocations")
	conf := validPerfConfig()
	conf.PIDs = []int32{int32(os.Getpid())}
	conf.PerfPath = writePreloadLoggingFakePerf(t, invocations)
	conf.OutputDir = t.TempDir()
	library := filepath.Join(conf.OutputDir, pollFixLibraryName)

	result, err := executePerf(context.Background(), conf)
	if err != nil {
		t.Fatalf("executePerf() error = %v result=%+v", err, result)
	}
	if result.Preflight.PollFix || !result.Success {
		t.Fatalf("preflight = %+v, success = %t: the recording must fall back to plain perf",
			result.Preflight, result.Success)
	}
	var records []fakePerfInvocation
	for _, call := range readFakePerfInvocations(t, invocations) {
		if call.subcommand == "record" {
			records = append(records, call)
		}
	}
	// 带垫片的探测、不带垫片的探测、不带垫片的录制，依次各一次。
	if len(records) != 3 ||
		records[0].last != "0.05" || records[0].preload != library ||
		records[1].last != "0.05" || records[1].preload != "-" ||
		records[2].last == "0.05" || records[2].preload != "-" {
		t.Fatalf("record invocations = %+v", records)
	}
	if _, err := os.Stat(library); !os.IsNotExist(err) {
		t.Fatalf("the poll fix must not stay in the run directory: %v", err)
	}
}

// 去掉垫片后探测仍然失败时，按原来的 perf_unavailable 失败，错误里是不带垫片那次的输出。
func TestExecutePerfReportsTheProbeErrorWithoutPollFix(t *testing.T) {
	requirePollFix(t)
	t.Setenv("LD_PRELOAD", "")
	t.Setenv("FAKE_PERF_REJECT_RECORD", "1")
	conf := validPerfConfig()
	conf.PIDs = []int32{int32(os.Getpid())}
	conf.PerfPath = writePreloadLoggingFakePerf(t, filepath.Join(t.TempDir(), "invocations"))
	conf.OutputDir = t.TempDir()

	_, err := executePerf(context.Background(), conf)
	if !errors.Is(err, executor.ErrPerfUnavailable) || !strings.Contains(err.Error(), "preload=-") {
		t.Fatalf("executePerf() error = %v, want perf_unavailable from the probe without the poll fix", err)
	}
}

var perfWakeupsPattern = regexp.MustCompile(`Woken up (\d+) times`)

// TestPerfRecordWithPollFixStaysIdleAfterATargetExits 用本机 perf 复现上游的空转：两个目标里的
// 一个在采样窗口中途退出，另一个继续运行。没有修复的 perf 会两个线程各占满一个核空转到窗口
// 结束，主循环被唤醒数十万次；预加载垫片后只被唤醒少数几次，CPU 也不随窗口剩余时长增长。
func TestPerfRecordWithPollFixStaysIdleAfterATargetExits(t *testing.T) {
	executortest.RequireRoot(t)
	requirePollFix(t)
	perfPath, err := exec.LookPath("perf")
	if err != nil {
		t.Skip("perf is not available")
	}
	dir := t.TempDir()
	conf := validPerfConfig()
	conf.DurationSec = 3
	busy := executortest.StartProcess(t, nil, "sh", "-c", "while :; do :; done")
	if output, err := exec.Command(perfPath,
		buildProbeArgs(conf, []int32{int32(busy.Process.Pid)}, filepath.Join(dir, "probe.data"))...,
	).CombinedOutput(); err != nil {
		t.Skipf("perf cannot record here: %v: %s", err, output)
	}
	perfData := filepath.Join(dir, "perf.data")
	exiting := executortest.StartProcess(t, nil, "sh", "-c",
		fmt.Sprintf("while [ ! -e %q ]; do sleep 0.01; done; sleep 0.5", perfData))

	env, remove := preloadPollFix(dir)
	defer remove()
	record := exec.Command(perfPath,
		buildRecordArgs(conf, []int32{int32(busy.Process.Pid), int32(exiting.Process.Pid)}, perfData)...)
	record.Env = append(os.Environ(), env...)
	var stderr bytes.Buffer
	record.Stderr = &stderr
	if err := record.Run(); err != nil {
		t.Fatalf("perf record with the poll fix failed: %v: %s", err, stderr.String())
	}
	if _, err := procfs.Inspect(int32(exiting.Process.Pid)); !errors.Is(err, procfs.ErrExited) {
		t.Fatalf("the exiting target is still running after recording: %v", err)
	}
	match := perfWakeupsPattern.FindStringSubmatch(stderr.String())
	if match == nil {
		t.Fatalf("perf record did not report its wakeups: %q", stderr.String())
	}
	wakeups, err := strconv.Atoi(match[1])
	if err != nil {
		t.Fatal(err)
	}
	usage := record.ProcessState.SysUsage().(*syscall.Rusage)
	used := time.Duration(usage.Utime.Nano() + usage.Stime.Nano())
	t.Logf("perf record woke up %d times and used %s of CPU", wakeups, used)
	if wakeups > 1000 || used > time.Second {
		t.Fatalf("perf record kept spinning after a target exited: woke up %d times, used %s of CPU", wakeups, used)
	}
}

func requirePollFix(t *testing.T) {
	t.Helper()
	if len(pollFixLibrary) == 0 {
		t.Skip("no poll fix is embedded for this architecture")
	}
}

type fakePerfInvocation struct {
	subcommand, last, preload, mapped string
}

// readFakePerfInvocations 读出假 perf 记下的调用：子命令、最后一个参数、LD_PRELOAD、垫片在
// maps 里出现的次数。
func readFakePerfInvocations(t *testing.T, path string) []fakePerfInvocation {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var calls []fakePerfInvocation
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 4 {
			t.Fatalf("unexpected invocation %q", line)
		}
		calls = append(calls, fakePerfInvocation{fields[0], fields[1], fields[2], fields[3]})
	}
	return calls
}

// writePreloadLoggingFakePerf 记录每次调用的子命令、最后一个参数、LD_PRELOAD，以及垫片是否
// 出现在 shell 自己的 maps 里。FAKE_PERF_REJECT_PRELOAD 模拟加载不了垫片的 perf：带
// LD_PRELOAD 的 record 直接失败；FAKE_PERF_REJECT_RECORD 让所有 record 都失败。
func writePreloadLoggingFakePerf(t *testing.T, invocations string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "perf")
	script := fmt.Sprintf(`#!/bin/sh
set -eu
for last in "$@"; do :; done
mapped=$(grep -c %q /proc/$$/maps || true)
echo "$1 $last ${LD_PRELOAD:--} $mapped" >>%q
if [ "$1" = record ]; then
  if [ -n "${FAKE_PERF_REJECT_PRELOAD:-}" ] && [ -n "${LD_PRELOAD:-}" ]; then
    echo "Error relocating ${LD_PRELOAD}: __poll: symbol not found" >&2
    exit 127
  fi
  if [ -n "${FAKE_PERF_REJECT_RECORD:-}" ]; then
    echo "event not supported preload=${LD_PRELOAD:--}" >&2
    exit 1
  fi
fi
case "$1" in
  version)
    echo "perf version fake"
    ;;
  record)
    shift
    output=""
    while [ "$#" -gt 0 ]; do
      if [ "$1" = "-o" ]; then output="$2"; fi
      shift
    done
    printf 'fake perf data' >"$output"
    ;;
  script)
    cat <<'EOF'
perf-busy %d 1.000: 10101010 cpu-clock:
                  40040f busy3+0xf (/tmp/perf-busy+0x40f)

EOF
    ;;
esac
`, pollFixLibraryName, invocations, os.Getpid())
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}
