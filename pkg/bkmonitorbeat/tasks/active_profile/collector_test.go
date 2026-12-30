// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License");

package active_profile

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/configs"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/tasks/active_profile/executor"
)

// 配置清洗接受的每种采集方式都必须注册了 collector，否则通过清洗的任务进入 collect 时
// 找不到入口。
func TestCollectorsCoverSupportedMethods(t *testing.T) {
	for _, method := range []string{
		configs.ActiveProfileMethodPerf, configs.ActiveProfileMethodGolang, configs.ActiveProfileMethodJava,
		configs.ActiveProfileMethodPython,
	} {
		if collectors[method] == nil {
			t.Errorf("collection_method %q has no collector", method)
		}
	}
}

type budgetProbeCollector struct {
	targetDeadline *time.Time
	runDeadline    *time.Time
}

func (c budgetProbeCollector) targets(ctx context.Context, _ *configs.ActiveProfileTaskConfig) ([]ProcessResult, error) {
	*c.targetDeadline, _ = ctx.Deadline()
	return []ProcessResult{{PID: 1, ProcessName: "init"}}, nil
}

func (c budgetProbeCollector) run(
	_ context.Context, _ *configs.ActiveProfileTaskConfig, req executor.Request, _ []ProcessResult, _ string,
) (*executor.Result, error) {
	*c.runDeadline = req.Deadline
	return &executor.Result{}, errors.New("stop here")
}

func (budgetProbeCollector) partial(_, _ []ProcessResult, _ *executor.Result) ExecutionOutcome {
	return ExecutionOutcome{}
}

// 执行预算从目标解析开始算：目标解析与采集拿到的是同一个截止时间。
func TestCollectSharesTheBudgetWithTargetResolution(t *testing.T) {
	var targetDeadline, runDeadline time.Time
	collectors["test-budget"] = budgetProbeCollector{targetDeadline: &targetDeadline, runDeadline: &runDeadline}
	t.Cleanup(func() { delete(collectors, "test-budget") })
	conf := newTestTaskConfig(t)
	conf.CollectionMethod = "test-budget"

	before := time.Now()
	collect(context.Background(), conf, &runContext{Key: "k", Dir: t.TempDir()}, before, "", nil)
	if targetDeadline.IsZero() || !targetDeadline.Equal(runDeadline) {
		t.Fatalf("target deadline = %s, run deadline = %s; want the same non-zero deadline", targetDeadline, runDeadline)
	}
	if got := targetDeadline.Sub(before); got < conf.ExecutionTimeout() || got > conf.ExecutionTimeout()+time.Second {
		t.Fatalf("deadline is %s after the start, want about %s", got, conf.ExecutionTimeout())
	}
}
