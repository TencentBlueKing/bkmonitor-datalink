// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License");

package python

import (
	"errors"
	"fmt"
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
)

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
	var exited, stopped, lagged, readErrors []string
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
	return notices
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
