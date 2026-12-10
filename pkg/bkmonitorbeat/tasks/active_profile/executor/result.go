// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License");

package executor

import (
	"fmt"
	"io"
	"os"
	"strings"
)

// ScriptOffsetMode 决定如何解释 perf script 每一帧的第一列。引入 dsoff 的那组 patch
// 同时改变了 callchain 第一列的语义，因此两者必须成对选择。
type ScriptOffsetMode int

const (
	// OffsetModeDSOFF 对应 perf >= 6.4：第一列是 raw ip，文件偏移由独立的 dsoff
	// 字段以 (dso+0x...) 形式给出。
	OffsetModeDSOFF ScriptOffsetMode = iota
	// OffsetModeLegacyIP 对应 perf < 6.4：callchain 第一列对非内核 DSO 本身就是
	// 文件偏移，没有 dsoff 字段。内核帧打印的仍然是 raw ip。
	OffsetModeLegacyIP
)

func (m ScriptOffsetMode) String() string {
	if m == OffsetModeLegacyIP {
		return "legacy_ip_offset"
	}
	return "dsoff"
}

type PerfPreflight struct {
	PerfPath            string
	PerfVersion         string
	OS                  string
	Arch                string
	KernelRelease       string
	EffectiveUID        int
	PerfEventParanoid   *int
	CapabilityEffective string
	CapPerfmon          bool
	CapSysAdmin         bool
	CapSysPtrace        bool
	SeccompMode         int
	TargetPIDs          []int32
	// AlivePIDs 是 preflight 收敛后仍然可采集的目标进程。解析之后退出的进程被
	// 移除，因此可能少于 TargetPIDs。
	AlivePIDs          []int32
	ReadableTargetPIDs int
	OutputWritable     bool
	EventProbe         bool
	// ScriptFields 与 OffsetMode 是探测出的 perf script 字段集及第一列语义。
	ScriptFields string
	OffsetMode   ScriptOffsetMode
	// ScriptNoInline 表示本机 perf script 接受 --no-inline。
	ScriptNoInline bool
	// PollFix 表示带 poll 垫片的探测通过，录制时预加载垫片。没有内嵌垫片、写入失败或带垫片
	// 的探测不通过时为 false，录制按原样执行。
	PollFix bool
}

// Result is the host-level execution result shared by the scheduled Gather and
// the lightweight one-shot CLI. Scheduling and delivery are intentionally not
// part of this type. 执行阶段与结果码不进入 Event 协议，只用于本机日志。
type Result struct {
	Success bool
	Message string
	// Notice 是成功终态需要告诉用户的说明，写入 finished 的 message，例如目标在采样窗口内全部
	// 退出。Message 可能带本机诊断信息，不进入成功终态。
	Notice    string
	Preflight PerfPreflight
	// CollectedPIDs 是实际交给 perf record 的目标进程，用于生成 finished Event
	// 的 processes 列表。
	CollectedPIDs []int32
	PerfDataPath  string
	PerfDataBytes int64
	// ProfilePath 是落在运行目录里的产物。perf 的产物由 perf 自己写盘，因此始终有
	// 值；Golang 采集只在 keep_artifacts 打开时为了事后检查才写一份，否则为空。
	ProfilePath string
	// ProfileData 是全程留在内存里的产物，未压缩 protobuf。Golang 采集从 endpoint
	// 取回的就是最终 pprof，中间没有放大环节，落盘不降低内存峰值、只多一次写读；
	// perf 的中间产物体积大且本就由 perf 写盘，这里为 nil。
	ProfileData  []byte
	ProfileBytes int64
	SampleCount  int64
	// PeriodType 是产物 pprof 的 PeriodType.Type（perf 与 go_cpu 为 cpu，go_heap 为
	// space）。它填上报载荷的 type 字段：Profiling 结果表的清洗规则逐条取这个键，
	// 缺失会让整条记录清洗不出来。
	PeriodType              string
	TotalFrames             int64
	UnknownFrames           int64
	UnknownDSOTop           []DSOCount
	SymbolizationStatus     string
	SymbolizerBackend       string
	SymbolizationCandidates int64
	SymbolizationAttempts   int64
	SymbolizedLocations     int64
	InlineLocations         int64
	SymbolizationFailures   int64
	SymbolizationSkipped    int64
	SymbolizationUnresolved int64
	SymbolizationError      string
	RecordStderr            string
	ScriptStderr            string

	// JavaAttachFailed 只用于 Java 采集：部分 JVM 没有采集到时，其中是否有 attach 失败。
	// 上层据此在 java_attach_failed 与 processes_exited 之间选部分成功的原因，逐 PID 的
	// 说明放在 Message 里。
	JavaAttachFailed bool
	// JavaTargets 是本次 Java 采集的目标数，只用于本机日志。
	JavaTargets int

	// PythonAttachFailed 只用于 Python 采集，含义与 JavaAttachFailed 相同。
	PythonAttachFailed bool
	// PythonTargets 是本次 Python 采集的目标数，只用于本机日志。
	PythonTargets int
}

// ProfileSize 返回待发送产物的字节数与它是否已经在内存里，上报前据此估算读回与编码的内存。
// 产物的载体随采集方式不同：perf、Java、Python 的在运行目录里，Golang 采集的在内存里。
func (r *Result) ProfileSize() (size int64, inMemory bool, err error) {
	if r.ProfileData != nil {
		return int64(len(r.ProfileData)), true, nil
	}
	if r.ProfilePath == "" {
		return 0, false, fmt.Errorf("execution produced no profile")
	}
	info, err := os.Stat(r.ProfilePath)
	if err != nil {
		return 0, false, fmt.Errorf("stat profile %s: %w", r.ProfilePath, err)
	}
	return info.Size(), false, nil
}

// ReadProfile 返回待发送产物的完整字节。内存里的产物直接返回、不再复制；文件按大小一次分配
// 读出，不走 io.ReadAll 的倍增扩容。文件在读的过程中变大说明不是执行器写完的产物，报错。
func (r *Result) ReadProfile() ([]byte, error) {
	if r.ProfileData != nil {
		return r.ProfileData, nil
	}
	if r.ProfilePath == "" {
		return nil, fmt.Errorf("execution produced no profile")
	}
	file, err := os.Open(r.ProfilePath)
	if err != nil {
		return nil, fmt.Errorf("open profile %s: %w", r.ProfilePath, err)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat profile %s: %w", r.ProfilePath, err)
	}
	data := make([]byte, info.Size())
	if _, err := io.ReadFull(file, data); err != nil {
		return nil, fmt.Errorf("read profile %s: %w", r.ProfilePath, err)
	}
	if n, _ := file.Read(make([]byte, 1)); n > 0 {
		return nil, fmt.Errorf("profile %s grew while being read", r.ProfilePath)
	}
	return data, nil
}

type DSOCount struct {
	DSO   string
	Count int64
}

// UnknownDSOSummary 把没有函数名的帧按 DSO 归类成一行日志。条目已由转换器按次数
// 降序截断为 Top 20，这里不再裁剪。计数是帧出现次数，同一地址在多个样本里重复出现
// 会重复计入。
func (r *Result) UnknownDSOSummary() string {
	if len(r.UnknownDSOTop) == 0 {
		return ""
	}
	pairs := make([]string, 0, len(r.UnknownDSOTop))
	for _, item := range r.UnknownDSOTop {
		pairs = append(pairs, fmt.Sprintf("%s=%d", item.DSO, item.Count))
	}
	return "[" + strings.Join(pairs, " ") + "]"
}
