// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License");

package jfr

import (
	"bytes"
	"encoding/json"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	pprofprofile "github.com/google/pprof/profile"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/tasks/active_profile/executor"
)

func writeJFRFile(t *testing.T, data []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "recording.jfr")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func newJFRConvertRequest(t *testing.T, collectionType string, files ...Input) Request {
	t.Helper()
	return Request{
		CollectionType: collectionType,
		Files:          files,
		Labels:         executor.SampleLabels{BizID: 11, TaskID: 1001, ScheduledAt: 1789032616000, BKHostID: 456, IP: "10.0.0.1"},
		OutputPath:     filepath.Join(t.TempDir(), "profile.pprof"),
		TimeNanos:      1789032616000000000,
		DurationNanos:  30_000_000_000,
	}
}

func readConvertedProfile(t *testing.T, path string) *pprofprofile.Profile {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	profile, err := pprofprofile.ParseData(data)
	if err != nil {
		t.Fatalf("parse converted profile: %v", err)
	}
	if err := profile.CheckValid(); err != nil {
		t.Fatalf("converted profile is invalid: %v", err)
	}
	return profile
}

func sampleTypeNames(profile *pprofprofile.Profile) []string {
	names := make([]string, 0, len(profile.SampleType))
	for _, sampleType := range profile.SampleType {
		names = append(names, sampleType.Type+"/"+sampleType.Unit)
	}
	return names
}

func TestConvertJavaCPU(t *testing.T) {
	path := writeJFRFile(t, loadJFRFixture(t))
	request := newJFRConvertRequest(t, "java_cpu", Input{Path: path, PID: 101, Comm: "java"})
	summary, err := convertJFRFiles(request)
	if err != nil {
		t.Fatalf("convertJFRFiles() error = %v", err)
	}
	if len(summary.Files) != 1 || summary.Files[0].Status != StatusParsed || summary.Files[0].Samples == 0 {
		t.Fatalf("summary = %+v, want the fixture parsed with samples", summary)
	}
	if summary.Samples != summary.Files[0].Samples || summary.ProfileBytes == 0 {
		t.Fatalf("summary = %+v", summary)
	}

	profile := readConvertedProfile(t, request.OutputPath)
	if got := strings.Join(sampleTypeNames(profile), ","); got != "cpu/nanoseconds" {
		t.Fatalf("sample types = %s", got)
	}
	if profile.PeriodType.Type != "cpu" || profile.PeriodType.Unit != "nanoseconds" || profile.Period != int64(CPUInterval) {
		t.Fatalf("period = %+v %d", profile.PeriodType, profile.Period)
	}
	if profile.TimeNanos != request.TimeNanos || profile.DurationNanos != request.DurationNanos {
		t.Fatalf("window = %d/%d", profile.TimeNanos, profile.DurationNanos)
	}
	var total int64
	for _, sample := range profile.Sample {
		if len(sample.Location) == 0 {
			t.Fatal("empty stacks must be skipped")
		}
		if sample.Value[0]%int64(CPUInterval) != 0 {
			t.Fatalf("cpu value %d is not a multiple of the interval", sample.Value[0])
		}
		total += sample.Value[0]
		for key, want := range map[string]string{
			"pid": "101", "comm": "java", "bk_biz_id": "11", "task_id": "1001",
			"scheduled_at": "1789032616000", "bk_host_id": "456", "ip": "10.0.0.1",
		} {
			if got := sample.Label[key]; len(got) != 1 || got[0] != want {
				t.Fatalf("label %s = %v, want %s", key, got, want)
			}
		}
	}
	if total != summary.Samples*int64(CPUInterval) {
		t.Fatalf("total cpu = %d, want %d samples x interval", total, summary.Samples)
	}
	for _, function := range profile.Function {
		if function.Name == "" || strings.HasPrefix(function.Name, ".") || strings.HasSuffix(function.Name, ".") {
			t.Fatalf("function name %q must join only the non-empty parts", function.Name)
		}
	}
}

