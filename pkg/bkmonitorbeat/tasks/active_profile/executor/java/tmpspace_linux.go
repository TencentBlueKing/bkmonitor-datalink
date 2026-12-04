// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License");

//go:build linux

package java

import (
	"errors"
	"fmt"
	"sync"
	"time"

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
	// javaTmpFloorBytes 是录制期间目标 /tmp 的余量底线，低于它就提前 stop 并删除本轮 JFR。预检
	// 留出的 64 MiB 余量被吃掉一半，说明 JFR 或业务自己的写入超出了预期。
	javaTmpFloorBytes = 32 << 20
)

// javaRecordingCheckInterval 是录制期间复查 JFR 体积与目标 /tmp 余量的间隔。按 256 KiB/s 的
// 估算，两次复查之间多写的量远小于预检留出的余量；测试里调小。
var javaRecordingCheckInterval = 2 * time.Second

// estimateRecordingBytes 估算一次录制的 JFR 体积，封顶为单个 JFR 的上限：更大的录制取回时
// 本来就会失败。
func estimateRecordingBytes(durationSec int) uint64 {
	estimate := uint64(max(durationSec, 0)) * javaRecordingBytesPerSecond
	return min(max(estimate, javaRecordingEstimateFloor), maxJavaRecordingBytes)
}

// tmpSpaceKey 标识目标 /tmp 的空间归属，同一个 key 上的录制共用剩余空间。按 statfs 的
// f_fsid：overlayfs 透传上层文件系统的 f_fsid，各容器的可写层落在同一块盘上，应当合计。
// f_fsid 为 0 的文件系统退回 /tmp 的设备号。
type tmpSpaceKey struct {
	fsid unix.Fsid
	dev  uint64
}

func newTmpSpaceKey(fs *unix.Statfs_t, dev uint64) tmpSpaceKey {
	if fs.Fsid == (unix.Fsid{}) {
		return tmpSpaceKey{dev: dev}
	}
	return tmpSpaceKey{fsid: fs.Fsid}
}

// tmpSpaceLedger 记录本进程里各目标 /tmp 已经预留给在途录制的空间。宿主上的 JVM 都写宿主的
// /tmp，同一容器的 JVM 共用容器的 /tmp：各自只看当时的剩余空间，会一起通过预检、合起来写满
// 文件系统。预留从预检通过开始，到本轮 JFR 从目标 /tmp 删除为止，同时运行的多个执行共用这
// 一份账本。预留按估算体积计，录制期间超出估算会被提前停下（见 checkRecordingGrowth），所以
// 它是每个录制的上限；已经写入的部分同时体现在剩余空间与预留里，判断偏保守。轻量 CLI 是独立
// 进程，不与常驻 Beat 共用账本。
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
//
// /tmp 在内存里（tmpfs、ramfs）时直接跳过。文件占的是 JVM 所在 memory cgroup 的内存：准入时
// 放得下，录制期间业务自己的内存涨上来，这份 JFR 仍可能把容器推到 OOM，而录制期间的复查只看
// 文件体积与 /tmp 余量。/tmp 在内存里的部署不多见，不为它在窗口内轮询 cgroup。
func reserveTargetTmpSpace(tmp int, durationSec int) (func(), error) {
	var fs unix.Statfs_t
	if err := unix.Fstatfs(tmp, &fs); err != nil {
		return nil, fmt.Errorf("statfs the target /tmp: %w", err)
	}
	// f_type 在 32 位平台上是 int32，按 uint32 比较才放得下 RAMFS_MAGIC。
	if magic := uint32(fs.Type); magic == unix.TMPFS_MAGIC || magic == unix.RAMFS_MAGIC {
		return nil, errors.New("the target /tmp is in memory (tmpfs), a recording there counts against the JVM's memory " +
			"and could get it OOM-killed")
	}
	var stat unix.Stat_t
	if err := unix.Fstat(tmp, &stat); err != nil {
		return nil, fmt.Errorf("stat the target /tmp: %w", err)
	}
	free := uint64(fs.Bavail) * uint64(fs.Bsize)
	return targetTmpSpace.reserve(
		newTmpSpaceKey(&fs, uint64(stat.Dev)),
		estimateRecordingBytes(durationSec),
		func(reserved uint64) error { return tmpSpaceError(free, reserved, durationSec) },
	)
}

// tmpSpaceError 按目标 /tmp 的剩余空间判断能否录制：可用空间（非 root 可用的部分，JVM 一般
// 不是 root）扣掉同一文件系统上其他在途录制的预留 reserved、写入估算体积之后，至少还剩
// 64 MiB。容器可写层的 ephemeral-storage 配额由 kubelet 统计，这里看不到，只能靠体积估算兜底。
func tmpSpaceError(free, reserved uint64, durationSec int) error {
	need := estimateRecordingBytes(durationSec) + javaTmpReserveBytes
	if free >= executor.SaturatingAdd(reserved, need) {
		return nil
	}
	var after string
	if reserved > 0 {
		left := uint64(0)
		if free > reserved {
			left = free - reserved
		}
		after = fmt.Sprintf(", %d MB after the %d MB reserved by other recordings writing to the same filesystem",
			left>>20, reserved>>20)
	}
	return fmt.Errorf("the target /tmp has %d MB free%s, less than the %d MB a %ds recording needs",
		free>>20, after, need>>20, durationSec)
}

// checkRecordingGrowth 在录制期间复查本轮 JFR：体积超过为它预留的 budget，或目标 /tmp 的余量
// 低于 javaTmpFloorBytes 时返回错误。读不到时不作判断，取回时还有单个 JFR 的体积上限兜底。
// stop 时 async-profiler 还要写入调用栈、方法名等常量池，这部分由预检留出的余量承担。
func checkRecordingGrowth(tmp int, recording string, budget uint64) error {
	var stat unix.Stat_t
	if err := unix.Fstatat(tmp, recording, &stat, unix.AT_SYMLINK_NOFOLLOW); err == nil && uint64(max(stat.Size, 0)) > budget {
		// 向上取整：刚超出预留时也不会显示成与预留相同的 MB 数。
		return fmt.Errorf("the JFR recording grew to %d MB during the window, more than the %d MB reserved for it "+
			"in the target /tmp; stopped early", (stat.Size+1<<20-1)>>20, budget>>20)
	}
	var fs unix.Statfs_t
	if err := unix.Fstatfs(tmp, &fs); err == nil {
		if free := uint64(fs.Bavail) * uint64(fs.Bsize); free < javaTmpFloorBytes {
			return fmt.Errorf("the target /tmp has only %d MB free during the window, less than %d MB; "+
				"stopped the recording early", free>>20, javaTmpFloorBytes>>20)
		}
	}
	return nil
}
