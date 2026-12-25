// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License");

package python

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	pprofprofile "github.com/google/pprof/profile"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/configs"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/tasks/active_profile/executor"
)

func writeRaw(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "py-spy.txt")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func testBuilder(collectionType string) *profileBuilder {
	return newProfileBuilder(collectionType, executor.SampleLabels{
		BizID: 11, TaskID: 3101, ScheduledAt: 1789032616000, BKHostID: 456, IP: "10.0.0.1",
	}, time.Unix(1789032616, 0), 30*time.Second)
}

func TestProfileBuilderMergesProcesses(t *testing.T) {
	builder := testBuilder(configs.ActiveProfileTypePythonCPU)
	first := writeRaw(t, strings.Join([]string{
		"<module> (/srv/app.py:30);handle (/srv/app.py:12);hot (/srv/app.py:5) 7",
		"<module> (/srv/app.py:30);handle (/srv/app.py:12);hot (/srv/app.py:6) 3",
		"garbage line",
		" 4",
		"",
	}, "\n"))
	second := writeRaw(t, "<module> (/srv/app.py:30);handle (/srv/app.py:12);hot (/srv/app.py:5) 2")

	stats, err := builder.addFile(context.Background(), first, executor.PythonProcess{PID: 100, Comm: "gunicorn"})
	if err != nil {
		t.Fatal(err)
	}
	if stats.samples != 10 || stats.malformed != 1 {
		t.Fatalf("stats = %+v, want 10 samples and 1 malformed line, the empty stack is neither", stats)
	}
	if _, err := builder.addFile(context.Background(), second, executor.PythonProcess{PID: 101, Comm: "gunicorn"}); err != nil {
		t.Fatal(err)
	}

	profile := builder.profile()
	if err := profile.CheckValid(); err != nil {
		t.Fatalf("CheckValid() error = %v", err)
	}
	if profile.PeriodType.Type != "cpu" || profile.SampleType[0].Type != "cpu" || profile.SampleType[0].Unit != "nanoseconds" ||
		profile.Period != int64(10*time.Millisecond) {
		t.Fatalf("types = %+v / %+v period %d", profile.PeriodType, profile.SampleType, profile.Period)
	}
	// 两个进程的同一调用栈按 pid 分开；同一进程不同行号是不同的 Location。
	if len(profile.Sample) != 3 {
		t.Fatalf("samples = %d, want 3", len(profile.Sample))
	}
	if len(profile.Function) != 3 || len(profile.Location) != 4 {
		t.Fatalf("functions = %d locations = %d, want 3 and 4", len(profile.Function), len(profile.Location))
	}
	var total int64
	for _, sample := range profile.Sample {
		total += sample.Value[0]
		leaf := sample.Location[0].Line[0]
		if leaf.Function.Name != "hot" || leaf.Function.Filename != "/srv/app.py" {
			t.Fatalf("leaf = %+v, pprof locations must be leaf first", leaf)
		}
		if root := sample.Location[len(sample.Location)-1].Line[0].Function.Name; root != "<module>" {
			t.Fatalf("root = %s", root)
		}
		if sample.Label["comm"][0] != "gunicorn" || sample.Label["task_id"][0] != "3101" || sample.Label["ip"][0] != "10.0.0.1" {
			t.Fatalf("labels = %v", sample.Label)
		}
	}
	if total != 12*int64(10*time.Millisecond) || builder.sampleCount != 12 {
		t.Fatalf("total value = %d samples = %d", total, builder.sampleCount)
	}

	path := filepath.Join(t.TempDir(), "profile.pprof")
	if _, err := builder.write(context.Background(), path); err != nil {
		t.Fatal(err)
	}
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if _, err := pprofprofile.Parse(file); err != nil {
		t.Fatalf("written profile cannot be parsed: %v", err)
	}
}

func TestProfileBuilderWallType(t *testing.T) {
	profile := testBuilder(configs.ActiveProfileTypePythonWall).profile()
	if profile.PeriodType.Type != executor.PeriodTypeWall || profile.SampleType[0].Type != executor.PeriodTypeWall {
		t.Fatalf("python_wall types = %+v / %+v", profile.PeriodType, profile.SampleType)
	}
}

func TestProfileBuilderStopsAtLimits(t *testing.T) {
	builder := testBuilder(configs.ActiveProfileTypePythonCPU)
	builder.limits.MaxFramesPerSample = 2
	path := writeRaw(t, "a (/x.py:1);b (/x.py:2);c (/x.py:3) 1\n")
	_, err := builder.addFile(context.Background(), path, executor.PythonProcess{PID: 1, Comm: "python"})
	if !executor.IsProfileConversionLimitError(err) {
		t.Fatalf("addFile() error = %v, want a conversion limit error", err)
	}
}

// 超长的行按转换上限整次失败，不能悄悄丢掉后报成功；关闭"资源不足时停止"时不设上限，只截短过长的名字。
func TestProfileBuilderRejectsOverlongLines(t *testing.T) {
	builder := testBuilder(configs.ActiveProfileTypePythonCPU)
	long := "a (/" + strings.Repeat("x", builder.limits.MaxLineBytes) + ".py:1) 1"
	path := writeRaw(t, "main (/m.py:1) 4\n"+long+"\nmain (/m.py:1) 4\n")
	_, err := builder.addFile(context.Background(), path, executor.PythonProcess{PID: 1, Comm: "python"})
	if !executor.IsProfileConversionLimitError(err) || !strings.Contains(err.Error(), "raw_line_bytes") {
		t.Fatalf("addFile() error = %v, want the raw_line_bytes conversion limit", err)
	}

	builder = testBuilder(configs.ActiveProfileTypePythonCPU)
	builder.limits = executor.UnlimitedProfileBuildLimits()
	stats, err := builder.addFile(context.Background(), path, executor.PythonProcess{PID: 1, Comm: "python"})
	if err != nil || stats.samples != 9 {
		t.Fatalf("addFile() without limits = %+v, %v, want all 9 samples", stats, err)
	}
	for key := range builder.functions {
		if len(key.file) > builder.limits.MaxStringBytes {
			t.Fatalf("file name is %d bytes, want it truncated to %d", len(key.file), builder.limits.MaxStringBytes)
		}
	}
}
