// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License");

//go:build !linux

package python

import (
	"context"
	"fmt"
	"runtime"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/configs"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/tasks/active_profile/executor"
)

func errUnsupportedPlatform() error {
	return executor.MarkError(executor.ErrPythonAttach,
		fmt.Errorf("python profiling is not supported on %s/%s", runtime.GOOS, runtime.GOARCH))
}

// ResolveTargets 在非 Linux 平台上不可用。
func ResolveTargets(context.Context, string, executor.ResourceGuardPolicy, []executor.PythonProcess) ([]executor.PythonProcess, error) {
	return nil, errUnsupportedPlatform()
}

// RunPython 在非 Linux 平台上不可用。
func RunPython(context.Context, *configs.ActiveProfileTaskConfig, executor.Request) (*executor.Result, error) {
	return &executor.Result{}, errUnsupportedPlatform()
}
