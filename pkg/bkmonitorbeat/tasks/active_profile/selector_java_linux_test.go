// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License");

//go:build linux

package active_profile

import (
	"errors"
	"os"
	"os/exec"
	"strconv"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/configs"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/tasks/active_profile/executor"
)

// 只剔除 maps 读取成功、内容非空且不含 libjvm.so 的进程；读不到的 PID 留给执行器归类。
func TestIsNonJVMProcess(t *testing.T) {
	if !isNonJVMProcess(int32(os.Getpid())) {
		t.Fatal("the test binary maps no libjvm.so and must be dropped")
	}
	if isNonJVMProcess(1 << 30) {
		t.Fatal("a pid whose maps cannot be read must stay a target")
	}
}

func TestResolveJavaProcessesDropsNonJVMs(t *testing.T) {
	original := currentEUID
	currentEUID = func() int { return 0 }
	t.Cleanup(func() { currentEUID = original })

	// 选择器会排除采集器自身，目标用一个独立的非 JVM 进程。
	cmd := exec.Command("sleep", "30")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	time.Sleep(50 * time.Millisecond)
	// PID 要经过配置清洗绑定到本机后才是目标。
	conf := newTestJavaTaskConfig(t, configs.ActiveProfileTypeJavaCPU)
	conf.ProcessSelector = configs.ActiveProfileProcessSelector{
		Type: configs.ActiveProfileSelectorPID,
		PIDs: strconv.Itoa(cmd.Process.Pid),
	}
	if err := conf.Clean(); err != nil {
		t.Fatal(err)
	}
	_, err := resolveJavaProcesses(&conf.ProcessSelector)
	if !errors.Is(err, executor.ErrNoTargetProcess) || errorTypeFor(err) != ErrorTypeProcessNotFound {
		t.Fatalf("resolveJavaProcesses() error = %v, want process_not_found when no JVM matched", err)
	}
}