func TestConvertJavaAllocationOutputsOnlyPresentFamilies(t *testing.T) {
	path := writeJFRFile(t, loadJFRFixture(t))
	request := newJFRConvertRequest(t, "java_allocation", Input{Path: path, PID: 101, Comm: "java"})
	summary, err := convertJFRFiles(request)
	if err != nil || summary.Samples == 0 {
		t.Fatalf("convertJFRFiles() = %+v, %v", summary, err)
	}
	profile := readConvertedProfile(t, request.OutputPath)
	if profile.PeriodType.Type != "space" || profile.PeriodType.Unit != "bytes" || profile.Period != AllocInterval {
		t.Fatalf("period = %+v %d", profile.PeriodType, profile.Period)
	}
	names := sampleTypeNames(profile)
	if len(names) != 2 && len(names) != 4 {
		t.Fatalf("sample types = %v, want one or two allocation families", names)
	}
	for i, name := range names {
		if !strings.HasPrefix(name, "alloc_in_new_tlab_") && !strings.HasPrefix(name, "alloc_outside_tlab_") {
			t.Fatalf("unexpected sample type %s", name)
		}
		var nonZero bool
		for _, sample := range profile.Sample {
			nonZero = nonZero || sample.Value[i] != 0
		}
		if !nonZero {
			t.Fatalf("column %s is all zero; only families that occurred may be written", name)
		}
	}
}

// 多 chunk 的文件按 chunk 各建 parser，样本跨 chunk、跨进程按 pid + comm + 栈合并。
func TestConvertJavaMergesChunksAndProcesses(t *testing.T) {
	fixture := loadJFRFixture(t)
	single := newJFRConvertRequest(t, "java_cpu", Input{Path: writeJFRFile(t, fixture), PID: 1, Comm: "java"})
	singleSummary, err := convertJFRFiles(single)
	if err != nil {
		t.Fatal(err)
	}

	twice := append(append([]byte{}, fixture...), fixture...)
	request := newJFRConvertRequest(t, "java_cpu",
		Input{Path: writeJFRFile(t, twice), PID: 101, Comm: "java"},
		Input{Path: writeJFRFile(t, fixture), PID: 202, Comm: "jsvc"},
	)
	summary, err := convertJFRFiles(request)
	if err != nil {
		t.Fatal(err)
	}
	if summary.Files[0].Samples != 2*singleSummary.Samples || summary.Files[1].Samples != singleSummary.Samples {
		t.Fatalf("samples = %d/%d, want %d/%d", summary.Files[0].Samples, summary.Files[1].Samples,
			2*singleSummary.Samples, singleSummary.Samples)
	}
	profile := readConvertedProfile(t, request.OutputPath)
	perPID := map[string]int64{}
	for _, sample := range profile.Sample {
		perPID[sample.Label["pid"][0]+"/"+sample.Label["comm"][0]] += sample.Value[0]
	}
	if perPID["101/java"] != 2*perPID["202/jsvc"] || perPID["202/jsvc"] == 0 || len(perPID) != 2 {
		t.Fatalf("per process cpu = %v", perPID)
	}
}

// 两份方法表不同的 JFR 拼成一个文件：每个 chunk 独立解析，结果必须等于分别解析之和。
// 跨 chunk 共用 ref 表时，第二个 chunk 的栈会被解析成第一个 chunk 的方法名。
func TestConvertJavaKeepsChunkRefsApart(t *testing.T) {
	first, second := loadJFRFixture(t), loadBusyJFRFixture(t)
	stacks := func(data ...[]byte) map[string]int64 {
		t.Helper()
		request := newJFRConvertRequest(t, "java_cpu",
			Input{Path: writeJFRFile(t, bytes.Join(data, nil)), PID: 1, Comm: "java"})
		if _, err := convertJFRFiles(request); err != nil {
			t.Fatal(err)
		}
		values := make(map[string]int64)
		for _, sample := range readConvertedProfile(t, request.OutputPath).Sample {
			names := make([]string, 0, len(sample.Location))
			for _, location := range sample.Location {
				names = append(names, location.Line[0].Function.Name)
			}
			values[strings.Join(names, ";")] += sample.Value[0]
		}
		return values
	}

	want := stacks(first)
	var distinct bool
	for stack, value := range stacks(second) {
		if _, shared := want[stack]; !shared && strings.Contains(stack, "Busy.") {
			distinct = true
		}
		want[stack] += value
	}
	if !distinct {
		t.Fatal("the second fixture must contribute stacks the first one does not have")
	}
	got := stacks(first, second)
	if !maps.Equal(got, want) {
		t.Fatalf("merged chunks = %d stacks, want %d: refs leaked across chunks", len(got), len(want))
	}
}

