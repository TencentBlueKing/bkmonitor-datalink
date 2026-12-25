// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License");

//go:build linux

package procfs

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// OpenTmp 打开目标进程根目录下的 /tmp，返回目录 fd。/proc/<pid>/root 是 procfs 的
// 魔术链接，必须正常打开；从 tmp 起每一级都带 O_NOFOLLOW，容器内的符号链接无法把 root
// 的写入引到宿主机。可被他人写的 /tmp 必须带 sticky 位，否则其中的条目可以被别人改名
// 替换，在校验与 JVM 加载之间存在本地提权竞态。
func OpenTmp(pid int32) (int, error) {
	root, err := unix.Open(Path(pid, "root"), unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, readError(pid, err)
	}
	defer unix.Close(root)

	tmp, err := unix.Openat(root, "tmp", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	switch {
	case errors.Is(err, unix.ENOENT):
		return -1, fmt.Errorf("the target has no /tmp")
	case errors.Is(err, unix.ELOOP), errors.Is(err, unix.ENOTDIR):
		return -1, fmt.Errorf("the target /tmp is a symlink or not a directory")
	case err != nil:
		return -1, fmt.Errorf("open the target /tmp: %w", err)
	}
	if err := validateTmp(tmp); err != nil {
		_ = unix.Close(tmp)
		return -1, err
	}
	return tmp, nil
}

func validateTmp(tmp int) error {
	var stat unix.Stat_t
	if err := unix.Fstat(tmp, &stat); err != nil {
		return fmt.Errorf("stat the target /tmp: %w", err)
	}
	if stat.Uid != 0 {
		return fmt.Errorf("the target /tmp is owned by uid %d instead of root", stat.Uid)
	}
	if stat.Mode&0o022 != 0 && stat.Mode&unix.S_ISVTX == 0 {
		return fmt.Errorf("the target /tmp is writable by others but has no sticky bit (common with a K8s emptyDir); " +
			"set the sticky bit on it, for example run chmod 1777 /tmp in an initContainer")
	}
	return nil
}

// OpenOwnedFile 打开目标 /tmp 里由 JVM 写出的文件：不跟随符号链接、不在 FIFO 上阻塞，
// 并校验它是普通文件、属主是目标 JVM 的 euid。返回文件与大小。
func OpenOwnedFile(tmp int, name string, euid uint32) (*os.File, int64, error) {
	fd, err := unix.Openat(tmp, name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, 0, err
	}
	file := os.NewFile(uintptr(fd), name)
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil {
		_ = file.Close()
		return nil, 0, err
	}
	if stat.Mode&unix.S_IFMT != unix.S_IFREG {
		_ = file.Close()
		return nil, 0, fmt.Errorf("/tmp/%s in the target is not a regular file", name)
	}
	if stat.Uid != euid {
		_ = file.Close()
		return nil, 0, fmt.Errorf("/tmp/%s in the target is owned by uid %d instead of the JVM user %d", name, stat.Uid, euid)
	}
	return file, stat.Size, nil
}

func Exists(tmp int, name string) bool {
	var stat unix.Stat_t
	return unix.Fstatat(tmp, name, &stat, unix.AT_SYMLINK_NOFOLLOW) == nil
}

func Remove(tmp int, name string) {
	_ = unix.Unlinkat(tmp, name, 0)
}
