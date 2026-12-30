// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License");

// Package jfr 把 async-profiler 写出的 JFR 转换为 pprof，转换在同一二进制的子进程里执行。
package jfr

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	pprofprofile "github.com/google/pprof/profile"
	"github.com/grafana/jfr-parser/parser"
	"github.com/grafana/jfr-parser/parser/types"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/configs"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/tasks/active_profile/executor"
)

// ConvertFlag 是转换子进程的命令行标志。JFR 文件位于目标 JVM 用户可写的目录里，而
// jfr-parser 会按文件里读到的计数预分配内存，Go 的内存耗尽无法 recover；转换因此放进同一
// 二进制的子进程里，解析器的任何故障都只会杀掉子进程。
const ConvertFlag = "-active-profile-jfr2pprof"

const (
	// CPUInterval 是 Java CPU 的采样间隔，与 async-profiler 的默认值一致（100Hz）。
	CPUInterval = 10 * time.Millisecond
	// AllocInterval 是分配采样间隔，单位字节，与 async-profiler 的默认值同一量级。
	AllocInterval = 512 * 1024
	// javaMaxFramesPerSample 是 Java 每个样本的栈深上限。async-profiler 默认最多 2048 层
	// Java 帧，另有一百多层 native 帧；perf 的 1024 层上限会让常见的深栈直接失败。
	javaMaxFramesPerSample = 4_096
	// overflowFrame 是 async-profiler 到达 memlimit 之后给新调用栈统一记的帧名。
	overflowFrame = "storage_overflow"
	// MaxPayloadBytes 限制父进程读取的转换摘要大小。
	MaxPayloadBytes = 1 << 20
)

// JFR 文件在转换摘要里的状态。
const (
	StatusParsed       = "parsed"
	StatusUnterminated = "unterminated"
	StatusCorrupt      = "corrupt"
)

// java_allocation 的 4 个槽：TLAB 内 objects / bytes、TLAB 外 objects / bytes。命名与
// bk-collector 的 JFR 转换一致，结果与持续 Profiling 的 Java 数据同名、同口径。
var javaAllocSampleTypes = [4]*pprofprofile.ValueType{
	{Type: "alloc_in_new_tlab_objects", Unit: "count"},
	{Type: "alloc_in_new_tlab_bytes", Unit: "bytes"},
	{Type: "alloc_outside_tlab_objects", Unit: "count"},
	{Type: "alloc_outside_tlab_bytes", Unit: "bytes"},
}

// Request 是父进程经 stdin 交给转换子进程的参数。
type Request struct {
	CollectionType string                `json:"collection_type"`
	Files          []Input               `json:"files"`
	Labels         executor.SampleLabels `json:"labels"`
	OutputPath     string                `json:"output_path"`
	TimeNanos      int64                 `json:"time_nanos"`
	DurationNanos  int64                 `json:"duration_nanos"`
	// MemoryBudget 是子进程在启动时已映射的虚拟内存之上还允许使用的字节数。0 表示任务关闭了“资源不足时停止”，
	// 内存与产物规模都不设上限。
	MemoryBudget uint64 `json:"memory_budget"`
	// RemoveInputs 表示读完一个 JFR 就删除它，降低多 JVM 时运行目录的磁盘峰值。
	RemoveInputs bool `json:"remove_inputs"`
}

type Input struct {
	Path string `json:"path"`
	PID  int32  `json:"pid"`
	Comm string `json:"comm"`
}

// Summary 是子进程经 stdout 交回的摘要，父进程据此逐 JVM 归类。
type Summary struct {
	Files        []FileResult `json:"files"`
	Samples      int64        `json:"samples"`
	ProfileBytes int64        `json:"profile_bytes"`
	// LimitError 非空表示合成 pprof 时触达节点保命上限，与 perf 一样不输出部分产物。
	LimitError string `json:"limit_error,omitempty"`
}

type FileResult struct {
	PID     int32  `json:"pid"`
	Status  string `json:"status"`
	Samples int64  `json:"samples"`
	// OverflowSamples 是 Samples 里没有记下调用栈的样本数：async-profiler 在 JVM 里的内存到达 memlimit。
	OverflowSamples int64  `json:"overflow_samples,omitempty"`
	Reason          string `json:"reason,omitempty"`
}

