// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License");

package jfr

import (
	"encoding/binary"
	"errors"
	"fmt"
)

// JFR 文件由若干 chunk 首尾相接组成。每个 chunk 以 68 字节的头部开始：magic、版本、
// chunk 大小、常量池偏移、metadata 偏移等；事件紧跟在头部之后，每个事件以 varint 编码的
// size 与 type 开头。
const (
	jfrChunkHeaderSize = 68
	jfrChunkMagic      = "FLR\x00"
	// jfrUnfinishedChunkSize 是 async-profiler 录制期间写在头部的占位 chunk 大小，两个
	// 偏移同时为 0；封口时才回填真实值。
	jfrUnfinishedChunkSize = 1 << 30

	// metadata 与常量池事件的 type，与 async-profiler 的 T_METADATA、T_CPOOL 一致。
	jfrEventMetadata     = 0
	jfrEventConstantPool = 1
)

var (
	errJFRUnterminated = errors.New("jfr recording is not finalized")
	errJFRCorrupt      = errors.New("jfr recording is corrupt")
)

// jfrChunk 是一个 chunk 在文件里的字节范围。
type jfrChunk struct {
	Start int
	End   int
}

// scanJFRChunks 在交给 jfr-parser 之前线性走一遍整份文件的分帧，返回每个 chunk 的范围。
//
// jfr-parser 有两处按文件内容跳转位置：常量池沿 delta 链跳转，ParseEvent 跳过不关心的
// 事件时用 int(size) 设置位置并在函数内部继续循环。坏文件可以让这两处原地打转，调用方的
// 取消与计数都插不进去。这里保证每个事件的 size 在 chunk 内严格前进、metadata 偏移指向
// metadata 事件、常量池链的每一跳都指向常量池事件且不成环，两处循环因此一定终止。
func scanJFRChunks(data []byte) ([]jfrChunk, error) {
	if len(data) == 0 {
		return nil, fmt.Errorf("%w: empty file", errJFRCorrupt)
	}
	var chunks []jfrChunk
	for pos := 0; pos < len(data); {
		chunk, err := scanJFRChunk(data, pos)
		if err != nil {
			return nil, err
		}
		chunks = append(chunks, chunk)
		pos = chunk.End
	}
	return chunks, nil
}

