// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License");

package python

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/configs"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/tasks/active_profile/executor"
)

func TestSpyReportObserve(t *testing.T) {
	var report spyReport
	for i, line := range []string{
		"py-spy> Sampling process 100 times a second for 10 seconds. Press Control-C to exit.",
		"py-spy> 1.07s behind in sampling, results may be inaccurate. Try reducing the sampling rate",
		"py-spy> 8.41s behind in sampling, results may be inaccurate. Try reducing the sampling rate",
		"py-spy> Stopped sampling because process exited",
		"py-spy> Wrote raw flamegraph data to 'x.txt'. Samples: 7413 Errors: 12",
	} {
		report.observe(line, time.Duration(i+10)*time.Second)
	}
	if report.lagLines != 2 || report.maxLag != 8410*time.Millisecond || report.lastLagAt != 12*time.Second {
		t.Fatalf("lag = %+v", report)
	}
	if !report.processExited || !report.hasSummary || report.samples != 7413 || report.errors != 12 {
		t.Fatalf("report = %+v", report)
	}
	// 实测：第 12 秒截止、最后落后 8.41 秒，约完成 10 秒计划的 36%。
	if got := report.coverage(12*time.Second, 10*time.Second); got < 0.35 || got > 0.37 {
		t.Fatalf("coverage = %.3f, want about 0.36", got)
	}
}

func testConf(collectionType string) *configs.ActiveProfileTaskConfig {
	conf := configs.NewActiveProfileTaskConfig()
	conf.CollectionMethod = configs.ActiveProfileMethodPython
	conf.CollectionType = collectionType
	conf.CollectorConfig.DurationSec = 30
	return conf
}

func collectedOutcome(pid int32) targetOutcome {
	return targetOutcome{process: executor.PythonProcess{PID: pid, Comm: "python3"}, state: stateCollected}
}

func TestFinishSucceedsWithNotices(t *testing.T) {
	exited := collectedOutcome(1)
	exited.report.processExited = true
	exited.elapsed = 12300 * time.Millisecond
	stopped := collectedOutcome(2)
	stopped.stoppedAtDeadline = true
	stopped.elapsed = 32 * time.Second
	stopped.report.lagLines, stopped.report.lastLag = 3, 21*time.Second
	lagged := collectedOutcome(3)
	lagged.report.maxLag = 2100 * time.Millisecond
	noisy := collectedOutcome(4)
	noisy.report.samples, noisy.report.errors = 3928, 508
	failed := targetOutcome{process: executor.PythonProcess{PID: 5, Comm: "python3"}, state: stateAttachFailed, reason: "Permission denied"}

	result := &executor.Result{SampleCount: 100}
	result, err := finish([]targetOutcome{exited, stopped, lagged, noisy, failed}, result,
		testConf(configs.ActiveProfileTypePythonWall), executor.CPUThrottling{Periods: 120, ThrottledPeriods: 118})
	if err != nil {
		t.Fatalf("finish() error = %v", err)
	}
	if !result.Success || !result.PythonAttachFailed || len(result.CollectedPIDs) != 4 {
		t.Fatalf("result = %+v", result)
	}
	for _, want := range []string{
		"pid 1 (python3) about 12.3s in",
		"stopped at the end of the 30s window",
		"pid 2 (python3) about 36%",
		"pid 3 (python3) up to 2.1s behind",
		"CPU limit in 118 of 120 scheduling periods (98%)",
		"use python_cpu",
		"pid 4 (python3) 508 of 4436",
	} {
		if !strings.Contains(result.Notice, want) {
			t.Errorf("notice %q lacks %q", result.Notice, want)
		}
	}
	if strings.Contains(result.Notice, "Permission denied") || !strings.Contains(result.Message, "pid 5 (python3): Permission denied") {
		t.Fatalf("failures belong to Message only: notice=%q message=%q", result.Notice, result.Message)
	}
}

func TestFinishWithoutLagHasNoNotice(t *testing.T) {
	ok := collectedOutcome(1)
	ok.report.samples, ok.report.errors = 1000, 3
	result, err := finish([]targetOutcome{ok}, &executor.Result{SampleCount: 1000},
		testConf(configs.ActiveProfileTypePythonCPU), executor.CPUThrottling{Periods: 100, ThrottledPeriods: 90})
	if err != nil || result.Notice != "" {
		t.Fatalf("finish() = %q, %v; throttling alone or rare read errors must not add notices", result.Notice, err)
	}
}

func TestFinishWithoutSamples(t *testing.T) {
	for _, test := range []struct {
		name     string
		outcomes []targetOutcome
		mark     error
		contains string
	}{
		{
			name: "attach failure wins",
			outcomes: []targetOutcome{
				collectedOutcome(1),
				{process: executor.PythonProcess{PID: 2, Comm: "python3"}, state: stateAttachFailed, reason: "denied"},
			},
			mark:     executor.ErrPythonAttach,
			contains: "1 profiled processes produced no samples",
		},
		{
			name:     "idle processes under python_cpu",
			outcomes: []targetOutcome{collectedOutcome(1)},
			mark:     executor.ErrEmptyProfile,
			contains: "use python_wall",
		},
		{
			name:     "exited during the window",
			outcomes: []targetOutcome{{process: executor.PythonProcess{PID: 1}, state: stateExitedDuringWindow}},
			mark:     executor.ErrEmptyProfile,
			contains: "exited during the 30s sampling window",
		},
		{
			name:     "all exited before start",
			outcomes: []targetOutcome{{process: executor.PythonProcess{PID: 1}, state: stateExitedBeforeStart}},
			mark:     executor.ErrNoTargetProcess,
			contains: "exited before profiling started",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			result, err := finish(test.outcomes, &executor.Result{}, testConf(configs.ActiveProfileTypePythonCPU), executor.CPUThrottling{})
			if !errors.Is(err, test.mark) || !strings.Contains(err.Error(), test.contains) {
				t.Fatalf("finish() error = %v, want %v mentioning %q", err, test.mark, test.contains)
			}
			if result.Success || result.Message != err.Error() {
				t.Fatalf("result = %+v", result)
			}
		})
	}
}

func TestListProcessesTruncates(t *testing.T) {
	items := []string{"a", "b", "c", "d", "e", "f", "g"}
	if got := listProcesses(items); got != "a, b, c, d, e and 2 more" {
		t.Fatalf("listProcesses() = %q", got)
	}
}
