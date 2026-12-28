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
	"net"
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

// quitTrappingShell 是一个捕获 SIGQUIT 的 shell，不是 JVM。
func quitTrappingShell(t *testing.T, env []string, args ...string) *exec.Cmd {
	t.Helper()
	return executortest.StartProcess(t, env, "sh", append([]string{"-c", quitTrappingScript, "sh"}, args...)...)
}

const quitTrappingScript = "trap : QUIT; while :; do sleep 1; done"

// fakeJVM 启动一个冒充 JVM 的进程：把 program 复制成名为 libjvm.so 的文件来执行，maps 里就有
// libjvm.so 的映射，预检据此认作 JVM。
func fakeJVM(t *testing.T, env []string, program string, args ...string) *exec.Cmd {
	t.Helper()
	path, err := exec.LookPath(program)
	if err != nil {
		t.Fatal(err)
	}
	return executortest.StartProcessAs(t, env, copyAsLibJVM(t, path, "libjvm.so"), program, args...)
}

// fakeJava 启动一个命令行与真实 java 进程相同的目标：测试二进制以 java 为 argv[0] 运行（见 TestMain），libjvm 是它
// 冒充的 libjvm.so 在 JDK 目录里的位置。Go 程序捕获 SIGQUIT，能通过信号检查。
func fakeJava(t *testing.T, libjvm string, env []string, args ...string) *exec.Cmd {
	t.Helper()
	return executortest.StartProcessAs(t, env, copyAsLibJVM(t, "/proc/self/exe", libjvm), "java", args...)
}

// perfDataEnv 让冒充 JVM 的进程映射一份 hsperfdata，值为 "own:<路径>"（像 JVM 对自己的文件那样可写）或
// "attached:<路径>"（像 jstat 读别的 JVM 那样只读）。
const perfDataEnv = "FAKE_JVM_PERF_DATA"

func init() {
	kind, path, ok := strings.Cut(os.Getenv(perfDataEnv), ":")
	if os.Args[0] != "java" || !ok {
		return
	}
	prot := unix.PROT_READ
	if kind == "own" {
		prot |= unix.PROT_WRITE
	}
	file, err := os.OpenFile(path, os.O_RDWR, 0)
	if err == nil {
		_, err = unix.Mmap(int(file.Fd()), 0, os.Getpagesize(), prot, unix.MAP_SHARED)
	}
	if err != nil {
		panic(err)
	}
}

// copyAsLibJVM 把可执行文件 program 复制到临时目录下的 relative，返回复制后的路径。
func copyAsLibJVM(t *testing.T, program, relative string) string {
	t.Helper()
	content, err := os.ReadFile(program)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), relative)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, content, 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// quitTrappingJVM 是一个像 JVM 一样捕获 SIGQUIT 的目标，attach 安全检查据此放行。
func quitTrappingJVM(t *testing.T, env []string, args ...string) *exec.Cmd {
	t.Helper()
	return fakeJVM(t, env, "sh", append([]string{"-c", quitTrappingScript, "sh"}, args...)...)
}

// loadedAsyncProfilerJVM 是一个已经加载了另一份 async-profiler 的目标：内嵌库复制到别的
// 路径，经 LD_PRELOAD 装进捕获 SIGQUIT 的假 JVM，返回目标与那份库的路径。
func loadedAsyncProfilerJVM(t *testing.T) (*exec.Cmd, string) {
	t.Helper()
	bundle, err := asyncprofiler.Load()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), asyncprofiler.LibraryName)
	if err := os.WriteFile(path, bundle.Library, 0o644); err != nil {
		t.Fatal(err)
	}
	return quitTrappingJVM(t, []string{"LD_PRELOAD=" + path}), path
}

func TestOtherAsyncProfiler(t *testing.T) {
	own := "/tmp/bkmonitorbeat-asprof-0123456789ab/libasyncProfiler.so"
	for _, test := range []struct {
		name        string
		maps        string
		want        string
		wantInode   uint64
		wantDeleted bool
		wantOwn     bool
	}{
		{name: "none loaded", maps: "7f00-7f01 r-xp 00000000 08:01 1 /usr/lib/jvm/lib/server/libjvm.so\n"},
		{name: "own library in a container", maps: "7f00-7f01 r-xp 00000000 08:01 2 " + own + "\n", wantOwn: true},
		{name: "own library under a chroot, deleted by tmpwatch", maps: "7f00-7f01 r-xp 00000000 08:01 2 /data/chroot" + own + " (deleted)\n", wantOwn: true},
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
			maps := scanJVMMaps(test.maps, own)
			if maps.other != test.want || maps.otherInode != test.wantInode || maps.otherDeleted != test.wantDeleted {
				t.Fatalf("other async-profiler = %q, %d, %t, want %q, %d, %t",
					maps.other, maps.otherInode, maps.otherDeleted, test.want, test.wantInode, test.wantDeleted)
			}
			if maps.ownLoaded != test.wantOwn {
				t.Fatalf("ownLoaded = %t, want %t", maps.ownLoaded, test.wantOwn)
			}
		})
	}
}

