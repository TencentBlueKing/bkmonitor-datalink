// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License");

package pyspy

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"
)

// wheelReleaseDigests 是 PyPI 上 py-spy 0.4.4 公布的 sha256，入库的 wheel 必须与之完全一致。
// 升级版本时同时替换 wheel 与这里的 digest。
var wheelReleaseDigests = map[string]string{
	"py_spy-0.4.4-py2.py3-none-manylinux1_x86_64.manylinux_2_5_x86_64.whl":       "286a9ab113d255ffc10bf7e7fe2ae78c82d0dedb95259888e72935cdbd8f41d2",
	"py_spy-0.4.4-py2.py3-none-manylinux2014_aarch64.manylinux_2_17_aarch64.whl": "a91503bfd625a8ebb304f02ebfe34dd8a5e9873043e6e39138d310840cec18cb",
}

func TestBundledWheelMatchesReleaseDigest(t *testing.T) {
	for name, want := range wheelReleaseDigests {
		t.Run(name, func(t *testing.T) {
			data, err := os.ReadFile(name)
			if err != nil {
				t.Fatal(err)
			}
			sum := sha256.Sum256(data)
			if got := hex.EncodeToString(sum[:]); got != want {
				t.Fatalf("sha256 = %s, want the release digest %s", got, want)
			}
			bin, err := readWheel(data)
			if err != nil {
				t.Fatalf("readWheel() error = %v", err)
			}
			if !bytes.HasPrefix(bin.Content, []byte("\x7fELF")) || len(bin.SHA256) != 64 {
				t.Fatalf("py-spy = %d bytes, sha %q; want an ELF executable", len(bin.Content), bin.SHA256)
			}
		})
	}
}

// 工具目录里的 py-spy 与内嵌的一致就直接用，缺失或被改动都重新释放。
func TestEnsureReleasesWhenMissingOrChanged(t *testing.T) {
	outputDir := t.TempDir()
	content := []byte("#!/bin/sh\nexit 0\n")
	sum := sha256.Sum256(content)
	bin := Binary{Content: content, SHA256: hex.EncodeToString(sum[:])}

	path, err := Ensure(outputDir, bin)
	if err != nil {
		t.Fatalf("Ensure() error = %v", err)
	}
	if want := filepath.Join(outputDir, "tools", "py-spy-"+Version, "py-spy"); path != want {
		t.Fatalf("path = %s, want %s", path, want)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o700 {
		t.Fatalf("mode = %o, want 0700", info.Mode().Perm())
	}
	before := info.ModTime()

	if _, err := Ensure(outputDir, bin); err != nil {
		t.Fatal(err)
	}
	if info, _ := os.Stat(path); !info.ModTime().Equal(before) {
		t.Fatal("an identical binary must be reused, not rewritten")
	}

	if err := os.WriteFile(path, []byte("tampered"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := Ensure(outputDir, bin); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(path); !bytes.Equal(got, content) {
		t.Fatalf("content = %q, a changed binary must be replaced", got)
	}

	// 符号链接即使指向内容一致的文件也不复用：工具目录里只认自己释放的普通文件。
	elsewhere := filepath.Join(t.TempDir(), "py-spy")
	if err := os.WriteFile(elsewhere, content, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(elsewhere, path); err != nil {
		t.Fatal(err)
	}
	if _, err := Ensure(outputDir, bin); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Lstat(path); err != nil || !info.Mode().IsRegular() {
		t.Fatalf("Lstat() = %v, %v; want the symlink replaced by a regular file", info, err)
	}
}

func TestReadWheelRejectsMissingMember(t *testing.T) {
	var buf bytes.Buffer
	if _, err := readWheel(buf.Bytes()); err == nil {
		t.Fatal("readWheel() of an empty archive must fail")
	}
}
