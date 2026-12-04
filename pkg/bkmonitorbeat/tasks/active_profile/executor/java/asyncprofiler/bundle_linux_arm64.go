// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License");

//go:build linux && arm64

package asyncprofiler

import _ "embed"

// asyncProfilerTarball 是官方发布的 async-profiler-4.6-linux-arm64.tar.gz，原样入库。
//
//go:embed async-profiler-4.6-linux-arm64.tar.gz
var asyncProfilerTarball []byte

const asyncProfilerTarballRoot = "async-profiler-4.6-linux-arm64"
