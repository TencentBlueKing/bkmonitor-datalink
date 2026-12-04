// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License");

//go:build linux

package procfs

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

const (
	// maxMapsBytes 限制读取 /proc/<pid>/maps 的大小。读取是逐行流式的，内存只与单行长度有关，
	// 上限只约束 CPU：原生进程的映射表通常只有几百 KB，mmap 大量索引文件的 Elasticsearch 一类
	// 进程可达几十 MB。
	maxMapsBytes = 64 << 20
	// mapsLineBuffer 是逐行读取的缓冲区。maps 的一行是地址、权限等固定列加上最长 PATH_MAX 的
	// 路径，放得下任何正常的行。
	mapsLineBuffer = 8 << 10
	// deletedSuffix 是映射的文件已被删除时 maps 与 perf 在路径后追加的标记。
	deletedSuffix = " (deleted)"
)

// ScanMaps 逐行读取 /proc/<pid>/maps，把不带换行符的每一行交给 visit，读满 limit 字节或 visit
// 返回 false 时停止。内存只与单行长度有关，不随映射表大小增长；visit 拿到的切片在下一行读入后
// 失效，要留存须复制。truncated 表示因为读满 limit 还有没读到的内容，读到一半的最后一行不会交出。
func ScanMaps(pid int32, limit int64, visit func(line []byte) bool) (truncated bool, err error) {
	file, err := os.Open(Path(pid, "maps"))
	if err != nil {
		return false, readError(pid, err)
	}
	defer file.Close()
	truncated, err = scanLines(file, limit, visit)
	if err != nil {
		return false, readError(pid, err)
	}
	return truncated, nil
}

func scanLines(r io.Reader, limit int64, visit func(line []byte) bool) (bool, error) {
	reader := bufio.NewReaderSize(io.LimitReader(r, limit+1), mapsLineBuffer)
	var consumed int64
	for {
		line, err := reader.ReadSlice('\n')
		// 超长的行（正常的 maps 不会出现）整行丢弃。
		long := errors.Is(err, bufio.ErrBufferFull)
		for errors.Is(err, bufio.ErrBufferFull) {
			consumed += int64(len(line))
			line, err = reader.ReadSlice('\n')
		}
		consumed += int64(len(line))
		if consumed > limit {
			return true, nil
		}
		switch {
		case err == nil:
			if !long && !visit(line[:len(line)-1]) {
				return false, nil
			}
		case errors.Is(err, io.EOF):
			// maps 总以换行结尾，没有换行的尾巴是读到一半的行，丢弃。
			return false, nil
		default:
			return false, err
		}
	}
}

// executableMapping 判断 maps 的一行是否是可执行映射。perf 默认只为可执行映射记录 mmap 事件，
// 样本的 DSO 都来自这类映射；只留它们，mmap 了大量数据文件的进程也只占几百条。
func executableMapping(line []byte) bool {
	_, rest, ok := bytes.Cut(line, []byte{' '})
	return ok && len(rest) >= 3 && rest[2] == 'x'
}

// ErrMappingBudget 表示留存映射文件的字节预算已经用完。
var ErrMappingBudget = errors.New("the budget for cached memory mappings is used up")

// mappedEntryOverhead 估算每留存一条映射在路径与值之外的开销：map 的桶、字符串头，以及调用方
// 按路径另建的索引。
const mappedEntryOverhead = 96

// MappingBudget 限制从 maps 里留存的字节数，跨进程、跨多次读取共用；nil 表示不限。一次读取
// 超出预算时整次作废、已记的账退回，调用方按读不到映射处理。
type MappingBudget struct {
	remaining int
}

func NewMappingBudget(bytes int) *MappingBudget {
	return &MappingBudget{remaining: bytes}
}

func (b *MappingBudget) take(n int) bool {
	if b == nil {
		return true
	}
	if n > b.remaining {
		return false
	}
	b.remaining -= n
	return true
}

func (b *MappingBudget) refund(n int) {
	if b != nil {
		b.remaining += n
	}
}

// MappedFiles 把进程视角的文件路径映射到 /proc/<pid>/map_files 下的条目。
type MappedFiles map[string]string

// Entry 返回 path 对应的 map_files 条目，找不到时为空。path 带不带 (deleted) 标记都可以。
func (f MappedFiles) Entry(path string) string {
	return f[strings.TrimSuffix(path, deletedSuffix)]
}

// ReadMappedFiles 读取进程可执行映射的全部文件。map_files 条目直接引用映射中的文件对象，打开时
// 不经过路径解析：容器里的路径不会落到宿主上的同名文件，文件被删除或替换后读到的仍是映射的
// 那一份。打开条目需要 CAP_SYS_ADMIN。同一个文件有多段映射时取第一段，它们都指向同一个文件；
// maps 超过读取上限时只解析读到的完整行。留存的条目计入 budget，超出时返回 ErrMappingBudget。
func ReadMappedFiles(pid int32, budget *MappingBudget) (MappedFiles, error) {
	files := make(MappedFiles)
	charged, over := 0, false
	_, err := ScanMaps(pid, maxMapsBytes, func(line []byte) bool {
		if !executableMapping(line) {
			return true
		}
		entry, path, ok := parseMapsLine(string(line))
		if !ok {
			return true
		}
		if _, exists := files[path]; exists {
			return true
		}
		value := Path(pid, "map_files/"+entry)
		cost := len(path) + len(value) + mappedEntryOverhead
		if !budget.take(cost) {
			over = true
			return false
		}
		charged += cost
		// 路径引用的是整行，留存前复制，预算只按路径本身计。
		files[strings.Clone(path)] = value
		return true
	})
	if err == nil && over {
		err = ErrMappingBudget
	}
	if err != nil {
		budget.refund(charged)
		return nil, err
	}
	return files, nil
}

