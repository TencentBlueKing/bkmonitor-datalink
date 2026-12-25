// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License");

//go:build linux

package executortest

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// RequireRoot 跳过需要 root 的测试：这些测试要在 /tmp 下创建属 root 的目录或改属主。
func RequireRoot(t *testing.T) {
	t.Helper()
	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}
}

// StartProcess 拉起一个常驻的目标进程，等它完成 exec 后返回，测试结束时回收。
func StartProcess(t *testing.T, env []string, name string, args ...string) *exec.Cmd {
	t.Helper()
	return startProcess(t, exec.Command(name, args...), env)
}

// StartProcessAs 与 StartProcess 相同，但以 argv0 作为 argv[0] 执行 path：复制到别处、改了
// 文件名的程序（如 busybox 的各个命令）仍按原名工作。
func StartProcessAs(t *testing.T, env []string, path, argv0 string, args ...string) *exec.Cmd {
	t.Helper()
	cmd := exec.Command(path, args...)
	cmd.Args[0] = argv0
	return startProcess(t, cmd, env)
}

func startProcess(t *testing.T, cmd *exec.Cmd, env []string) *exec.Cmd {
	t.Helper()
	cmd.Env = append(os.Environ(), env...)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	// 等 exec 完成，/proc 里的命令行与 maps 才是目标程序的。
	exe := filepath.Join("/proc", strconv.Itoa(cmd.Process.Pid), "exe")
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if target, err := os.Readlink(exe); err == nil && !strings.HasSuffix(target, ".test") {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond)
	return cmd
}

// OpenDirFD 以只读方式打开目录，返回的 fd 在测试结束时关闭。
func OpenDirFD(t *testing.T, path string) int {
	t.Helper()
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = unix.Close(fd) })
	return fd
}
