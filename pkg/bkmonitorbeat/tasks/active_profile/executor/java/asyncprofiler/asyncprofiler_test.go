// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License");

package asyncprofiler

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// asyncProfilerReleaseDigests 是 async-profiler v4.6 release 公布的 sha256，入库的 tarball
// 必须与之完全一致。升级版本时同时替换 tarball 与这里的 digest。
var asyncProfilerReleaseDigests = map[string]string{
	"async-profiler-4.6-linux-x64.tar.gz":   "1e79ed54d8952889a2e74f993d22ee925e3322460d4f37a2ed95bfb88585da36",
	"async-profiler-4.6-linux-arm64.tar.gz": "e9e26d2aae0d2935a0a676342c2e4612076ef15f04788c82f965d408a6659fbb",
}

func TestBundledAsyncProfilerMatchesReleaseDigest(t *testing.T) {
	for name, want := range asyncProfilerReleaseDigests {
		t.Run(name, func(t *testing.T) {
			data, err := os.ReadFile(name)
			if err != nil {
				t.Fatal(err)
			}
			sum := sha256.Sum256(data)
			if got := hex.EncodeToString(sum[:]); got != want {
				t.Fatalf("sha256 = %s, want the release digest %s", got, want)
			}
			bundle, err := readBundle(data, strings.TrimSuffix(name, ".tar.gz"))
			if err != nil {
				t.Fatalf("readBundle() error = %v", err)
			}
			if len(bundle.Asprof) == 0 || len(bundle.Library) == 0 || len(bundle.LibrarySHA256) != 64 {
				t.Fatalf("bundle = asprof %d bytes, library %d bytes, sha %q",
					len(bundle.Asprof), len(bundle.Library), bundle.LibrarySHA256)
			}
			if !bytes.HasPrefix(bundle.Asprof, []byte("\x7fELF")) || !bytes.HasPrefix(bundle.Library, []byte("\x7fELF")) {
				t.Fatal("asprof and libasyncProfiler.so must both be ELF files")
			}
		})
	}
}

// 工具目录里的 asprof 存在就直接用，缺失才从内嵌包释放。
func TestEnsureAsprofReleasesOnlyWhenMissing(t *testing.T) {
	outputDir := t.TempDir()
	bundle := Bundle{Asprof: []byte("#!/bin/sh\nexit 0\n")}

	path, err := EnsureAsprof(outputDir, bundle)
	if err != nil {
		t.Fatalf("EnsureAsprof() error = %v", err)
	}
	if want := filepath.Join(outputDir, "tools", "async-profiler-"+Version, "asprof"); path != want {
		t.Fatalf("path = %s, want %s", path, want)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o700 {
		t.Fatalf("mode = %o, want 0700", info.Mode().Perm())
	}

	if err := os.WriteFile(path, []byte("existing"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := EnsureAsprof(outputDir, bundle); err != nil {
		t.Fatal(err)
	}
	if content, _ := os.ReadFile(path); string(content) != "existing" {
		t.Fatalf("content = %q, an existing binary must be reused as is", content)
	}

	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if _, err := EnsureAsprof(outputDir, bundle); err != nil {
		t.Fatal(err)
	}
	if content, _ := os.ReadFile(path); !bytes.Equal(content, bundle.Asprof) {
		t.Fatalf("content = %q, a missing binary must be released again", content)
	}
}
