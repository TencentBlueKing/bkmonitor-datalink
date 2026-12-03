// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License");

//go:build linux

package perf

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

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

// systemd PrivateTmp 一类的服务在独立的 mount namespace 里，但库与 Beat 看到的是同一个文件：
// 存活时与退出后都按 perf 输出的路径打开、采信 perf 的符号，与 Beat 同一 namespace 的进程一样。
func TestMountNamespaceLocatorTreatsNamespaceSharingHostFilesAsHost(t *testing.T) {
	cmd, executable := startInOtherMountNamespace(t)
	skipOnOverlay(t, executable)
	pid := int32(cmd.Process.Pid)

	locator := newMountNamespaceLocator([]int32{pid}).(*mountNamespaceLocator)
	namespace := locator.namespaces[int64(pid)]
	if namespace == locator.self || namespace == unknownMountNS {
		t.Fatalf("the target must be recorded in another mount namespace, got %d", namespace)
	}
	if !locator.hostView[namespace] || locator.foreignTarget {
		t.Fatalf("hostView = %v, foreignTarget = %t: the namespace maps the same files as the host",
			locator.hostView, locator.foreignTarget)
	}
	want := dsoObject{path: executable}
	if got := locator.locate(int64(pid), executable); got != want {
		t.Fatalf("locate(alive) = %+v, want %+v", got, want)
	}
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	if got := locator.locate(int64(pid), executable); got != want {
		t.Fatalf("locate(exited) = %+v, want %+v", got, want)
	}
	// 录制期间才加载的库，以及读不到 namespace 的子进程，同样按 Beat 的视角处理。
	if got := locator.locate(int64(pid), "/usr/lib64/libloaded-later.so"); got != (dsoObject{path: "/usr/lib64/libloaded-later.so"}) {
		t.Fatalf("locate(unchecked path) = %+v, want the perf path", got)
	}
	if got := locator.locate(missingPID, executable); got != want {
		t.Fatalf("locate(unknown child) = %+v, want %+v", got, want)
	}
}

func TestMountNamespaceLocatorSameAsHost(t *testing.T) {
	const checked, unchecked, foreign = uint64(10), uint64(11), uint64(12)
	locator := &mountNamespaceLocator{
		hostFiles: map[uint64]map[string]bool{
			checked: {"/usr/lib64/libc.so.6": true, "/opt/app/libapp.so": false},
			foreign: {"/usr/lib64/libc.so.6": false},
		},
		hostView: map[uint64]bool{checked: false, unchecked: true, foreign: false},
	}
	for _, test := range []struct {
		namespace uint64
		dso       string
		want      bool
	}{
		{checked, "/usr/lib64/libc.so.6", true},
		{checked, "/opt/app/libapp.so", false},
		// 核对过的 namespace 里有不一致的文件时，没核对过的路径不能默认一致。
		{checked, "/usr/lib64/libnew.so", false},
		{unchecked, "/usr/lib64/libnew.so", true},
		{unchecked, "/usr/lib64/libold.so (deleted)", false},
		{foreign, "/usr/lib64/libc.so.6", false},
		{unknownMountNS, "/usr/lib64/libc.so.6", false},
	} {
		if got := locator.sameAsHost(test.namespace, test.dso); got != test.want {
			t.Errorf("sameAsHost(%d, %q) = %t, want %t", test.namespace, test.dso, got, test.want)
		}
	}
}

func TestMountNamespaceLocatorOpensMappedFileInOtherNamespace(t *testing.T) {
	cmd, executable, mappedFile := startWithOtherFileInOtherMountNamespace(t)
	pid := int32(cmd.Process.Pid)

	locator := newMountNamespaceLocator([]int32{pid}).(*mountNamespaceLocator)
	if !locator.foreignTarget {
		t.Fatal("a target that maps files the host does not see must be recorded as foreign")
	}
	object := locator.locate(int64(pid), executable)
	if object.mountNS == 0 || object.mountNS == unknownMountNS || !strings.HasPrefix(object.path, "/proc/") {
		t.Fatalf("locate(other namespace) = %+v, want a map_files entry", object)
	}
	mapped, err := os.Stat(object.path)
	if err != nil {
		t.Fatal(err)
	}
	original, err := os.Stat(mappedFile)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(mapped, original) {
		t.Fatalf("%s does not open the file %s mapped in the other namespace", object.path, mappedFile)
	}
	if again := locator.locate(int64(pid), executable); again != object {
		t.Fatalf("second locate = %+v, want the cached %+v", again, object)
	}
	if missing := locator.locate(int64(pid), "/not/mapped.so"); missing != (dsoObject{mountNS: object.mountNS}) {
		t.Fatalf("locate(unmapped) = %+v, want no file in the same namespace", missing)
	}
}

func TestMountNamespaceLocatorDistrustsTargetThatExitedDuringRecording(t *testing.T) {
	cmd, executable, _ := startWithOtherFileInOtherMountNamespace(t)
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
// 新 namespace 没有改动任何挂载，看到的文件与宿主相同。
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

// startWithOtherFileInOtherMountNamespace 模拟容器：在新的 mount namespace 里把另一份文件
// bind mount 到可执行文件的路径上再执行它，同一路径在宿主上是另一个文件。先把新 namespace 的
// 挂载设为私有，bind mount 不会传播回宿主。返回进程、它看到的可执行文件路径与实际映射的文件。
func startWithOtherFileInOtherMountNamespace(t *testing.T) (*exec.Cmd, string, string) {
	t.Helper()
	executortest.RequireRoot(t)
	sleep, err := exec.LookPath("sleep")
	if err != nil {
		t.Skip("sleep is not available")
	}
	mount, err := exec.LookPath("mount")
	if err != nil {
		t.Skip("mount is not available")
	}
	content, err := os.ReadFile(sleep)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	executable := filepath.Join(dir, "busy-target")
	mappedFile := filepath.Join(dir, "container-copy")
	for _, path := range []string{executable, mappedFile} {
		if err := os.WriteFile(path, content, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	script := fmt.Sprintf("%s --make-rprivate / && %s --bind %s %s && exec %s 30",
		mount, mount, mappedFile, executable, executable)
	cmd := exec.Command("/bin/sh", "-c", script)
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
	comm := filepath.Join("/proc", strconv.Itoa(cmd.Process.Pid), "comm")
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if raw, err := os.ReadFile(comm); err == nil && strings.TrimSpace(string(raw)) == filepath.Base(executable) {
			return cmd, executable, mappedFile
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("pid %d did not exec %s in time", cmd.Process.Pid, executable)
	return nil, "", ""
}

// skipOnOverlay 跳过 overlayfs 上的文件：maps 记的是底层文件的设备号，与 stat 看到的
// overlay 设备号不同，核对必然不一致。生产上的宿主文件系统不受影响。
func skipOnOverlay(t *testing.T, path string) {
	t.Helper()
	var stat unix.Statfs_t
	if err := unix.Statfs(path, &stat); err == nil && stat.Type == unix.OVERLAYFS_SUPER_MAGIC {
		t.Skipf("%s is on overlayfs", path)
	}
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
