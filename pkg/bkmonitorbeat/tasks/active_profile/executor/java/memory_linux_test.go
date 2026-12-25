// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License");

//go:build linux

package java

import (
	"bytes"
	"context"
	"debug/elf"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/tasks/active_profile/executor"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/tasks/active_profile/executor/internal/executortest"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/tasks/active_profile/executor/procfs"
)

func TestTargetMemoryError(t *testing.T) {
	const need = 66 << 20
	container := executor.MemoryRoom{Cgroup: "/sys/fs/cgroup/pod", Limit: 1 << 30}
	for _, test := range []struct {
		name      string
		room      executor.MemoryRoom
		available uint64
		reserved  uint64
		wantErr   string
	}{
		// 采集占 66 MB，之外还要给业务留 64 MB。
		{name: "exactly enough", room: container, available: 130 << 20},
		{name: "short", room: container, available: 129 << 20,
			wantErr: "the JVM has 129 MB of memory left under its 1024 MB cgroup limit, less than the 130 MB profiling needs"},
		{name: "enough after reservations", room: container, available: 230 << 20, reserved: 100 << 20},
		{name: "short after reservations", room: container, available: 229 << 20, reserved: 100 << 20,
			wantErr: "(100 MB of it reserved by other recordings)"},
		{name: "short on the host", available: 100 << 20, wantErr: "the host has 100 MB of memory available"},
	} {
		t.Run(test.name, func(t *testing.T) {
			test.room.Available = test.available
			err := targetMemoryError(test.room, test.reserved, need)
			switch {
			case test.wantErr == "" && err != nil:
				t.Fatalf("targetMemoryError() = %v, want nil", err)
			case test.wantErr != "" && (err == nil || !strings.Contains(err.Error(), test.wantErr)):
				t.Fatalf("targetMemoryError() = %v, want an error containing %q", err, test.wantErr)
			}
			if err != nil && len(err.Error()) > maxJavaReasonBytes {
				t.Fatalf("the reason is %d bytes and would be truncated in the message", len(err.Error()))
			}
		})
	}
}

// 本地库的符号会被 async-profiler 全部读进 JVM，memlimit 管不到，预检必须把它们算进去。
func TestNativeSymbolBytesCountsMappedLibraries(t *testing.T) {
	symbols := []executortest.ELFSymbol{executortest.ELFFunction("engine_run", 0x401100, 0x10), executortest.ELFFunction("engine_stop", 0x401200, 0x10)}
	complete := executortest.WriteELF(t, symbols...)
	assertMappedSymbolBytes(t, complete)

	// 剥离过的库自己没有符号，async-profiler 改读旁边的 debuginfo。
	stripped := filepath.Join(filepath.Dir(complete), "libstripped.so")
	content := executortest.BuildStrippedELF(t, elf.ELFCLASS64, binary.LittleEndian, nil, filepath.Base(complete))
	if err := os.WriteFile(stripped, content, 0o755); err != nil {
		t.Fatal(err)
	}
	assertMappedSymbolBytes(t, stripped)
}

func assertMappedSymbolBytes(t *testing.T, path string) {
	t.Helper()
	pid := int32(os.Getpid())
	before, err := nativeSymbolBytes(pid)
	if err != nil {
		t.Fatal(err)
	}
	library, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer library.Close()
	mapping, err := unix.Mmap(int(library.Fd()), 0, 4096, unix.PROT_READ|unix.PROT_EXEC, unix.MAP_PRIVATE)
	if err != nil {
		t.Skipf("executable mappings are not allowed here: %v", err)
	}
	defer unix.Munmap(mapping)
	after, err := nativeSymbolBytes(pid)
	if err != nil {
		t.Fatal(err)
	}
	// 符号表各有一个空项，字符串表各以 0 开头：.symtab 3 项、.dynsym 1 项，每项 24 字节。
	const entries, names = (3 + 1) * 24, 1 + len("engine_run\x00engine_stop\x00") + 1
	if got, want := after-before, uint64(4*entries+names); got != want {
		t.Fatalf("mapping the library adds %d bytes, want %d", got, want)
	}
}

func TestReserveTargetMemory(t *testing.T) {
	pid := int32(os.Getpid())
	identity, err := procfs.Inspect(pid)
	if err != nil {
		t.Fatal(err)
	}
	memory, release, err := reserveTargetMemory(pid, identity, false)
	if err != nil {
		t.Skipf("not enough memory here to admit a target: %v", err)
	}
	room, err := memory.Room()
	if err != nil {
		t.Fatal(err)
	}
	if got := reservedOn(targetMemory, room.Cgroup); got < javaAgentBytes {
		t.Fatalf("reserved %d bytes, want at least %d", got, javaAgentBytes)
	}
	release()
	release()
	if got := reservedOn(targetMemory, room.Cgroup); got != 0 {
		t.Fatalf("%d bytes still reserved after releasing twice", got)
	}

	exited := executortest.StartProcess(t, nil, "sleep", "60")
	_ = exited.Process.Kill()
	_, _ = exited.Process.Wait()
	if _, _, err := reserveTargetMemory(int32(exited.Process.Pid), procfs.Identity{}, false); !errors.Is(err, procfs.ErrExited) {
		t.Fatalf("reserveTargetMemory() = %v for an exited process, want ErrExited", err)
	}
}

