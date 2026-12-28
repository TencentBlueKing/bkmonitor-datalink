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

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/tasks/active_profile/executor"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/tasks/active_profile/executor/procfs"
)

const (
	// maxProcMapsBytes 限制读取 /proc/<pid>/maps 的大小，JVM 的映射表通常只有几 MB。读取是
	// 逐行流式的，所有 JVM 同时预检时 Beat 的内存也不随映射表大小增长。
	maxProcMapsBytes = 64 << 20
	// maxProcArgsBytes 限制读取命令行、环境变量与 hsperfdata 的大小，只用于识别 attach 是否被禁用。
	maxProcArgsBytes = 1 << 20
)

// checkJavaAttachSafety 在 attach 前做预检，不通过时跳过该 JVM 且不发任何信号。identity 须在
// 调用之前取得：maps 读在它之后，checkSignalSafety 再核对 starttime 未变，这份 maps 就属于
// identity 这个进程。选择器确认 libjvm.so 之后只传下 PID，期间 PID 可能已被复用成捕获 SIGQUIT
// 的非 JVM 进程（如 Go 程序，收到 SIGQUIT 会退出），所以在这里再确认一次；之后每条命令的复核
// 只认这个确认过是 JVM 的身份。ownLibrarySuffix 是本版本内嵌库在目标侧路径的后缀。JVM 里
// 已经加载了别的 async-profiler（持续 Profiling agent、旧版本 Beat 等）时返回它在 JVM 里的
// 路径：命令都交给它，同一个 JVM 里始终只有一份 agent。loaded 表示 JVM 里已经有一份 async-profiler，
// 不论是哪个版本。
func checkJavaAttachSafety(pid int32, identity procfs.Identity, ownLibrarySuffix string) (library string, loaded bool, err error) {
	maps := jvmMaps{own: ownLibrarySuffix}
	truncated, err := procfs.ScanMaps(pid, maxProcMapsBytes, maps.add)
	if err != nil {
		return "", false, err
	}
	if maps.lines == 0 {
		return "", false, fmt.Errorf("pid %d: %w", pid, procfs.ErrExited)
	}
	if truncated {
		return "", false, fmt.Errorf("the memory map is larger than %d MB, cannot verify which profilers are loaded", maxProcMapsBytes>>20)
	}
	if !maps.jvm {
		return "", false, fmt.Errorf("pid %d no longer maps libjvm.so, the PID was reused: %w", pid, procfs.ErrExited)
	}
	// 按路径再 load 一次时，JVM 先按路径字符串、再按 inode 认出已加载的库。文件已被删除或
	// 替换时可能装进第二份，只能跳过。
	if maps.other != "" {
		var stat unix.Stat_t
		if maps.otherDeleted || unix.Stat(procfs.Path(pid, "root")+maps.other, &stat) != nil || stat.Ino != maps.otherInode {
			return "", false, fmt.Errorf("the async-profiler loaded in the JVM (%s) was deleted or replaced on disk and cannot be reused; "+
				"restart the JVM to profile it", maps.other)
		}
	}
	if maps.other == "" && maps.bundledLibraryWouldDuplicate() {
		return "", false, fmt.Errorf("the bundled async-profiler loaded in this musl-based JVM was deleted from /tmp and cannot be loaded " +
			"again safely; restart the JVM to profile it")
	}
	if err := checkSignalSafety(pid, identity); err != nil {
		return "", false, err
	}
	if attachMechanismDisabled(pid, &maps) {
		return "", false, fmt.Errorf("the JVM disables dynamic attach with -XX:+DisableAttachMechanism")
	}
	return maps.other, maps.other != "" || maps.ownLoaded, nil
}