// scanJVMMaps 把一段 maps 文本逐行交给 jvmMaps，与预检读 /proc/<pid>/maps 的方式相同。
func scanJVMMaps(text, own string) jvmMaps {
	maps := jvmMaps{own: own}
	for _, line := range strings.Split(strings.TrimSuffix(text, "\n"), "\n") {
		maps.add([]byte(line))
	}
	return maps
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
			if got := scanJVMMaps(test.maps, own); got.bundledLibraryWouldDuplicate() != test.want {
				t.Fatalf("bundledLibraryWouldDuplicate() = %t, want %t", !test.want, test.want)
			}
		})
	}
}

func TestAttachDisabledByOptions(t *testing.T) {
	const on, off = "-XX:+DisableAttachMechanism", "-XX:-DisableAttachMechanism"
	for _, test := range []struct {
		name string
		env  map[string]string
		args []string
		jdk8 bool
		want bool
	}{
		{name: "command line", args: []string{"java", "-Xmx1g", on, "Main"}, want: true},
		{name: "command line overrides JAVA_TOOL_OPTIONS", env: map[string]string{"JAVA_TOOL_OPTIONS": on}, args: []string{"java", off, "Main"}},
		{name: "_JAVA_OPTIONS overrides the command line", env: map[string]string{"_JAVA_OPTIONS": off}, args: []string{"java", on, "Main"}},
		{name: "JDK_JAVA_OPTIONS", env: map[string]string{"JDK_JAVA_OPTIONS": "-Xmx1g " + on}, args: []string{"java", "Main"}, want: true},
		{name: "JDK 8 ignores JDK_JAVA_OPTIONS", env: map[string]string{"JDK_JAVA_OPTIONS": on}, args: []string{"java", "Main"}, jdk8: true},
		{name: "JDK 8 reads JAVA_TOOL_OPTIONS", env: map[string]string{"JAVA_TOOL_OPTIONS": on}, args: []string{"java", "Main"}, jdk8: true, want: true},
		{name: "only whole tokens count", args: []string{"java", on + "X", "Main"}},

		// 主类之后是应用自己的参数。
		{name: "after the main class", args: []string{"java", "-cp", "app.jar", "Main", on}},
		{name: "after the main class, JVM option before it", args: []string{"java", on, "Main", off}, want: true},
		{name: "after the -jar file", args: []string{"java", "-jar", "app.jar", on}},
		{name: "between -jar and its file", args: []string{"java", "-jar", on, "app.jar"}, want: true},
		{name: "after the main module", args: []string{"java", "-p", "mods", "-m", "app/Main", on}},
		{name: "after --module=", args: []string{"java", "--module=app/Main", on}},
		{name: "after a source file", args: []string{"java", "--source", "17", "Main.java", on}},
		{name: "an option value is not the main class",
			args: []string{"java", "-cp", "a.jar:b.jar", "--add-opens", "java.base/java.lang=ALL-UNNAMED", on, "Main"}, want: true},
		{name: "after an argument file", args: []string{"java", "@jvm.options", on, "Main"}, want: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := attachDisabledByOptions(test.env, test.args, test.jdk8); got != test.want {
				t.Fatalf("attachDisabledByOptions() = %t, want %t", got, test.want)
			}
		})
	}
}

func TestJVMMapsRecognizesTheJDK8Layout(t *testing.T) {
	for path, want := range map[string]bool{
		"/usr/lib/jvm/java-8-openjdk-amd64/jre/lib/amd64/server/libjvm.so":            true,
		"/usr/lib/jvm/java-1.8.0/jre/lib/aarch64/server/libjvm.so;5f0c1d2e (deleted)": true,
		"/opt/jre8/lib/amd64/server/libjvm.so (deleted)":                              true,
		"/usr/lib/jvm/java-17-openjdk-amd64/lib/server/libjvm.so":                     false,
		"/usr/lib/aarch64-linux-gnu/jvm/java-11-openjdk-arm64/lib/server/libjvm.so":   false,
	} {
		if maps := scanJVMMaps("7f00-7f01 r-xp 00000000 08:01 1 "+path+"\n", ""); !maps.jvm || maps.jdk8 != want {
			t.Errorf("%s: jvm = %t, jdk8 = %t, want true, %t", path, maps.jvm, maps.jdk8, want)
		}
	}
}

