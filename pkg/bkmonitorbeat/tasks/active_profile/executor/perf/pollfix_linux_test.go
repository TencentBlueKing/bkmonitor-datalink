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

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/tasks/active_profile/executor/internal/executortest"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/tasks/active_profile/executor/procfs"
)

func TestPreloadPollFixWritesTheEmbeddedLibrary(t *testing.T) {
	requirePollFix(t)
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

// 垫片写不进去时不预加载，perf 照常录制。
func TestPreloadPollFixSkipsWhenTheLibraryCannotBeWritten(t *testing.T) {
	requirePollFix(t)
	env, remove := preloadPollFix(filepath.Join(t.TempDir(), "missing"))
	remove()
	if env != nil {
		t.Fatalf("env = %q, want no preload", env)
	}
}

// 只有采样的那条 perf record 预加载垫片，且垫片确实被加载进了进程；探测命令与 perf script
// 不带。录制一结束垫片即被删除，不留在运行目录里。
func TestExecutePerfPreloadsPollFixOnlyForRecording(t *testing.T) {
	requirePollFix(t)
	invocations := filepath.Join(t.TempDir(), "invocations")
	conf := validPerfConfig()
	conf.PIDs = []int32{int32(os.Getpid())}
	conf.PerfPath = writePreloadLoggingFakePerf(t, invocations)
	conf.OutputDir = t.TempDir()
	library := filepath.Join(conf.OutputDir, pollFixLibraryName)

	if result, err := executePerf(context.Background(), conf); err != nil {
		t.Fatalf("executePerf() error = %v result=%+v", err, result)
	}
	raw, err := os.ReadFile(invocations)
	if err != nil {
		t.Fatal(err)
	}
	recorded := false
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		// 每行是：子命令、最后一个参数、LD_PRELOAD、垫片在 maps 里出现的次数。
		fields := strings.Fields(line)
		if len(fields) != 4 {
			t.Fatalf("unexpected invocation %q", line)
		}
		if fields[0] != "record" || fields[1] == "0.05" {
			if fields[2] != "-" {
				t.Fatalf("invocation %q must not preload the poll fix", line)
			}
			continue
		}
		recorded = true
		if fields[2] != library || fields[3] == "0" {
			t.Fatalf("recording %q must preload and map %s", line, library)
		}
	}
	if !recorded {
		t.Fatalf("no recording invocation logged: %q", raw)
	}
	if _, err := os.Stat(library); !os.IsNotExist(err) {
		t.Fatalf("the poll fix must not stay in the run directory: %v", err)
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

// writePreloadLoggingFakePerf 记录每次调用的子命令、最后一个参数、LD_PRELOAD，以及垫片是否
// 出现在 shell 自己的 maps 里。
func writePreloadLoggingFakePerf(t *testing.T, invocations string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "perf")
	script := fmt.Sprintf(`#!/bin/sh
set -eu
for last in "$@"; do :; done
mapped=$(grep -c %q /proc/$$/maps || true)
echo "$1 $last ${LD_PRELOAD:--} $mapped" >>%q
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