// checkSignalSafety 确认此刻让 jattach 发命令不会杀掉进程：pid 仍是预检时那个进程，并且它
// 捕获 SIGQUIT。jattach 找不到 attach socket 时会向 pid 发 SIGQUIT 拉起 Attach Listener，目标
// 没有捕获 SIGQUIT（如 -Xrs）时这个信号直接杀掉它。Beat 看到 socket 也不能放行：jattach 按
// 自己的规则找 socket（先看 JATTACH_PATH，再按 /proc/<pid>/root/tmp 跟随符号链接 stat），
// 与 Beat 看到的未必是同一个文件，也没有"只连 socket、绝不发信号"的模式，所以不捕获 SIGQUIT
// 的 JVM 一律跳过。OpenJDK 的 attach API 同样只向捕获 SIGQUIT 的进程发信号（JDK-8342449）。
// 只看 SigCgt 不够：Go 程序等进程也捕获 SIGQUIT，收到后却会退出，所以还要核对 starttime。
//
// 预检时调用一次；每条 asprof 命令拿到执行名额、启动之前再调用一次：排队可能持续数十秒，
// stop 距预检更是隔着整段录制。核对发生在启动 asprof 之前，而不是 jattach 发信号的那一刻，
// 中间隔着 asprof 启动的几毫秒；这几毫秒里 PID 被复用要求 PID 空间绕完一整圈。
func checkSignalSafety(pid int32, identity procfs.Identity) error {
	current, err := procfs.Inspect(pid)
	if err != nil {
		return err
	}
	// Inspect 先读 stat 再读 status，读完再核对一次 starttime，确保信号处置属于同一个进程。
	if current.Starttime != identity.Starttime || !procfs.Same(pid, identity) {
		return fmt.Errorf("pid %d: %w", pid, procfs.ErrExited)
	}
	if !current.SigQuitCaught {
		return fmt.Errorf("the JVM does not handle SIGQUIT (for example started with -Xrs), attaching could terminate it")
	}
	return nil
}

// jvmMaps 逐行汇总预检要从 maps 里知道的几件事，不保留整份映射表。own 是本版本内嵌库在
// 目标侧路径的后缀。
type jvmMaps struct {
	own   string
	lines int
	// jvm 表示映射了 libjvm.so，jdk8 表示它在 JDK 8 及更早的目录布局里。
	jvm  bool
	jdk8 bool
	// perfData 是这个 JVM 自己的 hsperfdata 的映射地址，没有时为空。
	perfData string
	// other 是第一个不属于本版本内嵌库的 libasyncProfiler 映射：路径、inode，以及文件是否已被
	// 删除或替换。本版本的判定按后缀：去掉 " (deleted)" 后以
	// /tmp/bkmonitorbeat-asprof-<sha12>/libasyncProfiler.so 结尾，覆盖容器私有 mount namespace、
	// 同 namespace 的 chroot 前缀与被 tmpwatch 删掉三种情况。
	other        string
	otherInode   uint64
	otherDeleted bool
	// ownLoaded 表示已加载本版本内嵌库，ownDeleted 表示它在磁盘上的文件已被清理。
	ownLoaded  bool
	ownDeleted bool
	musl       bool
}

// add 汇总一行 maps，总是返回 true：每一行都要看到。
func (m *jvmMaps) add(line []byte) bool {
	m.lines++
	if !m.jvm && bytes.Contains(line, []byte("/libjvm.so")) && executor.IsLibJVMMapping(string(line)) {
		m.jvm = true
		// JDK 8 及更早的 libjvm.so 在 <JAVA_HOME>/jre/lib/<arch>/server/ 下，JDK 9 起去掉了 <arch> 这一层。
		m.jdk8 = bytes.Contains(line, []byte("/lib/amd64/server/")) || bytes.Contains(line, []byte("/lib/aarch64/server/"))
	}
	// JVM 对自己的 hsperfdata 是可写共享映射；jstat 一类工具读别的 JVM 时是只读映射，不能认错。
	if m.perfData == "" && bytes.Contains(line, []byte("/hsperfdata_")) && bytes.Contains(line, []byte(" rw-s ")) {
		address, _, _ := bytes.Cut(line, []byte{' '})
		m.perfData = string(address)
	}
	if bytes.Contains(line, []byte("/ld-musl-")) {
		m.musl = true
	}
	if !bytes.Contains(line, []byte("libasyncProfiler")) {
		return true
	}
	fields := strings.Fields(string(line))
	if len(fields) < 6 {
		return true
	}
	path, deleted := strings.CutSuffix(strings.Join(fields[5:], " "), " (deleted)")
	if strings.HasSuffix(path, m.own) {
		m.ownLoaded = true
		m.ownDeleted = m.ownDeleted || deleted
		return true
	}
	if m.other == "" {
		m.other, m.otherDeleted = path, deleted
		m.otherInode, _ = strconv.ParseUint(fields[4], 10, 64)
	}
	return true
}

