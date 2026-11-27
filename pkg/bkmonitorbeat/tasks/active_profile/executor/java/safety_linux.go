// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License");

//go:build linux

package java

import (
	"bytes"
	"fmt"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/tasks/active_profile/executor/procfs"
)

const (
	// maxProcMapsBytes 限制读取 /proc/<pid>/maps 的大小，JVM 的映射表通常只有几 MB。
	maxProcMapsBytes = 64 << 20
	// maxProcArgsBytes 限制读取命令行与环境变量的大小，只用于识别 attach 是否被禁用。
	maxProcArgsBytes = 1 << 20
)

// checkJavaAttachSafety 在 attach 前做预检，不通过时跳过该 JVM 且不发任何信号。tmp 是已
// 安全打开的目标 /tmp 目录 fd，ownLibrarySuffix 是本版本内嵌库在目标侧路径的后缀。JVM 里
// 已经加载了别的 async-profiler（持续 Profiling agent、旧版本 Beat 等）时返回它在 JVM 里的
// 路径：命令都交给它，同一个 JVM 里始终只有一份 agent。
func checkJavaAttachSafety(pid int32, identity procfs.Identity, tmp int, ownLibrarySuffix string) (string, error) {
	maps, truncated, err := procfs.ReadBounded(pid, "maps", maxProcMapsBytes)
	if err != nil {
		return "", err
	}
	if len(maps) == 0 {
		return "", fmt.Errorf("pid %d: %w", pid, procfs.ErrExited)
	}
	if truncated {
		return "", fmt.Errorf("the memory map is larger than %d MB, cannot verify which profilers are loaded", maxProcMapsBytes>>20)
	}
	// 按路径再 load 一次时，JVM 先按路径字符串、再按 inode 认出已加载的库。文件已被删除或
	// 替换时可能装进第二份，只能跳过。
	loaded, inode, deleted := otherAsyncProfiler(maps, ownLibrarySuffix)
	if loaded != "" {
		var stat unix.Stat_t
		if deleted || unix.Stat(procfs.Path(pid, "root")+loaded, &stat) != nil || stat.Ino != inode {
			return "", fmt.Errorf("the async-profiler loaded in the JVM (%s) was deleted or replaced on disk and cannot be reused; "+
				"restart the JVM to profile it", loaded)
		}
	}
	if loaded == "" && bundledLibraryWouldDuplicate(maps, ownLibrarySuffix) {
		return "", fmt.Errorf("the bundled async-profiler loaded in this musl-based JVM was deleted from /tmp and cannot be loaded " +
			"again safely; restart the JVM to profile it")
	}
	// jattach 在 attach socket 不存在时会向目标发 SIGQUIT 拉起 Attach Listener；目标没有
	// 捕获 SIGQUIT（如 -Xrs）时这个信号会直接杀掉进程。
	if !identity.SigQuitCaught {
		if identity.NStgid == 0 {
			return "", fmt.Errorf("the JVM does not handle SIGQUIT and its pid inside the container is unknown, attaching could terminate it")
		}
		var socket unix.Stat_t
		name := ".java_pid" + strconv.Itoa(identity.NStgid)
		if err := unix.Fstatat(tmp, name, &socket, unix.AT_SYMLINK_NOFOLLOW); err != nil || socket.Mode&unix.S_IFMT != unix.S_IFSOCK {
			return "", fmt.Errorf("the JVM does not handle SIGQUIT (for example started with -Xrs) and has no attach socket, attaching could terminate it")
		}
	}
	if attachMechanismDisabled(pid) {
		return "", fmt.Errorf("the JVM disables dynamic attach with -XX:+DisableAttachMechanism")
	}
	return loaded, nil
}

// otherAsyncProfiler 返回 maps 里第一个不属于本版本内嵌库的 libasyncProfiler 映射：路径、
// inode，以及文件是否已被删除或替换。本版本的判定按后缀：去掉 " (deleted)" 后以
// /tmp/bkmonitorbeat-asprof-<sha12>/libasyncProfiler.so 结尾，覆盖容器私有 mount namespace、
// 同 namespace 的 chroot 前缀与被 tmpwatch 删掉三种情况。
func otherAsyncProfiler(maps []byte, ownLibrarySuffix string) (path string, inode uint64, deleted bool) {
	for _, line := range strings.Split(string(maps), "\n") {
		if !strings.Contains(line, "libasyncProfiler") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 6 {
			continue
		}
		path, deleted = strings.CutSuffix(strings.Join(fields[5:], " "), " (deleted)")
		if strings.HasSuffix(path, ownLibrarySuffix) {
			continue
		}
		inode, _ = strconv.ParseUint(fields[4], 10, 64)
		return path, inode, deleted
	}
	return "", 0, false
}

// attachMechanismDisabled 按 HotSpot 的生效顺序检查 -XX:[+-]DisableAttachMechanism：
// JAVA_TOOL_OPTIONS、JDK_JAVA_OPTIONS、命令行、_JAVA_OPTIONS，最后一次出现的为准。逐项
// 完整比对，不做子串匹配；万一业务参数碰巧相同，也只是跳过这个 JVM。读不到时按未禁用处理，
// 后续 attach 会给出真实结果。
// bundledLibraryWouldDuplicate 判断重新投放内嵌库是否会让 JVM 装进第二份：JVM 已加载的那份被
// 清理掉了（maps 标为 deleted），而 musl 只按 inode 认出已加载的库；glibc 先按路径名认，不受影响。
func bundledLibraryWouldDuplicate(maps []byte, ownLibrarySuffix string) bool {
	return bytes.Contains(maps, []byte(ownLibrarySuffix+" (deleted)")) && bytes.Contains(maps, []byte("/ld-musl-"))
}

func attachMechanismDisabled(pid int32) bool {
	env := make(map[string]string, 3)
	if raw, _, err := procfs.ReadBounded(pid, "environ", maxProcArgsBytes); err == nil {
		for _, entry := range strings.Split(string(raw), "\x00") {
			key, value, ok := strings.Cut(entry, "=")
			if !ok {
				continue
			}
			switch key {
			case "JAVA_TOOL_OPTIONS", "JDK_JAVA_OPTIONS", "_JAVA_OPTIONS":
				env[key] = value
			}
		}
	}
	var args []string
	if raw, _, err := procfs.ReadBounded(pid, "cmdline", maxProcArgsBytes); err == nil {
		args = strings.Split(string(raw), "\x00")
	}
	tokens := strings.Fields(env["JAVA_TOOL_OPTIONS"])
	tokens = append(tokens, strings.Fields(env["JDK_JAVA_OPTIONS"])...)
	tokens = append(tokens, args...)
	tokens = append(tokens, strings.Fields(env["_JAVA_OPTIONS"])...)

	disabled := false
	for _, token := range tokens {
		switch token {
		case "-XX:+DisableAttachMechanism":
			disabled = true
		case "-XX:-DisableAttachMechanism":
			disabled = false
		}
	}
	return disabled
}
