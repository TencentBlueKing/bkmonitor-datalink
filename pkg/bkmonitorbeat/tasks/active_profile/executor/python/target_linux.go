// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License");

package python

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/tasks/active_profile/executor"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/tasks/active_profile/executor/procfs"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/utils/logger"
)

const (
	// probeTimeout 是 py-spy dump 探测一个进程的时间预算，实测一次约 7ms。
	probeTimeout = 5 * time.Second
	// mapsScanLimit 限制判断是否映射了 libpython 时读取的 maps 字节数。
	mapsScanLimit = 16 << 20
)

var (
	// probeBudget 是一次执行里全部探测共用的时间预算，用完后剩下的进程不再探测、直接算目标，
	// 由执行阶段归类，不挤占采集的预算。测试里替换。
	probeBudget = 30 * time.Second
	// probeNotPython 是探测的外部依赖，测试里替换。
	probeNotPython = notPython
)

// ResolveTargets 剔除确定不是 Python 的进程（shell 包装、grep 等），它们不算目标，并记下每个
// 目标此刻的进程身份，启动 py-spy 前复核。可执行文件名是 python* 或映射了 libpython 的直接算
// Python；其余的用 py-spy dump 探测一次，py-spy 找不到 Python 解释器的才剔除。不能只看
// libpython：Debian/Ubuntu 的 python3 静态链接 libpython。读不到或探测出其他错误的进程仍算
// 目标，由执行阶段归类，否则会被误报成"都不是 Python"。
//
// ctx 带着本次执行的预算与取消：被取消或预算用尽时立即返回，不再拉起任何探测。第一次探测前按
// policy 做一次资源保护的内存准入：释放 py-spy 与探测子进程都在执行登记之前，可用内存不够时
// 以 memory_limit 失败，不再往下走。
func ResolveTargets(
	ctx context.Context,
	outputDir string,
	policy executor.ResourceGuardPolicy,
	candidates []executor.PythonProcess,
) ([]executor.PythonProcess, error) {
	probeCtx, cancel := context.WithTimeout(ctx, probeBudget)
	defer cancel()
	var spy string
	targets := make([]executor.PythonProcess, 0, len(candidates))
	for i, process := range candidates {
		if ctx.Err() != nil {
			return nil, executor.ContextCause(ctx)
		}
		if identity, err := procfs.Inspect(process.PID); err == nil {
			process.Starttime = identity.Starttime
		}
		if knownPython(process.PID) {
			targets = append(targets, process)
			continue
		}
		if probeCtx.Err() != nil {
			logger.Warnf("[active_profile] python probe budget %s used up, %d candidates kept without probing",
				probeBudget, len(candidates)-i)
			targets = append(targets, process)
			continue
		}
		if spy == "" {
			if err := executor.DefaultResourceGuard.CheckAdmission(policy); err != nil {
				return nil, err
			}
			path, err := ensurePySpy(outputDir)
			if err != nil {
				return nil, err
			}
			spy = path
		}
		if !probeNotPython(probeCtx, spy, process.PID) {
			targets = append(targets, process)
		}
	}
	if ctx.Err() != nil {
		return nil, executor.ContextCause(ctx)
	}
	return targets, nil
}

// knownPython 按可执行文件名与 maps 判断，读不到时返回 false，交给探测。
func knownPython(pid int32) bool {
	if exe, err := os.Readlink(procfs.Path(pid, "exe")); err == nil {
		name := filepath.Base(strings.TrimSuffix(exe, " (deleted)"))
		if strings.HasPrefix(name, "python") {
			return true
		}
	}
	found := false
	_, _ = procfs.ScanMaps(pid, mapsScanLimit, func(line []byte) bool {
		found = bytes.Contains(line, []byte("/libpython"))
		return !found
	})
	return found
}

// notPython 用 py-spy dump 探测：只读目标内存，不暂停、不发信号。只有 py-spy 明确报告找不到
// Python 解释器时才返回 true；ctx 已结束时不启动 py-spy，按不确定处理。
func notPython(ctx context.Context, spy string, pid int32) bool {
	probeCtx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	if probeCtx.Err() != nil {
		return false
	}
	stdout := &executor.LimitedBuffer{Limit: 4 << 10}
	stderr, err := executor.RunCommand(probeCtx, spy,
		[]string{"dump", "--pid", strconv.FormatInt(int64(pid), 10), "--nonblocking"}, stdout)
	if err == nil {
		return false
	}
	return strings.Contains(stderr, notPythonMessage) || strings.Contains(stdout.String(), notPythonMessage)
}
