// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License");

package executor

import (
	"errors"
	"fmt"
)

const (
	defaultMaxFramesPerSample       = 1_024
	defaultMaxProfileStringBytes    = 4_096
	defaultMaxProfileMappings       = 8_192
	defaultMaxProfileLocations      = 1_000_000
	defaultMaxProfileFunctions      = 1_000_000
	defaultMaxUniqueProfileSamples  = 500_000
	defaultMaxUniqueSampleFrameRefs = 8_000_000
)

type ProfileBuildLimits struct {
	MaxFramesPerSample       int
	MaxStringBytes           int
	MaxMappings              int
	MaxLocations             int
	MaxFunctions             int
	MaxUniqueSamples         int
	MaxUniqueSampleFrameRefs int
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
	return l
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
