// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License");

//go:build linux

package java

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	"golang.org/x/sys/unix"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/configs"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/tasks/active_profile/executor"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/tasks/active_profile/executor/internal/executortest"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/tasks/active_profile/executor/java/asyncprofiler"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/tasks/active_profile/executor/procfs"
)

// quitTrappingShell 是一个捕获 SIGQUIT 的目标，attach 安全检查据此放行。
func quitTrappingShell(t *testing.T, env []string, args ...string) *exec.Cmd {
	t.Helper()
	return executortest.StartProcess(t, env, "sh", append([]string{"-c", "trap : QUIT; while :; do sleep 1; done", "sh"}, args...)...)
}

// loadedAsyncProfilerShell 是一个已经加载了另一份 async-profiler 的目标：内嵌库复制到别的
// 路径，经 LD_PRELOAD 装进捕获 SIGQUIT 的 shell，返回目标与那份库的路径。
func loadedAsyncProfilerShell(t *testing.T) (*exec.Cmd, string) {
	t.Helper()
	bundle, err := asyncprofiler.Load()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), asyncprofiler.LibraryName)
	if err := os.WriteFile(path, bundle.Library, 0o644); err != nil {
		t.Fatal(err)
	}
	return quitTrappingShell(t, []string{"LD_PRELOAD=" + path}), path
}

func TestOtherAsyncProfiler(t *testing.T) {
	own := "/tmp/bkmonitorbeat-asprof-0123456789ab/libasyncProfiler.so"
	for _, test := range []struct {
		name        string
		maps        string
		want        string
		wantInode   uint64
		wantDeleted bool
	}{
		{name: "none loaded", maps: "7f00-7f01 r-xp 00000000 08:01 1 /usr/lib/jvm/lib/server/libjvm.so\n"},
		{name: "own library in a container", maps: "7f00-7f01 r-xp 00000000 08:01 2 " + own + "\n"},
		{name: "own library under a chroot, deleted by tmpwatch", maps: "7f00-7f01 r-xp 00000000 08:01 2 /data/chroot" + own + " (deleted)\n"},
		{
			name:      "a continuous profiling agent",
			maps:      "7f00-7f01 r-xp 00000000 08:01 3 /tmp/pyroscope-1/libasyncProfiler-linux-x64-17b9.so\n",
			want:      "/tmp/pyroscope-1/libasyncProfiler-linux-x64-17b9.so",
			wantInode: 3,
		},
		{
			name:      "an older bkmonitorbeat",
			maps:      "7f00-7f01 r-xp 00000000 08:01 4 /tmp/bkmonitorbeat-asprof-ffffffffffff/libasyncProfiler.so\n",
			want:      "/tmp/bkmonitorbeat-asprof-ffffffffffff/libasyncProfiler.so",
			wantInode: 4,
		},
		{
			name:        "a library replaced on disk",
			maps:        "7f00-7f01 r-xp 00000000 08:01 5 /opt/agent/lib/libasyncProfiler.so (deleted)\n",
			want:        "/opt/agent/lib/libasyncProfiler.so",
			wantInode:   5,
			wantDeleted: true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			path, inode, deleted := otherAsyncProfiler([]byte(test.maps), own)
			if path != test.want || inode != test.wantInode || deleted != test.wantDeleted {
				t.Fatalf("otherAsyncProfiler() = %q, %d, %t, want %q, %d, %t",
					path, inode, deleted, test.want, test.wantInode, test.wantDeleted)
			}
		})
	}
}

func TestBundledLibraryWouldDuplicate(t *testing.T) {
	own := "/tmp/bkmonitorbeat-asprof-0123456789ab/libasyncProfiler.so"
	glibc := "7f00-7f01 r-xp 00000000 08:01 7 /lib/x86_64-linux-gnu/ld-linux-x86-64.so.2\n"
	musl := "7f00-7f01 r-xp 00000000 08:01 7 /lib/ld-musl-x86_64.so.1\n"
	ownLine := "7f00-7f01 r-xp 00000000 08:01 2 " + own
	for _, test := range []struct {
		name string
		maps string
		want bool
	}{
		{name: "glibc recognizes the deleted library by its path", maps: glibc + ownLine + " (deleted)\n"},
		{name: "musl only matches by inode", maps: musl + ownLine + " (deleted)\n", want: true},
		{name: "musl with the library still on disk", maps: musl + ownLine + "\n"},
		{name: "musl without the bundled library", maps: musl},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := bundledLibraryWouldDuplicate([]byte(test.maps), own); got != test.want {
				t.Fatalf("bundledLibraryWouldDuplicate() = %t, want %t", got, test.want)
			}
		})
	}
}