// Run 是转换子进程的入口：先限制自身的内存，再按 stdin 的参数解析 JFR、
// 写出合并的 pprof，最后把摘要写到 stdout。返回错误时退出码非 0，父进程把已取回的 JVM
// 记为 attach 失败。
func Run(stdin io.Reader, stdout io.Writer) error {
	var request Request
	if err := json.NewDecoder(stdin).Decode(&request); err != nil {
		return fmt.Errorf("decode jfr convert request: %w", err)
	}
	if err := limitConverterMemory(request.MemoryBudget); err != nil {
		return fmt.Errorf("limit jfr converter memory: %w", err)
	}
	summary, err := convertJFRFiles(request)
	if err != nil {
		return err
	}
	return json.NewEncoder(stdout).Encode(summary)
}

// convertJFRFiles 逐个解析 JFR 并合并成一份 pprof。单个文件未封口或损坏只记录在摘要里，
// 不影响其他文件；触达节点保命上限时整份转换停止，不输出部分产物。
func convertJFRFiles(request Request) (Summary, error) {
	builder := newJFRProfileBuilder(request)
	summary := Summary{Files: make([]FileResult, 0, len(request.Files))}
	for _, input := range request.Files {
		result := FileResult{PID: input.PID}
		samples, overflow, err := builder.addFile(input)
		switch {
		case err == nil:
			result.Status = StatusParsed
			result.Samples, result.OverflowSamples = samples, overflow
		case executor.IsProfileConversionLimitError(err):
			summary.LimitError = err.Error()
			return summary, nil
		case errors.Is(err, errJFRUnterminated):
			result.Status = StatusUnterminated
			result.Reason = err.Error()
		default:
			result.Status = StatusCorrupt
			result.Reason = err.Error()
		}
		summary.Files = append(summary.Files, result)
	}
	summary.Samples = builder.sampleCount
	if summary.Samples == 0 {
		return summary, nil
	}
	written, err := builder.write(request.OutputPath)
	if err != nil {
		return summary, err
	}
	summary.ProfileBytes = written
	return summary, nil
}

// jfrStagedSample 是一个文件内已解析、尚未合入产物的唯一调用栈，帧是文件内帧名表的下标。
type jfrStagedSample struct {
	frames []int32
	values [4]int64
}

// jfrFileFrames 是一个文件内的帧名表。暂存的调用栈只存下标并按下标序列去重：长时间录制的
// 唯一栈上万、平均几十层，按完整帧名拼接去重键会让暂存表占到转换内存的一半以上。
type jfrFileFrames struct {
	names []string
	ids   map[string]int32
}

func (f *jfrFileFrames) id(name string) int32 {
	if id, ok := f.ids[name]; ok {
		return id
	}
	id := int32(len(f.names))
	f.names = append(f.names, name)
	f.ids[name] = id
	return id
}

// jfrSample 是产物里的一个唯一样本，聚合键为 pid、comm 与 Location 序列，与 perf 一致。
type jfrSample struct {
	locations []*pprofprofile.Location
	values    [4]int64
	labels    map[string][]string
}

type jfrProfileBuilder struct {
	cpu           bool
	timeNanos     int64
	durationNanos int64
	removeInputs  bool
	baseLabels    map[string][]string
	limits        executor.ProfileBuildLimits

	functions map[string]*pprofprofile.Function
	locations map[string]*pprofprofile.Location
	samples   map[string]*jfrSample
	order     []*jfrSample

	uniqueSampleFrameRefs int
	sampleCount           int64
	// allocFamilies 记录 TLAB 内、TLAB 外两类分配事件是否出现过，只输出出现过的那组列。
	allocFamilies [2]bool
}

func newJFRProfileBuilder(request Request) *jfrProfileBuilder {
	limits := executor.DefaultProfileBuildLimits()
	limits.MaxFramesPerSample = javaMaxFramesPerSample
	if request.MemoryBudget == 0 {
		limits = executor.UnlimitedProfileBuildLimits()
	}
	return &jfrProfileBuilder{
		cpu:           request.CollectionType == configs.ActiveProfileTypeJavaCPU,
		timeNanos:     request.TimeNanos,
		durationNanos: request.DurationNanos,
		removeInputs:  request.RemoveInputs,
		baseLabels:    executor.NewBaseSampleLabels(request.Labels),
		limits:        limits,
		functions:     make(map[string]*pprofprofile.Function),
		locations:     make(map[string]*pprofprofile.Location),
		samples:       make(map[string]*jfrSample),
	}
}

