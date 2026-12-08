// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License");

// Package pyspy 内嵌官方发布的 py-spy，负责从 wheel 解出静态链接的 py-spy 并释放到本机工具目录。
package pyspy

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
)

// Version 是随 Beat 内嵌的 py-spy 版本。PyPI 发布的 manylinux wheel 原样放在 pyspy 目录，
// 按构建标签只内嵌当前架构那一份。wheel 里的 py-spy 由 musl 目标构建、静态链接，不依赖目标
// 机器的 glibc。升级时替换 wheel 与单测里的 digest。
const Version = "0.4.4"

const (
	toolsDir = "tools"
	binary   = "py-spy"
	// wheelMember 是 wheel 里 py-spy 可执行文件的路径。
	wheelMember = "py_spy-" + Version + ".data/scripts/" + binary
	// memberLimit 限制从 wheel 解出的可执行文件大小，官方构建约 8 MB。
	memberLimit = 32 << 20
)

// Binary 是从内嵌 wheel 解出的 py-spy 及其 sha256。
type Binary struct {
	Content []byte
	SHA256  string
}

// Load 从内嵌 wheel 解出 py-spy。没有官方构建的平台不内嵌，Python 采集直接失败。
func Load() (Binary, error) {
	if len(wheel) == 0 {
		return Binary{}, fmt.Errorf("this bkmonitorbeat build (%s/%s) does not bundle py-spy", runtime.GOOS, runtime.GOARCH)
	}
	return readWheel(wheel)
}

func readWheel(data []byte) (Binary, error) {
	archive, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return Binary{}, fmt.Errorf("open bundled py-spy: %w", err)
	}
	for _, file := range archive.File {
		if file.Name != wheelMember {
			continue
		}
		if file.UncompressedSize64 > memberLimit {
			return Binary{}, fmt.Errorf("%s in bundled py-spy is too large", wheelMember)
		}
		reader, err := file.Open()
		if err != nil {
			return Binary{}, fmt.Errorf("read %s from bundled py-spy: %w", wheelMember, err)
		}
		content, err := io.ReadAll(io.LimitReader(reader, memberLimit+1))
		_ = reader.Close()
		if err != nil {
			return Binary{}, fmt.Errorf("read %s from bundled py-spy: %w", wheelMember, err)
		}
		if len(content) > memberLimit {
			return Binary{}, fmt.Errorf("%s in bundled py-spy is too large", wheelMember)
		}
		sum := sha256.Sum256(content)
		return Binary{Content: content, SHA256: hex.EncodeToString(sum[:])}, nil
	}
	return Binary{}, fmt.Errorf("bundled py-spy lacks %s", wheelMember)
}

// Ensure 保证本机工具目录里的 py-spy 与内嵌的完全一致并返回其路径。目录在运行目录同级，不会
// 被残留清扫删掉，只有 root 可读写。py-spy 以 root 读取其他进程的内存，所以每次执行前都按
// sha256 核对，不一致（半截文件、被替换）就重新释放。释放用临时文件加 rename，常驻 Beat 与
// 轻量 CLI 并发时也不会执行到半个文件。
func Ensure(outputDir string, bin Binary) (string, error) {
	dir := filepath.Join(outputDir, toolsDir, binary+"-"+Version)
	path := filepath.Join(dir, binary)
	if sameContent(path, bin.SHA256) {
		return path, nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("create py-spy directory %s: %w", dir, err)
	}
	temp, err := os.CreateTemp(dir, ".py-spy-*")
	if err != nil {
		return "", fmt.Errorf("create py-spy binary in %s: %w", dir, err)
	}
	tempPath := temp.Name()
	defer os.Remove(tempPath)
	if _, err := temp.Write(bin.Content); err != nil {
		_ = temp.Close()
		return "", fmt.Errorf("write py-spy binary %s: %w", tempPath, err)
	}
	if err := temp.Chmod(0o700); err != nil {
		_ = temp.Close()
		return "", fmt.Errorf("chmod py-spy binary %s: %w", tempPath, err)
	}
	if err := temp.Close(); err != nil {
		return "", fmt.Errorf("close py-spy binary %s: %w", tempPath, err)
	}
	if err := os.Rename(tempPath, path); err != nil {
		return "", fmt.Errorf("install py-spy binary %s: %w", path, err)
	}
	return path, nil
}

// sameContent 只接受普通文件且 sha256 一致；符号链接、目录与读不到的情况都按不一致处理。
func sameContent(path, want string) bool {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	file, err := os.Open(path)
	if err != nil {
		return false
	}
	defer file.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, io.LimitReader(file, memberLimit+1)); err != nil {
		return false
	}
	return hex.EncodeToString(hash.Sum(nil)) == want
}
