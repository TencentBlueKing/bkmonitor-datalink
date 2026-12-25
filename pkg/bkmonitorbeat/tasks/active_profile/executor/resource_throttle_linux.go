// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License");

package executor

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/containerd/cgroups"
)

// ResourceLimitCPUThrottling 返回 Beat 所在 resource_limit cgroup 至今的 CPU 限流统计。资源保护
// 打开时采集拉起的外部进程与 Beat 同在这个 cgroup 里，采集前后各读一次，差值就是本次采集期间
// 整个 cgroup 的限流情况。Beat 不在 resource_limit cgroup 里、没有 CPU 上限或读不到统计时 ok 为 false。
func ResourceLimitCPUThrottling() (CPUThrottling, bool) {
	switch cgroups.Mode() {
	case cgroups.Unified:
		return resourceLimitThrottledV2()
	case cgroups.Legacy, cgroups.Hybrid:
		return resourceLimitThrottledV1()
	default:
		return CPUThrottling{}, false
	}
}

func resourceLimitThrottledV2() (CPUThrottling, bool) {
	raw, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return CPUThrottling{}, false
	}
	path, ok := resourceLimitPathV2(string(raw))
	if !ok {
		return CPUThrottling{}, false
	}
	stat, err := os.ReadFile(filepath.Join(cgroupV2Mountpoint, path, "cpu.stat"))
	if err != nil {
		return CPUThrottling{}, false
	}
	return parseCPUStatV2(string(stat))
}

func resourceLimitThrottledV1() (CPUThrottling, bool) {
	current := cgroups.PidPath(os.Getpid())
	cgroup, err := cgroups.Load(cgroups.V1, func(name cgroups.Name) (string, error) {
		// 只读 cpu 子系统，且只认 resource_limit cgroup 本身。
		if name != cgroups.Cpu {
			return "", cgroups.ErrControllerNotActive
		}
		path, err := current(name)
		if err != nil {
			return "", err
		}
		if !strings.HasPrefix(filepath.Base(path), resourceLimitCgroupPrefix) {
			return "", cgroups.ErrControllerNotActive
		}
		return path, nil
	})
	if err != nil {
		return CPUThrottling{}, false
	}
	metrics, err := cgroup.Stat(cgroups.IgnoreNotExist)
	if err != nil || metrics.CPU == nil || metrics.CPU.Throttling == nil {
		return CPUThrottling{}, false
	}
	return CPUThrottling{
		Periods:          metrics.CPU.Throttling.Periods,
		ThrottledPeriods: metrics.CPU.Throttling.ThrottledPeriods,
	}, true
}
