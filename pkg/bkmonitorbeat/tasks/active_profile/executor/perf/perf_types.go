// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License");

package perf

import (
	"fmt"
	"strings"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/configs"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/tasks/active_profile/executor"
)

const (
	callGraphFP    = configs.ActiveProfileStackUnwindFP
	callGraphDWARF = configs.ActiveProfileStackUnwindDWARF

	inlineSymbolizationAuto  = configs.ActiveProfileInlineAuto
	inlineSymbolizationOff   = configs.ActiveProfileInlineOff
	symbolizationNotStarted  = "not_started"
	symbolizationDisabled    = "disabled"
	symbolizationUnavailable = "unavailable"
	symbolizationComplete    = "complete"
	symbolizationDegraded    = "degraded"

	// eventCPUClock 是一期 native_cpu 固定使用的 perf 事件，不作为下发协议字段。
	eventCPUClock = "cpu-clock"
)

// scriptFieldCandidate 是一组 perf script 字段及其第一列语义。
type scriptFieldCandidate struct {
	Fields string
	Mode   executor.ScriptOffsetMode
}

// scriptFieldCandidates 按顺序探测，使用第一个被本机 perf 接受的字段集。perf 在解析
// 选项阶段就会拒绝无效字段，因此探测与采样数据无关，只看退出码。
// 两级覆盖到 perf 3.x/4.x：dsoff 自 Linux 6.4 引入，低版本用第二级，第一列即偏移，
// 符号化质量与高版本一致。
var scriptFieldCandidates = []scriptFieldCandidate{
	{Fields: "comm,pid,time,period,event,ip,sym,dso,dsoff", Mode: executor.OffsetModeDSOFF},
	{Fields: "comm,pid,time,period,event,ip,sym,dso", Mode: executor.OffsetModeLegacyIP},
}

const (
	SymbolizationNotStarted  = symbolizationNotStarted
	SymbolizationUnavailable = symbolizationUnavailable
	SymbolizationDegraded    = symbolizationDegraded
)

type perfConfig struct {
	DurationSec int
	FrequencyHz int
	// PIDs 是本次采集的全部目标进程。一次 perf record 覆盖全部 PID，产出单个
	// 合并 pprof。SystemWide 只供本地调试使用，不属于下发协议。
	PIDs                []int32
	SystemWide          bool
	CallGraph           string
	InlineSymbolization string
	Event               string
	PerfPath            string
	// OutputDir 是调用方按单次执行创建的运行目录，采样文件、转换临时文件和
	// 清理范围都限定在该目录内。
	OutputDir     string
	KeepArtifacts bool
	Labels        executor.SampleLabels
	// OffsetMode 由 preflight 探测本机 perf 接受的字段集后决定，不是配置项。
	OffsetMode executor.ScriptOffsetMode
	// DSOLocator 由 executePerf 在录制之前按目标进程的 mount namespace 构造，转换据此决定
	// 符号化打开哪个文件；为 nil 时（非 Linux、测试）沿用 perf 输出的路径。
	DSOLocator dsoLocator
	// RecordDuration 只在目标提前全部退出、录制提前结束时设置，是从开始录制到看到目标全部退出的
	// 时长，产物的时间范围按它计算。
	RecordDuration      time.Duration
	ResourceGuard       *executor.ResourceGuard
	ResourceGuardPolicy executor.ResourceGuardPolicy
	ProfileBuildLimits  executor.ProfileBuildLimits
}

func (c perfConfig) validate() error {
	if c.DurationSec < 1 || c.DurationSec > configs.ActiveProfileMaxDurationSec {
		return fmt.Errorf("duration must be between 1 and %d seconds", configs.ActiveProfileMaxDurationSec)
	}
	if c.FrequencyHz < 1 || c.FrequencyHz > configs.ActiveProfileMaxFrequencyHz {
		return fmt.Errorf("frequency must be between 1 and %d hz", configs.ActiveProfileMaxFrequencyHz)
	}
	if c.SystemWide {
		if len(c.PIDs) > 0 {
			return fmt.Errorf("system wide profiling does not accept target pids")
		}
	} else {
		if len(c.PIDs) == 0 {
			return fmt.Errorf("at least one target pid is required")
		}
		for _, pid := range c.PIDs {
			if pid <= 0 {
				return fmt.Errorf("target pids must all be positive")
			}
		}
	}
	if c.CallGraph != callGraphFP && c.CallGraph != callGraphDWARF {
		return fmt.Errorf("unsupported call graph %q", c.CallGraph)
	}
	if c.InlineSymbolization != inlineSymbolizationAuto && c.InlineSymbolization != inlineSymbolizationOff {
		return fmt.Errorf("unsupported inline symbolization %q", c.InlineSymbolization)
	}
	if c.Event != eventCPUClock {
		return fmt.Errorf("unsupported event %q", c.Event)
	}
	if strings.TrimSpace(c.PerfPath) == "" {
		return fmt.Errorf("perf path is required")
	}
	if strings.TrimSpace(c.OutputDir) == "" {
		return fmt.Errorf("output directory is required")
	}
	return nil
}