// addFile 解析一个 JFR 并把它的样本合入产物，返回该文件计入的样本数与其中没有调用栈的样本数。样本先
// 在文件内暂存，整份文件解析成功后才合入：中途失败的文件不会留下一部分样本。
func (b *jfrProfileBuilder) addFile(input Input) (samples, overflow int64, returnErr error) {
	data, err := os.ReadFile(input.Path)
	if b.removeInputs {
		_ = os.Remove(input.Path)
	}
	if err != nil {
		return 0, 0, fmt.Errorf("%w: read %s: %v", errJFRCorrupt, input.Path, err)
	}
	chunks, err := scanJFRChunks(data)
	if err != nil {
		return 0, 0, err
	}

	frames := &jfrFileFrames{ids: make(map[string]int32)}
	staged := make(map[string]*jfrStagedSample)
	var stagedOrder []*jfrStagedSample
	var events int64
	var families [2]bool
	for _, chunk := range chunks {
		chunkEvents, err := b.parseChunk(data[chunk.Start:chunk.End], frames, staged, &stagedOrder, &families)
		if err != nil {
			return 0, 0, err
		}
		events += chunkEvents
	}

	// 合入时只用到已复制的帧名，data 在这之后不再被引用，不会钉住整份文件。
	labels := b.sampleLabels(input)
	for _, sample := range stagedOrder {
		if err := b.commit(input, frames.names, labels, sample); err != nil {
			return 0, 0, err
		}
	}
	b.sampleCount += events
	b.allocFamilies[0] = b.allocFamilies[0] || families[0]
	b.allocFamilies[1] = b.allocFamilies[1] || families[1]
	return events, b.overflowSamples(frames.names, stagedOrder), nil
}

// overflowSamples 返回一个文件里只有 overflowFrame 一帧的样本数。
func (b *jfrProfileBuilder) overflowSamples(names []string, staged []*jfrStagedSample) int64 {
	var total int64
	for _, sample := range staged {
		if len(sample.frames) != 1 || names[sample.frames[0]] != overflowFrame {
			continue
		}
		if b.cpu {
			total += sample.values[0] / int64(CPUInterval)
		} else {
			total += sample.values[0] + sample.values[2]
		}
	}
	return total
}

// parseChunk 用独立的 parser 解析一个 chunk。jfr-parser 每读一个 chunk 都会重置类、方法、
// 符号与调用栈表，ref 只在 chunk 内有效，所以按 ref 建的缓存也只在这里生效。
func (b *jfrProfileBuilder) parseChunk(
	chunk []byte,
	frames *jfrFileFrames,
	staged map[string]*jfrStagedSample,
	stagedOrder *[]*jfrStagedSample,
	families *[2]bool,
) (events int64, returnErr error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			returnErr = fmt.Errorf("%w: parser panic: %v", errJFRCorrupt, recovered)
		}
	}()
	p := parser.NewParser(chunk, parser.Options{ChunkSizeLimit: len(chunk), SymbolProcessor: parser.ProcessSymbols})
	stacks := make(map[types.StackTraceRef]*jfrStagedSample)
	methodIDs := make(map[types.MethodRef]int32)
	var key []byte
	for {
		eventType, err := p.ParseEvent()
		if errors.Is(err, io.EOF) {
			return events, nil
		}
		if err != nil {
			return events, fmt.Errorf("%w: %v", errJFRCorrupt, err)
		}
		var ref types.StackTraceRef
		var slot int
		var value int64
		switch {
		case b.cpu && eventType == p.TypeMap.T_EXECUTION_SAMPLE:
			sample := p.ExecutionSample
			if state := p.GetThreadState(sample.State); state != nil && state.Name == "STATE_SLEEPING" {
				continue
			}
			ref, slot, value = sample.StackTrace, 0, int64(CPUInterval)
		case !b.cpu && eventType == p.TypeMap.T_ALLOC_IN_NEW_TLAB:
			sample := p.ObjectAllocationInNewTLAB
			ref, slot, value = sample.StackTrace, 0, int64(sample.TlabSize)
		case !b.cpu && eventType == p.TypeMap.T_ALLOC_OUTSIDE_TLAB:
			sample := p.ObjectAllocationOutsideTLAB
			ref, slot, value = sample.StackTrace, 2, int64(sample.AllocationSize)
		default:
			continue
		}

		entry, ok := stacks[ref]
		if !ok {
			ids, err := b.stackFrames(p, ref, frames, methodIDs)
			if err != nil {
				return events, err
			}
			if len(ids) == 0 {
				// 空栈不计入样本，与 perf 一致。
				stacks[ref] = nil
				continue
			}
			key = key[:0]
			for _, id := range ids {
				key = strconv.AppendInt(key, int64(id), 10)
				key = append(key, ';')
			}
			entry = staged[string(key)]
			if entry == nil {
				if len(staged) >= b.limits.MaxUniqueSamples {
					return events, executor.NewProfileConversionLimitError("unique_samples", b.limits.MaxUniqueSamples, len(staged)+1)
				}
				entry = &jfrStagedSample{frames: ids}
				staged[string(key)] = entry
				*stagedOrder = append(*stagedOrder, entry)
			}
			stacks[ref] = entry
		}
		if entry == nil {
			continue
		}
		if b.cpu {
			entry.values[slot] += value
		} else {
			entry.values[slot]++
			entry.values[slot+1] += value
			// 只有真正计入样本的事件才算出现过，全是空栈的那类不输出列。
			families[slot/2] = true
		}
		events++
	}
}

