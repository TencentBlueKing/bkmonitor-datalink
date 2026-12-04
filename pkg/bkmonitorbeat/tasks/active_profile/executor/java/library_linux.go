// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License");

//go:build linux

package java

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"

	"golang.org/x/sys/unix"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/tasks/active_profile/executor/java/asyncprofiler"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/tasks/active_profile/executor/procfs"
)

// 目标侧文件都放在目标根目录下的 /tmp。库目录按内容寻址、可重复使用；JFR 与日志每次
// 用随机名，别人无法预先占位。日志名保留 asprof-log. 前缀：agent 只对这个前缀的日志在
// 每条命令结束后关闭，与原生 asprof 的行为一致。
const (
	javaLibraryDirPrefix = "bkmonitorbeat-asprof-"
	javaRecordingPrefix  = "bkmonitorbeat-asprof-"
	javaLogPrefix        = "asprof-log.bkm-"
)

// javaLibraryDirName 是目标侧库目录名，按内嵌库的 sha256 前 12 位命名。
func javaLibraryDirName(bundle asyncprofiler.Bundle) string {
	return javaLibraryDirPrefix + bundle.LibrarySHA256[:12]
}

// javaLibraryPath 是库文件在目标 JVM 视角下的绝对路径，作为 load 命令的库路径。
func javaLibraryPath(bundle asyncprofiler.Bundle) string {
	return "/tmp/" + javaLibraryDirName(bundle) + "/" + asyncprofiler.LibraryName
}

func randomSuffix() (string, error) {
	var buf [8]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf[:]), nil
}

// placeAsyncProfilerLibrary 把内嵌库投放到目标 /tmp 下按内容寻址的目录里。目录与文件都
// 只认 root 属主、group/other 不可写；文件还要与内嵌库的 sha256 一致才复用，否则在已
// 校验的目录内用临时文件加 rename 重建。目录被非预期属主占用时直接拒绝，不删除后原位
// 重建，避免 TOCTOU 竞态。
func placeAsyncProfilerLibrary(tmp int, bundle asyncprofiler.Bundle) error {
	name := javaLibraryDirName(bundle)
	if err := unix.Mkdirat(tmp, name, 0o755); err != nil {
		switch {
		case errors.Is(err, unix.EEXIST):
		case errors.Is(err, unix.EROFS):
			return fmt.Errorf("the target /tmp is read-only")
		default:
			return fmt.Errorf("create /tmp/%s in the target: %w", name, err)
		}
	}
	dir, err := unix.Openat(tmp, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("/tmp/%s in the target is occupied by something other than a directory: %w", name, err)
	}
	defer unix.Close(dir)
	var stat unix.Stat_t
	if err := unix.Fstat(dir, &stat); err != nil {
		return fmt.Errorf("stat /tmp/%s in the target: %w", name, err)
	}
	if stat.Uid != 0 || stat.Mode&0o022 != 0 {
		return fmt.Errorf("/tmp/%s in the target is occupied by uid %d with mode %o; remove it manually",
			name, stat.Uid, stat.Mode&0o7777)
	}
	// 被采的 JVM 常是非 root 用户，目录必须可进入。Mkdirat 受 umask 影响（如 0077），复用的
	// 目录也可能来自上次未完成的创建，统一设回 0755。
	if stat.Mode&0o777 != 0o755 {
		if err := unix.Fchmod(dir, 0o755); err != nil {
			return fmt.Errorf("chmod /tmp/%s in the target: %w", name, err)
		}
	}
	if libraryMatches(dir, bundle) {
		return nil
	}
	return writeLibrary(dir, name, bundle)
}

func libraryMatches(dir int, bundle asyncprofiler.Bundle) bool {
	fd, err := unix.Openat(dir, asyncprofiler.LibraryName, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return false
	}
	file := os.NewFile(uintptr(fd), asyncprofiler.LibraryName)
	defer file.Close()
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil {
		return false
	}
	// 权限严格为 0644：既不可他写，也保证非 root 的 JVM 能读取加载。
	if stat.Mode&unix.S_IFMT != unix.S_IFREG || stat.Uid != 0 || stat.Mode&0o7777 != 0o644 ||
		stat.Size != int64(len(bundle.Library)) {
		return false
	}
	hash := sha256.New()
	if _, err := io.Copy(hash, io.LimitReader(file, int64(len(bundle.Library))+1)); err != nil {
		return false
	}
	return hex.EncodeToString(hash.Sum(nil)) == bundle.LibrarySHA256
}

func writeLibrary(dir int, dirName string, bundle asyncprofiler.Bundle) error {
	suffix, err := randomSuffix()
	if err != nil {
		return err
	}
	tempName := "." + asyncprofiler.LibraryName + "." + suffix
	fd, err := unix.Openat(dir, tempName, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o644)
	if err != nil {
		return fmt.Errorf("create the library in /tmp/%s of the target: %w", dirName, err)
	}
	file := os.NewFile(uintptr(fd), tempName)
	_, writeErr := io.Copy(file, bytes.NewReader(bundle.Library))
	if writeErr == nil {
		writeErr = file.Chmod(0o644)
	}
	if writeErr == nil {
		writeErr = file.Sync()
	}
	closeErr := file.Close()
	if writeErr == nil {
		writeErr = closeErr
	}
	if writeErr == nil {
		writeErr = unix.Renameat(dir, tempName, dir, asyncprofiler.LibraryName)
	}
	if writeErr != nil {
		_ = unix.Unlinkat(dir, tempName, 0)
		return fmt.Errorf("install the library in /tmp/%s of the target: %w", dirName, writeErr)
	}
	return nil
}

// readTargetLog 读取并删除一次 load 命令的日志，只用于错误详情，读不到时为空串。
func readTargetLog(tmp int, name string, euid uint32) string {
	defer procfs.Remove(tmp, name)
	file, _, err := procfs.OpenOwnedFile(tmp, name, euid)
	if err != nil {
		return ""
	}
	defer file.Close()
	content, _ := io.ReadAll(io.LimitReader(file, maxJavaLogBytes))
	return string(bytes.TrimSpace(content))
}
