// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License");

package python

import (
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/configs"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/tasks/active_profile/executor"
)

// 单个进程的结果。
const (
	// stateRecorded 是 py-spy 正常结束、产物待转换。
	stateRecorded = "recorded"
	// stateCollected 是产物已转换，样本数可能为 0（进程在采样窗口内一直空闲）。
	stateCollected          = "collected"
	stateExitedBeforeStart  = "exited_before_start"
	stateExitedDuringWindow = "exited_during_window"
	stateAttachFailed       = "attach_failed"
	stateCancelled          = "cancelled"
)

// 落后截止。py-spy 的 --duration 按采样次数计，落后时不跳过采样点而是连续补采、把录制拖长，
// 拖过 stopAfter 就截止。
const (
	// stopGrace 是采样窗口之外给 py-spy 启动与写出留的固定余量。
	stopGrace = 2 * time.Second
	// stopJitterSigmas 是再给录制时长随机波动留的余量，按标准差计。py-spy 的采样间隔服从均值
	// 1/rate 的指数分布（避免与业务的周期性节奏混叠），没有落后时录制时长也围绕窗口波动，标准差约
	// √(duration/rate)：60 秒约 0.8 秒、600 秒约 2.4 秒。只留固定余量时 600 秒的任务约五分之一会在
	// 没有落后的情况下被截止；留 4 个标准差，误截止的概率在万分之一以下。
	stopJitterSigmas = 4
)

// stopAfter 返回 py-spy 启动后多久仍未结束就截止。
func stopAfter(durationSec int) time.Duration {
	if durationSec <= 0 {
		return stopGrace
	}
	jitter := stopJitterSigmas * math.Sqrt(float64(durationSec)/SampleRate) * float64(time.Second)
	return time.Duration(durationSec)*time.Second + stopGrace + time.Duration(jitter)
}

const (
	// maxReasonBytes 限制每个进程写进 message 的原因长度。
	maxReasonBytes = 512
	// maxListedProcesses 是提醒里逐个列出的进程数，其余只给个数。
	maxListedProcesses = 5
	// 读栈错误达到 errorPercentThreshold% 且不少于 minReportedErrors 次才提醒。
	errorPercentThreshold = 5
	minReportedErrors     = 10
	// 采样期间被限流的调度周期达到 minReportedThrottlePercent% 才写进提醒。
	minReportedThrottlePercent = 10
	// python_cpu 的 GIL 样本折合时长比目标实际用掉的 CPU 多出 minGILExcess 以上、且多出
	// gilExcessPercent% 以上才提醒。
	minGILExcess     = time.Second
	gilExcessPercent = 20
)

// cpuUsage 是目标在 py-spy 启动前到退出后之间用掉的 CPU，只在 python_cpu 时读取，用来核对
// GIL 样本与实际 CPU。
type cpuUsage struct {
	known bool
	cpu   time.Duration
}

type targetOutcome struct {
	process executor.PythonProcess
	state   string
	reason  string
	// output 是 py-spy 写出的 raw 文件。
	output string
	report spyReport
	// elapsed 是 py-spy 从启动到退出的时长。
	elapsed time.Duration
	// stoppedAtDeadline 表示 py-spy 落后、在采样窗口结束后被 Beat 截止。
	stoppedAtDeadline bool
	samples           int64
	malformed         int64
	usage             cpuUsage
}

func processLabel(process executor.PythonProcess) string {
	return fmt.Sprintf("pid %d (%s)", process.PID, process.Comm)
}

