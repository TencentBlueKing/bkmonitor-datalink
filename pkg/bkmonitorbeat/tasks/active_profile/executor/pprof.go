// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License");

package executor

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strconv"

	pprofprofile "github.com/google/pprof/profile"
)

// PeriodTypeCPU 是 perf 产物 pprof 的 PeriodType.Type。上报载荷的 type 取该值，
// Profiling 结果表的清洗规则按它逐条入库。
const PeriodTypeCPU = "cpu"

// PeriodTypeSpace 是 java_allocation 产物的 PeriodType.Type，与 go_heap 相同。
const PeriodTypeSpace = "space"

// PeriodTypeWall 是 python_wall 产物的 PeriodType.Type：每个线程每个采样周期计一次，不论是否
// 在运行。
const PeriodTypeWall = "wall"

// NewBaseSampleLabels 生成 pprof 的执行定位标签。ip 取主机执行时地址，解析不到时
// 保持标签不存在。
func NewBaseSampleLabels(labels SampleLabels) map[string][]string {
	base := map[string][]string{
		"bk_biz_id":    {strconv.FormatInt(int64(labels.BizID), 10)},
		"task_id":      {strconv.FormatInt(int64(labels.TaskID), 10)},
		"scheduled_at": {strconv.FormatInt(labels.ScheduledAt, 10)},
		"bk_host_id":   {strconv.FormatInt(labels.BKHostID, 10)},
	}
	if labels.IP != "" {
		base["ip"] = []string{labels.IP}
	}
	return base
}

func WriteProfileAtomic(profile *pprofprofile.Profile, outputPath string) error {
	return WriteProfileAtomicContext(context.Background(), profile, outputPath)
}

// 写出 pprof 时的内存估算系数，见 ProfileWriteEstimate。
const (
	profileWriteBaseBytes        = 1 << 20
	profileWriteBytesPerSample   = 1536
	profileWriteBytesPerFrameRef = 32
	profileWriteBytesPerEntry    = 144
)

// ProfileWriteEstimate 估算把已构建的 profile 编码写出时还要额外占用的内存。pprof 库编码前给每个
// 样本生成一份标签与 Location ID 列表，再把整份 protobuf 编码进一块会倍增扩容的缓冲，实测额外
// 峰值与已构建的 profile 本身相当，在转换期间按样本或行数的定期复查之后，管不到，所以写出前按
// 估算在进程级账本里占住。系数按 pprof 库写出时的累计分配拟合（累计分配不小于峰值）：每个唯一
// 样本 1536 字节、每个帧引用 32 字节、每个 Location 与 Function 144 字节、函数名与文件名两份，
// 另加 1 MiB；perf 与 Python 的单测按实际分配核对。
func ProfileWriteEstimate(samples, frameRefs, entries int, stringBytes uint64) uint64 {
	estimate := uint64(profileWriteBaseBytes)
	estimate += uint64(samples) * profileWriteBytesPerSample
	estimate += uint64(frameRefs) * profileWriteBytesPerFrameRef
	estimate += uint64(entries) * profileWriteBytesPerEntry
	estimate += 2 * stringBytes
	return estimate
}

func WriteProfileAtomicContext(ctx context.Context, profile *pprofprofile.Profile, outputPath string) error {
	if err := ContextCause(ctx); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(outputPath), 0o755); err != nil {
		return err
	}
	tmpPath := outputPath + ".tmp"
	fp, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	// 写未压缩的 protobuf：上报载荷要求的就是这个形态，采集端不做 gzip，避免产物
	// 落盘与上报两处形态不一致。
	if err := profile.WriteUncompressed(&contextWriter{ctx: ctx, writer: fp}); err != nil {
		_ = fp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := ContextCause(ctx); err != nil {
		_ = fp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := fp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, outputPath); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}

type contextWriter struct {
	ctx    context.Context
	writer io.Writer
}

func (w *contextWriter) Write(value []byte) (int, error) {
	if err := ContextCause(w.ctx); err != nil {
		return 0, err
	}
	return w.writer.Write(value)
}
