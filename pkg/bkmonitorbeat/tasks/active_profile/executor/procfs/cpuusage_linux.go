// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License");

//go:build linux

package procfs

import (
	"bytes"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tklauser/go-sysconf"
)

var (
	clockTicksOnce sync.Once
	clockTicks     int64 = 100
)

func userHZ() int64 {
	clockTicksOnce.Do(func() {
		if ticks, err := sysconf.Sysconf(sysconf.SC_CLK_TCK); err == nil && ticks > 0 {
			clockTicks = ticks
		}
	})
	return clockTicks
}

// CPUUsage 是进程累计的 CPU 时间。只读 /proc/<pid>/stat 一个文件，不碰目标进程。
type CPUUsage struct {
	// CPU 是 /proc/<pid>/stat 的 utime+stime，所有线程合计，已退出线程的部分也在内。
	CPU time.Duration
}

// ReadCPUUsage 读取 identity 对应进程当前的 CPU 用量。进程已退出、PID 被复用时返回 ErrExited。
func ReadCPUUsage(pid int32, identity Identity) (CPUUsage, error) {
	raw, err := os.ReadFile(Path(pid, "stat"))
	if err != nil {
		return CPUUsage{}, readError(pid, err)
	}
	end := bytes.LastIndexByte(raw, ')')
	if end < 0 {
		return CPUUsage{}, fmt.Errorf("pid %d: malformed /proc stat", pid)
	}
	// 从第 3 列 state 开始数：utime、stime 是第 14、15 列，starttime 是第 22 列。
	fields := strings.Fields(string(raw[end+1:]))
	if len(fields) < 20 {
		return CPUUsage{}, fmt.Errorf("pid %d: malformed /proc stat", pid)
	}
	if fields[0] == "Z" || fields[0] == "X" || fields[19] != identity.Starttime {
		return CPUUsage{}, fmt.Errorf("pid %d: %w", pid, ErrExited)
	}
	utime, err := strconv.ParseInt(fields[11], 10, 64)
	if err != nil {
		return CPUUsage{}, fmt.Errorf("pid %d: parse utime: %w", pid, err)
	}
	stime, err := strconv.ParseInt(fields[12], 10, 64)
	if err != nil {
		return CPUUsage{}, fmt.Errorf("pid %d: parse stime: %w", pid, err)
	}
	return CPUUsage{CPU: time.Duration(utime+stime) * time.Second / time.Duration(userHZ())}, nil
}