// stackFrames 把调用栈翻译成 Class.method 帧名在文件内帧名表里的下标，叶子在前。类不存在
// 时按空类名处理，类名或方法名为空时只取另一部分，两者都为空才跳过该帧（下标记为 -1）。
func (b *jfrProfileBuilder) stackFrames(
	p *parser.Parser,
	ref types.StackTraceRef,
	frames *jfrFileFrames,
	methodIDs map[types.MethodRef]int32,
) ([]int32, error) {
	stacktrace := p.GetStacktrace(ref)
	if stacktrace == nil {
		return nil, nil
	}
	if len(stacktrace.Frames) > b.limits.MaxFramesPerSample {
		return nil, executor.NewProfileConversionLimitError("sample_stack_depth", b.limits.MaxFramesPerSample, len(stacktrace.Frames))
	}
	ids := make([]int32, 0, len(stacktrace.Frames))
	for _, frame := range stacktrace.Frames {
		id, ok := methodIDs[frame.Method]
		if !ok {
			name := executor.TruncateName(b.methodName(p, frame.Method), b.limits.MaxStringBytes)
			id = -1
			if name != "" {
				id = frames.id(name)
			}
			methodIDs[frame.Method] = id
		}
		if id >= 0 {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

func (b *jfrProfileBuilder) methodName(p *parser.Parser, ref types.MethodRef) string {
	method := p.GetMethod(ref)
	if method == nil {
		return ""
	}
	var className string
	if class := p.GetClass(method.Type); class != nil {
		className = p.GetSymbolString(class.Name)
	}
	methodName := p.GetSymbolString(method.Name)
	switch {
	case className == "":
		// jfr-parser 的字符串零拷贝引用 JFR 缓冲区，留存前必须复制。
		return strings.Clone(methodName)
	case methodName == "":
		return strings.Clone(className)
	default:
		return className + "." + methodName
	}
}

// commit 把一个文件内暂存的调用栈合入产物，按 pid、comm 与 Location 序列聚合。names 是
// 该文件的帧名表，labels 是该文件的样本标签。
func (b *jfrProfileBuilder) commit(input Input, names []string, labels map[string][]string, staged *jfrStagedSample) error {
	locations := make([]*pprofprofile.Location, 0, len(staged.frames))
	key := append([]byte(input.Comm), 0)
	key = strconv.AppendInt(key, int64(input.PID), 10)
	key = append(key, 0)
	for i, id := range staged.frames {
		location, err := b.location(names[id])
		if err != nil {
			return err
		}
		locations = append(locations, location)
		if i > 0 {
			key = append(key, ';')
		}
		key = strconv.AppendUint(key, location.ID, 10)
	}
	if existing, ok := b.samples[string(key)]; ok {
		for i := range existing.values {
			existing.values[i] += staged.values[i]
		}
		return nil
	}
	if len(b.samples) >= b.limits.MaxUniqueSamples {
		return executor.NewProfileConversionLimitError("unique_samples", b.limits.MaxUniqueSamples, len(b.samples)+1)
	}
	attempted := b.uniqueSampleFrameRefs + len(locations)
	if attempted > b.limits.MaxUniqueSampleFrameRefs {
		return executor.NewProfileConversionLimitError("unique_sample_frame_refs", b.limits.MaxUniqueSampleFrameRefs, attempted)
	}
	sample := &jfrSample{locations: locations, values: staged.values, labels: labels}
	b.samples[string(key)] = sample
	b.order = append(b.order, sample)
	b.uniqueSampleFrameRefs = attempted
	return nil
}

func (b *jfrProfileBuilder) location(name string) (*pprofprofile.Location, error) {
	if location, ok := b.locations[name]; ok {
		return location, nil
	}
	if len(b.locations) >= b.limits.MaxLocations {
		return nil, executor.NewProfileConversionLimitError("locations", b.limits.MaxLocations, len(b.locations)+1)
	}
	if len(b.functions) >= b.limits.MaxFunctions {
		return nil, executor.NewProfileConversionLimitError("functions", b.limits.MaxFunctions, len(b.functions)+1)
	}
	function := &pprofprofile.Function{ID: uint64(len(b.functions) + 1), Name: name}
	b.functions[name] = function
	location := &pprofprofile.Location{
		ID:   uint64(len(b.locations) + 1),
		Line: []pprofprofile.Line{{Function: function}},
	}
	b.locations[name] = location
	return location, nil
}

// sampleLabels 在执行定位标签之外附加进程标签。comm 取进程名，不取 JFR 里的线程名：
// 按线程拆分会让同一调用栈裂成大量唯一样本。每个文件只构造一份，该文件的唯一样本共用，
// 产物写出前不会修改。
func (b *jfrProfileBuilder) sampleLabels(input Input) map[string][]string {
	label := make(map[string][]string, len(b.baseLabels)+2)
	for key, value := range b.baseLabels {
		label[key] = value
	}
	label["pid"] = []string{strconv.FormatInt(int64(input.PID), 10)}
	label["comm"] = []string{input.Comm}
	return label
}

// profile 组装最终产物。java_allocation 只输出出现过的事件类型列，不会出现全 0 的列。
func (b *jfrProfileBuilder) profile() *pprofprofile.Profile {
	result := &pprofprofile.Profile{
		TimeNanos:     b.timeNanos,
		DurationNanos: b.durationNanos,
	}
	columns := []int{0}
	if b.cpu {
		result.SampleType = []*pprofprofile.ValueType{{Type: executor.PeriodTypeCPU, Unit: "nanoseconds"}}
		result.PeriodType = &pprofprofile.ValueType{Type: executor.PeriodTypeCPU, Unit: "nanoseconds"}
		result.Period = int64(CPUInterval)
	} else {
		columns = columns[:0]
		for family, present := range b.allocFamilies {
			if !present {
				continue
			}
			columns = append(columns, family*2, family*2+1)
			result.SampleType = append(result.SampleType, javaAllocSampleTypes[family*2], javaAllocSampleTypes[family*2+1])
		}
		result.PeriodType = &pprofprofile.ValueType{Type: executor.PeriodTypeSpace, Unit: "bytes"}
		result.Period = AllocInterval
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
		values := make([]int64, len(columns))
		for i, column := range columns {
			values[i] = sample.values[column]
		}
		result.Sample = append(result.Sample, &pprofprofile.Sample{
			Location: sample.locations,
			Value:    values,
			Label:    sample.labels,
		})
	}
	return result
}

// write 校验产物结构后以未压缩 protobuf 写到运行目录，与 perf 的落盘形态一致。
func (b *jfrProfileBuilder) write(path string) (int64, error) {
	profile := b.profile()
	if err := profile.CheckValid(); err != nil {
		return 0, fmt.Errorf("invalid java profile: %w", err)
	}
	if err := executor.WriteProfileAtomic(profile, path); err != nil {
		return 0, fmt.Errorf("write java profile %s: %w", path, err)
	}
	info, err := os.Stat(path)
	if err != nil {
		return 0, fmt.Errorf("stat java profile %s: %w", path, err)
	}
	return info.Size(), nil
}
