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
	"testing"

	"golang.org/x/sys/unix"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/tasks/active_profile/executor/internal/executortest"
)

func TestParseMapsLine(t *testing.T) {
	for _, test := range []struct {
		name  string
		line  string
		entry string
		path  string
		ok    bool
	}{
		{
			name:  "shared library",
			line:  "7f0b849da000-7f0b84b50000 r-xp 00029000 fd:01 1182271                    /usr/lib64/libc.so.6",
			entry: "7f0b849da000-7f0b84b50000",
			path:  "/usr/lib64/libc.so.6",
			ok:    true,
		},
		{
			// maps 把地址补零到 8 位，map_files 的条目名不补零。
			name:  "non-PIE executable with a path containing spaces",
			line:  "00400000-00401000 r-xp 00000000 fd:01 42 /opt/my app/bin/server",
			entry: "400000-401000",
			path:  "/opt/my app/bin/server",
			ok:    true,
		},
		{
			name:  "deleted file",
			line:  "7f00-7f10 r-xp 00000000 fd:01 42 /usr/lib/libold.so (deleted)",
			entry: "7f00-7f10",
			path:  "/usr/lib/libold.so",
			ok:    true,
		},
		{name: "anonymous mapping", line: "7f00-7f10 rw-p 00000000 00:00 0 "},
		{name: "pseudo path", line: "7ffd0000-7ffd1000 rw-p 00000000 00:00 0                          [stack]"},
		{name: "truncated line", line: "7f00-7f10 r-xp"},
		{name: "malformed addresses", line: "zz-7f10 r-xp 00000000 fd:01 42 /usr/lib/libbad.so"},
	} {
		t.Run(test.name, func(t *testing.T) {
			entry, path, ok := parseMapsLine(test.line)
			if ok != test.ok || entry != test.entry || path != test.path {
				t.Fatalf("parseMapsLine() = (%q, %q, %t), want (%q, %q, %t)",
					entry, path, ok, test.entry, test.path, test.ok)
			}
		})
	}
}

func TestReadMappedFilesOpensTheMappedFile(t *testing.T) {
	executortest.RequireRoot(t)
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if executable, err = filepath.EvalSymlinks(executable); err != nil {
		t.Fatal(err)
	}
	files, err := ReadMappedFiles(int32(os.Getpid()))
	if err != nil {
		t.Fatal(err)
	}
	entry := files.Entry(executable)
	if entry == "" || files.Entry(executable+deletedSuffix) != entry {
		t.Fatalf("entry = %q, want the test binary found with or without the deleted marker", entry)
	}
	mapped, err := os.Stat(entry)
	if err != nil {
		t.Fatal(err)
	}
	original, err := os.Stat(executable)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(mapped, original) {
		t.Fatalf("%s does not open the mapped test binary", entry)
	}
}

func TestParseMapsFileIdentity(t *testing.T) {
	file, ok := parseMapsFile("7f0b849da000-7f0b84b50000 r-xp 00029000 fd:01 1182271  /usr/lib64/libc.so.6")
	want := FileID{Major: 0xfd, Minor: 0x01, Inode: 1182271}
	if !ok || file.id != want || file.deleted || file.path != "/usr/lib64/libc.so.6" {
		t.Fatalf("parseMapsFile() = %+v, %t, want id %+v", file, ok, want)
	}
	// 次设备号超过 255 时 maps 按十六进制完整打印。
	file, ok = parseMapsFile("7f00-7f10 r-xp 00000000 103:1a3 42 /data/lib/libold.so (deleted)")
	want = FileID{Major: 0x103, Minor: 0x1a3, Inode: 42}
	if !ok || file.id != want || !file.deleted || file.path != "/data/lib/libold.so" {
		t.Fatalf("parseMapsFile(deleted) = %+v, %t, want id %+v", file, ok, want)
	}
	// 设备号解析不了时身份留空，不会与任何真实文件一致。
	if file, ok = parseMapsFile("7f00-7f10 r-xp 00000000 zz 42 /usr/lib/libbad.so"); !ok || file.id != (FileID{}) {
		t.Fatalf("parseMapsFile(bad device) = %+v, %t", file, ok)
	}
}

func TestReadMappedFileIDsMatchStat(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if executable, err = filepath.EvalSymlinks(executable); err != nil {
		t.Fatal(err)
	}
	var fs unix.Statfs_t
	if err := unix.Statfs(executable, &fs); err == nil && fs.Type == unix.OVERLAYFS_SUPER_MAGIC {
		t.Skip("maps records the device of the underlying file on overlayfs")
	}
	files, err := ReadMappedFileIDs(int32(os.Getpid()))
	if err != nil {
		t.Fatal(err)
	}
	state, ok := files[executable]
	if !ok || state.Deleted {
		t.Fatalf("the test binary %s is not mapped: %+v", executable, state)
	}
	id, err := StatFileID(executable)
	if err != nil {
		t.Fatal(err)
	}
	if id != state.ID {
		t.Fatalf("stat identity %+v differs from maps identity %+v", id, state.ID)
	}
	if _, err := ReadMappedFileIDs(1 << 30); !errors.Is(err, ErrExited) {
		t.Fatalf("ReadMappedFileIDs(missing) error = %v, want ErrExited", err)
	}
}

func TestMountNamespace(t *testing.T) {
	var self unix.Stat_t
	if err := unix.Stat("/proc/self/ns/mnt", &self); err != nil {
		t.Fatal(err)
	}
	namespace, err := MountNamespace(int32(os.Getpid()))
	if err != nil || namespace != self.Ino {
		t.Fatalf("MountNamespace(self) = (%d, %v), want %d", namespace, err, self.Ino)
	}
	// 大于任何内核 pid_max 的 PID 一定不存在。
	if _, err := MountNamespace(1 << 30); !errors.Is(err, ErrExited) {
		t.Fatalf("MountNamespace(missing) error = %v, want ErrExited", err)
	}
}
