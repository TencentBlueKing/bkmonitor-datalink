// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License");

package perf

import (
	"bufio"
	"context"
	"debug/elf"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	pprofprofile "github.com/google/pprof/profile"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/tasks/active_profile/executor"
)

type profileStats struct {
	Samples                 int64
	TotalFrames             int64
	UnknownFrames           int64
	UnknownDSOTop           []executor.DSOCount
	SymbolizationStatus     string
	SymbolizerBackend       string
	SymbolizationCandidates int64
	SymbolizationAttempts   int64
	SymbolizedLocations     int64
	InlineLocations         int64
	SymbolizationFailures   int64
	SymbolizationSkipped    int64
	SymbolizationUnresolved int64
	SymbolizationError      string
}

type perfFrame struct {
	IP           uint64
	DSO          string
	DSOOffset    uint64
	HasDSOOffset bool
	Symbol       string
	// Object 是 Beat 为这一帧做符号化时打开的文件，由 addSample 按样本进程填写，解析阶段为空。
	Object dsoObject
}

// dsoObject 是 Beat 为某一帧做符号化时打开的文件。
type dsoObject struct {
	// path 为空表示不打开任何文件，这一帧只用 perf 自己解析的符号。
	path string
	// mountNS 区分不同 mount namespace 里同路径的文件，与 Beat 同一 namespace 时为 0。
	mountNS uint64
	// perfSymbolUnreliable 表示进程在转换时已经退出：perf 只能按宿主上的同名路径解析，宿主上
	// 恰好有同名文件时会给出错误的函数名，因此不采信它的符号。
	perfSymbolUnreliable bool
}

// dsoLocator 决定转换时为某个进程的 DSO 打开哪个文件。perf 输出的 DSO 是进程视角的路径，
// 容器里的进程看到的路径在宿主上未必是同一个文件。
type dsoLocator interface {
	locate(pid int64, dso string) dsoObject
}

type perfSample struct {
	Period int64
	Comm   string
	PID    int64
	Frames []perfFrame
}

var sampleHeaderPattern = regexp.MustCompile(`^(.*?)\s+(\d+)\s+\d+(?:\.\d+)?:`)

func convertPerfScript(scriptPath, outputPath string, conf perfConfig) (profileStats, error) {
	fp, err := os.Open(scriptPath)
	if err != nil {
		return profileStats{}, err
	}
	defer fp.Close()
	return convertPerfScriptReader(fp, outputPath, conf)
}

func convertPerfScriptReader(reader io.Reader, outputPath string, conf perfConfig) (profileStats, error) {
	return convertPerfScriptReaderContext(context.Background(), reader, outputPath, conf)
}

func convertPerfScriptReaderContext(
	ctx context.Context,
	reader io.Reader,
	outputPath string,
	conf perfConfig,
) (profileStats, error) {
	builder := newProfileBuilder(ctx, conf)
	defer builder.close()

	stats, err := parsePerfScriptReaderContext(ctx, reader, conf, builder.addSample)
	if err != nil {
		return stats, err
	}
	if stats.Samples == 0 {
		return stats, fmt.Errorf("perf script contains no samples: %w", executor.ErrEmptyProfile)
	}

	stats.UnknownFrames = builder.unknownFrames
	stats.TotalFrames = builder.totalFrames
	stats.UnknownDSOTop = builder.topUnknownDSOs(20)
	stats.SymbolizationStatus = builder.symbolizationStatus()
	stats.SymbolizerBackend = builder.symbolizerBackend()
	stats.SymbolizationCandidates = builder.symbolizationCandidates
	stats.SymbolizationAttempts = int64(builder.symbolizationAttempts)
	stats.SymbolizedLocations = builder.symbolizedLocations
	stats.InlineLocations = builder.inlineLocations
	stats.SymbolizationFailures = builder.symbolizationFailures
	stats.SymbolizationSkipped = builder.symbolizationSkipped
	stats.SymbolizationUnresolved = builder.symbolizationUnresolved
	stats.SymbolizationError = builder.symbolizationError()

	if err := executor.ContextCause(ctx); err != nil {
		return stats, err
	}
	if err := builder.profile.CheckValid(); err != nil {
		return stats, fmt.Errorf("validate pprof: %w", err)
	}
	if err := executor.ContextCause(ctx); err != nil {
		return stats, err
	}
	if err := builder.write(ctx, outputPath); err != nil {
		return stats, err
	}
	return stats, nil
}

// write 把产物写到 outputPath。开启内存保护时先按估算占住编码所需的内存：编码整份 pprof 的额外
// 峰值与已构建的 profile 本身相当（实测 5 万唯一样本约 93 MB），按唯一样本的定期复查管不到，
// 放不下以 memory_limit 失败、不写产物。
func (b *profileBuilder) write(ctx context.Context, outputPath string) error {
	if b.reserveMemory != nil {
		estimate := b.writeEstimate()
		release, err := b.reserveMemory(estimate)
		if err != nil {
			return fmt.Errorf("writing the perf profile needs about %d MB: %w", estimate/executor.BytesPerMB, err)
		}
		defer release()
	}
	return executor.WriteProfileAtomicContext(ctx, b.profile, outputPath)
}

