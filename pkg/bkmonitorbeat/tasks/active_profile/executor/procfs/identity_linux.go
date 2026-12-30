// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License");

//go:build linux

package procfs

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// ErrExited 表示目标进程已经退出，包括 /proc 条目仍在、等待父进程回收的僵尸进程。
var ErrExited = errors.New("process exited")

// Identity 是预检时缓存的目标进程身份。
type Identity struct {
	// Starttime 是 /proc/<pid>/stat 第 22 列的原始 clock ticks，进程生命周期内恒定，按
	// 字符串比对即可识别 PID 复用。gopsutil 的 CreateTime 只精确到秒，不用于这里。
	Starttime string
	EUID      uint32
	// NStgid 是目标在自己 PID namespace 里的 PID，确定不了时为 0。
	NStgid        int
	SigQuitCaught bool
}

func Path(pid int32, name string) string {
	return filepath.Join("/proc", strconv.FormatInt(int64(pid), 10), name)
}

// readError 把进程已退出时读 /proc 的错误统一为 ErrExited。
func readError(pid int32, err error) error {
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ESRCH) {
		return fmt.Errorf("pid %d: %w", pid, ErrExited)
	}
	return fmt.Errorf("pid %d: %w", pid, err)
}

func readStarttime(pid int32) (string, error) {
	raw, err := os.ReadFile(Path(pid, "stat"))
	if err != nil {
		return "", readError(pid, err)
	}
	// 进程名可能含空格和右括号，从最后一个右括号之后切字段；第 22 列 starttime 是其后
	// 的第 20 个字段（从第 3 列 state 开始数）。
	end := bytes.LastIndexByte(raw, ')')
	if end < 0 {
		return "", fmt.Errorf("pid %d: malformed /proc stat", pid)
	}
	fields := strings.Fields(string(raw[end+1:]))
	if len(fields) < 20 {
		return "", fmt.Errorf("pid %d: malformed /proc stat", pid)
	}
	// 僵尸进程的 /proc 条目在父进程回收前一直存在，starttime 不变但进程已经退出。
	if fields[0] == "Z" || fields[0] == "X" {
		return "", fmt.Errorf("pid %d: %w", pid, ErrExited)
	}
	return fields[19], nil
}

// Inspect 读取目标进程的身份。4.1 以下内核没有 NStgid：同一个 PID namespace
// 时用宿主机 PID；跨 namespace 时 nstgid 视为未知，不拿宿主机 PID 去猜容器内的 PID。
func Inspect(pid int32) (Identity, error) {
	starttime, err := readStarttime(pid)
	if err != nil {
		return Identity{}, err
	}
	raw, err := os.ReadFile(Path(pid, "status"))
	if err != nil {
		return Identity{}, readError(pid, err)
	}
	identity := Identity{Starttime: starttime}
	var haveUID, haveNStgid bool
	for _, line := range strings.Split(string(raw), "\n") {
		key, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		fields := strings.Fields(value)
		if len(fields) == 0 {
			continue
		}
		switch key {
		case "Uid":
			if len(fields) < 2 {
				continue
			}
			euid, err := strconv.ParseUint(fields[1], 10, 32)
			if err != nil {
				return Identity{}, fmt.Errorf("pid %d: parse euid: %w", pid, err)
			}
			identity.EUID = uint32(euid)
			haveUID = true
		case "NStgid":
			nstgid, err := strconv.Atoi(fields[len(fields)-1])
			if err != nil {
				return Identity{}, fmt.Errorf("pid %d: parse NStgid: %w", pid, err)
			}
			identity.NStgid = nstgid
			haveNStgid = true
		case "SigCgt":
			mask, err := strconv.ParseUint(fields[0], 16, 64)
			if err != nil {
				return Identity{}, fmt.Errorf("pid %d: parse SigCgt: %w", pid, err)
			}
			identity.SigQuitCaught = mask&(1<<(uint(unix.SIGQUIT)-1)) != 0
		}
	}
	if !haveUID {
		return Identity{}, fmt.Errorf("pid %d: /proc status has no Uid line", pid)
	}
	if !haveNStgid && samePIDNamespace(pid) {
		identity.NStgid = int(pid)
	}
	return identity, nil
}

// MountNamespace 返回进程所在 mount namespace 的 inode，同一个容器里的进程相同。
func MountNamespace(pid int32) (uint64, error) {
	var stat unix.Stat_t
	if err := unix.Stat(Path(pid, "ns/mnt"), &stat); err != nil {
		return 0, readError(pid, err)
	}
	return stat.Ino, nil
}

func samePIDNamespace(pid int32) bool {
	self, err := os.Stat("/proc/self/ns/pid")
	if err != nil {
		return false
	}
	target, err := os.Stat(Path(pid, "ns/pid"))
	if err != nil {
		return false
	}
	return os.SameFile(self, target)
}

// Same 复核 pid 仍是预检时那个进程。读不到 stat 也按不一致处理。
func Same(pid int32, identity Identity) bool {
	starttime, err := readStarttime(pid)
	return err == nil && starttime == identity.Starttime
}

func ReadBounded(pid int32, name string, limit int64) ([]byte, bool, error) {
	file, err := os.Open(Path(pid, name))
	if err != nil {
		return nil, false, readError(pid, err)
	}
	defer file.Close()
	content, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil {
		return nil, false, readError(pid, err)
	}
	if int64(len(content)) > limit {
		return content[:limit], true, nil
	}
	return content, false, nil
}
