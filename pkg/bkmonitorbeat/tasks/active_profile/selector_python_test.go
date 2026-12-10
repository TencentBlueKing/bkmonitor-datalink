// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License");

package active_profile

import (
	"context"
	"errors"
	"os"
	"strconv"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/configs"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/tasks/active_profile/executor"
)

// 非 root 时在进程解析之前就失败，与 Java 相同。
func TestResolvePythonProcessesRequiresRootFirst(t *testing.T) {
	original := currentEUID
	currentEUID = func() int { return 1000 }
	t.Cleanup(func() { currentEUID = original })

	conf := &configs.ActiveProfileTaskConfig{ProcessSelector: configs.ActiveProfileProcessSelector{Type: "container"}}
	_, err := resolvePythonProcesses(context.Background(), conf)
	if !errors.Is(err, executor.ErrPythonAttach) || errors.Is(err, executor.ErrInvalidConfig) {
		t.Fatalf("resolvePythonProcesses() error = %v, want the root requirement before any resolution", err)
	}
	if got := errorTypeFor(err); got != ErrorTypePythonAttachFailed {
		t.Fatalf("error_type = %s, want %s", got, ErrorTypePythonAttachFailed)
	}
}

func stubPythonTargets(t *testing.T, keep func(executor.PythonProcess) bool) {
	t.Helper()
	euid, resolve := currentEUID, resolvePythonTargets
	currentEUID = func() int { return 0 }
	resolvePythonTargets = func(
		_ context.Context, _ string, _ executor.ResourceGuardPolicy, candidates []executor.PythonProcess,
	) ([]executor.PythonProcess, error) {
		var kept []executor.PythonProcess
		for _, candidate := range candidates {
			if keep(candidate) {
				candidate.Starttime = "12345"
				kept = append(kept, candidate)
			}
		}
		return kept, nil
	}
	t.Cleanup(func() { currentEUID, resolvePythonTargets = euid, resolve })
}

func pythonSelectorConfig(t *testing.T) *configs.ActiveProfileTaskConfig {
	t.Helper()
	conf := newTestTaskConfig(t)
	conf.CollectionMethod = configs.ActiveProfileMethodPython
	conf.CollectionType = configs.ActiveProfileTypePythonCPU
	conf.ProcessSelector = configs.ActiveProfileProcessSelector{Type: configs.ActiveProfileSelectorPID, PIDs: strconv.Itoa(os.Getpid())}
	if err := conf.Clean(); err != nil {
		t.Fatal(err)
	}
	return conf
}

// 不是 Python 的进程不算目标；一个都不剩时按没有匹配到进程失败。
func TestResolvePythonProcessesDropsNonPython(t *testing.T) {
	conf := pythonSelectorConfig(t)

	stubPythonTargets(t, func(executor.PythonProcess) bool { return true })
	processes, err := resolvePythonProcesses(context.Background(), conf)
	if err != nil || len(processes) != 1 || processes[0].PID != int32(os.Getpid()) {
		t.Fatalf("resolvePythonProcesses() = %+v, %v", processes, err)
	}
	// 选中时的进程身份要一路带到执行器，启动 py-spy 前复核。
	if got := pythonProcesses(processes); got[0].Starttime != "12345" {
		t.Fatalf("python processes = %+v, want the identity recorded at selection", got)
	}

	stubPythonTargets(t, func(executor.PythonProcess) bool { return false })
	_, err = resolvePythonProcesses(context.Background(), conf)
	if !errors.Is(err, executor.ErrNoTargetProcess) || errorTypeFor(err) != ErrorTypeProcessNotFound {
		t.Fatalf("resolvePythonProcesses() error = %v, want process_not_found", err)
	}
}