// 以 JVM 自己公布的开关为准，读不到时才按参数判断。
func TestAttachSwitchPublishedByTheJVM(t *testing.T) {
	executortest.RequireRoot(t) // 打开 map_files 需要 CAP_SYS_ADMIN
	const disable = "-XX:+DisableAttachMechanism"
	quoted := `JAVA_TOOL_OPTIONS=-Dqa.desc="alpha ` + disable + ` omega"`
	quotedSwitch := `JAVA_TOOL_OPTIONS="` + disable + `"`
	for _, test := range []struct {
		name string
		// perfData 是映射方式，capabilities 是文件里 sun.rt.jvmCapabilities 的值。
		perfData, capabilities string
		env                    string
		args                   []string
		rejected               bool
	}{
		{name: "allowed", perfData: "own", capabilities: "1100", args: []string{"Main"}},
		{name: "allowed, quoted property value", perfData: "own", capabilities: "1100", env: quoted, args: []string{"Main"}},
		{name: "allowed, main class in an argument file", perfData: "own", capabilities: "1100", args: []string{"@start.args", disable}},
		{name: "disabled", perfData: "own", capabilities: "0100", args: []string{disable, "Main"}, rejected: true},
		{name: "disabled by a quoted option", perfData: "own", capabilities: "0100", env: quotedSwitch, args: []string{"Main"}, rejected: true},
		{name: "disabled in an argument file", perfData: "own", capabilities: "0100", args: []string{"@jvm.args", "Main"}, rejected: true},

		// 读不到或认不出时按参数判断。
		{name: "unknown value", perfData: "own", capabilities: "?", args: []string{disable, "Main"}, rejected: true},
		{name: "no perf data", args: []string{disable, "Main"}, rejected: true},
		{name: "another JVM allows attach", perfData: "attached", capabilities: "1100", args: []string{disable, "Main"}, rejected: true},
		{name: "another JVM disables attach", perfData: "attached", capabilities: "0100", args: []string{"Main"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			env := []string{test.env}
			if test.perfData != "" {
				path := filepath.Join(t.TempDir(), "hsperfdata_root", "1")
				content := make([]byte, os.Getpagesize())
				copy(content[100:], "sun.rt.jvmCapabilities\x00"+test.capabilities+"\x00")
				if err := os.Mkdir(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, content, 0o600); err != nil {
					t.Fatal(err)
				}
				env = append(env, perfDataEnv+"="+test.perfData+":"+path)
			}
			pid := int32(fakeJava(t, "lib/server/libjvm.so", env, test.args...).Process.Pid)
			// 等目标映射好 hsperfdata。
			for deadline := time.Now().Add(5 * time.Second); test.perfData != "" && time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
				if maps, _ := os.ReadFile(procfs.Path(pid, "maps")); strings.Contains(string(maps), "/hsperfdata_") {
					break
				}
			}
			identity, err := procfs.Inspect(pid)
			if err != nil {
				t.Fatal(err)
			}
			_, _, err = checkJavaAttachSafety(pid, identity, "/libasyncProfiler.so")
			if rejected := err != nil && strings.Contains(err.Error(), "DisableAttachMechanism"); rejected != test.rejected || err != nil && !rejected {
				t.Fatalf("checkJavaAttachSafety() = %v, want rejected = %t", err, test.rejected)
			}
		})
	}
}

