// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License");

package python

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"time"

	pprofprofile "github.com/google/pprof/profile"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/configs"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/tasks/active_profile/executor"
)

const (
	// SampleRate 是固定的采样频率，与 py-spy 和 pyroscope-io 的默认值一致。
	SampleRate = 100
	// samplePeriod 是每个样本代表的时长。
	samplePeriod = time.Second / SampleRate
	// pythonMaxFramesPerSample 是每个样本的栈深上限。Python 默认递归上限是 1000 层，深递归的
	// 业务实测出现过 600 层，perf 的 1024 层上限太紧，与 Java 一样放宽到 4096。
	pythonMaxFramesPerSample = 4_096
	// maxRawLineBytes 限制 raw 输出单行的长度。每栈帧数与字符串都有上限，超过它的行必然已经越过
	// 其中之一，按转换上限处理，与 perf、Java 一样整次失败、不输出部分产物。
	maxRawLineBytes = 4 << 20
	// linesPerContextCheck 控制转换时多久检查一次取消与内存。
	linesPerContextCheck = 1024
)

// fileStats 是一个 raw 文件的转换结果。
type fileStats struct {
	samples   int64
	malformed int64
}

type functionKey struct {
	name string
	file string
}

type locationKey struct {
	name string
	file string
	line int64
}

type builtSample struct {
	locations []*pprofprofile.Location
	count     int64
	labels    map[string][]string
}

// profileBuilder 把各个进程的 py-spy raw 输出合并成一份 pprof。raw 已按调用栈聚合，这里按
// pid、comm 与 Location 序列再聚合一次。
type profileBuilder struct {
	valueType     *pprofprofile.ValueType
	timeNanos     int64
	durationNanos int64
	baseLabels    map[string][]string
	limits        executor.ProfileBuildLimits
	// checkMemory 在开启内存保护时按读取的行数同步复查内存，未开启时为 nil。
	checkMemory func() error

	functions map[functionKey]*pprofprofile.Function
	locations map[locationKey]*pprofprofile.Location
	samples   map[string]*builtSample
	order     []*builtSample

	uniqueSampleFrameRefs int
	sampleCount           int64
	// stringBytes 是函数名与文件名的总字节数，用于估算写出时的字符串表。
	stringBytes uint64
}

func newProfileBuilder(collectionType string, labels executor.SampleLabels, windowStart time.Time, duration time.Duration) *profileBuilder {
	limits := executor.DefaultProfileBuildLimits()
	limits.MaxFramesPerSample = pythonMaxFramesPerSample
	return &profileBuilder{
		valueType:     &pprofprofile.ValueType{Type: periodType(collectionType), Unit: "nanoseconds"},
		timeNanos:     windowStart.UnixNano(),
		durationNanos: int64(duration),
		baseLabels:    executor.NewBaseSampleLabels(labels),
		limits:        limits,
		functions:     make(map[functionKey]*pprofprofile.Function),
		locations:     make(map[locationKey]*pprofprofile.Location),
		samples:       make(map[string]*builtSample),
	}
}

// periodType 是产物 pprof 的 PeriodType.Type，也是上报载荷的 type。
func periodType(collectionType string) string {
	if collectionType == configs.ActiveProfileTypePythonWall {
		return executor.PeriodTypeWall
	}
	return executor.PeriodTypeCPU
}

