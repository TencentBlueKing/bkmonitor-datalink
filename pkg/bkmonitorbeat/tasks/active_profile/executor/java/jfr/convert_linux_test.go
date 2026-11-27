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
	if output, err := probe(512<<20, 64<<20); err != nil {
		t.Fatalf("allocating within the budget failed: %v: %s", err, output)
	}
	output, err := probe(512<<20, 3<<29)
	if err == nil || !strings.Contains(string(output), "out of memory") {
		t.Fatalf("allocating beyond the budget must kill only the child, got %v: %s", err, output)
	}
}
