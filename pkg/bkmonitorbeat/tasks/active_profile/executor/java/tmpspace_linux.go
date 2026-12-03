// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License");

//go:build linux

package java

import (
	"fmt"
	"sync"

	"golang.org/x/sys/unix"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/tasks/active_profile/executor"
)

const (
	// javaRecordingBytesPerSecond 估算 JFR 的增长速度。实测最密的是 JDK 8 上的分配录制，7 核
	// 600 秒 89.4 MiB（约 150 KiB/s）；CPU 录制 16 核满载 600 秒 28.7 MiB。取 256 KiB/s 留出余量。
	javaRecordingBytesPerSecond = 256 << 10
	// javaRecordingEstimateFloor 是估算的下限，短时间录制也至少按它预留。
	javaRecordingEstimateFloor = 16 << 20
	// javaTmpReserveBytes 是写完 JFR 之后目标 /tmp 至少还要剩下的空间：不能为了采集把业务的
	// /tmp 写满。
	javaTmpReserveBytes = 64 << 20
)

// estimateRecordingBytes 估算一次录制的 JFR 体积，封顶为单个 JFR 的上限：更大的录制取回时
// 本来就会失败。
func estimateRecordingBytes(durationSec int) uint64 {
	estimate := uint64(max(durationSec, 0)) * javaRecordingBytesPerSecond
	return min(max(estimate, javaRecordingEstimateFloor), maxJavaRecordingBytes)
}

// tmpSpaceKey 标识目标 /tmp 的空间归属，同一个 key 上的录制共用剩余空间。普通文件系统按
// statfs 的 f_fsid：overlayfs 透传上层文件系统的 f_fsid，各容器的可写层落在同一块盘上，应当
// 合计。tmpfs 每个挂载有各自的容量，旧内核上 f_fsid 又都是 0，因此按 /tmp 的设备号区分；
// f_fsid 为 0 的其他文件系统同样退回设备号。
type tmpSpaceKey struct {
	fsid unix.Fsid
	dev  uint64
}

func newTmpSpaceKey(fs *unix.Statfs_t, dev uint64) tmpSpaceKey {
	if fs.Type == unix.TMPFS_MAGIC || fs.Fsid == (unix.Fsid{}) {
		return tmpSpaceKey{dev: dev}
	}
	return tmpSpaceKey{fsid: fs.Fsid}
}

// tmpSpaceLedger 记录本进程里各目标 /tmp 已经预留给在途录制的空间。宿主上的 JVM 都写宿主的
// /tmp，同一容器的 JVM 共用容器的 /tmp：各自只看当时的剩余空间，会一起通过预检、合起来写满
// 文件系统。预留从预检通过开始，到本轮 JFR 从目标 /tmp 删除为止，同时运行的多个执行共用这
// 一份账本。预留按估算体积计，录制中已经写入的部分同时体现在剩余空间与预留里，判断偏保守。
// 轻量 CLI 是独立进程，不与常驻 Beat 共用账本。
type tmpSpaceLedger struct {
	mu       sync.Mutex
	reserved map[tmpSpaceKey]uint64
}

var targetTmpSpace = newTmpSpaceLedger()

func newTmpSpaceLedger() *tmpSpaceLedger {
	return &tmpSpaceLedger{reserved: make(map[tmpSpaceKey]uint64)}
}

// reserve 把 key 上已有的预留交给 check 判断能否再放下一次录制，放得下就预留 bytes 并返回
// 释放函数（可重复调用）。判断与登记在同一把锁里，并发的预检不会同时看到同一份余量。
func (l *tmpSpaceLedger) reserve(key tmpSpaceKey, bytes uint64, check func(reserved uint64) error) (func(), error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if err := check(l.reserved[key]); err != nil {
		return nil, err
	}
	l.reserved[key] = executor.SaturatingAdd(l.reserved[key], bytes)
	var once sync.Once
	return func() {
		once.Do(func() {
			l.mu.Lock()
			defer l.mu.Unlock()
			if l.reserved[key] <= bytes {
				delete(l.reserved, key)
				return
			}
			l.reserved[key] -= bytes
		})
	}, nil
}

// reserveTargetTmpSpace 在 attach 之前确认目标 /tmp 放得下本轮 JFR，并在账本里为它预留空间；
// 放不下时跳过该 JVM：不发任何信号，也不投放库文件。返回的释放函数要在本轮 JFR 从目标 /tmp
// 删除之后调用。
func reserveTargetTmpSpace(pid int32, tmp int, durationSec int) (func(), error) {
	var fs unix.Statfs_t
	if err := unix.Fstatfs(tmp, &fs); err != nil {
		return nil, fmt.Errorf("statfs the target /tmp: %w", err)
	}
	var stat unix.Stat_t
	if err := unix.Fstat(tmp, &stat); err != nil {
		return nil, fmt.Errorf("stat the target /tmp: %w", err)
	}
	free := uint64(fs.Bavail) * uint64(fs.Bsize)
	tmpfs := fs.Type == unix.TMPFS_MAGIC
	memoryAvailable := func() (uint64, error) {
		return executor.ProcessMemoryAvailableBytes(pid)
	}
	return targetTmpSpace.reserve(
		newTmpSpaceKey(&fs, uint64(stat.Dev)),
		estimateRecordingBytes(durationSec),
		func(reserved uint64) error {
			return tmpSpaceError(free, reserved, tmpfs, memoryAvailable, durationSec)
		},
	)
}

// tmpSpaceError 按目标 /tmp 的剩余空间判断能否录制，reserved 是同一文件系统上其他在途录制
// 已经预留的空间：
//   - 可用空间（非 root 可用的部分，JVM 一般不是 root）扣掉已有预留、写入估算体积之后，至少
//     还剩 64 MiB；
//   - /tmp 是 tmpfs 时文件占的是内存，计入 JVM 所在的 memory cgroup，写多了可能让业务容器
//     被 OOM，所以 JVM 还能用的内存（宿主与其 cgroup 链路的较小值）也要同样放得下；读不到
//     JVM 的 cgroup 可用量时无法确认，按放不下处理。
//
// 容器可写层的 ephemeral-storage 配额由 kubelet 统计，这里看不到，只能靠体积估算兜底。
func tmpSpaceError(free, reserved uint64, tmpfs bool, memoryAvailable func() (uint64, error), durationSec int) error {
	need := estimateRecordingBytes(durationSec) + javaTmpReserveBytes
	if free < executor.SaturatingAdd(reserved, need) {
		return fmt.Errorf("the target /tmp has %d MB free%s, less than the %d MB a %ds recording needs",
			free>>20, afterReserved(free, reserved), need>>20, durationSec)
	}
	if !tmpfs {
		return nil
	}
	available, err := memoryAvailable()
	if err != nil {
		return fmt.Errorf("the target /tmp is tmpfs and the memory available to the JVM cannot be read: %w", err)
	}
	if available < executor.SaturatingAdd(reserved, need) {
		return fmt.Errorf("the target /tmp is tmpfs (in memory) and only %d MB of memory is available to the JVM%s, "+
			"less than the %d MB a %ds recording needs", available>>20, afterReserved(available, reserved), need>>20, durationSec)
	}
	return nil
}

// afterReserved 在有其他录制预留时说明扣掉预留之后还剩多少，没有预留时为空串。
func afterReserved(value, reserved uint64) string {
	if reserved == 0 {
		return ""
	}
	left := uint64(0)
	if value > reserved {
		left = value - reserved
	}
	return fmt.Sprintf(", %d MB after the %d MB reserved by other recordings writing to the same filesystem",
		left>>20, reserved>>20)
}
