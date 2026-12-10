// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License");

package active_profile

import (
	"context"
	"errors"
	"fmt"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/configs"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/tasks/active_profile/executor"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/tasks/active_profile/executor/python"
)

// resolvePythonTargets 是 Python 采集剔除非 Python 进程的外部依赖，测试里替换。
var resolvePythonTargets = python.ResolveTargets

// resolvePythonProcesses 解析 Python 采集的目标。root 检查在进程解析之前：py-spy 读取其他用户
// 进程的内存需要 root，非 root 时直接给出清晰的提示。之后只剔除确定不是 Python 的进程（如
// shell 包装、grep），它们不算目标。
func resolvePythonProcesses(ctx context.Context, conf *configs.ActiveProfileTaskConfig) ([]ProcessResult, error) {
	if currentEUID() != 0 {
		return nil, executor.MarkError(executor.ErrPythonAttach, errors.New("python profiling requires bkmonitorbeat to run as root"))
	}
	processes, err := resolveProcesses(&conf.ProcessSelector)
	if err != nil {
		return nil, err
	}
	policy := executor.ResourceGuardPolicyFromConfig(conf, "")
	targets, err := resolvePythonTargets(ctx, conf.OutputDir, policy, pythonProcesses(processes))
	if err != nil {
		return nil, err
	}
	kept := make(map[int32]string, len(targets))
	for _, target := range targets {
		kept[target.PID] = target.Starttime
	}
	results := make([]ProcessResult, 0, len(targets))
	for _, process := range processes {
		if starttime, ok := kept[process.PID]; ok {
			process.starttime = starttime
			results = append(results, process)
		}
	}
	if len(results) == 0 {
		return nil, executor.MarkError(executor.ErrNoTargetProcess,
			fmt.Errorf("matched %d processes but none of them is a Python process", len(processes)))
	}
	return results, nil
}