// writeEstimate 估算写出产物时还要额外占用的内存，见 executor.ProfileWriteEstimate。
func (b *profileBuilder) writeEstimate() uint64 {
	var stringBytes uint64
	for _, function := range b.profile.Function {
		stringBytes += uint64(len(function.Name) + len(function.Filename))
	}
	for _, mapping := range b.profile.Mapping {
		stringBytes += uint64(len(mapping.File))
	}
	entries := len(b.profile.Location) + len(b.profile.Function) + len(b.profile.Mapping)
	return executor.ProfileWriteEstimate(len(b.profile.Sample), b.uniqueSampleFrameRefs, entries, stringBytes)
}

func convertPerfScriptReaderSafely(
	reader io.Reader,
	outputPath string,
	conf perfConfig,
) (stats profileStats, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("convert perf script panic: %v", recovered)
		}
	}()
	return convertPerfScriptReader(reader, outputPath, conf)
}

func convertPerfScriptReaderSafelyContext(
	ctx context.Context,
	reader io.Reader,
	outputPath string,
	conf perfConfig,
) (stats profileStats, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("convert perf script panic: %v", recovered)
		}
	}()
	return convertPerfScriptReaderContext(ctx, reader, outputPath, conf)
}

func parsePerfScriptReader(reader io.Reader, conf perfConfig, consume func(perfSample) error) (profileStats, error) {
	return parsePerfScriptReaderContext(context.Background(), reader, conf, consume)
}

// parsePerfScriptReaderContext 流式解析 perf script 输出，逐个样本交给 consume。consume 不能
// 留存 sample.Frames：下一个样本复用同一块帧缓冲，长时间采集的样本数十万，逐个分配会让
// 转换期间的分配量翻倍。
func parsePerfScriptReaderContext(
	ctx context.Context,
	reader io.Reader,
	conf perfConfig,
	consume func(perfSample) error,
) (profileStats, error) {
	var (
		current perfSample
		active  bool
		stats   profileStats
		lines   uint64
	)
	defaultPeriod := int64(time.Second) / int64(conf.FrequencyHz)
	eventToken := conf.Event + ":"

	limits := conf.ProfileBuildLimits.Normalized()
	flush := func() error {
		if !active || len(current.Frames) == 0 {
			active = false
			return nil
		}
		active = false
		if err := consume(current); err != nil {
			return err
		}
		stats.Samples++
		return nil
	}

	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		lines++
		// A context check on every perf-script line is measurable on large
		// system profiles. Checking every 256 lines keeps cancellation prompt
		// while preserving streaming throughput.
		if lines&255 == 0 {
			if err := executor.ContextCause(ctx); err != nil {
				return stats, err
			}
		}
		line := scanner.Text()
		if strings.TrimSpace(line) == "" {
			if err := flush(); err != nil {
				return stats, err
			}
			continue
		}
		if !startsWithSpace(line) && strings.Contains(line, eventToken) {
			if err := flush(); err != nil {
				return stats, err
			}
			comm, pid := parseSampleIdentity(line)
			if len(comm) > limits.MaxStringBytes {
				return stats, executor.NewProfileConversionLimitError(
					"comm_string_bytes",
					limits.MaxStringBytes,
					len(comm),
				)
			}
			current = perfSample{
				Period: parseSamplePeriod(line, eventToken, defaultPeriod),
				Comm:   comm,
				PID:    pid,
				Frames: current.Frames[:0],
			}
			active = true
			continue
		}
		if !active || !startsWithSpace(line) {
			continue
		}
		frame, ok := parseFrame(line, conf.OffsetMode)
		if ok {
			if len(frame.DSO) > limits.MaxStringBytes {
				return stats, executor.NewProfileConversionLimitError(
					"dso_string_bytes",
					limits.MaxStringBytes,
					len(frame.DSO),
				)
			}
			if len(frame.Symbol) > limits.MaxStringBytes {
				return stats, executor.NewProfileConversionLimitError(
					"symbol_string_bytes",
					limits.MaxStringBytes,
					len(frame.Symbol),
				)
			}
			if len(current.Frames) >= limits.MaxFramesPerSample {
				return stats, executor.NewProfileConversionLimitError(
					"sample_stack_depth",
					limits.MaxFramesPerSample,
					len(current.Frames)+1,
				)
			}
			current.Frames = append(current.Frames, frame)
		}
	}
	if err := scanner.Err(); err != nil {
		return stats, err
	}
	if err := executor.ContextCause(ctx); err != nil {
		return stats, err
	}
	if err := flush(); err != nil {
		return stats, err
	}
	return stats, nil
}

