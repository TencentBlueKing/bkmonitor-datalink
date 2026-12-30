// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License");

// Package asyncprofiler 内嵌官方发布的 async-profiler，负责解出 asprof 与库文件。
package asyncprofiler

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
)

// Version 是随 Beat 内嵌的 async-profiler 版本。官方 tarball 原样放在
// asyncprofiler 目录，按构建标签只内嵌当前架构那一份。升级时替换 tarball 与单测里的
// digest；同一个 JVM 里不允许出现两份 agent，被旧版本采过的 JVM 会一直复用旧版本那份，
// 新版本的能力要等 JVM 重启才用得上，所以版本固定、尽量少升级。
const Version = "4.6"

const (
	asyncProfilerToolsDir = "tools"
	asyncProfilerBinary   = "asprof"
	LibraryName           = "libasyncProfiler.so"
	// asyncProfilerMemberLimit 限制从 tarball 解出的单个文件大小，官方包里两个文件都不到 1 MB。
	asyncProfilerMemberLimit = 8 << 20
)

// Bundle 是从内嵌 tarball 解出的两个文件。asprof 释放到本机工具目录执行；
// libasyncProfiler.so 直接投放到目标 JVM 能访问的 /tmp，本机不留副本。
type Bundle struct {
	Asprof  []byte
	Library []byte
	// LibrarySHA256 是 libasyncProfiler.so 的 sha256，目标侧目录按它命名，复用时按它校验。
	LibrarySHA256 string
}

// Load 从内嵌 tarball 解出 asprof 与 libasyncProfiler.so。没有官方构建
// 的平台不内嵌，Java 采集直接失败。
func Load() (Bundle, error) {
	if len(asyncProfilerTarball) == 0 {
		return Bundle{}, fmt.Errorf(
			"this bkmonitorbeat build (%s/%s) does not bundle async-profiler", runtime.GOOS, runtime.GOARCH)
	}
	return readBundle(asyncProfilerTarball, asyncProfilerTarballRoot)
}

func readBundle(tarball []byte, root string) (Bundle, error) {
	compressed, err := gzip.NewReader(bytes.NewReader(tarball))
	if err != nil {
		return Bundle{}, fmt.Errorf("open bundled async-profiler: %w", err)
	}
	defer compressed.Close()

	var bundle Bundle
	archive := tar.NewReader(compressed)
	for {
		header, err := archive.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return Bundle{}, fmt.Errorf("read bundled async-profiler: %w", err)
		}
		var target *[]byte
		switch header.Name {
		case root + "/bin/" + asyncProfilerBinary:
			target = &bundle.Asprof
		case root + "/lib/" + LibraryName:
			target = &bundle.Library
		default:
			continue
		}
		// 按头部记录的大小一次分配，不走 io.ReadAll 的倍增扩容。
		if header.Size < 0 || header.Size > asyncProfilerMemberLimit {
			return Bundle{}, fmt.Errorf("%s in bundled async-profiler is too large", header.Name)
		}
		content := make([]byte, header.Size)
		if _, err := io.ReadFull(archive, content); err != nil {
			return Bundle{}, fmt.Errorf("read %s from bundled async-profiler: %w", header.Name, err)
		}
		*target = content
	}
	if len(bundle.Asprof) == 0 || len(bundle.Library) == 0 {
		return Bundle{}, fmt.Errorf("bundled async-profiler lacks %s or %s", asyncProfilerBinary, LibraryName)
	}
	sum := sha256.Sum256(bundle.Library)
	bundle.LibrarySHA256 = hex.EncodeToString(sum[:])
	return bundle, nil
}

// EnsureAsprof 保证本机工具目录里有可执行的 asprof 并返回其路径。目录在运行目录同级，
// 不会被残留清扫删掉，只有 root 可写：文件在就直接用，缺失才从内嵌包释放。释放用临时
// 文件加 rename，常驻 Beat 与轻量 CLI 并发时也不会执行到半个文件。
func EnsureAsprof(outputDir string, bundle Bundle) (string, error) {
	dir := filepath.Join(outputDir, asyncProfilerToolsDir, "async-profiler-"+Version)
	path := filepath.Join(dir, asyncProfilerBinary)
	if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() {
		return path, nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("create async-profiler directory %s: %w", dir, err)
	}
	temp, err := os.CreateTemp(dir, ".asprof-*")
	if err != nil {
		return "", fmt.Errorf("create async-profiler binary in %s: %w", dir, err)
	}
	tempPath := temp.Name()
	defer os.Remove(tempPath)
	if _, err := temp.Write(bundle.Asprof); err != nil {
		_ = temp.Close()
		return "", fmt.Errorf("write async-profiler binary %s: %w", tempPath, err)
	}
	if err := temp.Chmod(0o700); err != nil {
		_ = temp.Close()
		return "", fmt.Errorf("chmod async-profiler binary %s: %w", tempPath, err)
	}
	if err := temp.Close(); err != nil {
		return "", fmt.Errorf("close async-profiler binary %s: %w", tempPath, err)
	}
	if err := os.Rename(tempPath, path); err != nil {
		return "", fmt.Errorf("install async-profiler binary %s: %w", path, err)
	}
	return path, nil
}