// 采过一次之后才加载的库要重新估算：开始录制的瞬间就会读入它的全部符号，录制期间的复查来不及。
func TestReserveTargetMemoryCountsLibrariesLoadedSinceTheLastRecording(t *testing.T) {
	useTargetMemory(t, 1<<30)
	pid := int32(os.Getpid())
	identity, err := procfs.Inspect(pid)
	if err != nil {
		t.Fatal(err)
	}
	reserved := func(identity procfs.Identity) uint64 {
		t.Helper()
		_, release, err := reserveTargetMemory(pid, identity, true)
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		return reservedOn(targetMemory, "/sys/fs/cgroup/pod")
	}
	before, err := nativeSymbolBytes(pid)
	if err != nil {
		t.Fatal(err)
	}
	symbolsRead.set(pid, identity, before)
	if got := reserved(identity); got != 0 {
		t.Fatalf("reserved %d bytes with no new library, want 0", got)
	}

	library, err := os.Open(executortest.WriteELF(t, executortest.ELFFunction("engine_run", 0x401100, 0x10)))
	if err != nil {
		t.Fatal(err)
	}
	defer library.Close()
	mapping, err := unix.Mmap(int(library.Fd()), 0, 4096, unix.PROT_READ|unix.PROT_EXEC, unix.MAP_PRIVATE)
	if err != nil {
		t.Skipf("executable mappings are not allowed here: %v", err)
	}
	defer unix.Munmap(mapping)
	after, err := nativeSymbolBytes(pid)
	if err != nil {
		t.Fatal(err)
	}
	if got := reserved(identity); after == before || got != after-before {
		t.Fatalf("reserved %d bytes, want the %d bytes of the new library", got, after-before)
	}
	// PID 被复用成另一个 JVM 时记录作废。
	identity.Starttime += "0"
	if got := reserved(identity); got != after {
		t.Fatalf("reserved %d bytes for another process, want all %d bytes", got, after)
	}
}

type fakeTargetMemory struct {
	rooms []uint64
	reads int
}

// Room 依次返回 rooms，读完后停在最后一个。
func (m *fakeTargetMemory) Room() (executor.MemoryRoom, error) {
	room := m.rooms[min(m.reads, len(m.rooms)-1)]
	m.reads++
	return executor.MemoryRoom{Available: room, Cgroup: "/sys/fs/cgroup/pod", Limit: 1 << 30}, nil
}

func useTargetMemory(t *testing.T, rooms ...uint64) {
	t.Helper()
	original := openTargetMemory
	openTargetMemory = func(int32) (memoryReader, error) { return &fakeTargetMemory{rooms: rooms}, nil }
	t.Cleanup(func() { openTargetMemory = original })
}

// 余量放不下 async-profiler 的 JVM 直接跳过：不投放库、不发任何命令与信号，也不留下预留。
func TestRunJavaSkipsAJVMNearItsMemoryLimit(t *testing.T) {
	f := newJavaRunFixture(t, loadJFRFixture(t), 1)
	f.conf.ResourceGuardConfig.AutoStopOnResourcePressure = true
	useTargetMemory(t, 100<<20)
	_, err := RunJava(context.Background(), f.conf, f.req)
	if !errors.Is(err, executor.ErrJavaAttach) || !strings.Contains(err.Error(), "the JVM has 100 MB of memory left under its 1024 MB cgroup limit") {
		t.Fatalf("RunJava() error = %v, want the JVM skipped for its memory headroom", err)
	}
	if _, err := os.Stat(f.calls); !os.IsNotExist(err) {
		t.Fatalf("asprof must not run against a JVM without headroom, stat error = %v", err)
	}
	if err := syscall.Kill(int(f.req.JavaProcesses[0].PID), 0); err != nil {
		t.Fatalf("the JVM must not be signalled: %v", err)
	}
	if len(targetMemory.reserved) != 0 {
		t.Fatalf("reservations left behind: %v", targetMemory.reserved)
	}
	assertNoTargetLeftovers(t)
}