// finish 按逐进程的结果收敛主机结果：有样本即成功，未采到的进程写进 Message，由上层判定部分
// 成功；没有样本时，有 attach 失败优先报 attach 失败，其次是空产物与进程退出。成功时 py-spy
// 落后、读栈错误偏多等提醒写进 Notice。
func finish(
	outcomes []targetOutcome,
	result *executor.Result,
	conf *configs.ActiveProfileTaskConfig,
	throttled executor.CPUThrottling,
) (*executor.Result, error) {
	durationSec := conf.CollectorConfig.DurationSec
	var collected []int32
	var attachFailures, exitedDuringWindow int
	var notes []string
	for _, outcome := range outcomes {
		label := processLabel(outcome.process)
		switch outcome.state {
		case stateCollected:
			collected = append(collected, outcome.process.PID)
		case stateAttachFailed:
			attachFailures++
			notes = append(notes, label+": "+truncateReason(outcome.reason))
		case stateExitedBeforeStart:
			notes = append(notes, label+": exited before profiling started")
		case stateExitedDuringWindow:
			exitedDuringWindow++
			notes = append(notes, fmt.Sprintf("%s: exited during the %ds sampling window", label, durationSec))
		}
	}
	result.PythonAttachFailed = attachFailures > 0
	result.CollectedPIDs = collected
	if result.SampleCount > 0 {
		notices := buildNotices(outcomes, conf, throttled)
		result.Success = true
		result.Notice = strings.Join(notices, "; ")
		result.Message = strings.Join(append(notes, notices...), "; ")
		return result, nil
	}

	message := strings.Join(notes, "; ")
	var err error
	switch {
	case attachFailures > 0:
		if len(collected) > 0 {
			message += fmt.Sprintf("; %d profiled processes produced no samples", len(collected))
		}
		err = executor.MarkError(executor.ErrPythonAttach, errors.New(message))
	case len(collected) > 0:
		detail := fmt.Sprintf("target processes produced no samples during the %ds sampling window", durationSec)
		if conf.CollectionType == configs.ActiveProfileTypePythonCPU {
			detail += "; python_cpu only counts threads holding the GIL, so processes that wait on I/O, " +
				"locks or sleep show nothing, use python_wall to see where they wait"
		}
		err = fmt.Errorf("%w: %s", executor.ErrEmptyProfile, detail)
	case exitedDuringWindow > 0:
		err = fmt.Errorf("%w: target processes exited during the %ds sampling window", executor.ErrEmptyProfile, durationSec)
	default:
		err = executor.MarkError(executor.ErrNoTargetProcess, errors.New("all target processes exited before profiling started"))
	}
	result.Message = err.Error()
	return result, err
}

