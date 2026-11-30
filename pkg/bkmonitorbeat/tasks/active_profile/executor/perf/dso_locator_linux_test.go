// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License");

//go:build linux

package perf

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/tasks/active_profile/executor/internal/executortest"
)

// missingPID 大于任何内核 pid_max，一定不存在。
const missingPID = 1 << 30

func TestMountNamespaceLocatorKeepsPathsInOwnNamespace(t *testing.T) {
	pid := int32(os.Getpid())
	locator, ok := newMountNamespaceLocator([]int32{pid}).(*mountNamespaceLocator)
	if !ok {
		t.Fatal("the locator must be available when /proc is readable")
	}
	if locator.foreignTarget {
		t.Fatal("the test process shares the mount namespace of the locator")
	}
	if got := locator.locate(int64(pid), "/usr/lib64/libc.so.6"); got != (dsoObject{path: "/usr/lib64/libc.so.6"}) {
		t.Fatalf("locate(self) = %+v, want the perf path unchanged", got)
	}
}

func TestMountNamespaceLocatorHandlesExitedProcesses(t *testing.T) {
	locator := newMountNamespaceLocator([]int32{int32(os.Getpid())}).(*mountNamespaceLocator)
	// 目标里没有其他 namespace 的进程时，读不到 namespace 的进程按与 Beat 同一 namespace 处理。
	if got := locator.locate(missingPID, "/usr/lib64/libc.so.6"); got != (dsoObject{path: "/usr/lib64/libc.so.6"}) {
		t.Fatalf("locate(exited, host targets) = %+v, want the perf path", got)
	}
	// 目标里有其他 namespace 的进程时无法确认，不打开任何文件，也不采信 perf 的符号。
	locator.foreignTarget = true
	want := dsoObject{mountNS: unknownMountNS, perfSymbolUnreliable: true}
	if got := locator.locate(missingPID, "/usr/lib64/libc.so.6"); got != want {
		t.Fatalf("locate(exited, container targets) = %+v, want %+v", got, want)
	}
}

func TestMountNamespaceLocatorOpensMappedFileInOtherNamespace(t *testing.T) {
	cmd, executable := startInOtherMountNamespace(t)
	pid := int32(cmd.Process.Pid)

	locator := newMountNamespaceLocator([]int32{pid}).(*mountNamespaceLocator)
	if !locator.foreignTarget {
		t.Fatal("a target in another mount namespace must be recorded")
	}
	object := locator.locate(int64(pid), executable)
	if object.mountNS == 0 || object.mountNS == unknownMountNS || !strings.HasPrefix(object.path, "/proc/") {
		t.Fatalf("locate(other namespace) = %+v, want a map_files entry", object)
	}
	mapped, err := os.Stat(object.path)
	if err != nil {
		t.Fatal(err)
	}
	original, err := os.Stat(executable)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(mapped, original) {
		t.Fatalf("%s does not open the mapped executable %s", object.path, executable)
	}
	if again := locator.locate(int64(pid), executable); again != object {
		t.Fatalf("second locate = %+v, want the cached %+v", again, object)
	}
	if missing := locator.locate(int64(pid), "/not/mapped.so"); missing != (dsoObject{mountNS: object.mountNS}) {
		t.Fatalf("locate(unmapped) = %+v, want no file in the same namespace", missing)
	}
}

func TestMountNamespaceLocatorDistrustsTargetThatExitedDuringRecording(t *testing.T) {
	cmd, executable := startInOtherMountNamespace(t)
	pid := int32(cmd.Process.Pid)
	// 录制之前记下 namespace，随后目标在采样窗口内退出。
	locator := newMountNamespaceLocator([]int32{pid}).(*mountNamespaceLocator)
	namespace := locator.namespaces[int64(pid)]
	_ = cmd.Process.Kill()
	_ = cmd.Wait()

	if !locator.foreignTarget {
		t.Fatal("a target recorded in another mount namespace must stay foreign after it exits")
	}
	want := dsoObject{mountNS: namespace, perfSymbolUnreliable: true}
	if got := locator.locate(int64(pid), executable); got != want {
		t.Fatalf("locate(exited target) = %+v, want %+v", got, want)
	}
}

// startInOtherMountNamespace 在新的 mount namespace 里拉起一个常驻进程，返回它与它的可执行文件路径。
func startInOtherMountNamespace(t *testing.T) (*exec.Cmd, string) {
	t.Helper()
	executortest.RequireRoot(t)
	sleep, err := exec.LookPath("sleep")
	if err != nil {
		t.Skip("sleep is not available")
	}
	cmd := exec.Command(sleep, "30")
	cmd.SysProcAttr = &syscall.SysProcAttr{Cloneflags: syscall.CLONE_NEWNS}
	if err := cmd.Start(); err != nil {
		if errors.Is(err, syscall.EPERM) {
			t.Skip("creating a mount namespace is not permitted here")
		}
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	return cmd, waitForExec(t, int32(cmd.Process.Pid))
}

// waitForExec 等目标完成 exec，返回它的可执行文件路径。
func waitForExec(t *testing.T, pid int32) string {
	t.Helper()
	exe := filepath.Join("/proc", strconv.Itoa(int(pid)), "exe")
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if target, err := os.Readlink(exe); err == nil && !strings.HasSuffix(target, ".test") {
			return target
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("pid %d did not exec in time", pid)
	return ""
}
