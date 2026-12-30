// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License");

package active_profile

import (
	"errors"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/configs"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/tasks/active_profile/executor"
)

// 非 root 时在进程解析之前就失败：这里给一个解析会报配置错误的选择器，拿到的仍是 root
// 提示，说明没有走到进程解析和读 maps。
func TestIsLibJVMMapping(t *testing.T) {
	const prefix = "7f0c1a200000-7f0c1b000000 r-xp 00000000 fd:01 1234 "
	for _, test := range []struct {
		path string
		want bool
	}{
		{path: "/usr/lib/jvm/java-17/lib/server/libjvm.so", want: true},
		{path: "/usr/lib/jvm/java-17/lib/server/libjvm.so (deleted)", want: true},
		{path: "/usr/lib/jvm/java-1.8.0/jre/lib/amd64/server/libjvm.so;5f3c2a1b (deleted)", want: true},
		{path: "/opt/app/libjvm.so.debug", want: false},
		{path: "/opt/app/libjvm.sox", want: false},
		{path: "[heap]", want: false},
	} {
		if got := executor.IsLibJVMMapping(prefix + test.path); got != test.want {
			t.Fatalf("IsLibJVMMapping(%q) = %t, want %t", test.path, got, test.want)
		}
	}
}

func TestResolveJavaProcessesRequiresRootFirst(t *testing.T) {
	original := currentEUID
	currentEUID = func() int { return 1000 }
	t.Cleanup(func() { currentEUID = original })

	_, err := resolveJavaProcesses(&configs.ActiveProfileProcessSelector{Type: "container"})
	if !errors.Is(err, executor.ErrJavaAttach) || errors.Is(err, executor.ErrInvalidConfig) {
		t.Fatalf("resolveJavaProcesses() error = %v, want the root requirement before any resolution", err)
	}
	if got := errorTypeFor(err); got != ErrorTypeJavaAttachFailed {
		t.Fatalf("error_type = %s, want %s", got, ErrorTypeJavaAttachFailed)
	}
}
