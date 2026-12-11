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

func TestStopAfter(t *testing.T) {
	for _, test := range []struct {
		durationSec int
		want        time.Duration
	}{
		{durationSec: 0, want: stopGrace},
		// 2 秒固定余量 + 4 × √(duration/100) 秒。
		{durationSec: 25, want: 25*time.Second + stopGrace + 2*time.Second},
		{durationSec: 60, want: 60*time.Second + stopGrace + 3098*time.Millisecond},
		{durationSec: 600, want: 600*time.Second + stopGrace + 9798*time.Millisecond},
	} {
		got := stopAfter(test.durationSec)
		if diff := got - test.want; diff < -time.Millisecond || diff > time.Millisecond {
			t.Errorf("stopAfter(%d) = %s, want %s", test.durationSec, got, test.want)
		}
	}
	// 600 秒时录制时长的标准差约 2.45 秒，旧的固定 2 秒余量不到 1 个标准差。
	if extra := stopAfter(600) - 600*time.Second; extra < 4*2450*time.Millisecond {
		t.Errorf("stopAfter(600) leaves %s over the window, want at least 4 standard deviations", extra)
	}
}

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

// 读数取自测试机端到端实测（各采 10 秒）：持锁计算、C 调用持锁睡眠、目标被限制在 20% CPU。
func TestFinishComparesGILTimeWithRealCPU(t *testing.T) {
	sampled := func(pid int32, cpu time.Duration) targetOutcome {
		outcome := collectedOutcome(pid)
		outcome.samples, outcome.elapsed = 999, 10*time.Second
		outcome.usage = cpuUsage{known: true, cpu: cpu}
		return outcome
	}
	busy := sampled(1, 9640*time.Millisecond)
	blocked := sampled(2, 10*time.Millisecond)
	throttled := sampled(3, 2150*time.Millisecond)
	unmeasured := collectedOutcome(4)
	unmeasured.samples = 999

	notice := func(collectionType string, outcomes ...targetOutcome) string {
		t.Helper()
		conf := testConf(collectionType)
		conf.CollectorConfig.DurationSec = 10
		result, err := finish(outcomes, &executor.Result{SampleCount: 999}, conf, executor.CPUThrottling{})
		if err != nil {
			t.Fatalf("finish() error = %v", err)
		}
		return result.Notice
	}

	if got := notice(configs.ActiveProfileTypePythonCPU, busy, unmeasured); got != "" {
		t.Fatalf("GIL time that matches CPU or was not measured must not add notices, got %q", got)
	}
	if got := notice(configs.ActiveProfileTypePythonWall, blocked); got != "" {
		t.Fatalf("python_wall samples idle threads on purpose and must not be compared, got %q", got)
	}

	got := notice(configs.ActiveProfileTypePythonCPU, busy, blocked, throttled)
	want := "part of these GIL samples is not CPU time (pid 2 (python3) 10s of GIL samples vs 0s of CPU, " +
		"pid 3 (python3) 10s of GIL samples vs 2.2s of CPU)"
	if !strings.Contains(got, want) {
		t.Errorf("notice %q lacks %q", got, want)
	}
	if strings.Contains(got, "pid 1 ") {
		t.Errorf("notice %q must not report the process whose GIL time matches its CPU", got)
	}
	// 只说明 GIL 样本不等于 CPU 时间：不推断差额来自排队还是持锁阻塞，也不承诺函数占比。
	for _, inferred := range []string{"waiting", "blocked", "CPU limit", "share"} {
		if strings.Contains(got, inferred) {
			t.Errorf("notice %q must not infer the cause (%q)", got, inferred)
		}
	}
}

func TestGILExcessThresholds(t *testing.T) {
	for _, test := range []struct {
		name    string
		samples int64
		elapsed time.Duration
		cpu     time.Duration
		want    bool
	}{
		{name: "under one second", samples: 1090, cpu: 10 * time.Second, want: false},
		{name: "under 20 percent", samples: 5500, cpu: 50 * time.Second, want: false},
		{name: "both exceeded", samples: 6100, cpu: 50 * time.Second, want: true},
		// py-spy 启动、写盘慢不影响折算：1000 个样本按标称周期是 10 秒，比 9.5 秒的 CPU 只多 0.5 秒。
		{name: "slow start and write", samples: 1000, elapsed: 15 * time.Second, cpu: 9500 * time.Millisecond, want: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			outcome := collectedOutcome(1)
			outcome.samples, outcome.elapsed = test.samples, test.elapsed
			outcome.usage = cpuUsage{known: true, cpu: test.cpu}
			gil, ok := gilExcess(outcome)
			if ok != test.want {
				t.Fatalf("gilExcess() ok = %t, want %t", ok, test.want)
			}
			if ok && gil != time.Duration(test.samples)*samplePeriod {
				t.Fatalf("gilExcess() = %s, want %d samples of %s", gil, test.samples, samplePeriod)
			}
		})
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
