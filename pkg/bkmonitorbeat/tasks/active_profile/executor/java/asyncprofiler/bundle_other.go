// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License");

//go:build !(linux && (amd64 || arm64))

package asyncprofiler

// async-profiler 只有 linux x64 / arm64 的官方构建，其他平台不内嵌，Java 采集直接失败。
var asyncProfilerTarball []byte

const asyncProfilerTarballRoot = ""
