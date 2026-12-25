// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License");

//go:build linux

package jfr

import (
	"os/exec"
	"strconv"
	"strings"
	"testing"
)

// 子进程按"当前已映射的虚拟内存 + 预算"限制地址空间：Go runtime 起步不会因此崩溃，超出
// 预算的分配会让子进程自己退出。
func TestConverterAddressSpaceLimit(t *testing.T) {
	probe := func(budget, size int) ([]byte, error) {
		cmd := exec.Command("/proc/self/exe", rlimitProbeFlag, strconv.Itoa(budget), strconv.Itoa(size))
		return cmd.CombinedOutput()
	}
	output, err := probe(512<<20, 64<<20)
	if err != nil {
		t.Fatalf("allocating within the budget failed: %v: %s", err, output)
	}
	// 子进程无论父进程是否开启资源保护，都要先于业务进程被 OOM killer 选中。
	if !strings.Contains(string(output), "oom_score_adj=1000\n") {
		t.Fatalf("the converter must raise its own oom_score_adj to 1000, got %q", output)
	}
	const unlimited = "Max address space unlimited unlimited"
	if strings.Contains(string(output), unlimited) {
		t.Fatalf("the budget must limit the address space, got %q", output)
	}
	// 预算为 0（关闭资源保护）时不限制内存，仍然先于业务进程被选中。
	output, err = probe(0, 64<<20)
	if err != nil || !strings.Contains(string(output), unlimited) || !strings.Contains(string(output), "oom_score_adj=1000\n") {
		t.Fatalf("a zero budget must leave the address space unlimited, got %v: %s", err, output)
	}
	output, err = probe(512<<20, 3<<29)
	if err == nil || !strings.Contains(string(output), "out of memory") {
		t.Fatalf("allocating beyond the budget must kill only the child, got %v: %s", err, output)
	}
}
