// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

//go:build activeprofile || basetask

package beater

import (
	"flag"
	"fmt"
	"os"
	"strings"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/tasks/active_profile"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/utils/logger"
)

// 立即执行由 BK-JOB 在目标主机上拉起同一个二进制的轻量模式，配置从 stdin 读入。
// 取消整次执行同样通过新的 JOB 下发一次取消命令。
var (
	activeProfileRun = flag.Bool(
		"active-profile-run",
		false,
		"Run one immediate active profiling execution, reading its single-host config as JSON from stdin",
	)
	activeProfileCancel = flag.Bool(
		"active-profile-cancel",
		false,
		"Cancel one immediate active profiling execution, reading its execution key as JSON from stdin",
	)
	// 匹配预览供页面在提交前确认采集目标：JOB 执行它并回收 stdout，SaaS 直接解析。
	activeProfileMatch = flag.Bool(
		"active-profile-match",
		false,
		"Match host processes by the process_selector read as JSON from stdin, printing the result as JSON",
	)
	// Java 采集把 JFR 转换放进同一二进制的子进程，解析器的任何故障都只会杀掉子进程。
	activeProfileJFRConvert = flag.Bool(
		strings.TrimPrefix(active_profile.JFRConvertFlag, "-"),
		false,
		"Internal: convert the JFR recordings of one java active profiling execution into pprof",
	)
)

// HandleActiveProfileCLI 在 Beat 框架初始化之前处理轻量模式，处理完直接退出。
// 放在 beater 子包而不是 package main，确保仅传单个 main.go 的外部构建命令与
// 流水线（go build ... main.go）也能按 build tag 自动编入该入口。
func HandleActiveProfileCLI() {
	modes := 0
	for _, enabled := range []bool{*activeProfileRun, *activeProfileCancel, *activeProfileMatch, *activeProfileJFRConvert} {
		if enabled {
			modes++
		}
	}
	if modes == 0 {
		return
	}
	if modes > 1 {
		fmt.Println("active-profile-run, active-profile-cancel, active-profile-match and active-profile-jfr2pprof are mutually exclusive")
		os.Exit(1)
	}

	var err error
	switch {
	case *activeProfileJFRConvert:
		// stdout 只能有转换摘要 JSON，日志全部丢弃；失败原因写到 stderr，由父进程纳入错误详情。
		logger.SetOptions(logger.Options{DevNull: true})
		if err := active_profile.JFRConvertCLI(os.Stdin, os.Stdout); err != nil {
			fmt.Fprintf(os.Stderr, "active profile jfr conversion failed: %v\n", err)
			os.Exit(1)
		}
		os.Exit(0)
	case *activeProfileMatch:
		// 结果要被 SaaS 直接解析，stdout 只能有 JSON，因此这一模式丢弃日志而不是让
		// 单个进程的 WARN 混进结果里。失败由非 0 退出码表达，stdout 是失败原因的 JSON。
		logger.SetOptions(logger.Options{DevNull: true})
		if err := active_profile.MatchCLI(os.Stdin, os.Stdout); err != nil {
			active_profile.WriteMatchFailure(os.Stdout, err)
			os.Exit(1)
		}
		os.Exit(0)
	case *activeProfileRun:
		logger.SetOptions(logger.Options{Stdout: true, Level: "info"})
		err = active_profile.RunCLI(os.Stdin)
	default:
		logger.SetOptions(logger.Options{Stdout: true, Level: "info"})
		err = active_profile.CancelCLI(os.Stdin)
	}
	if err != nil {
		fmt.Printf("active profile cli failed: %v\n", err)
		os.Exit(1)
	}
	os.Exit(0)
}
