// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License");

package perf

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/tasks/active_profile/executor"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/tasks/active_profile/executor/internal/executortest"
)

// buildSyntheticProfile 构造 samples 个唯一样本、每个 depth 层栈的 perf 产物。
func buildSyntheticProfile(t *testing.T, conf perfConfig, samples, depth, functions int) *profileBuilder {
	t.Helper()
	builder := newProfileBuilderWithSymbolizer(conf, nil)
	t.Cleanup(builder.close)
	for i := 0; i < samples; i++ {
		frames := make([]perfFrame, depth)
		for level := range frames {
			function := (i*7 + level*13) % functions
			frames[level] = perfFrame{
				IP:     uint64(0x400000 + function*16),
				DSO:    fmt.Sprintf("/usr/lib/lib%d.so", function%50),
				Symbol: fmt.Sprintf("namespace::Class::function_%d", function),
			}
		}
		frames[0].IP = uint64(0x900000 + i)
		if err := builder.addSample(perfSample{Period: 10_000_000, Comm: "worker", PID: int64(1000 + i%16), Frames: frames}); err != nil {
			t.Fatal(err)
		}
	}
	return builder
}

// 写出产物前按 writeEstimate 占住内存，估算不能少于写出时的实际分配。累计分配不小于峰值，
// 按它核对更保守。形状覆盖唯一样本多、Location 多与栈深三种情况。
func TestWriteEstimateCoversAllocations(t *testing.T) {
	for _, shape := range []struct{ samples, depth, functions int }{
		{samples: 20000, depth: 30, functions: 20000},
		{samples: 50000, depth: 5, functions: 200},
		{samples: 2000, depth: 400, functions: 200000},
	} {
		t.Run(fmt.Sprintf("%d samples %d deep", shape.samples, shape.depth), func(t *testing.T) {
			builder := buildSyntheticProfile(t, validPerfConfig(), shape.samples, shape.depth, shape.functions)
			runtime.GC()
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			if err := builder.write(context.Background(), filepath.Join(t.TempDir(), "profile.pprof")); err != nil {
				t.Fatal(err)
			}
			runtime.ReadMemStats(&after)
			allocated := after.TotalAlloc - before.TotalAlloc
			if estimate := builder.writeEstimate(); estimate < allocated {
				t.Fatalf("writeEstimate() = %d bytes, but writing allocated %d", estimate, allocated)
			}
		})
	}
}

// 开启内存保护时，写出前占不住估算的内存就以 memory_limit 失败、不写产物；占得住时写出后归还。
func TestWriteReservesMemoryBeforeEncoding(t *testing.T) {
	probe := &executortest.FakeResourceProbe{MemoryAvailable: 1 << 40}
	guard := executor.NewResourceGuardWithProbe(probe, time.Hour)
	defer guard.Close()
	conf := validPerfConfig()
	conf.OutputDir = t.TempDir()
	conf.ResourceGuard = guard
	conf.ResourceGuardPolicy = executor.ResourceGuardPolicy{RunDir: conf.OutputDir, ProtectBeat: true}
	unregister, err := guard.Register(conf.OutputDir, time.Now(), conf.ResourceGuardPolicy, func(error) {})
	if err != nil {
		t.Fatal(err)
	}
	defer unregister()
	builder := buildSyntheticProfile(t, conf, 2000, 20, 500)
	estimate := builder.writeEstimate()
	const reserve = 64 * executor.BytesPerMB // Beat 自身保留余量的下限
	output := filepath.Join(conf.OutputDir, "profile.pprof")

	probe.Set(reserve+estimate, 0)
	if err := builder.write(context.Background(), output); !errors.Is(err, executor.ErrMemoryLimit) {
		t.Fatalf("write() error = %v, want memory_limit", err)
	}
	if _, err := os.Stat(output); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("no profile may be written without the reservation: %v", err)
	}

	probe.Set(reserve+estimate+1, 0)
	for i := 0; i < 2; i++ {
		if err := builder.write(context.Background(), output); err != nil {
			t.Fatalf("write() #%d error = %v; the reservation must be returned after each write", i+1, err)
		}
	}
	if _, err := os.Stat(output); err != nil {
		t.Fatal(err)
	}
}