// 单个文件未封口或损坏只记在摘要里，不影响其他文件，也不留下它的任何样本。
func TestConvertJavaIsolatesBadFiles(t *testing.T) {
	fixture := loadJFRFixture(t)
	truncated := fixture[:len(fixture)/2]
	request := newJFRConvertRequest(t, "java_cpu",
		Input{Path: writeJFRFile(t, fixture), PID: 1, Comm: "java"},
		Input{Path: writeJFRFile(t, unterminatedJFRTestChunk()), PID: 2, Comm: "java"},
		Input{Path: writeJFRFile(t, truncated), PID: 3, Comm: "java"},
		Input{Path: filepath.Join(t.TempDir(), "missing.jfr"), PID: 4, Comm: "java"},
	)
	summary, err := convertJFRFiles(request)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{StatusParsed, StatusUnterminated, StatusCorrupt, StatusCorrupt}
	for i, file := range summary.Files {
		if file.Status != want[i] {
			t.Fatalf("file %d status = %s (%s), want %s", file.PID, file.Status, file.Reason, want[i])
		}
	}
	if summary.Samples != summary.Files[0].Samples {
		t.Fatalf("samples = %d, want only the samples of the good file", summary.Samples)
	}
	for _, sample := range readConvertedProfile(t, request.OutputPath).Sample {
		if sample.Label["pid"][0] != "1" {
			t.Fatalf("sample from pid %s leaked into the profile", sample.Label["pid"][0])
		}
	}
}

func TestConvertJavaRemovesInputsWhenAsked(t *testing.T) {
	path := writeJFRFile(t, loadJFRFixture(t))
	request := newJFRConvertRequest(t, "java_cpu", Input{Path: path, PID: 1, Comm: "java"})
	request.RemoveInputs = true
	if _, err := convertJFRFiles(request); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("the recording must be removed after reading, stat error = %v", err)
	}
}

func TestConvertJavaWithoutSamplesWritesNoProfile(t *testing.T) {
	// 分帧合法但 metadata 不是真实内容的文件会被 jfr-parser 判为损坏，样本数同样为 0。
	request := newJFRConvertRequest(t, "java_cpu",
		Input{Path: writeJFRFile(t, validJFRTestChunk()), PID: 1, Comm: "java"})
	summary, err := convertJFRFiles(request)
	if err != nil || summary.Samples != 0 || summary.Files[0].Status != StatusCorrupt {
		t.Fatalf("convertJFRFiles() = %+v, %v", summary, err)
	}
	if _, err := os.Stat(request.OutputPath); !os.IsNotExist(err) {
		t.Fatal("no profile may be written when there are no samples")
	}
}

// 内存预算为 0 表示任务关闭了"资源不足时停止"，产物规模也不设上限。
func TestJavaConversionLimitsFollowTheBudget(t *testing.T) {
	request := newJFRConvertRequest(t, "java_cpu")
	if got := newJFRProfileBuilder(request).limits; got != executor.UnlimitedProfileBuildLimits() {
		t.Fatalf("limits without a budget = %+v", got)
	}
	request.MemoryBudget = 512 << 20
	want := executor.DefaultProfileBuildLimits()
	want.MaxFramesPerSample = javaMaxFramesPerSample
	if got := newJFRProfileBuilder(request).limits; got != want {
		t.Fatalf("limits with a budget = %+v, want %+v", got, want)
	}
}

func TestLongFrameNamesAreTruncated(t *testing.T) {
	builder := newJFRProfileBuilder(newJFRConvertRequest(t, "java_cpu"))
	builder.limits.MaxStringBytes = 20
	samples, _, err := builder.addFile(Input{Path: writeJFRFile(t, loadJFRFixture(t)), PID: 1, Comm: "java"})
	if err != nil || samples == 0 {
		t.Fatalf("addFile() = %d samples, %v, want long names truncated instead of failing", samples, err)
	}
	var truncated bool
	for name := range builder.functions {
		if len(name) > builder.limits.MaxStringBytes {
			t.Fatalf("function name %q is longer than %d bytes", name, builder.limits.MaxStringBytes)
		}
		truncated = truncated || strings.HasSuffix(name, "...[truncated]")
	}
	if !truncated {
		t.Fatal("the fixture has no name long enough to be truncated")
	}
}

func TestJavaConversionStopsAtLimits(t *testing.T) {
	builder := newJFRProfileBuilder(newJFRConvertRequest(t, "java_cpu"))
	builder.limits.MaxUniqueSamples = 1
	_, _, err := builder.addFile(Input{Path: writeJFRFile(t, loadJFRFixture(t)), PID: 1, Comm: "java"})
	if !executor.IsProfileConversionLimitError(err) {
		t.Fatalf("addFile() error = %v, want a conversion limit error", err)
	}
}

