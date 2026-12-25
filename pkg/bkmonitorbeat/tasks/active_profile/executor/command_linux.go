// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License");

//go:build linux

package executor

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"
)

const (
	MaxCommandStderr      = 64 * 1024
	ProcessInterruptGrace = 2 * time.Second
)

func RunCommand(ctx context.Context, path string, args []string, stdout io.Writer) (string, error) {
	return runCommand(ctx, path, args, nil, nil, stdout)
}

// RunCommandIO 与 RunCommand 相同，额外把 stdin 交给子进程。
func RunCommandIO(ctx context.Context, path string, args []string, stdin io.Reader, stdout io.Writer) (string, error) {
	return runCommand(ctx, path, args, nil, stdin, stdout)
}

// RunCommandEnv 与 RunCommand 相同，额外给子进程追加环境变量。
func RunCommandEnv(ctx context.Context, path string, args, env []string, stdout io.Writer) (string, error) {
	return runCommand(ctx, path, args, env, nil, stdout)
}

func runCommand(ctx context.Context, path string, args, env []string, stdin io.Reader, stdout io.Writer) (string, error) {
	stderr := &LimitedBuffer{Limit: MaxCommandStderr}
	cmd := exec.Command(path, args...)
	if len(env) > 0 {
		cmd.Env = append(os.Environ(), env...)
	}
	cmd.Stdin = stdin
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	if err := cmd.Start(); err != nil {
		return stderr.String(), err
	}
	LeaveResourceLimit(ctx, cmd.Process.Pid)
	PreferChildOOMKill(ctx, cmd.Process.Pid)
	done := make(chan error, 1)
	go func() {
		done <- cmd.Wait()
	}()

	select {
	case err := <-done:
		return stderr.String(), err
	case <-ctx.Done():
		stopErr := StopProcessGroup(cmd.Process.Pid, done, ProcessInterruptGrace)
		ctxErr := ContextCause(ctx)
		if stopErr != nil {
			return stderr.String(), fmt.Errorf("%w; stop process group: %v", ctxErr, stopErr)
		}
		return stderr.String(), ctxErr
	}
}

func StopProcessGroup(pid int, done <-chan error, grace time.Duration) error {
	interruptErr := SignalProcessGroup(pid, syscall.SIGINT)
	if interruptErr != nil {
		_ = SignalProcessGroup(pid, syscall.SIGKILL)
		<-done
		return interruptErr
	}
	timer := time.NewTimer(grace)
	defer timer.Stop()
	select {
	case <-done:
		return nil
	case <-timer.C:
		if err := SignalProcessGroup(pid, syscall.SIGKILL); err != nil {
			return err
		}
		<-done
		return nil
	}
}

func SignalProcessGroup(pid int, signal syscall.Signal) error {
	if pid <= 0 {
		return fmt.Errorf("invalid process id %d", pid)
	}
	err := syscall.Kill(-pid, signal)
	if errors.Is(err, syscall.ESRCH) {
		return nil
	}
	return err
}

func ErrWithOutput(err error, output string) error {
	if strings.TrimSpace(output) == "" {
		return err
	}
	return fmt.Errorf("%w: %s", err, strings.TrimSpace(output))
}

type LimitedBuffer struct {
	buf       bytes.Buffer
	Limit     int
	truncated bool
}

func (b *LimitedBuffer) Write(p []byte) (int, error) {
	originalLen := len(p)
	remaining := b.Limit - b.buf.Len()
	if remaining <= 0 {
		b.truncated = true
		return originalLen, nil
	}
	if len(p) > remaining {
		_, _ = b.buf.Write(p[:remaining])
		b.truncated = true
		return originalLen, nil
	}
	_, _ = b.buf.Write(p)
	return originalLen, nil
}

// Bytes 返回已写入且未被截断的内容。
func (b *LimitedBuffer) Bytes() []byte {
	return b.buf.Bytes()
}

// Truncated 表示写入的内容超过了上限。
func (b *LimitedBuffer) Truncated() bool {
	return b.truncated
}

func (b *LimitedBuffer) String() string {
	if b.truncated {
		return b.buf.String() + "\n...[truncated]"
	}
	return b.buf.String()
}
