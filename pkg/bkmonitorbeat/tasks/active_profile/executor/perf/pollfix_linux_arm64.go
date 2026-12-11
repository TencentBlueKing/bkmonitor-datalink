// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License");

//go:build linux && arm64

package perf

import _ "embed"

// pollFixLibrary 是 pollfix/build.sh 按 pollfix.c 编出的 poll 垫片。
//
//go:embed pollfix/libpollfix_arm64.so
var pollFixLibrary []byte
