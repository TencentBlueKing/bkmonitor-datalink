// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License");

package executor

import (
	"path/filepath"
	"strconv"
	"strings"
)

// resourceLimitPathV2 从 /proc/self/cgroup 取 Beat 所在 resource_limit cgroup 本身（不是上一级）。
func resourceLimitPathV2(content string) (string, bool) {
	for _, line := range strings.Split(content, "\n") {
		path, ok := strings.CutPrefix(line, "0::")
		if ok && strings.HasPrefix(filepath.Base(path), resourceLimitCgroupPrefix) {
			return path, true
		}
	}
	return "", false
}

// CPUThrottling 是 cgroup CPU 带宽控制的累计统计：经历的调度周期数与其中被限流的周期数。
// 不用 throttled_usec / throttled_time：它们按 CPU 累加，多核上会远大于墙钟时间。
type CPUThrottling struct {
	Periods          uint64
	ThrottledPeriods uint64
}

// Since 返回从 before 到 t 之间的增量；计数回退（cgroup 被重建）时返回零值。
func (t CPUThrottling) Since(before CPUThrottling) CPUThrottling {
	if t.Periods < before.Periods || t.ThrottledPeriods < before.ThrottledPeriods {
		return CPUThrottling{}
	}
	return CPUThrottling{Periods: t.Periods - before.Periods, ThrottledPeriods: t.ThrottledPeriods - before.ThrottledPeriods}
}

// parseCPUStatV2 从 cgroup v2 的 cpu.stat 取 nr_periods 与 nr_throttled。没有 CPU 上限时内核不
// 输出这两项，返回 false。
func parseCPUStatV2(content string) (CPUThrottling, bool) {
	var stats CPUThrottling
	var periods, throttled bool
	for _, line := range strings.Split(content, "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			continue
		}
		value, err := strconv.ParseUint(fields[1], 10, 64)
		if err != nil {
			continue
		}
		switch fields[0] {
		case "nr_periods":
			stats.Periods, periods = value, true
		case "nr_throttled":
			stats.ThrottledPeriods, throttled = value, true
		}
	}
	return stats, periods && throttled
}