// buildNotices 生成成功终态需要告诉用户的提醒。
func buildNotices(outcomes []targetOutcome, conf *configs.ActiveProfileTaskConfig, throttled executor.CPUThrottling) []string {
	durationSec := conf.CollectorConfig.DurationSec
	window := time.Duration(durationSec) * time.Second
	var exited, stopped, lagged, readErrors, offCPU []string
	for _, outcome := range outcomes {
		if outcome.state != stateCollected {
			continue
		}
		label := processLabel(outcome.process)
		report := outcome.report
		if report.processExited {
			exited = append(exited, fmt.Sprintf("%s about %s in", label, outcome.elapsed.Round(100*time.Millisecond)))
		}
		switch {
		case outcome.stoppedAtDeadline && report.lagLines > 0:
			stopped = append(stopped, fmt.Sprintf("%s about %d%%", label, int(report.coverage(outcome.elapsed, window)*100)))
		case outcome.stoppedAtDeadline:
			stopped = append(stopped, label)
		case report.maxLag > 0:
			lagged = append(lagged, fmt.Sprintf("%s up to %s behind", label, report.maxLag.Round(100*time.Millisecond)))
		}
		if total := report.samples + report.errors; report.errors >= minReportedErrors &&
			report.errors*100 >= total*errorPercentThreshold {
			readErrors = append(readErrors, fmt.Sprintf("%s %d of %d", label, report.errors, total))
		}
		if conf.CollectionType != configs.ActiveProfileTypePythonCPU {
			continue
		}
		if gil, ok := gilExcess(outcome); ok {
			offCPU = append(offCPU, fmt.Sprintf("%s %s of GIL samples vs %s of CPU",
				label, gil.Round(100*time.Millisecond), outcome.usage.cpu.Round(100*time.Millisecond)))
		}
	}

	var notices []string
	if len(exited) > 0 {
		notices = append(notices, fmt.Sprintf(
			"target processes exited during the %ds sampling window (%s); the profile covers the samples taken before they exited",
			durationSec, listProcesses(exited)))
	}
	if len(stopped) > 0 {
		notices = append(notices, fmt.Sprintf(
			"py-spy fell behind the sampling schedule and was stopped at the end of the %ds window, "+
				"so these profiles cover only part of it (%s)", durationSec, listProcesses(stopped)))
	}
	if len(lagged) > 0 {
		notices = append(notices, fmt.Sprintf(
			"py-spy fell behind the sampling schedule and caught up later, so samples are unevenly spread over the window (%s)",
			listProcesses(lagged)))
	}
	if len(stopped)+len(lagged) > 0 {
		if throttled.Periods > 0 && throttled.ThrottledPeriods*100 >= throttled.Periods*minReportedThrottlePercent {
			notices = append(notices, fmt.Sprintf(
				"bkmonitorbeat's resource_limit cgroup hit its CPU limit in %d of %d scheduling periods (%d%%) during sampling",
				throttled.ThrottledPeriods, throttled.Periods, throttled.ThrottledPeriods*100/throttled.Periods))
		}
		advice := "for complete results profile fewer processes or turn off resource protection"
		if conf.CollectionType == configs.ActiveProfileTypePythonWall {
			advice += ", or use python_cpu, which reads only the thread holding the GIL"
		}
		notices = append(notices, advice)
	}
	if len(readErrors) > 0 {
		notices = append(notices, fmt.Sprintf(
			"py-spy could not read some stack samples because the stacks changed while being read (%s)", listProcesses(readErrors)))
	}
	if len(offCPU) > 0 {
		notices = append(notices, fmt.Sprintf(
			"python_cpu samples the thread holding the GIL whether or not it is running on a CPU, "+
				"so part of these GIL samples is not CPU time (%s)", listProcesses(offCPU)))
	}
	return notices
}

// gilExcess 比较 GIL 样本折合的时长与目标实际用掉的 CPU，GIL 时长明显更多时返回折合时长。
// 只判断 GIL 样本不等于 CPU 时间，不推断差额的来源：排队等 CPU 的时间只能按全部线程累计，
// 分不出是不是持锁线程在排队。
//
// 样本按标称周期折算，与 pprof 里的时长一致，也不受 py-spy 启动、写盘耗时的影响。py-spy 实测
// 比标称频率快 4%～10%，折算会略偏多，由 gilExcessPercent 吸收；读 CPU 的区间包含 py-spy 启动
// 与写盘，实际 CPU 还包括释放 GIL 的 C 代码、其他线程与内核态，py-spy 落后时样本更少，这些
// 偏差都只会让实际 CPU 显得更多。
func gilExcess(outcome targetOutcome) (time.Duration, bool) {
	if !outcome.usage.known {
		return 0, false
	}
	gil := time.Duration(outcome.samples) * samplePeriod
	excess := gil - outcome.usage.cpu
	if excess < minGILExcess || excess*100 < outcome.usage.cpu*gilExcessPercent {
		return 0, false
	}
	return gil, true
}

func listProcesses(items []string) string {
	if len(items) <= maxListedProcesses {
		return strings.Join(items, ", ")
	}
	return strings.Join(items[:maxListedProcesses], ", ") + fmt.Sprintf(" and %d more", len(items)-maxListedProcesses)
}

func truncateReason(reason string) string {
	if len(reason) <= maxReasonBytes {
		return reason
	}
	end := maxReasonBytes
	for end > 0 && !utf8.RuneStart(reason[end]) {
		end--
	}
	return reason[:end] + "...[truncated]"
}