// async-profiler 到达 memlimit 之后，新调用栈的样本只剩 storage_overflow 一帧，要单独计数告诉用户。
func TestOverflowSamplesCountsOnlyTheOverflowFrame(t *testing.T) {
	names := []string{"Main.run", overflowFrame}
	interval := int64(CPUInterval)
	for _, test := range []struct {
		collectionType string
		staged         []*jfrStagedSample
	}{
		{collectionType: "java_cpu", staged: []*jfrStagedSample{
			{frames: []int32{0}, values: [4]int64{5 * interval}},
			{frames: []int32{1}, values: [4]int64{7 * interval}},
			{frames: []int32{1, 0}, values: [4]int64{9 * interval}},
		}},
		{collectionType: "java_allocation", staged: []*jfrStagedSample{
			{frames: []int32{0}, values: [4]int64{5, 1024, 0, 0}},
			{frames: []int32{1}, values: [4]int64{3, 4096, 4, 8192}},
		}},
	} {
		builder := newJFRProfileBuilder(newJFRConvertRequest(t, test.collectionType))
		if got := builder.overflowSamples(names, test.staged); got != 7 {
			t.Errorf("%s: overflowSamples() = %d, want 7", test.collectionType, got)
		}
	}
}

// java_allocation 合并时按 4 个槽暂存，最后只输出出现过的事件类型列。
func TestJavaAllocationColumns(t *testing.T) {
	for _, test := range []struct {
		name     string
		families [2]bool
		values   [4]int64
		want     string
		row      []int64
	}{
		{
			name:     "in tlab only",
			families: [2]bool{true, false},
			values:   [4]int64{2, 1024, 0, 0},
			want:     "alloc_in_new_tlab_objects/count,alloc_in_new_tlab_bytes/bytes",
			row:      []int64{2, 1024},
		},
		{
			name:     "outside tlab only",
			families: [2]bool{false, true},
			values:   [4]int64{0, 0, 1, 4096},
			want:     "alloc_outside_tlab_objects/count,alloc_outside_tlab_bytes/bytes",
			row:      []int64{1, 4096},
		},
		{
			name:     "both families",
			families: [2]bool{true, true},
			values:   [4]int64{2, 1024, 1, 4096},
			want: "alloc_in_new_tlab_objects/count,alloc_in_new_tlab_bytes/bytes," +
				"alloc_outside_tlab_objects/count,alloc_outside_tlab_bytes/bytes",
			row: []int64{2, 1024, 1, 4096},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			builder := newJFRProfileBuilder(newJFRConvertRequest(t, "java_allocation"))
			names := []string{"java/util/ArrayList.grow", "Main.main"}
			staged := &jfrStagedSample{frames: []int32{0, 1}, values: test.values}
			input := Input{PID: 1, Comm: "java"}
			if err := builder.commit(input, names, builder.sampleLabels(input), staged); err != nil {
				t.Fatal(err)
			}
			builder.allocFamilies = test.families
			profile := builder.profile()
			if got := strings.Join(sampleTypeNames(profile), ","); got != test.want {
				t.Fatalf("sample types = %s, want %s", got, test.want)
			}
			if got := profile.Sample[0].Value; len(got) != len(test.row) || !equalInt64s(got, test.row) {
				t.Fatalf("values = %v, want %v", got, test.row)
			}
		})
	}
}

func equalInt64s(left, right []int64) bool {
	for i := range left {
		if left[i] != right[i] {
			return false
		}
	}
	return len(left) == len(right)
}

// 父子进程之间的协议：stdin 是请求，stdout 只有摘要 JSON；失败时退出码非 0，原因在 stderr。
// 转换入口会限制所在进程的地址空间，所以经子进程调用，测试二进制由 TestMain 充当转换子进程。
func TestRunJFRConvertProtocol(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	convert := func(payload []byte) (string, string, error) {
		cmd := exec.Command(executable, ConvertFlag)
		cmd.Stdin = bytes.NewReader(payload)
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		err := cmd.Run()
		return stdout.String(), stderr.String(), err
	}

	request := newJFRConvertRequest(t, "java_cpu",
		Input{Path: writeJFRFile(t, loadJFRFixture(t)), PID: 101, Comm: "java"})
	request.MemoryBudget = 512 << 20
	payload, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	stdout, stderr, err := convert(payload)
	if err != nil {
		t.Fatalf("converter failed: %v: %s", err, stderr)
	}
	var summary Summary
	if err := json.Unmarshal([]byte(stdout), &summary); err != nil {
		t.Fatalf("stdout must hold exactly the summary JSON: %v (%q)", err, stdout)
	}
	if summary.Samples == 0 || summary.Files[0].PID != 101 {
		t.Fatalf("summary = %+v", summary)
	}

	_, stderr, err = convert([]byte(`{"collection_type":`))
	if err == nil || !strings.Contains(stderr, "decode jfr convert request") {
		t.Fatalf("a malformed request must fail with the reason on stderr, got %v: %q", err, stderr)
	}
}
