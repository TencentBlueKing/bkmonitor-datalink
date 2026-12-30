// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License");

//go:build !windows

package elffile

import (
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// 被采集方可以把映射过的文件换成管道：打开它会一直等写端，采集就卡住了。
func TestOpenDoesNotBlockOnAFIFO(t *testing.T) {
	path := filepath.Join(t.TempDir(), "libengine.so")
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Skipf("cannot create a FIFO here: %v", err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := Open(path, 1<<20)
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("Open() accepted a FIFO")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Open() blocks on a FIFO")
	}
}
