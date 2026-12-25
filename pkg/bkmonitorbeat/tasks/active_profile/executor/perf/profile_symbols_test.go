// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License");

package perf

import (
	"debug/elf"
	"fmt"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/tasks/active_profile/executor"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/tasks/active_profile/executor/internal/executortest"
)

// addressOf 用标准库查出 path 里名字以 suffix 结尾的函数地址。
func addressOf(t *testing.T, path, suffix string) (uint64, bool) {
	t.Helper()
	file, err := elf.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	symbols, _ := file.Symbols()
	for _, symbol := range symbols {
		if elf.ST_TYPE(symbol.Info) == elf.STT_FUNC && len(symbol.Name) >= len(suffix) && symbol.Name[len(symbol.Name)-len(suffix):] == suffix {
			return symbol.Value, true
		}
	}
	return 0, false
}

// unnamedFrame 是 perf 解不出名字的一帧，只带文件偏移。
func unnamedFrame(path string, address uint64) perfFrame {
	return perfFrame{
		IP: address, DSO: path, HasDSOOffset: true,
		DSOOffset: address - executortest.ELFLoadAddress + executortest.ELFLoadOffset,
	}
}

func addFrames(t *testing.T, builder *profileBuilder, frames ...perfFrame) {
	t.Helper()
	if err := builder.addSample(perfSample{Period: 10, Comm: "app", PID: 1, Frames: frames}); err != nil {
		t.Fatalf("addSample() error = %v, an unresolved function must not fail the conversion", err)
	}
}

func functionNames(builder *profileBuilder) []string {
	var names []string
	for _, function := range builder.profile.Function {
		names = append(names, function.Name)
	}
	return names
}

// 建函数索引要先占得住内存，占不占得住看 Beat 当时的余量，其中保留余量随配置的内存上限变化；占不住只
// 影响函数名，不取消本次执行。关闭内存保护时不受限制。
func TestProfileBuilderIndexesFunctionsWithinTheMemoryLeft(t *testing.T) {
	const functions = 1_000
	symbols := make([]executortest.ELFSymbol, functions)
	for i := range symbols {
		symbols[i] = executortest.ELFFunction(fmt.Sprintf("function_%d", i), uint64(0x401100+i*0x10), 0x10)
	}
	path := executortest.WriteELF(t, symbols...)
	const mb, indexBytes = 1 << 20, functions * 8
	for _, test := range []struct {
		name             string
		guarded          bool
		limit, available uint64
		want             int
	}{
		{name: "guard off", available: 0, want: 1},
		{name: "no limit, just enough", guarded: true, available: 64*mb + indexBytes + 1, want: 1},
		{name: "no limit, short", guarded: true, available: 64*mb + indexBytes, want: 0},
		{name: "limit 200 MB, just enough", guarded: true, limit: 200 * mb, available: 64*mb + indexBytes + 1, want: 1},
		{name: "limit 1000 MB, just enough", guarded: true, limit: 1000 * mb, available: 200*mb + indexBytes + 1, want: 1},
		{name: "limit 1000 MB, short", guarded: true, limit: 1000 * mb, available: 200*mb + indexBytes, want: 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			probe := &executortest.FakeResourceProbe{MemoryAvailable: 1 << 40, MemoryLimit: test.limit}
			guard := executor.NewResourceGuardWithProbe(probe, time.Hour)
			defer guard.Close()
			conf := validPerfConfig()
			conf.OutputDir = t.TempDir()
			conf.ResourceGuard = guard
			if test.guarded {
				conf.ResourceGuardPolicy = executor.ResourceGuardPolicy{RunDir: conf.OutputDir, ProtectBeat: true}
			}
			cancelled := false
			unregister, err := guard.Register(conf.OutputDir, time.Now(), conf.ResourceGuardPolicy, func(error) { cancelled = true })
			if err != nil {
				t.Fatal(err)
			}
			defer unregister()
			probe.Set(test.available, 0)
			builder := newProfileBuilderWithSymbolizer(conf, nil)
			defer builder.close()
			addFrames(t, builder, unnamedFrame(path, 0x401104), unnamedFrame(path, 0x401108))
			if names := functionNames(builder); len(names) != test.want {
				t.Fatalf("functions = %v, want %d", names, test.want)
			}
			if cancelled {
				t.Fatal("a function index that does not fit must not cancel the execution")
			}
			if err := builder.profile.CheckValid(); err != nil {
				t.Fatal(err)
			}
		})
	}
}
