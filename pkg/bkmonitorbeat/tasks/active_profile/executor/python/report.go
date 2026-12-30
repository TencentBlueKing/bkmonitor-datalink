// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License");

package python

import (
	"regexp"
	"strconv"
	"strings"
	"time"
)

var (
	// py-spy 落后超过 1 秒时在 stdout 打印，每秒至多一行，例如
	// `py-spy> 8.41s behind in sampling, results may be inaccurate. Try reducing the sampling rate`。
	lagPattern = regexp.MustCompile(`([0-9]+(?:\.[0-9]+)?)(s|ms|µs|us|ns) behind in sampling`)
	// 结束时的汇总，例如 `py-spy> Wrote raw flamegraph data to 'x'. Samples: 299 Errors: 0`。
	summaryPattern = regexp.MustCompile(`Samples: ([0-9]+) Errors: ([0-9]+)`)
)

const (
	processExitedMessage = "Stopped sampling because process exited"
	notPythonMessage     = "Failed to find python version"
	processGoneMessage   = "Failed to get process executable name"
)

// spyReport 汇总 py-spy 一次 record 在 stdout 上的输出。落后提示与汇总只进本机日志，达到条件的
// 才写进 finished 的 message。
type spyReport struct {
	samples    int64
	errors     int64
	hasSummary bool
	// processExited 表示目标在采样窗口内退出，py-spy 提前结束并照常写出已采部分。
	processExited bool
	lagLines      int
	maxLag        time.Duration
	// lastLag 与 lastLagAt 是最后一条落后提示报告的落后时长，以及读到它时 py-spy 已经运行的时长。
	lastLag   time.Duration
	lastLagAt time.Duration
}

// observe 处理 stdout 的一行。elapsed 是读到这一行时 py-spy 已经运行的时长。
func (r *spyReport) observe(line string, elapsed time.Duration) {
	if strings.Contains(line, processExitedMessage) {
		r.processExited = true
	}
	if match := lagPattern.FindStringSubmatch(line); match != nil {
		if lag, ok := parseLag(match[1], match[2]); ok {
			r.lagLines++
			r.lastLag, r.lastLagAt = lag, elapsed
			if lag > r.maxLag {
				r.maxLag = lag
			}
		}
	}
	if match := summaryPattern.FindStringSubmatch(line); match != nil {
		r.samples, _ = strconv.ParseInt(match[1], 10, 64)
		r.errors, _ = strconv.ParseInt(match[2], 10, 64)
		r.hasSummary = true
	}
}

func parseLag(value, unit string) (time.Duration, bool) {
	number, err := strconv.ParseFloat(value, 64)
	if err != nil {
		return 0, false
	}
	scale := map[string]time.Duration{
		"s": time.Second, "ms": time.Millisecond, "µs": time.Microsecond, "us": time.Microsecond, "ns": time.Nanosecond,
	}[unit]
	return time.Duration(number * float64(scale)), true
}

// coverage 估算落后截止时已完成的采样比例。py-spy 的 --duration 按采样次数计，落后时补采而不是
// 跳过，所以截止时已追上的计划时长约为"截止时已运行时长 - 最后一次报告的落后时长"。落后在最后
// 一条提示之后继续扩大时会略微高估，只用于提示。
func (r *spyReport) coverage(stoppedAt time.Duration, window time.Duration) float64 {
	if window <= 0 {
		return 1
	}
	progress := stoppedAt - r.lastLag
	if progress < 0 {
		progress = 0
	}
	ratio := float64(progress) / float64(window)
	if ratio > 1 {
		return 1
	}
	return ratio
}
