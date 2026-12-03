// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License");

//go:build linux

package procfs

import (
	"bytes"
	"fmt"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

const (
	// maxMapsBytes 限制读取 /proc/<pid>/maps 的大小，原生进程的映射表通常只有几百 KB。
	maxMapsBytes = 64 << 20
	// deletedSuffix 是映射的文件已被删除时 maps 与 perf 在路径后追加的标记。
	deletedSuffix = " (deleted)"
)

// MappedFiles 把进程视角的文件路径映射到 /proc/<pid>/map_files 下的条目。
type MappedFiles map[string]string

// Entry 返回 path 对应的 map_files 条目，找不到时为空。path 带不带 (deleted) 标记都可以。
func (f MappedFiles) Entry(path string) string {
	return f[strings.TrimSuffix(path, deletedSuffix)]
}

// ReadMappedFiles 读取进程映射的全部文件。map_files 条目直接引用映射中的文件对象，打开时
// 不经过路径解析：容器里的路径不会落到宿主上的同名文件，文件被删除或替换后读到的仍是映射的
// 那一份。打开条目需要 CAP_SYS_ADMIN。同一个文件有多段映射时取第一段，它们都指向同一个文件；
// maps 超过读取上限时只解析读到的完整行。
func ReadMappedFiles(pid int32) (MappedFiles, error) {
	content, truncated, err := ReadBounded(pid, "maps", maxMapsBytes)
	if err != nil {
		return nil, err
	}
	if truncated {
		content = content[:bytes.LastIndexByte(content, '\n')+1]
	}
	files := make(MappedFiles)
	for _, line := range strings.Split(string(content), "\n") {
		entry, path, ok := parseMapsLine(line)
		if !ok {
			continue
		}
		if _, exists := files[path]; !exists {
			// 路径引用的是整份 maps 内容，留存前复制。
			files[strings.Clone(path)] = Path(pid, "map_files/"+entry)
		}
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

// ReadMappedFileIDs 读取进程映射的全部文件在 maps 里的身份，键是去掉 (deleted) 标记的路径。
// 同一路径多段映射的身份不一致（替换前后各映射过一次）时按已删除处理。maps 超过读取上限时
// 返回错误：调用方据此判断"全部映射文件"，只读到一部分不能下结论。
func ReadMappedFileIDs(pid int32) (map[string]MappedFileState, error) {
	content, truncated, err := ReadBounded(pid, "maps", maxMapsBytes)
	if err != nil {
		return nil, err
	}
	if truncated {
		return nil, fmt.Errorf("pid %d: the memory map is larger than %d MB", pid, maxMapsBytes>>20)
	}
	files := make(map[string]MappedFileState)
	for _, line := range strings.Split(string(content), "\n") {
		file, ok := parseMapsFile(line)
		if !ok {
			continue
		}
		state := MappedFileState{ID: file.id, Deleted: file.deleted}
		if existing, exists := files[file.path]; exists {
			if existing != state {
				existing.Deleted = true
				files[file.path] = existing
			}
			continue
		}
		// 路径引用的是整份 maps 内容，留存前复制。
		files[strings.Clone(file.path)] = state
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
