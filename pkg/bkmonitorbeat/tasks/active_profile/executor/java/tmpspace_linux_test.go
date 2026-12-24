// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License");

//go:build linux

package java

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/tasks/active_profile/executor/internal/executortest"
)

func TestEstimateRecordingBytes(t *testing.T) {
	for duration, want := range map[int]uint64{
		0:    16 << 20,
		30:   16 << 20,
		120:  30 << 20,
		600:  150 << 20,
		3600: maxJavaRecordingBytes,
	} {
		if got := estimateRecordingBytes(duration); got != want {
			t.Errorf("estimateRecordingBytes(%d) = %d MB, want %d MB", duration, got>>20, want>>20)
		}
	}
}

func TestTmpSpaceError(t *testing.T) {
	const enough = uint64(1) << 30
	for _, test := range []struct {
		name     string
		free     uint64
		reserved uint64
		wantErr  string
	}{
		{name: "room", free: enough},
		// 30 秒录制按 16 MB 估算，写完还要剩 64 MB。
		{name: "exactly enough", free: 80 << 20},
		{name: "too small", free: 79 << 20, wantErr: "has 79 MB free, less than the 80 MB"},
		// 同一文件系统上其他录制的预留要先扣掉。
		{name: "enough after reservations", free: 112 << 20, reserved: 32 << 20},
		{name: "short after reservations", free: 111 << 20, reserved: 32 << 20,
			wantErr: "has 111 MB free, 79 MB after the 32 MB reserved by other recordings writing to the same filesystem"},
		{name: "reservations exceed free space", free: 100 << 20, reserved: 200 << 20,
			wantErr: "has 100 MB free, 0 MB after the 200 MB reserved"},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := tmpSpaceError(test.free, test.reserved, 30)
			switch {
			case test.wantErr == "" && err != nil:
				t.Fatalf("tmpSpaceError() = %v, want nil", err)
			case test.wantErr != "" && (err == nil || !strings.Contains(err.Error(), test.wantErr)):
				t.Fatalf("tmpSpaceError() = %v, want an error containing %q", err, test.wantErr)
			}
		})
	}
}

// reserveTargetTmpSpace 读的是已经打开的目标 /tmp 目录 fd，并在进程级账本里登记预留。
func TestReserveTargetTmpSpaceUsesTheDirectory(t *testing.T) {
	dir := t.TempDir()
	fd := executortest.OpenDirFD(t, dir)
	var fs unix.Statfs_t
	if err := unix.Statfs(dir, &fs); err != nil {
		t.Fatal(err)
	}
	var stat unix.Stat_t
	if err := unix.Stat(dir, &stat); err != nil {
		t.Fatal(err)
	}
	key := newTmpSpaceKey(&fs, uint64(stat.Dev))
	before := reservedOn(targetTmpSpace, key)
	free := uint64(fs.Bavail) * uint64(fs.Bsize)
	release, err := reserveTargetTmpSpace(fd, 30)
	if fs.Type != unix.TMPFS_MAGIC && free >= before+estimateRecordingBytes(30)+javaTmpReserveBytes && err != nil {
		t.Fatalf("reserveTargetTmpSpace() = %v with %d MB free", err, free>>20)
	}
	if err != nil && strings.Contains(err.Error(), "statfs") {
		t.Fatalf("reserveTargetTmpSpace() could not read the directory: %v", err)
	}
	if err == nil {
		if got := reservedOn(targetTmpSpace, key); got != before+estimateRecordingBytes(30) {
			t.Fatalf("reserved %d MB after reserving, want %d MB", got>>20, (before+estimateRecordingBytes(30))>>20)
		}
		release()
		release()
		if got := reservedOn(targetTmpSpace, key); got != before {
			t.Fatalf("reserved %d MB after releasing twice, want %d MB", got>>20, before>>20)
		}
	}
	if _, err := reserveTargetTmpSpace(-1, 30); err == nil || !strings.Contains(err.Error(), "statfs") {
		t.Fatalf("reserveTargetTmpSpace(bad fd) = %v, want a statfs error", err)
	}
}

