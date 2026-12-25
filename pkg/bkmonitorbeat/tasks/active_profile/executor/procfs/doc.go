// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License");

// Package procfs 读取目标进程的身份，并在 /proc/<pid>/root 下以不跟随符号链接的方式访问
// 目标的文件。被采集的进程常在容器里，这些规则对各采集方式通用。
//
// 只在 linux 上实现，其他平台的构建里这个包为空。
package procfs