// addFile 读取一个进程的 raw 输出并合入产物。格式不对的行丢弃并计数；触达节点保命上限（含超长
// 的行）、读文件失败或被取消时返回错误，调用方不输出部分产物。
func (b *profileBuilder) addFile(ctx context.Context, path string, process executor.PythonProcess) (fileStats, error) {
	var stats fileStats
	file, err := os.Open(path)
	if err != nil {
		return stats, err
	}
	defer file.Close()

	labels := b.sampleLabels(process)
	reader := bufio.NewReaderSize(file, 64<<10)
	var frames []rawFrame
	var lines int
	for {
		line, size, err := readRawLine(reader)
		if errors.Is(err, io.EOF) {
			return stats, nil
		}
		if errors.Is(err, errRawLineTooLong) {
			return stats, executor.NewProfileConversionLimitError("raw_line_bytes", maxRawLineBytes, size)
		}
		if err != nil {
			return stats, err
		}
		lines++
		if lines%linesPerContextCheck == 0 {
			if err := executor.ContextCause(ctx); err != nil {
				return stats, err
			}
			if b.checkMemory != nil {
				if err := b.checkMemory(); err != nil {
					return stats, err
				}
			}
		}
		if line == "" {
			continue
		}
		var count int64
		frames, count, err = parseRawLine(line, frames)
		if err != nil {
			stats.malformed++
			continue
		}
		if len(frames) == 0 {
			// 没有 Python 帧的样本画不出调用栈，不进产物，也不计入样本数。
			continue
		}
		if err := b.add(process, labels, frames, count); err != nil {
			return stats, err
		}
		stats.samples += count
	}
}

var errRawLineTooLong = errors.New("py-spy raw line is too long")

// readRawLine 读一行，不含换行符，同时返回这一行的字节数。超过 maxRawLineBytes 的行读完后返回
// errRawLineTooLong。
func readRawLine(reader *bufio.Reader) (string, int, error) {
	var line []byte
	size := 0
	tooLong := false
	for {
		chunk, err := reader.ReadSlice('\n')
		size += len(chunk)
		if !tooLong {
			if len(line)+len(chunk) > maxRawLineBytes {
				tooLong, line = true, nil
			} else {
				line = append(line, chunk...)
			}
		}
		switch {
		case errors.Is(err, bufio.ErrBufferFull):
			continue
		case errors.Is(err, io.EOF):
			if len(line) == 0 && !tooLong {
				return "", 0, io.EOF
			}
		case err != nil:
			return "", size, err
		}
		if tooLong {
			return "", size, errRawLineTooLong
		}
		if n := len(line); n > 0 && line[n-1] == '\n' {
			line = line[:n-1]
		}
		return string(line), size, nil
	}
}

// add 把一条调用栈（根到叶）合入产物。pprof 的 Location 序列是叶到根。
func (b *profileBuilder) add(process executor.PythonProcess, labels map[string][]string, frames []rawFrame, count int64) error {
	if len(frames) == 0 {
		return nil
	}
	if len(frames) > b.limits.MaxFramesPerSample {
		return executor.NewProfileConversionLimitError("sample_stack_depth", b.limits.MaxFramesPerSample, len(frames))
	}
	locations := make([]*pprofprofile.Location, 0, len(frames))
	key := append([]byte(process.Comm), 0)
	key = strconv.AppendInt(key, int64(process.PID), 10)
	key = append(key, 0)
	for i := len(frames) - 1; i >= 0; i-- {
		location, err := b.location(frames[i])
		if err != nil {
			return err
		}
		if len(locations) > 0 {
			key = append(key, ';')
		}
		key = strconv.AppendUint(key, location.ID, 10)
		locations = append(locations, location)
	}
	value := count * int64(samplePeriod)
	b.sampleCount += count
	if existing, ok := b.samples[string(key)]; ok {
		existing.count += value
		return nil
	}
	if len(b.samples) >= b.limits.MaxUniqueSamples {
		return executor.NewProfileConversionLimitError("unique_samples", b.limits.MaxUniqueSamples, len(b.samples)+1)
	}
	attempted := b.uniqueSampleFrameRefs + len(locations)
	if attempted > b.limits.MaxUniqueSampleFrameRefs {
		return executor.NewProfileConversionLimitError("unique_sample_frame_refs", b.limits.MaxUniqueSampleFrameRefs, attempted)
	}
	sample := &builtSample{locations: locations, count: value, labels: labels}
	b.samples[string(key)] = sample
	b.order = append(b.order, sample)
	b.uniqueSampleFrameRefs = attempted
	return nil
}

