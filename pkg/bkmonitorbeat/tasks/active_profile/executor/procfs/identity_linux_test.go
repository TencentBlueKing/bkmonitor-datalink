// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License");

//go:build linux

package procfs

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/tasks/active_profile/executor/internal/executortest"
)

func TestReadProcessStarttimeHandlesUnusualComm(t *testing.T) {
	// 进程名里带空格和右括号，必须从最后一个右括号之后切字段。目标用脚本而不是改名的
	// sleep：有的发行版 sleep 是按 argv[0] 分派的 multi-call 二进制，改名后直接退出；脚本
	// 也不能 exec，否则进程名会变回 sleep。
	odd := filepath.Join(t.TempDir(), "a) b (c")
	if err := os.WriteFile(odd, []byte("#!/bin/sh\nwhile :; do sleep 1; done\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	cmd := executortest.StartProcess(t, nil, odd)
	pid := int32(cmd.Process.Pid)
	if comm, _ := os.ReadFile(Path(pid, "comm")); strings.TrimSpace(string(comm)) != "a) b (c" {
		t.Fatalf("comm = %q, want the unusual script name", comm)
	}

	identity, err := Inspect(pid)
	if err != nil {
		t.Fatalf("Inspect() error = %v", err)
	}
	if _, err := strconv.ParseUint(identity.Starttime, 10, 64); err != nil {
		t.Fatalf("starttime = %q, want the raw clock ticks", identity.Starttime)
	}
	if !Same(pid, identity) {
		t.Fatal("the identity must match the running process")
	}

	// 父进程回收之前它是僵尸，/proc 条目与 starttime 都还在，也必须按已退出处理。
	_ = cmd.Process.Kill()
	deadline := time.Now().Add(5 * time.Second)
	for Same(pid, identity) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if Same(pid, identity) {
		t.Fatal("a zombie must not match its old identity")
	}
	_ = cmd.Wait()
	if Same(pid, identity) {
		t.Fatal("an exited process must not match its old identity")
	}
	if _, err := Inspect(pid); !errors.Is(err, ErrExited) {
		t.Fatalf("Inspect(exited) error = %v, want ErrExited", err)
	}
}

func TestInspectReadsOwnIdentity(t *testing.T) {
	identity, err := Inspect(int32(os.Getpid()))
	if err != nil {
		t.Fatal(err)
	}
	if identity.EUID != uint32(os.Geteuid()) || identity.NStgid != os.Getpid() || !identity.SigQuitCaught {
		t.Fatalf("identity = %+v, want euid %d, nstgid %d and SIGQUIT handled by the Go runtime",
			identity, os.Geteuid(), os.Getpid())
	}
}

func TestValidateTargetTmp(t *testing.T) {
	executortest.RequireRoot(t)
	for _, test := range []struct {
		name    string
		mode    os.FileMode
		owner   int
		wantErr string
	}{
		{name: "sticky and world writable", mode: 0o777 | os.ModeSticky},
		{name: "not writable by others", mode: 0o755},
		{name: "world writable without sticky bit", mode: 0o777, wantErr: "sticky bit"},
		{name: "group writable without sticky bit", mode: 0o775, wantErr: "sticky bit"},
		{name: "not owned by root", mode: 0o777 | os.ModeSticky, owner: 65534, wantErr: "instead of root"},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "tmp")
			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(dir, test.mode); err != nil {
				t.Fatal(err)
			}
			if err := os.Chown(dir, test.owner, test.owner); err != nil {
				t.Fatal(err)
			}
			err := validateTmp(executortest.OpenDirFD(t, dir))
			if (err == nil) != (test.wantErr == "") || (err != nil && !strings.Contains(err.Error(), test.wantErr)) {
				t.Fatalf("validateTmp() error = %v, want %q", err, test.wantErr)
			}
		})
	}
}
