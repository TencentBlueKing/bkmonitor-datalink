// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License");

package executor

import (
	"errors"
)

// ErrEmptyProfile 表示采集正常结束但没有产出样本，例如目标进程在采集窗口内没有
// 被调度到。没有可查看的结果，上层按失败收敛并在 message 中说明。
var ErrEmptyProfile = errors.New("empty profile")

// 以下标记执行失败的类别，上层据此生成 finished 的 error_type。标记经 MarkError
// 附在原错误上，不改变错误文本。
var (
	// ErrPerfUnavailable 表示本机 perf 不可用或权限不足。
	ErrPerfUnavailable = errors.New("perf unavailable")
	// ErrNoTargetProcess 表示采集开始前目标进程已全部退出。
	ErrNoTargetProcess = errors.New("no target process")
	// ErrGoEndpoint 表示无法从 Go pprof endpoint 取到可用的产物。
	ErrGoEndpoint = errors.New("go pprof endpoint failed")
	// ErrJavaAttach 表示 attach 目标 JVM 或运行 async-profiler 失败，包括预检拒绝与产物不可用。
	ErrJavaAttach = errors.New("java attach failed")
	// ErrPythonAttach 表示 py-spy 读取目标 Python 进程失败，包括权限不足、解释器版本不受支持与
	// py-spy 不可用。
	ErrPythonAttach = errors.New("python attach failed")
	// ErrInvalidConfig 表示配置不被当前采集器支持，多为 SaaS 与采集器版本不一致。
	ErrInvalidConfig = errors.New("invalid config")
	// ErrMemoryLimit 与 ErrDiskLimit 由资源保护触发，ResourceGuardError 按触发类别匹配。
	ErrMemoryLimit = errors.New("memory limit")
	ErrDiskLimit   = errors.New("disk limit")
)

type markedError struct {
	err  error
	mark error
}

func (e *markedError) Error() string { return e.err.Error() }

func (e *markedError) Unwrap() []error { return []error{e.err, e.mark} }

// MarkError 给错误附上类别标记，errors.Is 既能匹配原错误链也能匹配标记。
func MarkError(mark, err error) error {
	return &markedError{err: err, mark: mark}
}