func parseSampleIdentity(line string) (string, int64) {
	match := sampleHeaderPattern.FindStringSubmatch(line)
	if len(match) != 3 {
		return "", 0
	}
	pid, err := strconv.ParseInt(match[2], 10, 64)
	if err != nil {
		return strings.TrimSpace(match[1]), 0
	}
	return strings.TrimSpace(match[1]), pid
}

func startsWithSpace(line string) bool {
	return len(line) > 0 && (line[0] == ' ' || line[0] == '\t')
}

func parseSamplePeriod(line, eventToken string, fallback int64) int64 {
	fields := strings.Fields(line)
	for i, field := range fields {
		if field == eventToken && i > 0 {
			value := strings.TrimSuffix(fields[i-1], ":")
			if period, err := strconv.ParseInt(value, 10, 64); err == nil && period > 0 {
				return period
			}
		}
	}
	return fallback
}

// isKernelDSO 判断该帧是否来自内核或无法归属的映射。perf 对这类 DSO 打印的始终是
// raw ip，不是文件偏移。
func isKernelDSO(dso string) bool {
	return dso == "" || strings.HasPrefix(dso, "[")
}

func parseFrame(line string, mode executor.ScriptOffsetMode) (perfFrame, bool) {
	trimmed := strings.TrimSpace(line)
	sep := strings.IndexAny(trimmed, " \t")
	if sep <= 0 {
		return perfFrame{}, false
	}
	ip, err := strconv.ParseUint(strings.TrimPrefix(trimmed[:sep], "0x"), 16, 64)
	if err != nil {
		return perfFrame{}, false
	}
	rest := strings.TrimLeft(trimmed[sep+1:], " \t")
	if rest == "" {
		return perfFrame{}, false
	}

	frame := perfFrame{IP: ip}
	// 部分 perf 版本把文件偏移打印在 (dso) 后的独立列，如:
	//   40040f busy3+0xf (/tmp/perf-busy) 0x40f
	if !strings.HasSuffix(rest, ")") {
		lastSpace := strings.LastIndexAny(rest, " \t")
		if lastSpace < 0 {
			return perfFrame{}, false
		}
		tail := strings.TrimPrefix(rest[lastSpace+1:], "+")
		if !strings.HasPrefix(tail, "0x") {
			return perfFrame{}, false
		}
		offset, parseErr := strconv.ParseUint(strings.TrimPrefix(tail, "0x"), 16, 64)
		if parseErr != nil {
			return perfFrame{}, false
		}
		frame.DSOOffset = offset
		frame.HasDSOOffset = true
		rest = strings.TrimRight(rest[:lastSpace], " \t")
		if !strings.HasSuffix(rest, ")") {
			return perfFrame{}, false
		}
	}

	// 从行尾反查与最后一个 ')' 配对的 '('，兼容含空格 DSO 路径、(/path/app (deleted))
	// 以及含空格与括号的 C++ 符号（如 operator new(unsigned long)+0x1c）。
	openIdx := matchingOpenParen(rest)
	if openIdx < 0 || (openIdx > 0 && rest[openIdx-1] != ' ' && rest[openIdx-1] != '\t') {
		return perfFrame{}, false
	}

	dsoValue := rest[openIdx+1 : len(rest)-1]
	frame.DSO = dsoValue
	if offsetIndex := strings.LastIndex(dsoValue, "+0x"); offsetIndex > 0 {
		if offset, parseErr := strconv.ParseUint(dsoValue[offsetIndex+3:], 16, 64); parseErr == nil {
			frame.DSO = dsoValue[:offsetIndex]
			frame.DSOOffset = offset
			frame.HasDSOOffset = true
		}
	}

	symbolPart := strings.TrimSpace(rest[:openIdx])
	if symbolPart != "" && symbolPart != "[unknown]" {
		frame.Symbol = stripSymbolOffset(symbolPart)
	}
	// perf < 6.4 没有 dsoff 字段，callchain 第一列对非内核 DSO 本身就是文件偏移。
	// 内核模块（.ko）同样被 perf 视为内核 DSO 而打印 raw ip，这里按 DSO 名无法区分，
	// 属于已知的次要偏差：用户态 CPU profile 中内核模块占比极低，且其符号通常已由
	// perf 自己的 sym 字段解出。
	if mode == executor.OffsetModeLegacyIP && !frame.HasDSOOffset && !isKernelDSO(frame.DSO) {
		frame.DSOOffset = frame.IP
		frame.HasDSOOffset = true
	}
	return frame, true
}

