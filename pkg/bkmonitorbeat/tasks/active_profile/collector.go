// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License");

package active_profile

import (
	"context"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/configs"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/tasks/active_profile/executor"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/tasks/active_profile/executor/gopprof"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/tasks/active_profile/executor/java"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/tasks/active_profile/executor/perf"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/tasks/active_profile/executor/python"
)

// collector 是一种采集方式在编排层的入口：先解析目标进程，再执行采集。新增采集方式时
// 实现它并在 collectors 里注册，collect 不按 collection_method 分叉。
type collector interface {
	// targets 解析本次采集的目标进程，结果进入 Event processes。
	targets(ctx context.Context, conf *configs.ActiveProfileTaskConfig) ([]ProcessResult, error)
	// run 执行采集，内部诊断信息只留在本机日志里。
	run(
		ctx context.Context,
		conf *configs.ActiveProfileTaskConfig,
		req executor.Request,
		processes []ProcessResult,
		runKey string,
	) (*executor.Result, error)
	// partial 收敛部分进程没有采集到的执行。
	partial(collected, processes []ProcessResult, result *executor.Result) ExecutionOutcome
}

// collectors 覆盖配置清洗接受的全部 collection_method。被拒绝的配置不会进入 collect。
var collectors = map[string]collector{
	configs.ActiveProfileMethodPerf:   perfCollector{},
	configs.ActiveProfileMethodGolang: goCollector{},
	configs.ActiveProfileMethodJava:   javaCollector{},
	configs.ActiveProfileMethodPython: pythonCollector{},
}

type perfCollector struct{}

func (perfCollector) targets(_ context.Context, conf *configs.ActiveProfileTaskConfig) ([]ProcessResult, error) {
	return resolveProcesses(&conf.ProcessSelector)
}

func (perfCollector) run(
	ctx context.Context,
	conf *configs.ActiveProfileTaskConfig,
	req executor.Request,
	_ []ProcessResult,
	runKey string,
) (*executor.Result, error) {
	result, err := perf.RunCPU(ctx, conf, req)
	logExecutorResult(runKey, result)
	return result, err
}

func (perfCollector) partial(collected, processes []ProcessResult, _ *executor.Result) ExecutionOutcome {
	return processesExitedOutcome(collected, processes)
}

// goCollector 没有 process_selector：目标由 pprof endpoint 决定，进程只是采集后尽力
// 反查出来的标签来源，反查不到不影响本次执行。
type goCollector struct{}

func (goCollector) targets(ctx context.Context, conf *configs.ActiveProfileTaskConfig) ([]ProcessResult, error) {
	return resolveGoEndpointProcess(ctx, conf.CollectorConfig.IPAddress, conf.CollectorConfig.Port), nil
}

func (goCollector) run(
	ctx context.Context,
	conf *configs.ActiveProfileTaskConfig,
	req executor.Request,
	processes []ProcessResult,
	runKey string,
) (*executor.Result, error) {
	if len(processes) == 1 {
		req.GoEndpointProcess = &executor.GoEndpointProcess{
			PID:  processes[0].PID,
			Comm: processes[0].ProcessName,
		}
	}
	result, err := gopprof.RunGoPprof(ctx, conf, req)
	logGoExecutorResult(runKey, result)
	return result, err
}

func (goCollector) partial(collected, processes []ProcessResult, _ *executor.Result) ExecutionOutcome {
	return processesExitedOutcome(collected, processes)
}

// javaCollector 逐个 attach 目标 JVM。目标解析先确认 Beat 以 root 运行，再剔除确定不是
// JVM 的进程；部分 JVM 没有采到时，按其中是否有 attach 失败选择原因。
type javaCollector struct{}

func (javaCollector) targets(_ context.Context, conf *configs.ActiveProfileTaskConfig) ([]ProcessResult, error) {
	return resolveJavaProcesses(&conf.ProcessSelector)
}

func (javaCollector) run(
	ctx context.Context,
	conf *configs.ActiveProfileTaskConfig,
	req executor.Request,
	processes []ProcessResult,
	runKey string,
) (*executor.Result, error) {
	req.JavaProcesses = javaProcesses(processes)
	result, err := java.RunJava(ctx, conf, req)
	logJavaExecutorResult(runKey, result)
	return result, err
}

func (javaCollector) partial(collected, _ []ProcessResult, result *executor.Result) ExecutionOutcome {
	return javaPartialOutcome(collected, result)
}

// pythonCollector 对每个目标进程起一个 py-spy。目标解析先确认 Beat 以 root 运行，再剔除确定
// 不是 Python 的进程；部分进程没有采集到时，按其中是否有 attach 失败选择原因。
type pythonCollector struct{}

func (pythonCollector) targets(ctx context.Context, conf *configs.ActiveProfileTaskConfig) ([]ProcessResult, error) {
	return resolvePythonProcesses(ctx, conf)
}

func (pythonCollector) run(
	ctx context.Context,
	conf *configs.ActiveProfileTaskConfig,
	req executor.Request,
	processes []ProcessResult,
	runKey string,
) (*executor.Result, error) {
	req.PythonProcesses = pythonProcesses(processes)
	result, err := python.RunPython(ctx, conf, req)
	logPythonExecutorResult(runKey, result)
	return result, err
}

func (pythonCollector) partial(collected, _ []ProcessResult, result *executor.Result) ExecutionOutcome {
	return pythonPartialOutcome(collected, result)
}
