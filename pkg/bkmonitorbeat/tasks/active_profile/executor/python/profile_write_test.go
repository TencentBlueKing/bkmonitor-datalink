// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License");

package python

import (
	"context"
	"fmt"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/configs"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/tasks/active_profile/executor"
)

// 写出产物前按 writeEstimate 占住内存，估算不能少于写出时的实际分配。累计分配不小于峰值，
// 按它核对更保守。形状覆盖唯一样本多、Location 多与栈深三种情况。
func TestWriteEstimateCoversAllocations(t *testing.T) {
	for _, shape := range []struct{ samples, depth, functions int }{
		{samples: 2000, depth: 20, functions: 500},
		{samples: 20000, depth: 5, functions: 100},
		{samples: 500, depth: 400, functions: 50000},
	} {
		t.Run(fmt.Sprintf("%d samples %d deep", shape.samples, shape.depth), func(t *testing.T) {
			builder := newProfileBuilder(configs.ActiveProfileTypePythonCPU, executor.SampleLabels{
				BizID: 2, TaskID: 1, ScheduledAt: 1, BKHostID: 9, IP: "10.0.0.1",
			}, time.Now(), 10*time.Second)
			for i := 0; i < shape.samples; i++ {
				process := executor.PythonProcess{PID: int32(1000 + i%8), Comm: "python3"}
				frames := make([]rawFrame, shape.depth)
				for depth := range frames {
					function := (i*7 + depth*13) % shape.functions
					frames[depth] = rawFrame{
						Name: fmt.Sprintf("module.Class.function_%d", function),
						File: fmt.Sprintf("/srv/app/package/module_%d.py", function%300),
						Line: int64(10 + depth),
					}
				}
				frames[0].Line = int64(i)
				if err := builder.add(process, builder.sampleLabels(process), frames, 3); err != nil {
					t.Fatal(err)
				}
			}
			runtime.GC()
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			if _, err := builder.write(context.Background(), filepath.Join(t.TempDir(), "profile.pprof")); err != nil {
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