func TestAttachMechanismDisabledPrecedence(t *testing.T) {
	for _, test := range []struct {
		name string
		env  []string
		args []string
		want bool
	}{
		{name: "command line", args: []string{"-XX:+DisableAttachMechanism"}, want: true},
		{name: "command line overrides JAVA_TOOL_OPTIONS", env: []string{"JAVA_TOOL_OPTIONS=-XX:+DisableAttachMechanism"},
			args: []string{"-XX:-DisableAttachMechanism"}},
		{name: "_JAVA_OPTIONS overrides the command line", env: []string{"_JAVA_OPTIONS=-XX:-DisableAttachMechanism"},
			args: []string{"-XX:+DisableAttachMechanism"}},
		{name: "JDK_JAVA_OPTIONS", env: []string{"JDK_JAVA_OPTIONS=-Xmx1g -XX:+DisableAttachMechanism"}, want: true},
		{name: "only whole tokens count", args: []string{"-XX:+DisableAttachMechanismX"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			// 用循环而不是单条命令：sh 是 bash 时 `-c "sleep 30"` 会直接 exec 成 sleep，命令行里
			// 就没有这些参数了。
			cmd := executortest.StartProcess(t, test.env, "sh", append([]string{"-c", "while :; do sleep 1; done", "sh"}, test.args...)...)
			if got := attachMechanismDisabled(int32(cmd.Process.Pid)); got != test.want {
				t.Fatalf("attachMechanismDisabled() = %t, want %t", got, test.want)
			}
		})
	}
}

