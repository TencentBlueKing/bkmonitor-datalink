// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License");

package active_profile

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/configs"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/tasks/active_profile/executor"
)

// currentEUID 是 Java 采集 root 前置检查的外部依赖，测试里替换。
var currentEUID = os.Geteuid

// resolveJavaProcesses 解析 Java 采集的目标。root 检查在进程解析和读 maps 之前：非 root
// 时读其他用户 JVM 的 maps 会先撞上 EACCES，走不到这条清晰的提示。之后只剔除确定不是
// JVM 的进程（如 shell 包装、grep），它们不算目标，也不会收到任何信号。
func resolveJavaProcesses(selector *configs.ActiveProfileProcessSelector) ([]ProcessResult, error) {
	if currentEUID() != 0 {
		return nil, executor.MarkError(executor.ErrJavaAttach, errors.New("java profiling requires bkmonitorbeat to run as root"))
	}
	processes, err := resolveProcesses(selector)
	if err != nil {
		return nil, err
	}
	targets := make([]ProcessResult, 0, len(processes))
	for _, process := range processes {
		if !isNonJVMProcess(process.PID) {
			targets = append(targets, process)
		}
	}
	if len(targets) == 0 {
		return nil, executor.MarkError(executor.ErrNoTargetProcess,
			fmt.Errorf("matched %d processes but none of them is a JVM", len(processes)))
	}
	return targets, nil
}

// isNonJVMProcess 只在 maps 读取成功、内容非空且不含 libjvm.so 时返回 true。读不到或
// 内容为空（进程已退出、僵尸进程）的 PID 仍作为目标交给执行器，由预检归为采集开始前已
// 退出，否则会被误报成"都不是 JVM"，多 JVM 时还会把部分成功误判成成功。
func isNonJVMProcess(pid int32) bool {
	file, err := os.Open(filepath.Join("/proc", strconv.FormatInt(int64(pid), 10), "maps"))
	if err != nil {
		return false
	}
	defer file.Close()
	scanner := bufio.NewScanner(file)
	var lines int
	for scanner.Scan() {
		lines++
		if isLibJVMMapping(scanner.Text()) {
			return false
		}
	}
	return lines > 0 && scanner.Err() == nil
}

// isLibJVMMapping 判断一行 maps 是否映射了 libjvm.so。升级 JDK 后未重启的 JVM 仍映射着
// 旧库：通常显示为 "libjvm.so (deleted)"，RPM 替换时在部分内核上显示为
// "libjvm.so;<8 位十六进制> (deleted)"。
func isLibJVMMapping(line string) bool {
	path := strings.TrimSuffix(line, " (deleted)")
	return strings.HasSuffix(path, "/libjvm.so") || strings.Contains(path, "/libjvm.so;")
}
