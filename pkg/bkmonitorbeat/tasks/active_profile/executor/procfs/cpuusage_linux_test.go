// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License");

//go:build linux

package procfs

import (
	"errors"
	"os"
	"testing"
	"time"
)

func TestReadCPUUsage(t *testing.T) {
	pid := int32(os.Getpid())
	identity, err := Inspect(pid)
	if err != nil {
		t.Fatal(err)
	}
	before, err := ReadCPUUsage(pid, identity)
	if err != nil {
		t.Fatalf("ReadCPUUsage() error = %v", err)
	}
	spin := 0
	for deadline := time.Now().Add(300 * time.Millisecond); time.Now().Before(deadline); {
		spin++
	}
	after, err := ReadCPUUsage(pid, identity)
	if err != nil {
		t.Fatalf("ReadCPUUsage() error = %v", err)
	}
	if used := after.CPU - before.CPU; used < 200*time.Millisecond {
		t.Fatalf("CPU grew by %s after spinning 300ms (%d rounds)", used, spin)
	}

	// PID 被复用之后 starttime 对不上，按已退出处理，不能把别的进程的用量算给目标。
	reused := identity
	reused.Starttime = "1"
	if _, err := ReadCPUUsage(pid, reused); !errors.Is(err, ErrExited) {
		t.Fatalf("ReadCPUUsage() with another starttime error = %v, want ErrExited", err)
	}
	if _, err := ReadCPUUsage(1<<22, identity); !errors.Is(err, ErrExited) {
		t.Fatalf("ReadCPUUsage() of a missing pid error = %v, want ErrExited", err)
	}
}