func TestCheckJavaAttachSafety(t *testing.T) {
	own := "/tmp/bkmonitorbeat-asprof-0123456789ab/libasyncProfiler.so"
	check := func(t *testing.T, cmd *exec.Cmd) (string, error) {
		t.Helper()
		pid := int32(cmd.Process.Pid)
		identity, err := procfs.Inspect(pid)
		if err != nil {
			t.Fatal(err)
		}
		tmp, err := procfs.OpenTmp(pid)
		if err != nil {
			t.Fatal(err)
		}
		defer unix.Close(tmp)
		return checkJavaAttachSafety(pid, identity, tmp, own)
	}

	if _, err := check(t, executortest.StartProcess(t, nil, "sleep", "30")); err == nil || !strings.Contains(err.Error(), "SIGQUIT") {
		t.Fatalf("a process without a SIGQUIT handler or attach socket must be skipped, got %v", err)
	}
	if library, err := check(t, quitTrappingShell(t, nil)); err != nil || library != "" {
		t.Fatalf("a process handling SIGQUIT must pass with the bundled library, got %q, %v", library, err)
	}
	disabled := quitTrappingShell(t, nil, "-XX:+DisableAttachMechanism")
	if _, err := check(t, disabled); err == nil || !strings.Contains(err.Error(), "DisableAttachMechanism") {
		t.Fatalf("a JVM with attach disabled must be skipped, got %v", err)
	}

	// 已加载别的 async-profiler 时交给它；它的库文件被替换后按路径 load 可能装进第二份，只能跳过。
	target, loaded := loadedAsyncProfilerShell(t)
	if library, err := check(t, target); err != nil || library != loaded {
		t.Fatalf("checkJavaAttachSafety() = %q, %v, want the loaded library %s", library, err, loaded)
	}
	content, err := os.ReadFile(loaded)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(loaded+".new", content, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(loaded+".new", loaded); err != nil {
		t.Fatal(err)
	}
	if _, err := check(t, target); err == nil || !strings.Contains(err.Error(), "deleted or replaced") {
		t.Fatalf("a replaced library must not be reused, got %v", err)
	}
}

func testLibraryBundle(content string) asyncprofiler.Bundle {
	sum := sha256.Sum256([]byte(content))
	return asyncprofiler.Bundle{Library: []byte(content), LibrarySHA256: hex.EncodeToString(sum[:])}
}

func TestPlaceAsyncProfilerLibrary(t *testing.T) {
	executortest.RequireRoot(t)
	tmpDir := t.TempDir()
	tmp := executortest.OpenDirFD(t, tmpDir)
	bundle := testLibraryBundle("library-content")
	libraryPath := filepath.Join(tmpDir, javaLibraryDirName(bundle), asyncprofiler.LibraryName)

	if err := placeAsyncProfilerLibrary(tmp, bundle); err != nil {
		t.Fatalf("placeAsyncProfilerLibrary() error = %v", err)
	}
	info, err := os.Stat(libraryPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o644 {
		t.Fatalf("library mode = %o, want 0644", info.Mode().Perm())
	}
	if dirInfo, _ := os.Stat(filepath.Dir(libraryPath)); dirInfo.Mode().Perm() != 0o755 {
		t.Fatalf("library directory mode = %o, want 0755", dirInfo.Mode().Perm())
	}
	inode := info.Sys().(*syscall.Stat_t).Ino

	if err := placeAsyncProfilerLibrary(tmp, bundle); err != nil {
		t.Fatal(err)
	}
	if again, _ := os.Stat(libraryPath); again.Sys().(*syscall.Stat_t).Ino != inode {
		t.Fatal("an intact library must be reused as is")
	}

	if err := os.WriteFile(libraryPath, []byte("library-CONTENT"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := placeAsyncProfilerLibrary(tmp, bundle); err != nil {
		t.Fatal(err)
	}
	if content, _ := os.ReadFile(libraryPath); string(content) != "library-content" {
		t.Fatalf("content = %q, a library that fails the sha256 check must be rewritten", content)
	}

	// 被采的 JVM 常是非 root 用户：复用的目录不是 0755 时要设回，内容正确但不是 0644 的库
	// 要重写，否则 JVM 进不去目录或读不到库。
	if err := os.Chmod(filepath.Dir(libraryPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(libraryPath, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := placeAsyncProfilerLibrary(tmp, bundle); err != nil {
		t.Fatal(err)
	}
	if dirInfo, _ := os.Stat(filepath.Dir(libraryPath)); dirInfo.Mode().Perm() != 0o755 {
		t.Fatalf("library directory mode = %o, want it reset to 0755", dirInfo.Mode().Perm())
	}
	if info, _ := os.Stat(libraryPath); info.Mode().Perm() != 0o644 {
		t.Fatalf("library mode = %o, want it rewritten as 0644", info.Mode().Perm())
	}
	if content, _ := os.ReadFile(libraryPath); string(content) != "library-content" {
		t.Fatalf("content = %q after the permission repair", content)
	}

	squatted := testLibraryBundle("another-library")
	squattedDir := filepath.Join(tmpDir, javaLibraryDirName(squatted))
	if err := os.Mkdir(squattedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(squattedDir, 65534, 65534); err != nil {
		t.Fatal(err)
	}
	if err := placeAsyncProfilerLibrary(tmp, squatted); err == nil || !strings.Contains(err.Error(), "occupied") {
		t.Fatalf("a directory squatted by another user must be refused, got %v", err)
	}
	if _, err := os.Stat(squattedDir); err != nil {
		t.Fatal("a squatted directory must not be removed")
	}

	linked := testLibraryBundle("linked-library")
	if err := os.Symlink("/etc", filepath.Join(tmpDir, javaLibraryDirName(linked))); err != nil {
		t.Fatal(err)
	}
	if err := placeAsyncProfilerLibrary(tmp, linked); err == nil {
		t.Fatal("a symlink in place of the library directory must be refused")
	}
}

// fakeAsprof 模拟 asprof load：解析 agent 选项，按 file= / log= 在目标根目录里写文件，
// 并把每次调用记到 FAKE_ASPROF_CALLS。
const fakeAsprof = `#!/bin/sh
echo "$@" >> "$FAKE_ASPROF_CALLS"
pid=$2
options=$5
root=/proc/$pid/root
file=$(echo "$options" | tr ',' '\n' | sed -n 's/^file=//p')
log=$(echo "$options" | tr ',' '\n' | sed -n 's/^log=//p')
case "$options" in
start,*)
  if [ -n "$FAKE_ASPROF_START_ERROR" ]; then
    echo "$FAKE_ASPROF_START_ERROR" > "$root$log"
    exit 1
  fi
  if [ -n "$FAKE_ASPROF_START_STDOUT" ]; then
    echo "$FAKE_ASPROF_START_STDOUT"
    exit 1
  fi
  cp "$FAKE_JFR" "$root$file"
  echo "Profiling started" > "$root$log"
  ;;
stop,*)
  echo "Profiling stopped" > "$root$log"
  if [ -n "$FAKE_ASPROF_KILL_ON_STOP" ]; then
    kill -9 "$pid"
  fi
  ;;
esac
exit 0
`

type javaRunFixture struct {
	conf  *configs.ActiveProfileTaskConfig
	req   executor.Request
	calls string
}

func newJavaRunFixture(t *testing.T, recording []byte, durationSec int) *javaRunFixture {
	t.Helper()
	executortest.RequireRoot(t)
	target := quitTrappingShell(t, nil)
	pid := int32(target.Process.Pid)

	conf := configs.NewActiveProfileTaskConfig()
	conf.BKTenantID = "system"
	conf.BizID = 11
	conf.TaskID = 1001
	conf.BKHostID = 456
	conf.Name = "java-cpu-demo"
	conf.OutputDir = t.TempDir()
	conf.CollectionMethod = configs.ActiveProfileMethodJava
	conf.CollectionType = configs.ActiveProfileTypeJavaCPU
	conf.Schedule = configs.ActiveProfileScheduleConfig{
		Type:      configs.ActiveProfileScheduleOnceAt,
		ExecuteAt: time.Now().Add(time.Hour).UnixMilli(),
		Timezone:  "UTC",
	}
	conf.ProcessSelector = configs.ActiveProfileProcessSelector{
		Type: configs.ActiveProfileSelectorPID,
		PIDs: strconv.Itoa(int(pid)),
	}
	conf.CollectorConfig.DurationSec = durationSec
	conf.EventDataID = 110001
	conf.ProfileDataID = 110002
	conf.ProfileAppName = "builtin_profile_app"
	conf.ProfileServiceName = "builtin_profile_app"
	if err := conf.Clean(); err != nil {
		t.Fatal(err)
	}

	toolsDir := filepath.Join(conf.OutputDir, "tools", "async-profiler-"+asyncprofiler.Version)
	if err := os.MkdirAll(toolsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(toolsDir, "asprof"), []byte(fakeAsprof), 0o700); err != nil {
		t.Fatal(err)
	}
	recordingPath := filepath.Join(t.TempDir(), "fake.jfr")
	if err := os.WriteFile(recordingPath, recording, 0o644); err != nil {
		t.Fatal(err)
	}
	calls := filepath.Join(t.TempDir(), "calls")
	t.Setenv("FAKE_JFR", recordingPath)
	t.Setenv("FAKE_ASPROF_CALLS", calls)

	runDir := filepath.Join(conf.OutputDir, "runs", "test")
	if err := os.MkdirAll(runDir, 0o750); err != nil {
		t.Fatal(err)
	}
	bundle, err := asyncprofiler.Load()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(filepath.Join("/tmp", javaLibraryDirName(bundle))) })
	return &javaRunFixture{
		conf: conf,
		req: executor.Request{
			ScheduledAt:   time.Now(),
			RunDir:        runDir,
			IP:            "10.0.0.1",
			JavaProcesses: []executor.JavaProcess{{PID: pid, Comm: "sh"}},
		},
		calls: calls,
	}
}

func assertNoTargetLeftovers(t *testing.T) {
	t.Helper()
	entries, err := os.ReadDir("/tmp")
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, javaLogPrefix) || (strings.HasPrefix(name, javaRecordingPrefix) && strings.HasSuffix(name, ".jfr")) {
			t.Fatalf("leftover %s in the target /tmp", name)
		}
	}
}

func TestRunJavaCollectsWithAsprofLoad(t *testing.T) {
	f := newJavaRunFixture(t, loadJFRFixture(t), 1)
	result, err := RunJava(context.Background(), f.conf, f.req)
	if err != nil {
		t.Fatalf("RunJava() error = %v", err)
	}
	if !result.Success || result.SampleCount == 0 || result.PeriodType != "cpu" ||
		len(result.CollectedPIDs) != 1 || result.CollectedPIDs[0] != f.req.JavaProcesses[0].PID {
		t.Fatalf("result = %+v", result)
	}
	if _, err := os.Stat(result.ProfilePath); err != nil {
		t.Fatalf("profile must be written to the run directory: %v", err)
	}

	raw, _ := os.ReadFile(f.calls)
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 2 {
		t.Fatalf("asprof calls = %q, want exactly start and stop", lines)
	}
	start, stop := strings.Fields(lines[0]), strings.Fields(lines[1])
	pid := strconv.Itoa(int(f.req.JavaProcesses[0].PID))
	if start[0] != "load" || start[1] != pid || start[3] != "true" || stop[2] != start[2] {
		t.Fatalf("start = %q, stop = %q: both must be load passthroughs with the same library path", start, stop)
	}
	if !strings.HasPrefix(start[2], "/tmp/"+javaLibraryDirPrefix) {
		t.Fatalf("library path = %s", start[2])
	}
	if !strings.HasPrefix(start[4], "start,event=ctimer,interval=10ms,jfr,file=/tmp/"+javaRecordingPrefix) ||
		!strings.Contains(start[4], ",timeout=31,log=/tmp/"+javaLogPrefix) {
		t.Fatalf("start options = %s", start[4])
	}
	file := strings.TrimPrefix(strings.Split(start[4], ",")[4], "file=")
	if !strings.HasPrefix(stop[4], "stop,jfr,file="+file+",log=/tmp/"+javaLogPrefix) {
		t.Fatalf("stop options = %s, want the same recording with the jfr output kept", stop[4])
	}
	assertNoTargetLeftovers(t)
}

// JVM 里已经有别的 async-profiler 时把命令交给它：不投放内嵌库，start 与 stop 都用它的路径。
func TestRunJavaReusesTheLoadedAsyncProfiler(t *testing.T) {
	f := newJavaRunFixture(t, loadJFRFixture(t), 1)
	target, loaded := loadedAsyncProfilerShell(t)
	f.req.JavaProcesses = []executor.JavaProcess{{PID: int32(target.Process.Pid), Comm: "sh"}}
	bundle, err := asyncprofiler.Load()
	if err != nil {
		t.Fatal(err)
	}
	bundled := filepath.Join("/tmp", javaLibraryDirName(bundle))
	if err := os.RemoveAll(bundled); err != nil {
		t.Fatal(err)
	}

	result, err := RunJava(context.Background(), f.conf, f.req)
	if err != nil || !result.Success || result.SampleCount == 0 {
		t.Fatalf("RunJava() = %+v, %v", result, err)
	}
	raw, _ := os.ReadFile(f.calls)
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 2 {
		t.Fatalf("asprof calls = %q, want exactly start and stop", lines)
	}
	for _, line := range lines {
		if fields := strings.Fields(line); len(fields) < 3 || fields[2] != loaded {
			t.Fatalf("asprof call %q must target the loaded library %s", line, loaded)
		}
	}
	if _, err := os.Stat(bundled); !os.IsNotExist(err) {
		t.Fatalf("the bundled library must not be placed when one is loaded, stat error = %v", err)
	}
	assertNoTargetLeftovers(t)
}

// "Profiler already started" 是其他任务或人工的会话：本轮绝不 stop，该 JVM 记为 attach 失败。
func TestRunJavaNeverStopsAForeignSession(t *testing.T) {
	f := newJavaRunFixture(t, loadJFRFixture(t), 1)
	t.Setenv("FAKE_ASPROF_START_ERROR", "[ERROR] Profiler already started")
	_, err := RunJava(context.Background(), f.conf, f.req)
	if !errors.Is(err, executor.ErrJavaAttach) || !strings.Contains(err.Error(), "Profiler already started") {
		t.Fatalf("RunJava() error = %v, want an attach failure carrying the agent log", err)
	}
	raw, _ := os.ReadFile(f.calls)
	if lines := strings.Split(strings.TrimSpace(string(raw)), "\n"); len(lines) != 1 {
		t.Fatalf("asprof calls = %q, a foreign session must not be stopped", lines)
	}
	assertNoTargetLeftovers(t)
}

// stop 返回成功也不代表录制已封口；进程还在时未封口的 JFR 归为 attach 失败。
func TestRunJavaRejectsAnUnterminatedRecording(t *testing.T) {
	f := newJavaRunFixture(t, unterminatedJFRTestChunk(), 1)
	_, err := RunJava(context.Background(), f.conf, f.req)
	if !errors.Is(err, executor.ErrJavaAttach) || !strings.Contains(err.Error(), "unterminated") {
		t.Fatalf("RunJava() error = %v, want an attach failure for the unterminated recording", err)
	}
	assertNoTargetLeftovers(t)
}

// 库加载失败（如目标 /tmp 为 noexec）时 agent 不会执行、日志不会生成，jattach 只把 JVM
// 返回的详情打在 stdout 里，错误详情必须带上它。
func TestRunJavaReportsLoadFailureFromStdout(t *testing.T) {
	f := newJavaRunFixture(t, loadJFRFixture(t), 1)
	detail := "Could not load library: failed to map segment from shared object"
	t.Setenv("FAKE_ASPROF_START_STDOUT", detail)
	_, err := RunJava(context.Background(), f.conf, f.req)
	if !errors.Is(err, executor.ErrJavaAttach) || !strings.Contains(err.Error(), detail) {
		t.Fatalf("RunJava() error = %v, want an attach failure carrying the stdout detail", err)
	}
	assertNoTargetLeftovers(t)
}

// 未封口的 JFR 按取回当下的存活快照归类：stop 之后进程已经退出，算退出而不是 attach 失败。
func TestRunJavaClassifiesByTheFetchSnapshot(t *testing.T) {
	f := newJavaRunFixture(t, unterminatedJFRTestChunk(), 1)
	t.Setenv("FAKE_ASPROF_KILL_ON_STOP", "1")
	_, err := RunJava(context.Background(), f.conf, f.req)
	if !errors.Is(err, executor.ErrEmptyProfile) || errors.Is(err, executor.ErrJavaAttach) || !strings.Contains(err.Error(), "exited during") {
		t.Fatalf("RunJava() error = %v, want the target counted as exited during the window", err)
	}
	assertNoTargetLeftovers(t)
}

// 取消时仍会 stop 本轮的会话，删除目标侧文件，不解析、不上报。
func TestRunJavaStopsAndDiscardsOnCancel(t *testing.T) {
	f := newJavaRunFixture(t, loadJFRFixture(t), 10)
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(time.Second, cancel)
	result, err := RunJava(ctx, f.conf, f.req)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("RunJava() error = %v, want the cancellation", err)
	}
	if result.ProfilePath != "" {
		t.Fatal("a cancelled execution must not produce a profile")
	}
	raw, _ := os.ReadFile(f.calls)
	if !bytes.Contains(raw, []byte(" stop,jfr,file=")) {
		t.Fatalf("asprof calls = %q, the started session must still be stopped", raw)
	}
	assertNoTargetLeftovers(t)
}

// finish 按逐 JVM 的结果收敛主机结果，对应 README 的终态表。
func TestJavaSessionFinishConvergesOutcomes(t *testing.T) {
	conf := configs.NewActiveProfileTaskConfig()
	conf.CollectorConfig.DurationSec = 30
	session := &javaSession{conf: conf}
	target := func(pid int32, state, reason string) javaTargetOutcome {
		return javaTargetOutcome{process: executor.JavaProcess{PID: pid, Comm: "java"}, state: state, reason: reason}
	}
	collected := target(1, javaCollected, "")
	idle := target(2, javaCollected, "")
	attachFailed := target(3, javaAttachFailed, "the target /tmp is read-only")
	exitedBefore := target(4, javaExitedBeforeStart, "")
	exitedDuring := target(5, javaExitedDuringWindow, "")

	for _, test := range []struct {
		name             string
		outcomes         []javaTargetOutcome
		samples          int64
		wantErr          error
		wantCollected    []int32
		wantAttachFailed bool
		wantMessage      string
	}{
		{name: "every JVM collected, idle ones included", outcomes: []javaTargetOutcome{collected, idle}, samples: 10,
			wantCollected: []int32{1, 2}},
		{name: "partial with an attach failure", outcomes: []javaTargetOutcome{collected, attachFailed, exitedBefore}, samples: 10,
			wantCollected: []int32{1}, wantAttachFailed: true, wantMessage: "pid 3 (java): the target /tmp is read-only"},
		{name: "partial with exits only", outcomes: []javaTargetOutcome{collected, exitedDuring}, samples: 10,
			wantCollected: []int32{1}, wantMessage: "pid 5 (java): exited during the 30s sampling window"},
		{name: "no samples with an attach failure", outcomes: []javaTargetOutcome{idle, attachFailed},
			wantErr: executor.ErrJavaAttach, wantAttachFailed: true, wantMessage: "1 attached JVMs produced no samples"},
		{name: "attached JVMs stayed idle", outcomes: []javaTargetOutcome{idle},
			wantErr: executor.ErrEmptyProfile, wantMessage: "produced no samples during the 30s sampling window"},
		{name: "targets exited during the window", outcomes: []javaTargetOutcome{exitedBefore, exitedDuring},
			wantErr: executor.ErrEmptyProfile, wantMessage: "exited during the 30s sampling window"},
		{name: "every target exited before start", outcomes: []javaTargetOutcome{exitedBefore},
			wantErr: executor.ErrNoTargetProcess, wantMessage: "exited before profiling started"},
	} {
		t.Run(test.name, func(t *testing.T) {
			result, err := session.finish(test.outcomes, &executor.Result{SampleCount: test.samples})
			if test.wantErr == nil {
				if err != nil || !result.Success {
					t.Fatalf("finish() = %+v, %v, want success", result, err)
				}
				if !equalInt32s(result.CollectedPIDs, test.wantCollected) {
					t.Fatalf("collected = %v, want %v", result.CollectedPIDs, test.wantCollected)
				}
			} else if !errors.Is(err, test.wantErr) || result.Success {
				t.Fatalf("finish() error = %v, want %v", err, test.wantErr)
			}
			if result.JavaAttachFailed != test.wantAttachFailed || !strings.Contains(result.Message, test.wantMessage) {
				t.Fatalf("attach failed = %t, message = %q, want %t and %q",
					result.JavaAttachFailed, result.Message, test.wantAttachFailed, test.wantMessage)
			}
		})
	}
}

// 预算按 JFR 总大小放大，多 JVM 时封顶，RLIMIT_AS 不会被放大到失去意义。
func TestJavaConvertBudget(t *testing.T) {
	for _, test := range []struct {
		total int64
		want  uint64
	}{
		{total: 1 << 20, want: javaConvertBudgetFloor},
		{total: 64 << 20, want: 1 << 30},
		{total: maxJavaRecordingBytes, want: javaConvertBudgetCeiling},
		{total: 20 * 50 << 20, want: javaConvertBudgetCeiling},
	} {
		if got := javaConvertBudget(test.total); got != test.want {
			t.Fatalf("javaConvertBudget(%d) = %d, want %d", test.total, got, test.want)
		}
	}
}

func TestTruncateReasonKeepsUTF8(t *testing.T) {
	reason := strings.Repeat("a", maxJavaReasonBytes-1) + "目标"
	got := truncateReason(reason)
	if !utf8.ValidString(got) || got != strings.Repeat("a", maxJavaReasonBytes-1)+"...[truncated]" {
		t.Fatalf("truncateReason() = %q, want the cut moved back to a rune boundary", got)
	}
}

func equalInt32s(left, right []int32) bool {
	if len(left) != len(right) {
		return false
	}
	for i := range left {
		if left[i] != right[i] {
			return false
		}
	}
	return true
}

// loadJFRFixture 读取 jfr 包测试数据里那份 async-profiler 写出的真实 JFR。
func loadJFRFixture(t *testing.T) []byte {
	t.Helper()
	file, err := os.Open(filepath.Join("jfr", "testdata", "async-profiler-cpu-lock-alloc.jfr.gz"))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	reader, err := gzip.NewReader(file)
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// unterminatedJFRTestChunk 是录制中途的 JFR：头部是 1GB 的占位 chunk 大小，两个偏移为 0。
func unterminatedJFRTestChunk() []byte {
	header := make([]byte, 68)
	copy(header, "FLR\x00")
	binary.BigEndian.PutUint64(header[8:], 1<<30)
	return append(header, 3, 0, 1)
}
