// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License");

//go:build linux && arm64

package pyspy

import _ "embed"

// wheel 是 PyPI 发布的 py-spy manylinux aarch64 wheel，原样入库。
//
//go:embed py_spy-0.4.4-py2.py3-none-manylinux2014_aarch64.manylinux_2_17_aarch64.whl
var wheel []byte

// binaryDigest 是这份 wheel 里 py-spy 可执行文件的 sha256。
const binaryDigest = binaryDigestARM64