// bundledLibraryWouldDuplicate 判断重新投放内嵌库是否会让 JVM 装进第二份：JVM 已加载的那份被
// 清理掉了（maps 标为 deleted），而 musl 只按 inode 认出已加载的库；glibc 先按路径名认，不受影响。
func (m *jvmMaps) bundledLibraryWouldDuplicate() bool {
	return m.ownDeleted && m.musl
}

// attachMechanismDisabled 判断 JVM 是否以 -XX:+DisableAttachMechanism 启动，以 JVM 自己公布的开关为准，读不到时才按命令行与
// 环境变量判断。后者只认常见写法，不展开 @argfile，也不处理引号；读不到时按未禁用处理，后续 attach 会给出真实结果。
// 这项检查不负责保住进程：看漏时捕获了 SIGQUIT 的 JVM 只在标准输出打一份线程栈，attach 随后超时失败；看错则会让能采的
// JVM 一直采不了，关闭资源保护也绕不过。
func attachMechanismDisabled(pid int32, maps *jvmMaps) bool {
	if allowed, known := publishedAttachSwitch(pid, maps.perfData); known {
		return !allowed
	}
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
	return attachDisabledByOptions(env, args, maps.jdk8)
}

// publishedAttachSwitch 读 JVM 自己公布的 attach 开关：hsperfdata 里 sun.rt.jvmCapabilities 的第一个字符，1 表示允许，0 表示
// 禁用，值紧跟在名字后面。JDK 的 attach API 也以它为准（MonitoredVmUtil.isAttachable）。JVM 关闭了 hsperfdata
// （-XX:-UsePerfData、-XX:+PerfDisableSharedMem）或内核没有 map_files 时读不到，known 为 false。
func publishedAttachSwitch(pid int32, perfData string) (allowed, known bool) {
	if perfData == "" {
		return false, false
	}
	raw, _, err := procfs.ReadBounded(pid, "map_files/"+perfData, maxProcArgsBytes)
	if err != nil {
		return false, false
	}
	_, capabilities, _ := bytes.Cut(raw, []byte("sun.rt.jvmCapabilities\x00"))
	switch {
	case bytes.HasPrefix(capabilities, []byte("1")):
		return true, true
	case bytes.HasPrefix(capabilities, []byte("0")):
		return false, true
	}
	return false, false
}

// attachDisabledByOptions 按 HotSpot 的生效顺序检查 -XX:[+-]DisableAttachMechanism：JAVA_TOOL_OPTIONS、
// JDK_JAVA_OPTIONS、命令行、_JAVA_OPTIONS，最后一次出现的为准。逐项完整比对，不做子串匹配。
// JDK_JAVA_OPTIONS 由 JDK 9 起的 java 启动器读取，JDK 8 忽略它。
func attachDisabledByOptions(env map[string]string, args []string, jdk8 bool) bool {
	tokens := strings.Fields(env["JAVA_TOOL_OPTIONS"])
	if !jdk8 {
		tokens = append(tokens, strings.Fields(env["JDK_JAVA_OPTIONS"])...)
	}
	tokens = append(tokens, launcherOptions(args)...)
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

// launcherOptions 返回 java 命令行里主类（或 -jar 的文件、-m 的模块）之前的部分，之后的是应用自己的参数，JVM 不读。
// 判定与 OpenJDK 启动器相同（libjli/args.c 的 checkArg）：第一个不以 - 开头、又不是上一个选项取值的参数就是主类。
// @argfile 里的选项不展开，它后面的参数仍按选项看。
func launcherOptions(args []string) []string {
	for i := 1; i < len(args); i++ {
		switch {
		case strings.HasPrefix(args[i], "--module="):
			return args[:i]
		case strings.HasPrefix(args[i], "-"), strings.HasPrefix(args[i], "@"), optionTakesValue(args[i-1]):
		default:
			return args[:i]
		}
	}
	return args
}

// optionTakesValue 判断 java 启动器的选项是否把下一个参数当作取值（libjli/java.c 的 IsWhiteSpaceOption）。
// -m 与 --module 的取值就是主模块，不算在内。
func optionTakesValue(option string) bool {
	switch option {
	case "-cp", "-classpath", "--class-path", "-p", "--module-path", "--upgrade-module-path", "--add-modules",
		"--limit-modules", "--add-exports", "--add-opens", "--add-reads", "--patch-module", "--enable-native-access", "--source":
		return true
	}
	return false
}
