// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License");

//go:build !(linux && (amd64 || arm64))

package pyspy

// 只内嵌 linux x86_64 / aarch64 的官方构建，其他平台 Python 采集直接失败。
var wheel []byte

const binaryDigest = ""
