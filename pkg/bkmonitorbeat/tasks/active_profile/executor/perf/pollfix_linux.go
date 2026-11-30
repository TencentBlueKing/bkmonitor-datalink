// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License");

//go:build linux

package perf

import (
	"os"
	"path/filepath"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/utils/logger"
)

const pollFixLibraryName = "libpollfix.so"

// preloadPollFix 把内嵌的 poll 垫片写进运行目录，返回 perf record 要追加的环境变量和删除
// 垫片的函数。垫片只在 perf 与它拉起的 sleep 启动时加载，录制一结束即可删除。当前架构没有
// 内嵌垫片或写入失败时不预加载，perf 照常录制，只是目标线程退出后 perf 仍会空转。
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
	return []string{"LD_PRELOAD=" + path}, func() { _ = os.Remove(path) }
}
