// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License");

//go:build linux && !(amd64 || arm64)

package perf

// 其他架构不内嵌 poll 垫片，perf record 不预加载任何库。
var pollFixLibrary []byte