func (b *profileBuilder) location(frame rawFrame) (*pprofprofile.Location, error) {
	key := locationKey{name: frame.Name, file: frame.File, line: frame.Line}
	if location, ok := b.locations[key]; ok {
		return location, nil
	}
	if len(frame.Name) > b.limits.MaxStringBytes || len(frame.File) > b.limits.MaxStringBytes {
		return nil, executor.NewProfileConversionLimitError("function_string_bytes", b.limits.MaxStringBytes,
			max(len(frame.Name), len(frame.File)))
	}
	if len(b.locations) >= b.limits.MaxLocations {
		return nil, executor.NewProfileConversionLimitError("locations", b.limits.MaxLocations, len(b.locations)+1)
	}
	functionKey := functionKey{name: frame.Name, file: frame.File}
	function, ok := b.functions[functionKey]
	if !ok {
		if len(b.functions) >= b.limits.MaxFunctions {
			return nil, executor.NewProfileConversionLimitError("functions", b.limits.MaxFunctions, len(b.functions)+1)
		}
		function = &pprofprofile.Function{
			ID:         uint64(len(b.functions) + 1),
			Name:       frame.Name,
			SystemName: frame.Name,
			Filename:   frame.File,
		}
		b.functions[functionKey] = function
		b.stringBytes += uint64(len(frame.Name) + len(frame.File))
	}
	location := &pprofprofile.Location{
		ID:   uint64(len(b.locations) + 1),
		Line: []pprofprofile.Line{{Function: function, Line: frame.Line}},
	}
	b.locations[key] = location
	return location, nil
}

// sampleLabels 在执行定位标签之外附加进程标签。每个进程只构造一份，该进程的唯一样本共用，
// 产物写出前不会修改。
func (b *profileBuilder) sampleLabels(process executor.PythonProcess) map[string][]string {
	label := make(map[string][]string, len(b.baseLabels)+2)
	for key, value := range b.baseLabels {
		label[key] = value
	}
	label["pid"] = []string{strconv.FormatInt(int64(process.PID), 10)}
	label["comm"] = []string{process.Comm}
	return label
}

func (b *profileBuilder) profile() *pprofprofile.Profile {
	result := &pprofprofile.Profile{
		SampleType:    []*pprofprofile.ValueType{b.valueType},
		PeriodType:    &pprofprofile.ValueType{Type: b.valueType.Type, Unit: b.valueType.Unit},
		Period:        int64(samplePeriod),
		TimeNanos:     b.timeNanos,
		DurationNanos: b.durationNanos,
	}
	result.Function = make([]*pprofprofile.Function, len(b.functions))
	for _, function := range b.functions {
		result.Function[function.ID-1] = function
	}
	result.Location = make([]*pprofprofile.Location, len(b.locations))
	for _, location := range b.locations {
		result.Location[location.ID-1] = location
	}
	result.Sample = make([]*pprofprofile.Sample, 0, len(b.order))
	for _, sample := range b.order {
		result.Sample = append(result.Sample, &pprofprofile.Sample{
			Location: sample.locations,
			Value:    []int64{sample.count},
			Label:    sample.labels,
		})
	}
	return result
}

// writeEstimate 估算写出产物时还要额外占用的内存，见 executor.ProfileWriteEstimate。Python 的
// 估算还要覆盖写出前由内部结构组装 pprof 的那一份。
func (b *profileBuilder) writeEstimate() uint64 {
	return executor.ProfileWriteEstimate(len(b.order), b.uniqueSampleFrameRefs, len(b.locations)+len(b.functions), b.stringBytes)
}

// write 校验产物结构后以未压缩 protobuf 写到运行目录，与 perf、Java 的落盘形态一致。
func (b *profileBuilder) write(ctx context.Context, path string) (int64, error) {
	profile := b.profile()
	if err := profile.CheckValid(); err != nil {
		return 0, fmt.Errorf("invalid python profile: %w", err)
	}
	if err := executor.WriteProfileAtomicContext(ctx, profile, path); err != nil {
		return 0, fmt.Errorf("write python profile %s: %w", path, err)
	}
	info, err := os.Stat(path)
	if err != nil {
		return 0, fmt.Errorf("stat python profile %s: %w", path, err)
	}
	return info.Size(), nil
}