func matchingOpenParen(s string) int {
	depth := 0
	for i := len(s) - 1; i >= 0; i-- {
		switch s[i] {
		case ')':
			depth++
		case '(':
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

func stripSymbolOffset(symbol string) string {
	if idx := strings.LastIndex(symbol, "+0x"); idx > 0 {
		if _, err := strconv.ParseUint(symbol[idx+3:], 16, 64); err == nil {
			return symbol[:idx]
		}
	}
	return symbol
}

// locationKey 是 Location 的缓存键。perf script 对同地址内联栈会按不同 Symbol 打印多帧，
// 键纳入 Symbol 避免 inner->middle->outer 在同一 IP 撞缓存坍缩成 inner->inner->outer。
type locationKey struct {
	dso    string
	ip     uint64
	symbol string
	// mountNS 与 located 让解析方式不同的帧各自成为 Location：不同容器里同路径的文件可能不同，
	// 拿不到文件的帧也不能与拿到文件的帧共用解析结果。
	mountNS uint64
	located bool
}

type processKey struct {
	pid  int64
	comm string
}

type profileBuilder struct {
	profile *pprofprofile.Profile
	// baseSampleLabels 是本次执行的定位标签，与具体样本无关，因此只构造一次并在
	// 所有样本间共享。
	baseSampleLabels map[string][]string
	// processLabels 是附加了 pid、comm 的样本标签，同一进程的唯一样本共用一份。
	processLabels map[processKey]map[string][]string
	resolvers     map[string]*elfResolver
	mappings      map[string]*pprofprofile.Mapping
	functions     map[string]*pprofprofile.Function
	locations     map[locationKey]*pprofprofile.Location
	sampleIndex   map[string]*pprofprofile.Sample
	// sampleKey 与 sampleLocations 是 addSample 的复用缓冲：重复样本占绝大多数，只有
	// 新的唯一样本才分配。
	sampleKey             []byte
	sampleLocations       []*pprofprofile.Location
	nextMappingID         uint64
	nextFuncID            uint64
	nextLocID             uint64
	totalFrames           int64
	unknownFrames         int64
	unknownByDSO          map[string]int64
	limits                executor.ProfileBuildLimits
	uniqueSampleFrameRefs int
	// checkMemory 在开启内存保护时按新增唯一样本同步复查内存，未开启时为 nil。
	checkMemory func() error
	// reserveMemory 在开启内存保护时于写出前占住估算的内存，未开启时为 nil。
	reserveMemory func(bytes uint64) (func(), error)

	symbolizer               inlineSymbolizer
	locator                  dsoLocator
	symbolCache              map[string][]symbolizedFrame
	resolveAddress           func(perfFrame) (uint64, bool)
	maxSymbolizedLocations   int
	maxSymbolizedBytes       int
	maxELFResolvers          int
	symbolizationAttempts    int
	symbolizationCandidates  int64
	symbolizedBytes          int
	symbolizedLocations      int64
	inlineLocations          int64
	symbolizationFailures    int64
	symbolizationSkipped     int64
	symbolizationUnresolved  int64
	symbolizationLimitReason string
	closeOnce                sync.Once
}

func newProfileBuilder(ctx context.Context, conf perfConfig) *profileBuilder {
	var symbolizer inlineSymbolizer
	if conf.InlineSymbolization == inlineSymbolizationAuto {
		symbolizer = newAutoSymbolizer(ctx, discoverSymbolizerOptions())
	}
	return newProfileBuilderWithSymbolizer(conf, symbolizer)
}

func newProfileBuilderWithSymbolizer(conf perfConfig, symbolizer inlineSymbolizer) *profileBuilder {
	period := int64(time.Second) / int64(conf.FrequencyHz)
	duration := time.Duration(conf.DurationSec) * time.Second
	if conf.RecordDuration > 0 {
		duration = conf.RecordDuration
	}
	builder := &profileBuilder{
		profile: &pprofprofile.Profile{
			SampleType: []*pprofprofile.ValueType{
				{Type: "samples", Unit: "count"},
				{Type: "cpu", Unit: "nanoseconds"},
			},
			PeriodType:    &pprofprofile.ValueType{Type: executor.PeriodTypeCPU, Unit: "nanoseconds"},
			Period:        period,
			TimeNanos:     time.Now().Add(-duration).UnixNano(),
			DurationNanos: int64(duration),
		},
		baseSampleLabels:       executor.NewBaseSampleLabels(conf.Labels),
		processLabels:          make(map[processKey]map[string][]string),
		resolvers:              make(map[string]*elfResolver),
		mappings:               make(map[string]*pprofprofile.Mapping),
		functions:              make(map[string]*pprofprofile.Function),
		locations:              make(map[locationKey]*pprofprofile.Location),
		sampleIndex:            make(map[string]*pprofprofile.Sample),
		nextMappingID:          1,
		nextFuncID:             1,
		nextLocID:              1,
		unknownByDSO:           make(map[string]int64),
		limits:                 conf.ProfileBuildLimits.Normalized(),
		symbolizer:             symbolizer,
		locator:                conf.DSOLocator,
		symbolCache:            make(map[string][]symbolizedFrame),
		maxSymbolizedLocations: defaultMaxSymbolizedLocations,
		maxSymbolizedBytes:     defaultMaxSymbolizedBytes,
		maxELFResolvers:        defaultMaxELFResolvers,
	}
	builder.resolveAddress = builder.symbolAddress
	if conf.ResourceGuard != nil && conf.ResourceGuardPolicy.MemoryEnabled() {
		guard, runID := conf.ResourceGuard, conf.OutputDir
		builder.checkMemory = func() error { return guard.CheckMemory(runID) }
		builder.reserveMemory = func(bytes uint64) (func(), error) { return guard.ReserveMemory(runID, bytes) }
	}
	return builder
}

func (b *profileBuilder) close() {
	b.closeOnce.Do(func() {
		if b.symbolizer != nil {
			_ = b.symbolizer.Close()
		}
		for _, resolver := range b.resolvers {
			if resolver != nil {
				_ = resolver.close()
			}
		}
	})
}

func (b *profileBuilder) addSample(sample perfSample) error {
	locations := b.sampleLocations[:0]
	key := append(b.sampleKey[:0], sample.Comm...)
	key = append(key, 0)
	key = strconv.AppendInt(key, sample.PID, 10)
	key = append(key, 0)
	for i, frame := range sample.Frames {
		b.totalFrames++
		frame.Object = b.locateObject(sample.PID, frame.DSO)
		if frame.Object.perfSymbolUnreliable {
			frame.Symbol = ""
		}
		location, known, err := b.location(frame)
		if err != nil {
			return err
		}
		if !known {
			b.unknownFrames++
			dso := frame.DSO
			if dso == "" {
				dso = "[unknown]"
			}
			b.unknownByDSO[dso]++
		}
		locations = append(locations, location)
		if i > 0 {
			key = append(key, ';')
		}
		key = strconv.AppendUint(key, location.ID, 10)
	}
	b.sampleLocations, b.sampleKey = locations, key

	if existing, ok := b.sampleIndex[string(key)]; ok {
		existing.Value[0]++
		existing.Value[1] += sample.Period
		return nil
	}
	if len(b.sampleIndex) >= b.limits.MaxUniqueSamples {
		return executor.NewProfileConversionLimitError(
			"unique_samples",
			b.limits.MaxUniqueSamples,
			len(b.sampleIndex)+1,
		)
	}
	attemptedFrameRefs := b.uniqueSampleFrameRefs + len(locations)
	if attemptedFrameRefs > b.limits.MaxUniqueSampleFrameRefs {
		return executor.NewProfileConversionLimitError(
			"unique_sample_frame_refs",
			b.limits.MaxUniqueSampleFrameRefs,
			attemptedFrameRefs,
		)
	}
	entry := &pprofprofile.Sample{
		Location: slices.Clone(locations),
		Value:    []int64{1, sample.Period},
		Label:    b.sampleLabels(sample),
	}
	b.sampleIndex[string(key)] = entry
	b.profile.Sample = append(b.profile.Sample, entry)
	b.uniqueSampleFrameRefs = attemptedFrameRefs
	if b.checkMemory != nil && len(b.sampleIndex)%uniqueSamplesPerMemoryCheck == 0 {
		return b.checkMemory()
	}
	return nil
}

// sampleLabels 在执行定位标签之外附加进程标签，多进程合并产物依赖 pid/comm 区分。同一进程
// 的唯一样本标签完全相同，共用一份 map：长时间多进程采集的唯一样本上十万，各复制一份会
// 占上百 MB。产物写出前不会修改这些 map。
func (b *profileBuilder) sampleLabels(sample perfSample) map[string][]string {
	key := processKey{pid: sample.PID, comm: sample.Comm}
	if label, ok := b.processLabels[key]; ok {
		return label
	}
	// comm 引用 perf script 的整行，留存前复制。
	key.comm = strings.Clone(key.comm)
	label := make(map[string][]string, len(b.baseSampleLabels)+2)
	for name, value := range b.baseSampleLabels {
		label[name] = value
	}
	label["pid"] = []string{strconv.FormatInt(sample.PID, 10)}
	label["comm"] = []string{key.comm}
	b.processLabels[key] = label
	return label
}

func (b *profileBuilder) topUnknownDSOs(limit int) []executor.DSOCount {
	counts := make([]executor.DSOCount, 0, len(b.unknownByDSO))
	for dso, count := range b.unknownByDSO {
		counts = append(counts, executor.DSOCount{DSO: dso, Count: count})
	}
	sort.Slice(counts, func(i, j int) bool {
		if counts[i].Count == counts[j].Count {
			return counts[i].DSO < counts[j].DSO
		}
		return counts[i].Count > counts[j].Count
	})
	if len(counts) > limit {
		counts = counts[:limit]
	}
	return counts
}

// locateObject 返回 Beat 为这一帧打开的文件。没有 locator 时（非 Linux、测试）沿用 perf
// 输出的路径。
func (b *profileBuilder) locateObject(pid int64, dso string) dsoObject {
	if b.locator == nil || isKernelDSO(dso) {
		return dsoObject{path: dso}
	}
	return b.locator.locate(pid, dso)
}

func (b *profileBuilder) resolve(frame perfFrame) (string, string, int64, bool) {
	if frame.DSO == "" || strings.HasPrefix(frame.DSO, "[") {
		return "", "", 0, false
	}
	resolver := b.getELFResolver(frame.Object.path)
	if resolver == nil {
		return "", "", 0, false
	}
	return resolver.resolve(frame)
}

func (b *profileBuilder) getELFResolver(path string) *elfResolver {
	if path == "" || strings.HasPrefix(path, "[") {
		return nil
	}
	resolver, ok := b.resolvers[path]
	if !ok {
		if len(b.resolvers) >= b.maxELFResolvers {
			return nil
		}
		path = strings.Clone(path)
		var err error
		resolver, err = newELFResolver(path)
		if err != nil {
			b.resolvers[path] = nil
			return nil
		}
		b.resolvers[path] = resolver
	}
	return resolver
}

func (b *profileBuilder) symbolAddress(frame perfFrame) (uint64, bool) {
	resolver := b.getELFResolver(frame.Object.path)
	if resolver == nil {
		return 0, false
	}
	return resolver.objectAddress(frame)
}

func (b *profileBuilder) mapping(dso string) (*pprofprofile.Mapping, error) {
	if mapping, ok := b.mappings[dso]; ok {
		return mapping, nil
	}
	if len(b.mappings) >= b.limits.MaxMappings {
		return nil, executor.NewProfileConversionLimitError(
			"mappings",
			b.limits.MaxMappings,
			len(b.mappings)+1,
		)
	}
	dso = strings.Clone(dso)
	mapping := &pprofprofile.Mapping{
		ID:           b.nextMappingID,
		File:         dso,
		HasFunctions: true,
	}
	b.nextMappingID++
	b.mappings[dso] = mapping
	b.profile.Mapping = append(b.profile.Mapping, mapping)
	return mapping, nil
}

func (b *profileBuilder) location(frame perfFrame) (*pprofprofile.Location, bool, error) {
	key := locationKey{
		dso:     frame.DSO,
		ip:      frame.IP,
		symbol:  frame.Symbol,
		mountNS: frame.Object.mountNS,
		located: frame.Object.path != "",
	}
	if location, ok := b.locations[key]; ok {
		return location, locationHasFunction(location), nil
	}
	if len(b.locations) >= b.limits.MaxLocations {
		return nil, false, executor.NewProfileConversionLimitError(
			"locations",
			b.limits.MaxLocations,
			len(b.locations)+1,
		)
	}
	frames := b.locationFrames(frame)
	newFunctions := make(map[string]struct{}, len(frames))
	for _, frameLine := range frames {
		if len(frameLine.Function) > b.limits.MaxStringBytes {
			return nil, false, executor.NewProfileConversionLimitError(
				"function_string_bytes",
				b.limits.MaxStringBytes,
				len(frameLine.Function),
			)
		}
		if len(frameLine.File) > b.limits.MaxStringBytes {
			return nil, false, executor.NewProfileConversionLimitError(
				"file_string_bytes",
				b.limits.MaxStringBytes,
				len(frameLine.File),
			)
		}
		if frameLine.Function == "" {
			continue
		}
		functionKey := frameLine.Function + "\x00" + frameLine.File
		if _, exists := b.functions[functionKey]; exists {
			continue
		}
		newFunctions[functionKey] = struct{}{}
	}
	if len(b.functions)+len(newFunctions) > b.limits.MaxFunctions {
		return nil, false, executor.NewProfileConversionLimitError(
			"functions",
			b.limits.MaxFunctions,
			len(b.functions)+len(newFunctions),
		)
	}
	mapping, err := b.mapping(frame.DSO)
	if err != nil {
		return nil, false, err
	}
	location := &pprofprofile.Location{
		ID:      b.nextLocID,
		Mapping: mapping,
		Address: frame.IP,
	}
	b.nextLocID++
	for _, frameLine := range frames {
		if frameLine.Function == "" {
			continue
		}
		function, err := b.function(frameLine.Function, frameLine.File, frameLine.StartLine)
		if err != nil {
			return nil, false, err
		}
		location.Line = append(location.Line, pprofprofile.Line{Function: function, Line: frameLine.Line})
		if frameLine.File != "" && frameLine.File != frame.DSO {
			mapping.HasFilenames = true
		}
		if frameLine.Line > 0 {
			mapping.HasLineNumbers = true
		}
	}
	if len(location.Line) > 1 {
		mapping.HasInlineFrames = true
	}
	// 帧里的字符串引用 perf script 的整行，留存前复制。
	key.dso, key.symbol = strings.Clone(key.dso), strings.Clone(key.symbol)
	b.locations[key] = location
	b.profile.Location = append(b.profile.Location, location)
	return location, locationHasFunction(location), nil
}

func (b *profileBuilder) locationFrames(frame perfFrame) []symbolizedFrame {
	if b.symbolizer == nil || frame.DSO == "" || strings.HasPrefix(frame.DSO, "[") {
		return b.basicLocationFrames(frame)
	}
	b.symbolizationCandidates++
	if !b.symbolizer.Available() {
		b.symbolizationSkipped++
		if b.symbolizationLimitReason == "" {
			b.symbolizationLimitReason = "symbolizer unavailable or its deadline was reached"
		}
		return b.basicLocationFrames(frame)
	}
	address, ok := b.resolveAddress(frame)
	if !ok {
		b.symbolizationUnresolved++
		return b.basicLocationFrames(frame)
	}
	cacheKey := fmt.Sprintf("%s:%x", frame.Object.path, address)
	if cached, exists := b.symbolCache[cacheKey]; exists {
		if len(cached) > 0 {
			return cached
		}
		return b.basicLocationFrames(frame)
	}
	if b.symbolizationAttempts >= b.maxSymbolizedLocations {
		b.symbolizationSkipped++
		b.symbolizationLimitReason = fmt.Sprintf(
			"symbolization unique-location limit %d reached",
			b.maxSymbolizedLocations,
		)
		return b.basicLocationFrames(frame)
	}
	b.symbolizationAttempts++
	frames, err := b.symbolizer.Symbolize(frame.Object.path, address)
	if err != nil {
		b.symbolizationFailures++
		b.symbolCache[cacheKey] = nil
		return b.basicLocationFrames(frame)
	}
	if len(frames) == 0 {
		b.symbolizationUnresolved++
		b.symbolCache[cacheKey] = nil
		return b.basicLocationFrames(frame)
	}
	frameBytes := symbolizedFramesSize(frames)
	if b.symbolizedBytes+frameBytes > b.maxSymbolizedBytes {
		b.symbolizationSkipped++
		b.symbolizationLimitReason = fmt.Sprintf(
			"symbolization cache limit %d bytes reached",
			b.maxSymbolizedBytes,
		)
		b.symbolCache[cacheKey] = nil
		return b.basicLocationFrames(frame)
	}
	b.symbolizedBytes += frameBytes
	b.symbolizedLocations++
	if len(frames) > 1 {
		b.inlineLocations++
	}
	b.symbolCache[cacheKey] = frames
	return frames
}

func symbolizedFramesSize(frames []symbolizedFrame) int {
	const frameOverheadEstimate = 64
	total := 0
	for _, frame := range frames {
		total += len(frame.Function) + len(frame.File) + frameOverheadEstimate
	}
	return total
}

func (b *profileBuilder) basicLocationFrames(frame perfFrame) []symbolizedFrame {
	functionName := frame.Symbol
	fileName := frame.DSO
	line := int64(0)
	if functionName == "" {
		if resolvedName, resolvedFile, resolvedLine, ok := b.resolve(frame); ok {
			functionName = resolvedName
			if resolvedFile != "" {
				fileName = resolvedFile
			}
			line = resolvedLine
		}
	}
	if functionName == "" {
		return nil
	}
	return []symbolizedFrame{{Function: functionName, File: fileName, Line: line}}
}

func locationHasFunction(location *pprofprofile.Location) bool {
	for _, line := range location.Line {
		if line.Function != nil && line.Function.Name != "" {
			return true
		}
	}
	return false
}

func (b *profileBuilder) symbolizerBackend() string {
	if b.symbolizer == nil {
		return "off"
	}
	return b.symbolizer.Backend()
}

func (b *profileBuilder) symbolizationError() string {
	if b.symbolizer == nil {
		return ""
	}
	messages := make([]string, 0, 2)
	if lastError := strings.TrimSpace(b.symbolizer.LastError()); lastError != "" {
		messages = append(messages, lastError)
	}
	if b.symbolizationLimitReason != "" {
		messages = append(messages, b.symbolizationLimitReason)
	}
	return limitString(strings.Join(messages, "; "), maxSymbolizerStringBytes)
}

func (b *profileBuilder) symbolizationStatus() string {
	if b.symbolizer == nil {
		return symbolizationDisabled
	}
	if b.symbolizerBackend() == "basic" && b.symbolizationAttempts == 0 {
		return symbolizationUnavailable
	}
	if b.symbolizationFailures > 0 || b.symbolizationSkipped > 0 ||
		b.symbolizationUnresolved > 0 || b.symbolizationError() != "" {
		return symbolizationDegraded
	}
	return symbolizationComplete
}

func (b *profileBuilder) function(name, file string, startLine int64) (*pprofprofile.Function, error) {
	key := name + "\x00" + file
	if function, ok := b.functions[key]; ok {
		if function.StartLine == 0 && startLine > 0 {
			function.StartLine = startLine
		}
		return function, nil
	}
	if len(b.functions) >= b.limits.MaxFunctions {
		return nil, executor.NewProfileConversionLimitError(
			"functions",
			b.limits.MaxFunctions,
			len(b.functions)+1,
		)
	}
	name, file = strings.Clone(name), strings.Clone(file)
	function := &pprofprofile.Function{
		ID:         b.nextFuncID,
		Name:       name,
		SystemName: name,
		Filename:   file,
		StartLine:  startLine,
	}
	b.nextFuncID++
	b.functions[key] = function
	b.profile.Function = append(b.profile.Function, function)
	return function, nil
}

type elfResolver struct {
	file        *elf.File
	rawFile     *os.File
	symbols     []elf.Symbol
	symbolsOnce sync.Once
}

func newELFResolver(path string) (*elfResolver, error) {
	rawFile, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	stat, err := rawFile.Stat()
	if err != nil {
		_ = rawFile.Close()
		return nil, err
	}
	if !stat.Mode().IsRegular() {
		_ = rawFile.Close()
		return nil, fmt.Errorf("ELF path is not a regular file")
	}
	if stat.Size() <= 0 || stat.Size() > maxSymbolizerDSOFileBytes {
		_ = rawFile.Close()
		return nil, fmt.Errorf("ELF size %d is outside the supported range", stat.Size())
	}
	file, err := elf.NewFile(rawFile)
	if err != nil {
		_ = rawFile.Close()
		return nil, err
	}
	return &elfResolver{file: file, rawFile: rawFile}, nil
}

func (r *elfResolver) close() error {
	if r == nil || r.rawFile == nil {
		return nil
	}
	err := r.rawFile.Close()
	r.rawFile = nil
	return err
}

func (r *elfResolver) loadSymbols() {
	r.symbolsOnce.Do(func() {
		symbols, _ := r.file.Symbols()
		dynamic, _ := r.file.DynamicSymbols()
		symbols = append(symbols, dynamic...)
		functions := make([]elf.Symbol, 0, len(symbols))
		for _, symbol := range symbols {
			if elf.ST_TYPE(symbol.Info) == elf.STT_FUNC && symbol.Value > 0 && symbol.Name != "" {
				functions = append(functions, symbol)
			}
		}
		sort.Slice(functions, func(i, j int) bool {
			return functions[i].Value < functions[j].Value
		})
		r.symbols = functions
	})
}

func (r *elfResolver) resolve(frame perfFrame) (string, string, int64, bool) {
	r.loadSymbols()
	address, ok := r.objectAddress(frame)
	if !ok {
		return "", "", 0, false
	}

	index := sort.Search(len(r.symbols), func(i int) bool {
		return r.symbols[i].Value > address
	}) - 1
	if index < 0 {
		return "", "", 0, false
	}
	symbol := r.symbols[index]
	if symbol.Size > 0 && address >= symbol.Value+symbol.Size {
		return "", "", 0, false
	}
	return symbol.Name, frame.DSO, 0, symbol.Name != ""
}

// objectAddress 把一帧换算成可用于查符号表的 ELF 虚拟地址。
//
// 优先使用文件偏移：它与加载基址无关，两种 perf 输出语义下都正确，也避免了
// "非 PIE 可执行文件在 legacy 模式下第一列是偏移、却被当成虚拟地址查表"的问题。
// 只有拿不到偏移时才退回第一列——此时它只对非 PIE（ET_EXEC）有意义，因为这类镜像
// 链接地址固定、不参与 ASLR，运行时地址本身就等于 ELF 虚拟地址；ET_DYN 缺少偏移
// 则无法反推加载基址，只能放弃。
func (r *elfResolver) objectAddress(frame perfFrame) (uint64, bool) {
	if frame.HasDSOOffset {
		if address, ok := r.offsetToVirtualAddress(frame.DSOOffset); ok {
			return address, true
		}
	}
	if r.file.Type != elf.ET_DYN {
		return frame.IP, true
	}
	return 0, false
}

func (r *elfResolver) offsetToVirtualAddress(offset uint64) (uint64, bool) {
	for _, program := range r.file.Progs {
		if program.Type != elf.PT_LOAD {
			continue
		}
		if offset >= program.Off && offset < program.Off+program.Filesz {
			return program.Vaddr + offset - program.Off, true
		}
	}
	return 0, false
}

// uniqueSamplesPerMemoryCheck 是 perf 转换两次同步复查内存之间新增的唯一样本数。新的
// Location 必然带来新的唯一样本，转换内存随唯一样本增长，实测每个约 4 KB，两次复查之间
// 最多增长约 4 MB。
const uniqueSamplesPerMemoryCheck = 1_024