// FileID 是文件的身份：所在设备的主、次设备号与 inode。maps 的每行都记着它，与 stat 的结果
// 一致时说明两个视角下的同一路径是同一个文件。
type FileID struct {
	Major, Minor uint32
	Inode        uint64
}

// MappedFileState 是映射的文件在 maps 里记下的身份。Deleted 表示映射的文件已被删除或替换，
// 同一路径现在已经不是它。
type MappedFileState struct {
	ID      FileID
	Deleted bool
}

// ReadMappedFileIDs 读取进程可执行映射的全部文件在 maps 里的身份，键是去掉 (deleted) 标记的
// 路径。同一路径多段映射的身份不一致（替换前后各映射过一次）时按已删除处理。maps 超过读取上限
// 时返回错误：调用方据此判断"全部映射文件"，只读到一部分不能下结论。留存的条目计入 budget，
// 超出时返回 ErrMappingBudget。
func ReadMappedFileIDs(pid int32, budget *MappingBudget) (map[string]MappedFileState, error) {
	files := make(map[string]MappedFileState)
	charged, over := 0, false
	truncated, err := ScanMaps(pid, maxMapsBytes, func(line []byte) bool {
		if !executableMapping(line) {
			return true
		}
		file, ok := parseMapsFile(string(line))
		if !ok {
			return true
		}
		state := MappedFileState{ID: file.id, Deleted: file.deleted}
		if existing, exists := files[file.path]; exists {
			if existing != state {
				existing.Deleted = true
				files[file.path] = existing
			}
			return true
		}
		cost := len(file.path) + mappedEntryOverhead
		if !budget.take(cost) {
			over = true
			return false
		}
		charged += cost
		files[strings.Clone(file.path)] = state
		return true
	})
	switch {
	case err != nil:
	case over:
		err = ErrMappingBudget
	case truncated:
		err = fmt.Errorf("pid %d: the memory map is larger than %d MB", pid, maxMapsBytes>>20)
	}
	if err != nil {
		budget.refund(charged)
		return nil, err
	}
	return files, nil
}

// StatFileID 返回 path 在本进程视角下的身份，跟随符号链接。
func StatFileID(path string) (FileID, error) {
	var stat unix.Stat_t
	if err := unix.Stat(path, &stat); err != nil {
		return FileID{}, err
	}
	// Dev 与 Ino 在部分架构上不是 uint64。
	dev := uint64(stat.Dev)
	return FileID{Major: unix.Major(dev), Minor: unix.Minor(dev), Inode: uint64(stat.Ino)}, nil
}

// mapsFile 是 maps 里的一行文件映射。
type mapsFile struct {
	// entry 是 map_files 下对应的条目名。
	entry string
	// path 去掉了 (deleted) 标记。
	path    string
	id      FileID
	deleted bool
}

// parseMapsLine 取出一行 maps 对应的 map_files 条目名与文件路径。
func parseMapsLine(line string) (string, string, bool) {
	file, ok := parseMapsFile(line)
	return file.entry, file.path, ok
}

// parseMapsFile 解析一行文件映射。路径可能含空格，所以跳过前五列之后余下的整段都是路径；
// 匿名映射以及 [heap]、[vdso] 这类伪路径不是文件，不返回。设备号或 inode 解析不了时身份
// 留空，不会与任何真实文件一致。
func parseMapsFile(line string) (mapsFile, bool) {
	rest := line
	var columns [5]string
	for column := range columns {
		rest = strings.TrimLeft(rest, " ")
		end := strings.IndexByte(rest, ' ')
		if end < 0 {
			return mapsFile{}, false
		}
		columns[column] = rest[:end]
		rest = rest[end:]
	}
	path := strings.TrimLeft(rest, " ")
	if !strings.HasPrefix(path, "/") {
		return mapsFile{}, false
	}
	entry, ok := mapFilesEntry(columns[0])
	if !ok {
		return mapsFile{}, false
	}
	file := mapsFile{entry: entry}
	file.path, file.deleted = strings.CutSuffix(path, deletedSuffix)
	file.id, _ = parseFileID(columns[3], columns[4])
	return file, true
}

// parseFileID 解析 maps 的设备列（十六进制的主:次设备号）与 inode 列（十进制）。
func parseFileID(device, inode string) (FileID, bool) {
	majorText, minorText, ok := strings.Cut(device, ":")
	if !ok {
		return FileID{}, false
	}
	major, err := strconv.ParseUint(majorText, 16, 32)
	if err != nil {
		return FileID{}, false
	}
	minor, err := strconv.ParseUint(minorText, 16, 32)
	if err != nil {
		return FileID{}, false
	}
	ino, err := strconv.ParseUint(inode, 10, 64)
	if err != nil {
		return FileID{}, false
	}
	return FileID{Major: uint32(major), Minor: uint32(minor), Inode: ino}, true
}

// mapFilesEntry 把 maps 的地址范围换成 map_files 下的条目名：maps 把地址补零到至少 8 位，
// map_files 的条目名不补零，非 PIE 程序映射在 0x400000 附近时两者就不一样。
func mapFilesEntry(addresses string) (string, bool) {
	start, end, ok := strings.Cut(addresses, "-")
	if !ok {
		return "", false
	}
	startValue, err := strconv.ParseUint(start, 16, 64)
	if err != nil {
		return "", false
	}
	endValue, err := strconv.ParseUint(end, 16, 64)
	if err != nil {
		return "", false
	}
	return strconv.FormatUint(startValue, 16) + "-" + strconv.FormatUint(endValue, 16), true
}