// /tmp 在内存里时直接跳过，不论空间与内存是否充足：录制期间业务内存上涨时这份 JFR 可能把它
// 推到 OOM。
func TestReserveTargetTmpSpaceSkipsTmpfs(t *testing.T) {
	const shm = "/dev/shm"
	var fs unix.Statfs_t
	if err := unix.Statfs(shm, &fs); err != nil || fs.Type != unix.TMPFS_MAGIC {
		t.Skipf("%s is not tmpfs here: %v", shm, err)
	}
	if _, err := reserveTargetTmpSpace(executortest.OpenDirFD(t, shm), 30); err == nil || !strings.Contains(err.Error(), "in memory (tmpfs)") {
		t.Fatalf("reserveTargetTmpSpace(tmpfs) = %v, want the target skipped", err)
	}
}

func reservedOn[K comparable](ledger *ledger[K], key K) uint64 {
	ledger.mu.Lock()
	defer ledger.mu.Unlock()
	return ledger.reserved[key]
}

// 同一文件系统上的录制合计预留：各自只看剩余空间会一起放行，合起来写满 /tmp。
func TestTmpSpaceLedgerSumsReservationsOnTheSameFilesystem(t *testing.T) {
	ledger := newLedger[tmpSpaceKey]()
	host := tmpSpaceKey{fsid: unix.Fsid{Val: [2]int32{1, 2}}}
	container := tmpSpaceKey{dev: 42}
	const free = 300 << 20
	check := func(reserved uint64) error { return tmpSpaceError(free, reserved, 600) }
	// 600 秒按 150 MB 估算，写完要剩 64 MB：单个需要 214 MB，300 MB 只放得下一个。
	releaseFirst, err := ledger.reserve(host, estimateRecordingBytes(600), check)
	if err != nil {
		t.Fatalf("first reservation: %v", err)
	}
	if _, err := ledger.reserve(host, estimateRecordingBytes(600), check); err == nil ||
		!strings.Contains(err.Error(), "after the 150 MB reserved by other recordings") {
		t.Fatalf("second reservation on the same filesystem = %v, want it refused", err)
	}
	releaseContainer, err := ledger.reserve(container, estimateRecordingBytes(600), check)
	if err != nil {
		t.Fatalf("reservation on another filesystem: %v", err)
	}
	releaseFirst()
	releaseFirst()
	releaseSecond, err := ledger.reserve(host, estimateRecordingBytes(600), check)
	if err != nil {
		t.Fatalf("reservation after the first was released: %v", err)
	}
	releaseSecond()
	releaseContainer()
	if len(ledger.reserved) != 0 {
		t.Fatalf("reservations left after releasing all: %v", ledger.reserved)
	}
}

func TestCheckRecordingGrowth(t *testing.T) {
	dir := t.TempDir()
	fd := executortest.OpenDirFD(t, dir)
	const name = "bkmonitorbeat-test.jfr"
	if err := checkRecordingGrowth(fd, name, 1<<20); err != nil {
		t.Fatalf("a recording not created yet must not stop the window: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), make([]byte, 1<<20), 0o600); err != nil {
		t.Fatal(err)
	}
	var fs unix.Statfs_t
	if err := unix.Statfs(dir, &fs); err != nil {
		t.Fatal(err)
	}
	roomy := uint64(fs.Bavail)*uint64(fs.Bsize) >= javaTmpFloorBytes
	if err := checkRecordingGrowth(fd, name, 1<<20); roomy && err != nil {
		t.Fatalf("a recording within its budget must not stop the window: %v", err)
	}
	if err := checkRecordingGrowth(fd, name, 1<<20-1); err == nil || !strings.Contains(err.Error(), "more than the 0 MB reserved") {
		t.Fatalf("checkRecordingGrowth() = %v, want the recording stopped for growing past its budget", err)
	}
}

func TestNewTmpSpaceKey(t *testing.T) {
	fsid := unix.Fsid{Val: [2]int32{7, 8}}
	for _, test := range []struct {
		name string
		fs   unix.Statfs_t
		want tmpSpaceKey
	}{
		// overlayfs 透传上层文件系统的 f_fsid，多个容器的可写层按同一块盘合计。
		{name: "disk", fs: unix.Statfs_t{Type: 0x794c7630, Fsid: fsid}, want: tmpSpaceKey{fsid: fsid}},
		{name: "no fsid", fs: unix.Statfs_t{Type: 0x58465342}, want: tmpSpaceKey{dev: 9}},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := newTmpSpaceKey(&test.fs, 9); got != test.want {
				t.Fatalf("newTmpSpaceKey() = %+v, want %+v", got, test.want)
			}
		})
	}
}