// 采过一次的 JVM 再采时只要求给业务留的那部分内存：async-profiler 与已经读入的符号都不在余量里了，再要求一遍的话，
// 余量不大的 JVM 采过一次之后就再也采不了。没有采过的记录时分不出哪些库是新的，按全部库算。
func TestRunJavaNeedsLessHeadroomOnceProfiled(t *testing.T) {
	f := newJavaRunFixture(t, loadJFRFixture(t), 1)
	f.conf.ResourceGuardConfig.AutoStopOnResourcePressure = true
	target, _ := loadedAsyncProfilerJVM(t)
	f.req.JavaProcesses = []executor.JavaProcess{{PID: int32(target.Process.Pid), Comm: "sh"}}
	run := func(room uint64) error {
		useTargetMemory(t, room)
		_, err := RunJava(context.Background(), f.conf, f.req)
		return err
	}

	if err := run(javaMemoryReserveBytes); err == nil || !strings.Contains(err.Error(), "used by async-profiler inside the JVM") {
		t.Fatalf("first run with 64 MB left = %v, want it refused because the symbols already read are unknown", err)
	}
	if err := run(1 << 30); err != nil {
		t.Fatal(err)
	}
	if err := run(javaMemoryReserveBytes); err != nil {
		t.Fatalf("next run with 64 MB left = %v, want it admitted", err)
	}
	if err := run(javaMemoryReserveBytes - 1); err == nil ||
		!strings.Contains(err.Error(), "the JVM has 63 MB of memory left under its 1024 MB cgroup limit, less than the 64 MB kept for the application") {
		t.Fatalf("next run with 63 MB left = %v, want it refused", err)
	}
	if len(targetMemory.reserved) != 0 {
		t.Fatalf("reservations left behind: %v", targetMemory.reserved)
	}
	assertNoTargetLeftovers(t)
}

// 关闭"资源不足时停止"表示无条件采集：不看目标还剩多少内存，不限制 async-profiler 占用的内存，JFR 超出估算的体积也
// 录满整个时长。
func TestRunJavaIsUnconditionalWithTheGuardOff(t *testing.T) {
	interval := javaRecordingCheckInterval
	javaRecordingCheckInterval = 100 * time.Millisecond
	t.Cleanup(func() { javaRecordingCheckInterval = interval })
	chunk := loadJFRFixture(t)
	f := newJavaRunFixture(t, bytes.Repeat(chunk, int(estimateRecordingBytes(1))/len(chunk)+1), 1)
	useTargetMemory(t, 0)
	result, err := RunJava(context.Background(), f.conf, f.req)
	if err != nil || !result.Success {
		t.Fatalf("RunJava() = %+v, %v, want the JVM profiled regardless of its headroom and the recording size", result, err)
	}
	if len(targetTmpSpace.reserved) != 0 {
		t.Fatalf("/tmp space reserved with the guard off: %v", targetTmpSpace.reserved)
	}
	raw, _ := os.ReadFile(f.calls)
	if strings.Contains(string(raw), "memlimit") {
		t.Fatalf("asprof calls = %q, want no memory limit", raw)
	}
	if len(targetMemory.reserved) != 0 {
		t.Fatalf("reservations left behind: %v", targetMemory.reserved)
	}
	assertNoTargetLeftovers(t)
}

// 录制期间余量见底时提前 stop，不等到采集时长结束；预留随之释放。
func TestRunJavaStopsWhenTheMemoryHeadroomRunsOut(t *testing.T) {
	interval := javaRecordingCheckInterval
	javaRecordingCheckInterval = 100 * time.Millisecond
	t.Cleanup(func() { javaRecordingCheckInterval = interval })
	f := newJavaRunFixture(t, loadJFRFixture(t), 10)
	f.conf.ResourceGuardConfig.AutoStopOnResourcePressure = true
	useTargetMemory(t, 1<<30, javaMemoryFloorBytes, javaMemoryFloorBytes-1)
	started := time.Now()
	_, err := RunJava(context.Background(), f.conf, f.req)
	if !errors.Is(err, executor.ErrJavaAttach) || !strings.Contains(err.Error(), "only 31 MB of memory left during the window") {
		t.Fatalf("RunJava() error = %v, want the recording stopped for the memory headroom", err)
	}
	if elapsed := time.Since(started); elapsed > 5*time.Second {
		t.Fatalf("RunJava() took %s, the recording must be stopped before the window ends", elapsed)
	}
	raw, _ := os.ReadFile(f.calls)
	if lines := strings.Split(strings.TrimSpace(string(raw)), "\n"); len(lines) != 2 ||
		!strings.Contains(lines[0], ",memlimit=32m,") || !strings.Contains(lines[1], " stop,jfr,file=") {
		t.Fatalf("asprof calls = %q, want a start with a memory limit and an early stop", lines)
	}
	if len(targetMemory.reserved) != 0 {
		t.Fatalf("reservations left behind: %v", targetMemory.reserved)
	}
	assertNoTargetLeftovers(t)
}
