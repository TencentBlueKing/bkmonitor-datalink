// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License");

//go:build !linux

package java

import (
	"context"
	"fmt"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/configs"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/tasks/active_profile/executor"
)

func RunJava(_ context.Context, _ *configs.ActiveProfileTaskConfig, req executor.Request) (*executor.Result, error) {
	err := executor.MarkError(executor.ErrJavaAttach, fmt.Errorf("java active profiling is supported on linux only"))
	return &executor.Result{JavaTargets: len(req.JavaProcesses), Message: err.Error()}, err
}