func scanJFRChunk(data []byte, pos int) (jfrChunk, error) {
	remaining := uint64(len(data) - pos)
	if remaining < jfrChunkHeaderSize {
		return jfrChunk{}, fmt.Errorf("%w: truncated chunk header at offset %d", errJFRCorrupt, pos)
	}
	header := data[pos : pos+jfrChunkHeaderSize]
	if string(header[:4]) != jfrChunkMagic {
		return jfrChunk{}, fmt.Errorf("%w: bad chunk magic at offset %d", errJFRCorrupt, pos)
	}
	size := binary.BigEndian.Uint64(header[8:16])
	constantPoolOffset := binary.BigEndian.Uint64(header[16:24])
	metadataOffset := binary.BigEndian.Uint64(header[24:32])
	if size == jfrUnfinishedChunkSize && constantPoolOffset == 0 && metadataOffset == 0 {
		return jfrChunk{}, errJFRUnterminated
	}
	if size < jfrChunkHeaderSize || size > remaining {
		return jfrChunk{}, fmt.Errorf("%w: chunk size %d at offset %d exceeds the file", errJFRCorrupt, size, pos)
	}
	// async-profiler 把 metadata 紧接在头部之后写入，合法文件的 metadata 偏移恰好是 68，
	// 所以区间左端是闭的。
	if metadataOffset < jfrChunkHeaderSize || metadataOffset >= size ||
		constantPoolOffset < jfrChunkHeaderSize || constantPoolOffset >= size {
		return jfrChunk{}, fmt.Errorf("%w: chunk offsets out of range at offset %d", errJFRCorrupt, pos)
	}

	chunk := data[pos : pos+int(size)]
	// 只记下 metadata 与常量池事件的偏移：两项校验只查它们，一个 chunk 里通常只有个位数；
	// 普通采样事件动辄几百万条，为它们建表会让预检本身吃掉上百 MB。
	anchors := make(map[uint64]uint64)
	for offset := uint64(jfrChunkHeaderSize); offset < size; {
		eventSize, n := readJFRVarLong(chunk[offset:])
		if n == 0 {
			return jfrChunk{}, fmt.Errorf("%w: truncated event header at chunk offset %d", errJFRCorrupt, offset)
		}
		// 先在 uint64 域比较，避免超大值转换成 int 后溢出成负数而往回跳。事件至少要容纳
		// 自己的 size 字段与 1 字节的 type，补齐成多字节的 size 不能让 type 落到下一个事件里。
		if eventSize <= uint64(n) || eventSize > size-offset {
			return jfrChunk{}, fmt.Errorf("%w: event size %d at chunk offset %d is out of range", errJFRCorrupt, eventSize, offset)
		}
		eventType, m := readJFRVarLong(chunk[offset+uint64(n) : offset+eventSize])
		if m == 0 {
			return jfrChunk{}, fmt.Errorf("%w: truncated event type at chunk offset %d", errJFRCorrupt, offset)
		}
		if eventType == jfrEventMetadata || eventType == jfrEventConstantPool {
			anchors[offset] = eventType
		}
		offset += eventSize
	}
	if eventType, ok := anchors[metadataOffset]; !ok || eventType != jfrEventMetadata {
		return jfrChunk{}, fmt.Errorf("%w: metadata offset %d does not point to a metadata event", errJFRCorrupt, metadataOffset)
	}
	if err := checkJFRConstantPoolChain(chunk, constantPoolOffset, anchors); err != nil {
		return jfrChunk{}, err
	}
	return jfrChunk{Start: pos, End: pos + int(size)}, nil
}

// checkJFRConstantPoolChain 沿常量池事件的 delta 链走一遍：每一跳都必须指向常量池事件，
// 且不能回到走过的位置。字段顺序与 jfr-parser 的 readConstantPool 一致：size、type、
// startTime、duration、delta。
func checkJFRConstantPoolChain(chunk []byte, offset uint64, anchors map[uint64]uint64) error {
	visited := make(map[uint64]struct{})
	for {
		if eventType, ok := anchors[offset]; !ok || eventType != jfrEventConstantPool {
			return fmt.Errorf("%w: constant pool offset %d does not point to a constant pool event", errJFRCorrupt, offset)
		}
		if _, ok := visited[offset]; ok {
			return fmt.Errorf("%w: constant pool chain loops back to offset %d", errJFRCorrupt, offset)
		}
		visited[offset] = struct{}{}

		position := offset
		var delta uint64
		for field := 0; field < 5; field++ {
			value, n := readJFRVarLong(chunk[position:])
			if n == 0 {
				return fmt.Errorf("%w: truncated constant pool event at chunk offset %d", errJFRCorrupt, offset)
			}
			position += uint64(n)
			delta = value
		}
		if delta == 0 {
			return nil
		}
		next := int64(offset) + int64(delta)
		if next < jfrChunkHeaderSize || next >= int64(len(chunk)) {
			return fmt.Errorf("%w: constant pool delta at chunk offset %d leaves the chunk", errJFRCorrupt, offset)
		}
		offset = uint64(next)
	}
}

// readJFRVarLong 按 JFR 压缩整数解码：每字节 7 位、低位在前，第 9 个字节取满 8 位。
// 返回值与消耗的字节数，缓冲区不够时消耗数为 0。
func readJFRVarLong(buf []byte) (uint64, int) {
	var value uint64
	for i := 0; i < 9; i++ {
		if i >= len(buf) {
			return 0, 0
		}
		b := buf[i]
		if i == 8 {
			return value | uint64(b)<<56, i + 1
		}
		value |= uint64(b&0x7f) << (7 * i)
		if b < 0x80 {
			return value, i + 1
		}
	}
	return 0, 0
}
