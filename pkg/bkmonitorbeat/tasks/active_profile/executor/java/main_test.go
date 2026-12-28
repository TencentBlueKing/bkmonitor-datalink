// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License");

package java

import (
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/tasks/active_profile/executor/java/jfr"
)

// TestMain 让测试二进制也能充当转换子进程：Java 采集经 /proc/self/exe 拉起它，go test 时
// 那是测试二进制，没有 main.go 的入口，所以这里识别到标志就直接调用转换入口。
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == jfr.ConvertFlag {
		if err := jfr.Run(os.Stdin, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	// 冒充 JVM 的进程，见 fakeJava：停在那里等测试读它的 /proc。
	if os.Args[0] == "java" {
		time.Sleep(time.Minute)
		os.Exit(0)
	}
	os.Exit(m.Run())
}
