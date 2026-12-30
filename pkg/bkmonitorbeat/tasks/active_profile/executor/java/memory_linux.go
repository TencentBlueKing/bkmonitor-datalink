// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License");

//go:build linux

package java

import (
	"errors"
	"fmt"
	"io/fs"
	"math"
	"sync"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/tasks/active_profile/executor"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/tasks/active_profile/executor/elffile"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/tasks/active_profile/executor/procfs"
)

// async-profiler 运行在目标 JVM 里，占的是业务自己的内存，采集结束也不归还。JVM 贴着容器上限运行时，
// 这部分内存会让它被 OOM killer 杀掉，所以 attach 之前先确认放得下，录制期间再定时复查。
const (
	// javaCallTraceLimitMB 是 async-profiler 保存调用栈的上限（memlimit 选项）。不设时调用栈种类越多占得
	// 越多，没有封顶。其中约 8 MB 是固定开销，余下放得下约 2.4 万种 60 层的调用栈；到达上限后已经记录的
	// 调用栈照常计数，新的都归到一个 storage_overflow 帧，占比偏高时写进 message。
	javaCallTraceLimitMB = 32
	// javaAgentBytes 是一次录制在目标 JVM 里的内存峰值，不含本地库的符号：加载与录制缓冲约 8 MB；调用栈按
	// 上限的 1.5 倍计，stop 时还要把它们整理成常量池。实测峰值合计 42 MB，停止后仍占约 36 MB。
	javaAgentBytes = (8 + javaCallTraceLimitMB*3/2) << 20
	// javaMemoryReserveBytes 是采集占用之外至少还要给业务留下的内存。
	javaMemoryReserveBytes = 64 << 20
	// javaMemoryFloorBytes 是录制期间余量的底线，低于它就提前 stop，不再继续占用。
	javaMemoryFloorBytes = 32 << 20
	// javaMappingBudgetBytes 约束读取一个 JVM 的映射文件列表时 Beat 占用的内存。
	javaMappingBudgetBytes = 4 << 20
)

// targetMemory 记录各 cgroup 里已经预留给在途录制的内存，键为空表示只受宿主可用内存约束。同一个容器
// 里的多个 JVM 共用余量，各自只看当时的余量会一起放行。
var targetMemory = newLedger[string]()

// memoryReader 读取目标还能增长多少内存，由 *executor.ProcessMemory 实现。
type memoryReader interface {
	Room() (executor.MemoryRoom, error)
}

// openTargetMemory 是读取目标内存余量的外部依赖，测试里替换。
var openTargetMemory = func(pid int32) (memoryReader, error) { return executor.NewProcessMemory(pid) }

// reserveTargetMemory 在 attach 之前确认目标 JVM 放得下 async-profiler，并预留这部分内存；放不下时跳过该
// JVM，不发任何信号。返回的 memoryReader 供录制期间复查，释放函数在录制结束后调用。读不到余量时
// 同样跳过：无法确认不会把业务推到 OOM。
//
// loaded 表示 JVM 里已经有一份 async-profiler：它占的内存停止后不归还，已经不在余量里，不再要求一遍，否则余量
// 不大的 JVM 采过一次之后就再也采不了。它还可能涨到上限（最多约 42 MB），由给业务留的内存与录制期间的复查承担。
// 这时只要求上次录制之后新加载的本地库：符号会在开始录制的瞬间全部读入，录制期间的复查来不及。
func reserveTargetMemory(pid int32, identity procfs.Identity, loaded bool) (memoryReader, func(), error) {
	need, err := nativeSymbolBytes(pid)
	if err != nil {
		return nil, nil, err
	}
	if loaded {
		need -= min(need, symbolsRead.of(pid, identity))
	} else {
		need = executor.SaturatingAdd(need, javaAgentBytes)
	}
	memory, err := openTargetMemory(pid)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil, fmt.Errorf("pid %d: %w", pid, procfs.ErrExited)
	}
	if err != nil {
		return nil, nil, fmt.Errorf("cannot tell how much memory the JVM has left: %w", err)
	}
	room, err := memory.Room()
	if err != nil {
		return nil, nil, fmt.Errorf("cannot tell how much memory the JVM has left: %w", err)
	}
	release, err := targetMemory.reserve(room.Cgroup, need, func(reserved uint64) error {
		return targetMemoryError(room, reserved, need)
	})
	if err != nil {
		return nil, nil, err
	}
	return memory, release, nil
}

