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
// 机器的 glibc。升级时替换 wheel、这里的可执行文件 digest 与单测里的 wheel digest。
const Version = "0.4.4"

// 两个 wheel 里 py-spy 可执行文件的 sha256，单测按 wheel 的实际内容核对。释放与复用都按它
// 校验，不需要先把可执行文件解进内存再算。
const (
	binaryDigestAMD64 = "a942634cb227b4e7104a2236462534c0ac4613e503f8a0e89a91e95ade0a7beb"
	binaryDigestARM64 = "fabb2d960b842f12544099d46007e2f087f466e3542defd0b4838fa70a640859"
)

const (
	toolsDir = "tools"
	binary   = "py-spy"
	// wheelMember 是 wheel 里 py-spy 可执行文件的路径。
	wheelMember = "py_spy-" + Version + ".data/scripts/" + binary
	// memberLimit 限制从 wheel 解出的可执行文件大小，官方构建约 8 MB。
	memberLimit = 32 << 20
)

// Ensure 保证本机工具目录里有与内嵌 wheel 一致的 py-spy 并返回其路径。目录在运行目录同级，
// 不会被残留清扫删掉，只有 root 可写。
//
// 全程不把可执行文件整份读进内存：它约 8 MB，资源保护打开时 Beat 的内存余量可能放不下。已有
// 文件只流式算一遍 sha256，一致（且是普通文件）就直接用；缺失、被改动或是符号链接时，从
// wheel 边解压边写临时文件边算 sha256，核对一致后 rename，常驻 Beat 与轻量 CLI 并发时也
// 不会执行到半个文件。
func Ensure(outputDir string) (string, error) {
	if len(wheel) == 0 {
		return "", fmt.Errorf("this bkmonitorbeat build (%s/%s) does not bundle py-spy", runtime.GOOS, runtime.GOARCH)
	}
	return ensure(outputDir, wheel, binaryDigest)
}

func ensure(outputDir string, data []byte, digest string) (string, error) {
	dir := filepath.Join(outputDir, toolsDir, binary+"-"+Version)
	path := filepath.Join(dir, binary)
	if sameContent(path, digest) {
		return path, nil
	}
	member, err := wheelFile(data)
	if err != nil {
		return "", err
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
	if err := extract(member, temp, digest); err != nil {
		_ = temp.Close()
		return "", err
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

// wheelFile 在 wheel 的目录里找到 py-spy 可执行文件，只读 zip 的中央目录。
func wheelFile(data []byte) (*zip.File, error) {
	archive, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, fmt.Errorf("open bundled py-spy: %w", err)
	}
	for _, file := range archive.File {
		if file.Name != wheelMember {
			continue
		}
		if file.UncompressedSize64 > memberLimit {
			return nil, fmt.Errorf("%s in bundled py-spy is too large", wheelMember)
		}
		return file, nil
	}
	return nil, fmt.Errorf("bundled py-spy lacks %s", wheelMember)
}

// extract 把 member 流式解压到 dst，同时核对 sha256。zip 的读取器在读完时还会核对 CRC32。
func extract(member *zip.File, dst io.Writer, digest string) error {
	reader, err := member.Open()
	if err != nil {
		return fmt.Errorf("read %s from bundled py-spy: %w", wheelMember, err)
	}
	defer reader.Close()
	hash := sha256.New()
	written, err := io.Copy(io.MultiWriter(dst, hash), io.LimitReader(reader, memberLimit+1))
	if err != nil {
		return fmt.Errorf("extract %s from bundled py-spy: %w", wheelMember, err)
	}
	if written > memberLimit {
		return fmt.Errorf("%s in bundled py-spy is too large", wheelMember)
	}
	if got := hex.EncodeToString(hash.Sum(nil)); got != digest {
		return fmt.Errorf("bundled py-spy sha256 %s does not match the expected %s", got, digest)
	}
	return nil
}

// sameContent 判断 path 是否是内容与 digest 一致的普通文件。符号链接即使指向一致的文件也不认。
func sameContent(path, digest string) bool {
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
	return hex.EncodeToString(hash.Sum(nil)) == digest
}