func TestCheckJavaAttachSafety(t *testing.T) {
	own := "/tmp/bkmonitorbeat-asprof-0123456789ab/libasyncProfiler.so"
	check := func(t *testing.T, cmd *exec.Cmd) (string, bool, error) {
		t.Helper()
		pid := int32(cmd.Process.Pid)
		identity, err := procfs.Inspect(pid)
		if err != nil {
			t.Fatal(err)
		}
		return checkJavaAttachSafety(pid, identity, own)
	}

	// PID 已被复用成捕获 SIGQUIT 的非 JVM 进程（如 Go 程序，收到 SIGQUIT 会退出）：在同一次
	// 身份检查里确认 libjvm.so，按已退出处理。
	if _, _, err := check(t, quitTrappingShell(t, nil)); !errors.Is(err, procfs.ErrExited) || !strings.Contains(err.Error(), "libjvm.so") {
		t.Fatalf("a process that is not a JVM must be treated as the target having exited, got %v", err)
	}
	// 不捕获 SIGQUIT 时即使 attach socket 存在也跳过：jattach 找 socket 的规则与 Beat 不同，
	// 找不到就会发 SIGQUIT。
	sleeper := fakeJVM(t, nil, "sleep", "30")
	listener, err := net.Listen("unix", filepath.Join("/tmp", ".java_pid"+strconv.Itoa(sleeper.Process.Pid)))
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	if _, _, err := check(t, sleeper); err == nil || !strings.Contains(err.Error(), "SIGQUIT") {
		t.Fatalf("a process without a SIGQUIT handler must be skipped even with an attach socket, got %v", err)
	}
	if library, loaded, err := check(t, quitTrappingJVM(t, nil)); err != nil || library != "" || loaded {
		t.Fatalf("a process handling SIGQUIT must pass with the bundled library, got %q, %t, %v", library, loaded, err)
	}
	// 命令行与环境变量都从目标的 /proc 读：真正禁用了 attach 的跳过，JVM 不读的地方出现同样的字样不影响采集。
	const jdk8, jdk17 = "jre/lib/amd64/server/libjvm.so", "lib/server/libjvm.so"
	const disable = "-XX:+DisableAttachMechanism"
	for _, disabled := range []*exec.Cmd{
		fakeJava(t, jdk8, nil, disable, "-cp", "app.jar", "Main"),
		fakeJava(t, jdk17, []string{"JDK_JAVA_OPTIONS=" + disable}, "-cp", "app.jar", "Main"),
	} {
		if _, _, err := check(t, disabled); err == nil || !strings.Contains(err.Error(), "DisableAttachMechanism") {
			t.Fatalf("a JVM with attach disabled must be skipped, got %v", err)
		}
	}
	for _, enabled := range []*exec.Cmd{
		fakeJava(t, jdk17, nil, "-cp", "app.jar", "Main", disable),
		fakeJava(t, jdk8, []string{"JDK_JAVA_OPTIONS=" + disable}, "-cp", "app.jar", "Main"),
	} {
		if _, _, err := check(t, enabled); err != nil {
			t.Fatalf("a JVM that allows attach must pass, got %v", err)
		}
	}

	// 已加载别的 async-profiler 时交给它；它的库文件被替换后按路径 load 可能装进第二份，只能跳过。
	target, path := loadedAsyncProfilerJVM(t)
	if library, loaded, err := check(t, target); err != nil || library != path || !loaded {
		t.Fatalf("checkJavaAttachSafety() = %q, %t, %v, want the loaded library %s", library, loaded, err, path)
	}
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+".new", content, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path+".new", path); err != nil {
		t.Fatal(err)
	}
	if _, _, err := check(t, target); err == nil || !strings.Contains(err.Error(), "deleted or replaced") {
		t.Fatalf("a replaced library must not be reused, got %v", err)
	}
}

