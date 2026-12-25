// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License");

package executor

import (
	"errors"
	"fmt"
	"math"
	"unicode/utf8"
)

const (
	defaultMaxFramesPerSample       = 1_024
	defaultMaxProfileStringBytes    = 4_096
	defaultMaxProfileMappings       = 8_192
	defaultMaxProfileLocations      = 1_000_000
	defaultMaxProfileFunctions      = 1_000_000
	defaultMaxUniqueProfileSamples  = 500_000
	defaultMaxUniqueSampleFrameRefs = 8_000_000
	defaultMaxProfileLineBytes      = 4 << 20

	truncatedNameSuffix = "...[truncated]"
)

// ProfileBuildLimits 是合成 pprof 时的上限。名字过长只影响显示，按 MaxStringBytes 截短；其余各项触达时整次转换
// 失败，不输出部分产物。
type ProfileBuildLimits struct {
	MaxFramesPerSample       int
	MaxStringBytes           int
	MaxMappings              int
	MaxLocations             int
	MaxFunctions             int
	MaxUniqueSamples         int
	MaxUniqueSampleFrameRefs int
	// MaxLineBytes 限制采集工具文本输出的单行长度。
	MaxLineBytes int
}

func DefaultProfileBuildLimits() ProfileBuildLimits {
	return ProfileBuildLimits{
		MaxFramesPerSample:       defaultMaxFramesPerSample,
		MaxStringBytes:           defaultMaxProfileStringBytes,
		MaxMappings:              defaultMaxProfileMappings,
		MaxLocations:             defaultMaxProfileLocations,
		MaxFunctions:             defaultMaxProfileFunctions,
		MaxUniqueSamples:         defaultMaxUniqueProfileSamples,
		MaxUniqueSampleFrameRefs: defaultMaxUniqueSampleFrameRefs,
		MaxLineBytes:             defaultMaxProfileLineBytes,
	}
}

// UnlimitedProfileBuildLimits 用于关闭“资源不足时停止”的任务：用户选择无条件采集，转换不因数量过多而失败，
// 只截短过长的名字。
func UnlimitedProfileBuildLimits() ProfileBuildLimits {
	return ProfileBuildLimits{
		MaxFramesPerSample:       math.MaxInt,
		MaxStringBytes:           defaultMaxProfileStringBytes,
		MaxMappings:              math.MaxInt,
		MaxLocations:             math.MaxInt,
		MaxFunctions:             math.MaxInt,
		MaxUniqueSamples:         math.MaxInt,
		MaxUniqueSampleFrameRefs: math.MaxInt,
		MaxLineBytes:             math.MaxInt,
	}
}

func (l ProfileBuildLimits) Normalized() ProfileBuildLimits {
	defaults := DefaultProfileBuildLimits()
	if l.MaxFramesPerSample <= 0 {
		l.MaxFramesPerSample = defaults.MaxFramesPerSample
	}
	if l.MaxStringBytes <= 0 {
		l.MaxStringBytes = defaults.MaxStringBytes
	}
	if l.MaxMappings <= 0 {
		l.MaxMappings = defaults.MaxMappings
	}
	if l.MaxLocations <= 0 {
		l.MaxLocations = defaults.MaxLocations
	}
	if l.MaxFunctions <= 0 {
		l.MaxFunctions = defaults.MaxFunctions
	}
	if l.MaxUniqueSamples <= 0 {
		l.MaxUniqueSamples = defaults.MaxUniqueSamples
	}
	if l.MaxUniqueSampleFrameRefs <= 0 {
		l.MaxUniqueSampleFrameRefs = defaults.MaxUniqueSampleFrameRefs
	}
	if l.MaxLineBytes <= 0 {
		l.MaxLineBytes = defaults.MaxLineBytes
	}
	return l
}

// TruncateName 把超过 limit 字节的函数名、文件名截短并标出。模板展开很深的 C++ 函数名能到 8 KB 以上，不值得为它
// 让整次采集失败。结果不超过 limit，重复截短不再变化。
func TruncateName(name string, limit int) string {
	if len(name) <= limit {
		return name
	}
	end := max(limit-len(truncatedNameSuffix), 0)
	for end > 0 && !utf8.RuneStart(name[end]) {
		end--
	}
	return name[:end] + truncatedNameSuffix
}

type ProfileConversionLimitError struct {
	Resource  string
	Limit     int
	Attempted int
}

func (e *ProfileConversionLimitError) Error() string {
	if e == nil {
		return "pprof conversion limit reached"
	}
	return fmt.Sprintf(
		"pprof conversion %s limit %d reached before insertion (attempted %d)",
		e.Resource,
		e.Limit,
		e.Attempted,
	)
}

func NewProfileConversionLimitError(resource string, limit, attempted int) error {
	return &ProfileConversionLimitError{Resource: resource, Limit: limit, Attempted: attempted}
}

func IsProfileConversionLimitError(err error) bool {
	var limitErr *ProfileConversionLimitError
	return errors.As(err, &limitErr)
}
