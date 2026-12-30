// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License");

package executor

import (
	"strings"
	"time"
)

// Request 是一次主机级采集执行的输入。目标进程由上层的 process_selector 解析，
// 运行目录由上层按单次执行创建并负责清理。
type Request struct {
	ScheduledAt time.Time
	PIDs        []int32
	RunDir      string
	// Deadline 是本次执行预算的截止时间，从目标解析开始算：Python 的目标解析要拉起 py-spy
	// 探测，与采集共用同一个预算。零值表示执行器自己按 ExecutionTimeout 计时。
	Deadline time.Time
	// IP 是主机执行时 IP，与 Event target、运营指标同一来源。写入 pprof 的 ip
	// 标签供展示和按执行时 IP 检索；空值不写该标签，也不回退成 pprof endpoint
	// 上用户填写的 127.0.0.1。
	IP string

	// GoEndpointProcess 只用于 Golang 采集：pprof 响应不携带进程信息，样本的
	// pid/comm 标签只能来自按 endpoint 端口反查的唯一监听进程。反查不到时为 nil，
	// 产物只带执行定位标签。
	GoEndpointProcess *GoEndpointProcess

	// JavaProcesses 只用于 Java 采集：进程选择器解析出的目标及其进程名。样本的 comm
	// 取这里的进程名，不取 JFR 里的线程名。
	JavaProcesses []JavaProcess

	// PythonProcesses 只用于 Python 采集：进程选择器解析出、确认是 Python 的目标及其进程名。
	PythonProcesses []PythonProcess
}

// GoEndpointProcess 是 pprof endpoint 端口反查到的监听进程。
type GoEndpointProcess struct {
	PID  int32
	Comm string
}

// JavaProcess 是一个待 attach 的目标进程。
type JavaProcess struct {
	PID  int32
	Comm string
}

// PythonProcess 是一个待 py-spy 采集的目标进程。样本的 comm 取这里的进程名。
type PythonProcess struct {
	PID  int32
	Comm string
	// Starttime 是选中时读到的进程身份（/proc/<pid>/stat 的 starttime），启动 py-spy 前复核，
	// 不一致说明 PID 已被复用。读不到时为空，不复核。
	Starttime string
}

// IsLibJVMMapping 判断一行 /proc/<pid>/maps 是否映射了 libjvm.so。选择器据此剔除不是 JVM 的
// 进程，Java 执行器在 attach 前的同一次身份检查里再确认一次。升级 JDK 后未重启的 JVM 仍映射着
// 旧库：通常显示为 "libjvm.so (deleted)"，RPM 替换时在部分内核上显示为
// "libjvm.so;<8 位十六进制> (deleted)"。
func IsLibJVMMapping(line string) bool {
	path := strings.TrimSuffix(line, " (deleted)")
	return strings.HasSuffix(path, "/libjvm.so") || strings.Contains(path, "/libjvm.so;")
}

// SampleLabels 是写入 pprof 每个样本的执行定位标签。查询侧用业务、执行时间、
// 主机和任务定位一次主机执行，多进程产物再由 pid/comm 区分。ip 是主机执行时
// IP，与 Event target 相同，供展示和历史检索，不参与唯一定位；采集方式和采集
// 类型仍只留在 Event 里，不重复写入样本。
type SampleLabels struct {
	BizID int32
	// TaskID 三类执行都有：计划任务为计划 ID，立即执行为 SaaS 建的执行行 ID。
	TaskID      int32
	ScheduledAt int64
	BKHostID    int64
	IP          string
}
