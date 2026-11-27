// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License");

//go:build !linux

package jfr

// limitConverterMemory 只在 linux 上生效：Java 采集只支持 linux，其他平台的转换只出现在单测里。
func limitConverterMemory(uint64) error { return nil }
