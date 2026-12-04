// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License");

//go:build linux

package perf

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/utils/logger"
)

const pollFixLibraryName = "libpollfix.so"

// preloadPollFix 把内嵌的 poll 垫片写进运行目录，返回 perf record 要追加的环境变量和删除
// 垫片的函数（可重复调用）。垫片只在 perf 与它拉起的 sleep 启动时加载，录制一结束即可删除。
// 当前架构没有内嵌垫片或写入失败时不预加载，perf 照常录制，只是目标线程退出后 perf 仍会空转。
// 是否真正用于录制由 preflight 带垫片的探测决定，见 runPreflight。
func preloadPollFix(dir string) (env []string, remove func()) {
	if len(pollFixLibrary) == 0 {
		return nil, func() {}
	}
	path := filepath.Join(dir, pollFixLibraryName)
	if err := os.WriteFile(path, pollFixLibrary, 0o600); err != nil {
		_ = os.Remove(path)
		logger.Warnf("[active_profile] write perf poll fix %s: %v", path, err)
		return nil, func() {}
	}
	return []string{"LD_PRELOAD=" + preloadList(path)}, func() { _ = os.Remove(path) }
}

// preloadList 把垫片排在 Beat 环境里已有的 LD_PRELOAD 之前：perf 原本就继承这些预加载，
// 不能因为追加垫片把它们覆盖掉。
func preloadList(path string) string {
	if existing := strings.TrimSpace(os.Getenv("LD_PRELOAD")); existing != "" {
		return path + ":" + existing
	}
	return path
}
