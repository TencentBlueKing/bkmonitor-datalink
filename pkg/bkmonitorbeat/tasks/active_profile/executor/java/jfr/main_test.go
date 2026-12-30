// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License");

package jfr

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"
)

// rlimitProbeFlag 让测试二进制在子进程里验证转换子进程的地址空间上限。
const rlimitProbeFlag = "-test-rlimit-probe"

// TestMain 让测试二进制能充当转换子进程与地址空间探针：转换入口会限制所在进程的地址
// 空间，只能在子进程里调用。
func TestMain(m *testing.M) {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case ConvertFlag:
			if err := Run(os.Stdin, os.Stdout); err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(1)
			}
			os.Exit(0)
		case rlimitProbeFlag:
			os.Exit(runRLIMITProbe(os.Args[2:]))
		}
	}
	os.Exit(m.Run())
}

// runRLIMITProbe 按预算限制地址空间后分配指定字节数，用于验证上限既不会让 Go runtime
// 起步就崩溃，又能拦住超出预算的分配。
func runRLIMITProbe(args []string) int {
	if len(args) != 2 {
		return 3
	}
	budget, err := strconv.ParseUint(args[0], 10, 64)
	if err != nil {
		return 3
	}
	size, err := strconv.Atoi(args[1])
	if err != nil {
		return 3
	}
	if err := limitConverterMemory(budget); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 3
	}
	if adj, err := os.ReadFile("/proc/self/oom_score_adj"); err == nil {
		fmt.Printf("oom_score_adj=%s", adj)
	}
	if limits, err := os.ReadFile("/proc/self/limits"); err == nil {
		for _, line := range strings.Split(string(limits), "\n") {
			if strings.HasPrefix(line, "Max address space") {
				fmt.Println(strings.Join(strings.Fields(line), " "))
			}
		}
	}
	data := make([]byte, size)
	for i := 0; i < len(data); i += 4096 {
		data[i] = 1
	}
	fmt.Println(len(data))
	return 0
}
