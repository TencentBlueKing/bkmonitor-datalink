// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License");

//go:build linux

package jfr

import (
	"fmt"
	"os"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/tasks/active_profile/executor"
)

// limitConverterMemory 在转换子进程开始解析之前限制它的地址空间，budget 为 0 时不限制。
//
// RLIMIT_AS 限的是整个虚拟地址空间而不是 RSS：Go runtime 进入 main 之前已经用 PROT_NONE
// 保留了数百 MiB，加上 heap arena、二进制映射与线程栈，起步就可能接近 1 GiB。所以上限按
// "当前已映射的虚拟内存 + 预算"设置，而不是一个小的固定值，否则后续 arena 扩容或新建
// 线程会直接 ENOMEM。串行解析用不上多核，先把 GOMAXPROCS 压到 2，减少线程栈。
//
// 子进程只是 Beat 的辅助进程，内存紧张时必须先于业务进程被 OOM killer 选中，所以把自己的
// oom_score_adj 调到 1000。父进程只在开启资源保护时才调高子进程的值，关闭时子进程还会移出
// Beat 的 cgroup、直接面对宿主内存，因此由子进程自己设置，与开关无关；调高自身的值不需要特权。
func limitConverterMemory(budget uint64) error {
	_ = os.WriteFile("/proc/self/oom_score_adj", []byte("1000"), 0o644)
	runtime.GOMAXPROCS(2)
	if budget == 0 {
		return nil
	}
	raw, err := os.ReadFile("/proc/self/statm")
	if err != nil {
		return err
	}
	fields := strings.Fields(string(raw))
	if len(fields) == 0 {
		return fmt.Errorf("unexpected /proc/self/statm content %q", string(raw))
	}
	pages, err := strconv.ParseUint(fields[0], 10, 64)
	if err != nil {
		return fmt.Errorf("parse /proc/self/statm: %w", err)
	}
	limit := executor.SaturatingAdd(pages*uint64(os.Getpagesize()), budget)
	debug.SetMemoryLimit(int64(budget))
	return unix.Setrlimit(unix.RLIMIT_AS, &unix.Rlimit{Cur: limit, Max: limit})
}
