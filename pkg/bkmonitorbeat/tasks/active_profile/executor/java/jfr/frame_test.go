// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License");

package jfr

import (
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"testing"
)

// loadJFRFixture 读取一份 async-profiler 写出的真实 JFR（Pyroscope Java agent 产出，
// 含 CPU、锁与分配事件），单个 chunk，metadata 偏移为 68。
func loadJFRFixture(t *testing.T) []byte {
	t.Helper()
	return readGzipTestdata(t, "async-profiler-cpu-lock-alloc.jfr.gz")
}

// loadBusyJFRFixture 读取内嵌的 async-profiler 4.6 对一个忙循环 Java 程序录制 2 秒 CPU
// 的 JFR，方法表与 loadJFRFixture 完全不同。
func loadBusyJFRFixture(t *testing.T) []byte {
	t.Helper()
	return readGzipTestdata(t, "async-profiler-4.6-busy-cpu.jfr.gz")
}

func readGzipTestdata(t *testing.T, name string) []byte {
	t.Helper()
	file, err := os.Open(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	reader, err := gzip.NewReader(file)
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func appendJFRVarLong(buf []byte, value uint64) []byte {
	for i := 0; i < 8; i++ {
		if value < 0x80 {
			return append(buf, byte(value))
		}
		buf = append(buf, byte(value&0x7f|0x80))
		value >>= 7
	}
	return append(buf, byte(value))
}

// appendJFRVarLong9 总是写满 9 个字节，便于在偏移确定之前预知事件长度。
func appendJFRVarLong9(buf []byte, value uint64) []byte {
	for i := 0; i < 8; i++ {
		buf = append(buf, byte(value&0x7f|0x80))
		value >>= 7
	}
	return append(buf, byte(value))
}

// jfrTestEvent 编码一个事件：1 字节的 size 之后是若干 varint 字段。
func jfrTestEvent(fields ...uint64) []byte {
	var payload []byte
	for _, field := range fields {
		payload = appendJFRVarLong(payload, field)
	}
	return append([]byte{byte(len(payload) + 1)}, payload...)
}

// jfrTestConstantPool 编码一个常量池事件，delta 固定占 9 个字节。
func jfrTestConstantPool(delta int64) []byte {
	payload := appendJFRVarLong(nil, 1) // type
	payload = appendJFRVarLong(payload, 0)
	payload = appendJFRVarLong(payload, 0)
	payload = appendJFRVarLong9(payload, uint64(delta))
	payload = appendJFRVarLong(payload, 0) // flush
	payload = appendJFRVarLong(payload, 0) // pool count
	return append([]byte{byte(len(payload) + 1)}, payload...)
}

// jfrTestChunk 把事件拼成一个 chunk，返回 chunk 与每个事件相对 chunk 起点的偏移。
func jfrTestChunk(events [][]byte, metadataIndex, constantPoolIndex int) ([]byte, []uint64) {
	offsets := make([]uint64, len(events))
	body := make([]byte, 0)
	for i, event := range events {
		offsets[i] = uint64(jfrChunkHeaderSize + len(body))
		body = append(body, event...)
	}
	header := make([]byte, jfrChunkHeaderSize)
	copy(header, jfrChunkMagic)
	binary.BigEndian.PutUint16(header[4:], 2)
	binary.BigEndian.PutUint64(header[8:], uint64(jfrChunkHeaderSize+len(body)))
	binary.BigEndian.PutUint64(header[16:], offsets[constantPoolIndex])
	binary.BigEndian.PutUint64(header[24:], offsets[metadataIndex])
	return append(header, body...), offsets
}

func validJFRTestChunk() []byte {
	chunk, _ := jfrTestChunk([][]byte{jfrTestEvent(0, 1, 2, 3), jfrTestConstantPool(0)}, 0, 1)
	return chunk
}

func unterminatedJFRTestChunk() []byte {
	header := make([]byte, jfrChunkHeaderSize)
	copy(header, jfrChunkMagic)
	binary.BigEndian.PutUint64(header[8:], jfrUnfinishedChunkSize)
	return append(header, jfrTestEvent(0, 1)...)
}

func TestScanJFRChunksAcceptsRealRecording(t *testing.T) {
	for _, data := range [][]byte{loadJFRFixture(t), loadBusyJFRFixture(t)} {
		chunks, err := scanJFRChunks(data)
		if err != nil {
			t.Fatalf("scanJFRChunks() error = %v", err)
		}
		if len(chunks) != 1 || chunks[0].Start != 0 || chunks[0].End != len(data) {
			t.Fatalf("chunks = %+v, want one chunk covering the file", chunks)
		}
		// 合法文件的 metadata 紧跟在 68 字节的头部之后，区间左端必须是闭的。
		if offset := binary.BigEndian.Uint64(data[24:32]); offset != jfrChunkHeaderSize {
			t.Fatalf("fixture metadata offset = %d, want %d", offset, jfrChunkHeaderSize)
		}
	}

	data := loadJFRFixture(t)
	twice := append(append([]byte{}, data...), data...)
	chunks, err := scanJFRChunks(twice)
	if err != nil || len(chunks) != 2 || chunks[1].Start != len(data) {
		t.Fatalf("scanJFRChunks(two chunks) = %+v, %v", chunks, err)
	}
}

func TestScanJFRChunksRejectsBadFraming(t *testing.T) {
	valid := validJFRTestChunk()
	if _, err := scanJFRChunks(valid); err != nil {
		t.Fatalf("the synthetic chunk must be valid: %v", err)
	}

	metadataOffMark := append([]byte{}, valid...)
	binary.BigEndian.PutUint64(metadataOffMark[24:], jfrChunkHeaderSize+1)

	oversized := append([]byte{}, valid...)
	binary.BigEndian.PutUint64(oversized[8:], uint64(len(valid)+1))

	badMagic := append([]byte{}, valid...)
	copy(badMagic, "JFR\x00")

	tinyEvent, _ := jfrTestChunk([][]byte{jfrTestEvent(0, 1), {1}, jfrTestConstantPool(0)}, 0, 2)
	// size 用 3 个字节补齐编码成 3：事件只够放下自己的 size 字段，type 会落到下一个事件里。
	paddedSize, _ := jfrTestChunk([][]byte{jfrTestEvent(0, 1), {0x83, 0x80, 0x00}, jfrTestConstantPool(0)}, 0, 2)
	hugeEvent, _ := jfrTestChunk([][]byte{jfrTestEvent(0, 1), jfrTestConstantPool(0)}, 0, 1)
	hugeEvent = append(hugeEvent[:len(hugeEvent):len(hugeEvent)], appendJFRVarLong(nil, math.MaxUint64)...)
	binary.BigEndian.PutUint64(hugeEvent[8:], uint64(len(hugeEvent)))

	// 两个常量池事件互相指向：沿 delta 链会原地打转。
	loopEvents := [][]byte{jfrTestEvent(0, 1), jfrTestConstantPool(0), jfrTestConstantPool(0)}
	_, offsets := jfrTestChunk(loopEvents, 0, 2)
	loopEvents[1] = jfrTestConstantPool(int64(offsets[2]) - int64(offsets[1]))
	loopEvents[2] = jfrTestConstantPool(int64(offsets[1]) - int64(offsets[2]))
	loop, _ := jfrTestChunk(loopEvents, 0, 2)

	leaving, _ := jfrTestChunk([][]byte{jfrTestEvent(0, 1), jfrTestConstantPool(-1 << 20)}, 0, 1)

	// 偏移落在事件边界上，但指向的不是对应类型的事件。
	metadataOnSample, _ := jfrTestChunk([][]byte{jfrTestEvent(101, 1), jfrTestEvent(0, 1), jfrTestConstantPool(0)}, 0, 2)
	poolOnSample, _ := jfrTestChunk([][]byte{jfrTestEvent(0, 1), jfrTestEvent(101, 1), jfrTestConstantPool(0)}, 0, 1)

	for _, test := range []struct {
		name string
		data []byte
		want error
	}{
		{name: "empty file", data: nil, want: errJFRCorrupt},
		{name: "unterminated recording", data: unterminatedJFRTestChunk(), want: errJFRUnterminated},
		{name: "truncated header", data: valid[:jfrChunkHeaderSize-1], want: errJFRCorrupt},
		{name: "bad magic", data: badMagic, want: errJFRCorrupt},
		{name: "chunk larger than the file", data: oversized, want: errJFRCorrupt},
		{name: "metadata offset off an event boundary", data: metadataOffMark, want: errJFRCorrupt},
		{name: "event size below two", data: tinyEvent, want: errJFRCorrupt},
		{name: "padded event size covering only itself", data: paddedSize, want: errJFRCorrupt},
		{name: "event size beyond the chunk", data: hugeEvent, want: errJFRCorrupt},
		{name: "constant pool chain loops", data: loop, want: errJFRCorrupt},
		{name: "constant pool delta leaves the chunk", data: leaving, want: errJFRCorrupt},
		{name: "metadata offset on a sample event", data: metadataOnSample, want: errJFRCorrupt},
		{name: "constant pool offset on a sample event", data: poolOnSample, want: errJFRCorrupt},
		{name: "trailing garbage after a valid chunk", data: append(append([]byte{}, valid...), 'x'), want: errJFRCorrupt},
	} {
		t.Run(test.name, func(t *testing.T) {
			if _, err := scanJFRChunks(test.data); !errors.Is(err, test.want) {
				t.Fatalf("scanJFRChunks() error = %v, want %v", err, test.want)
			}
		})
	}
}

// 预检的额外内存不能随事件数增长：几百万条采样事件的大文件里，只有 metadata 与常量池
// 事件需要记下偏移。
func TestScanJFRChunksDoesNotAllocatePerEvent(t *testing.T) {
	events := make([][]byte, 0, 200_002)
	events = append(events, jfrTestEvent(0, 1, 2, 3))
	sample := jfrTestEvent(101, 1, 2, 3)
	for i := 0; i < 200_000; i++ {
		events = append(events, sample)
	}
	events = append(events, jfrTestConstantPool(0))
	chunk, _ := jfrTestChunk(events, 0, len(events)-1)

	allocs := testing.AllocsPerRun(3, func() {
		if _, err := scanJFRChunks(chunk); err != nil {
			t.Fatal(err)
		}
	})
	if allocs > 16 {
		t.Fatalf("scanJFRChunks made %.0f allocations for 200k events, want a small constant", allocs)
	}
}

func TestReadJFRVarLong(t *testing.T) {
	for _, value := range []uint64{0, 1, 127, 128, 1 << 20, 1<<56 - 1, 1 << 56, math.MaxUint64} {
		encoded := appendJFRVarLong(nil, value)
		got, n := readJFRVarLong(encoded)
		if got != value || n != len(encoded) {
			t.Fatalf("readJFRVarLong(%x) = %d/%d, want %d/%d", encoded, got, n, value, len(encoded))
		}
		padded := appendJFRVarLong9(nil, value)
		if got, n := readJFRVarLong(padded); got != value || n != 9 {
			t.Fatalf("readJFRVarLong(padded %x) = %d/%d, want %d/9", padded, got, n, value)
		}
	}
	if _, n := readJFRVarLong(bytes.Repeat([]byte{0x80}, 3)); n != 0 {
		t.Fatalf("a truncated varint must report 0 consumed bytes, got %d", n)
	}
}