// targetMemoryError 判断余量能否放下 need：扣掉同一 cgroup 上其他在途录制的预留 reserved 与这次的占用
// 之后，至少还要给业务留 javaMemoryReserveBytes。
func targetMemoryError(room executor.MemoryRoom, reserved, need uint64) error {
	total := executor.SaturatingAdd(need, javaMemoryReserveBytes)
	if room.Available >= executor.SaturatingAdd(reserved, total) {
		return nil
	}
	where := fmt.Sprintf("the host has %d MB of memory available", room.Available>>20)
	if room.Cgroup != "" {
		where = fmt.Sprintf("the JVM has %d MB of memory left under its %d MB cgroup limit", room.Available>>20, room.Limit>>20)
	}
	if reserved > 0 {
		where += fmt.Sprintf(" (%d MB of it reserved by other recordings)", reserved>>20)
	}
	if need == 0 {
		return fmt.Errorf("%s, less than the %d MB kept for the application; profiling it could get it OOM-killed",
			where, javaMemoryReserveBytes>>20)
	}
	return fmt.Errorf("%s, less than the %d MB profiling needs: up to %d MB used by async-profiler inside the JVM "+
		"plus %d MB kept for the application; profiling it could get it OOM-killed",
		where, total>>20, need>>20, javaMemoryReserveBytes>>20)
}

// symbolsRead 记录 Beat 采过的 JVM 在最近一次录制结束时已经读入的本地库符号量，按 PID 记、用启动时间核对。没有记录
// （Beat 重启过、由轻量 CLI 或别的工具加载）时分不出哪些库是新的，按全部库算。
var symbolsRead = symbolRecords{jvms: make(map[int32]symbolRecord)}

type symbolRecord struct {
	starttime string
	bytes     uint64
}

type symbolRecords struct {
	mu   sync.Mutex
	jvms map[int32]symbolRecord
}

func (r *symbolRecords) of(pid int32, identity procfs.Identity) uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	if record := r.jvms[pid]; record.starttime == identity.Starttime {
		return record.bytes
	}
	return 0
}

func (r *symbolRecords) set(pid int32, identity procfs.Identity, bytes uint64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.jvms[pid] = symbolRecord{starttime: identity.Starttime, bytes: bytes}
}

// checkTargetMemory 在录制期间复查目标的余量：业务自己的内存可能在窗口内上涨。读不到时不作判断。
func checkTargetMemory(memory memoryReader) error {
	room, err := memory.Room()
	if err != nil || room.Available >= javaMemoryFloorBytes {
		return nil
	}
	return fmt.Errorf("the JVM has only %d MB of memory left during the window, less than %d MB; stopped the recording early",
		room.Available>>20, javaMemoryFloorBytes>>20)
}

// nativeSymbolBytes 估算 async-profiler 读入目标 JVM 全部本地库的符号要占多少内存。第一次开始录制时它把
// 每个本地库的符号都复制进 JVM，memlimit 管不到这部分：加载了大型 C++ 引擎的 JVM 会一下子多占几百 MB。
// 实测每个符号占 65~105 字节，另加名字，按字符串表加 4 倍符号表项计。剥离过的库，它改读 debuginfo 文件
// 里的符号，取两者中较大的。打不开或不是 ELF 的映射文件 async-profiler 同样读不到符号，不计。
func nativeSymbolBytes(pid int32) (uint64, error) {
	files, err := procfs.ReadMappedFiles(pid, procfs.NewMappingBudget(javaMappingBudgetBytes))
	if err != nil {
		return 0, err
	}
	root := procfs.Path(pid, "root")
	var total uint64
	for path, entry := range files {
		// 只读文件头，不限制文件大小。3.x 内核可能没有 map_files，退回目标根目录下的同一路径。
		file, err := elffile.Open(entry, math.MaxInt64)
		if err != nil {
			file, err = elffile.Open(root+path, math.MaxInt64)
		}
		if err != nil {
			continue
		}
		symbols := loadedSymbolBytes(file)
		for _, candidate := range file.DebugFiles(path) {
			if debug, err := elffile.Open(root+candidate, math.MaxInt64); err == nil {
				symbols = max(symbols, loadedSymbolBytes(debug))
				_ = debug.Close()
			}
		}
		_ = file.Close()
		total = executor.SaturatingAdd(total, symbols)
	}
	return total, nil
}

func loadedSymbolBytes(file *elffile.File) uint64 {
	entries, names := file.SymbolTableBytes()
	return executor.SaturatingAdd(4*entries, names)
}