// 排队等名额期间 PID 可能被复用：load 拿到名额后、启动 asprof 之前重新核对，不安全时不发
// 命令，jattach 也就不会发 SIGQUIT。
func TestLoadRechecksTheTargetBeforeRunningAsprof(t *testing.T) {
	calls := filepath.Join(t.TempDir(), "calls")
	asprof := filepath.Join(t.TempDir(), "asprof")
	if err := os.WriteFile(asprof, []byte("#!/bin/sh\necho \"$@\" >> "+calls+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	session := &javaSession{ctx: context.Background(), asprof: asprof, commands: make(chan struct{}, 1)}
	load := func(t *testing.T, cmd *exec.Cmd, mutate func(*procfs.Identity)) error {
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
		mutate(&identity)
		return session.load(context.Background(), pid, identity, tmp, "/tmp/libasyncProfiler.so", "stop,jfr,file=/tmp/x.jfr")
	}

	// starttime 对不上：PID 已被其他进程复用。
	if err := load(t, quitTrappingShell(t, nil), func(identity *procfs.Identity) { identity.Starttime = "0" }); !errors.Is(err, procfs.ErrExited) {
		t.Fatalf("load() on a reused pid = %v, want ErrExited", err)
	}
	// 以此刻的信号处置为准：没有捕获 SIGQUIT 时不发命令，即使 attach socket 存在。
	sleeper := executortest.StartProcess(t, nil, "sleep", "30")
	if err := load(t, sleeper, func(identity *procfs.Identity) { identity.SigQuitCaught = true }); err == nil || !strings.Contains(err.Error(), "SIGQUIT") {
		t.Fatalf("load() on a target that does not handle SIGQUIT = %v, want it refused", err)
	}
	if _, err := os.Stat(calls); !os.IsNotExist(err) {
		t.Fatalf("asprof must not run when the target fails the re-check, stat error = %v", err)
	}
	if err := sleeper.Process.Signal(syscall.Signal(0)); err != nil {
		t.Fatalf("the target must not be signalled: %v", err)
	}
	if err := load(t, quitTrappingShell(t, nil), func(*procfs.Identity) {}); err != nil {
		t.Fatalf("load() on a target that passes the re-check = %v", err)
	}
	if raw, _ := os.ReadFile(calls); len(strings.Split(strings.TrimSpace(string(raw)), "\n")) != 1 {
		t.Fatalf("asprof calls = %q, want exactly the one that passed the re-check", raw)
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
	// 目标的 /tmp 就是这里的 /tmp，在内存里时预检会跳过目标。
	var tmpFS unix.Statfs_t
	if err := unix.Statfs("/tmp", &tmpFS); err != nil || tmpFS.Type == unix.TMPFS_MAGIC {
		t.Skipf("/tmp is tmpfs or unreadable here (%v), Java targets would be skipped", err)
	}
	target := quitTrappingJVM(t, nil)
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

// profileAppearsProbe 只在运行目录里出现 profile.pprof 之后才报磁盘用量达到配额，内存始终充足。
type profileAppearsProbe struct{ quota uint64 }

func (profileAppearsProbe) MemoryAvailableBytes() (uint64, error) { return 64 << 30, nil }

func (profileAppearsProbe) MemoryLimitBytes() uint64 { return 0 }

func (p profileAppearsProbe) DirectoryUsageBytes(path string) (uint64, error) {
	if _, err := os.Stat(filepath.Join(path, "profile.pprof")); err == nil {
		return p.quota, nil
	}
	return 0, nil
}

// 转换出的 pprof 超出磁盘配额：写出之后同步复查，以 disk_limit 收敛、不留产物。巡检间隔设成 1 小时，
// 只有同步复查能发现。
func TestRunJavaChecksDiskQuotaAfterProfileIsWritten(t *testing.T) {
	f := newJavaRunFixture(t, loadJFRFixture(t), 1)
	original := executor.DefaultResourceGuard
	executor.DefaultResourceGuard = executor.NewResourceGuardWithProbe(profileAppearsProbe{quota: 1 << 20}, time.Hour)
	t.Cleanup(func() {
		executor.DefaultResourceGuard.Close()
		executor.DefaultResourceGuard = original
	})
	f.conf.ResourceGuardConfig = configs.ActiveProfileResourceGuardConfig{AutoStopOnResourcePressure: true, MaxDiskUsage: 1}

	result, err := RunJava(context.Background(), f.conf, f.req)
	if !errors.Is(err, executor.ErrDiskLimit) || result.Success || result.ProfilePath != "" {
		t.Fatalf("RunJava() = %+v, %v; want disk_limit without a profile", result, err)
	}
	if _, err := os.Stat(filepath.Join(f.req.RunDir, "profile.pprof")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the oversized profile must be removed: %v", err)
	}
	assertNoTargetLeftovers(t)
}

// JVM 里已经有别的 async-profiler 时把命令交给它：不投放内嵌库，start 与 stop 都用它的路径。
func TestRunJavaReusesTheLoadedAsyncProfiler(t *testing.T) {
	f := newJavaRunFixture(t, loadJFRFixture(t), 1)
	target, loaded := loadedAsyncProfilerJVM(t)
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

// 选择器确认过的 PID 已被复用成捕获 SIGQUIT 的非 JVM 进程：预检确认不到 libjvm.so，不发任何
// 命令，按采集开始前已退出处理。
func TestRunJavaSkipsAPIDThatIsNoLongerAJVM(t *testing.T) {
	f := newJavaRunFixture(t, loadJFRFixture(t), 1)
	shell := quitTrappingShell(t, nil)
	f.req.JavaProcesses = []executor.JavaProcess{{PID: int32(shell.Process.Pid), Comm: "sh"}}
	_, err := RunJava(context.Background(), f.conf, f.req)
	if !errors.Is(err, executor.ErrNoTargetProcess) || !strings.Contains(err.Error(), "exited before profiling started") {
		t.Fatalf("RunJava() error = %v, want the target counted as exited before start", err)
	}
	if _, err := os.Stat(f.calls); !os.IsNotExist(err) {
		t.Fatalf("asprof must not run against a process that is not a JVM, stat error = %v", err)
	}
	if err := shell.Process.Signal(syscall.Signal(0)); err != nil {
		t.Fatalf("the process must not be signalled: %v", err)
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

// 录制期间 JFR 超出为它预留的体积时提前 stop 并删除，不等到采集时长结束、也不取回。
func TestRunJavaStopsARecordingThatOutgrowsItsBudget(t *testing.T) {
	interval := javaRecordingCheckInterval
	javaRecordingCheckInterval = 100 * time.Millisecond
	t.Cleanup(func() { javaRecordingCheckInterval = interval })
	// 10 秒的录制按 16 MiB 预留，假 JFR 一启动就比它大。
	f := newJavaRunFixture(t, make([]byte, estimateRecordingBytes(10)+1), 10)
	f.conf.ResourceGuardConfig.AutoStopOnResourcePressure = true
	useTargetMemory(t, 1<<30)
	started := time.Now()
	_, err := RunJava(context.Background(), f.conf, f.req)
	if !errors.Is(err, executor.ErrJavaAttach) || !strings.Contains(err.Error(), "stopped early") {
		t.Fatalf("RunJava() error = %v, want an attach failure for the oversized recording", err)
	}
	if elapsed := time.Since(started); elapsed > 5*time.Second {
		t.Fatalf("RunJava() took %s, the recording must be stopped before the window ends", elapsed)
	}
	raw, _ := os.ReadFile(f.calls)
	if lines := strings.Split(strings.TrimSpace(string(raw)), "\n"); len(lines) != 2 || !strings.Contains(lines[1], " stop,jfr,file=") {
		t.Fatalf("asprof calls = %q, want start and an early stop", lines)
	}
	assertNoTargetLeftovers(t)
}

// finish 按逐 JVM 的结果收敛主机结果，对应 README 的终态表。
// 单个 JFR 的体积上限只在开启资源保护时生效。
func TestFetchLimitsTheRecordingOnlyWithTheGuardOn(t *testing.T) {
	dir := t.TempDir()
	const name = "large.jfr"
	if err := os.WriteFile(filepath.Join(dir, name), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(filepath.Join(dir, name), maxJavaRecordingBytes+1); err != nil {
		t.Fatal(err)
	}
	session := &javaSession{conf: configs.NewActiveProfileTaskConfig(), req: executor.Request{RunDir: t.TempDir()}}
	for _, protected := range []bool{true, false} {
		session.conf.ResourceGuardConfig.AutoStopOnResourcePressure = protected
		_, err := session.fetch(1, procfs.Identity{EUID: uint32(os.Geteuid())}, executortest.OpenDirFD(t, dir), name)
		if protected != (err != nil && strings.Contains(err.Error(), "larger than the 256 MB limit")) || (!protected && err != nil) {
			t.Errorf("fetch() of an oversized recording with the guard on=%t: %v", protected, err)
		}
	}
}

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
	overflowed := target(6, javaCollected, "")
	overflowed.samples, overflowed.overflow = 100, 40
	barelyOverflowed := target(7, javaCollected, "")
	barelyOverflowed.samples, barelyOverflowed.overflow = 100, 4

	for _, test := range []struct {
		name             string
		outcomes         []javaTargetOutcome
		samples          int64
		wantErr          error
		wantCollected    []int32
		wantAttachFailed bool
		wantMessage      string
		wantNotice       string
	}{
		{name: "every JVM collected, idle ones included", outcomes: []javaTargetOutcome{collected, idle}, samples: 10,
			wantCollected: []int32{1, 2}},
		// 成功终态只带 Notice，部分成功带 Message，两处都要看得到。
		{name: "call stacks overflowed", outcomes: []javaTargetOutcome{overflowed, barelyOverflowed}, samples: 200,
			wantCollected: []int32{6, 7}, wantMessage: "shown as storage_overflow (pid 6 (java) 40%)",
			wantNotice: "shown as storage_overflow (pid 6 (java) 40%)"},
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
			if (test.wantNotice == "") != (result.Notice == "") || !strings.Contains(result.Notice, test.wantNotice) {
				t.Fatalf("notice = %q, want %q", result.Notice, test.wantNotice)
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
