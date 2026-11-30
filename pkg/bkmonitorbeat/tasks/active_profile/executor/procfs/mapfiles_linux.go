// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License");

//go:build linux

package procfs

import (
	"bytes"
	"strconv"
	"strings"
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

// parseMapsLine 取出一行 maps 对应的 map_files 条目名与文件路径。路径可能含空格，所以跳过前
// 五列之后余下的整段都是路径；匿名映射以及 [heap]、[vdso] 这类伪路径不是文件，不返回。
func parseMapsLine(line string) (string, string, bool) {
	rest := line
	var addresses string
	for column := 0; column < 5; column++ {
		rest = strings.TrimLeft(rest, " ")
		end := strings.IndexByte(rest, ' ')
		if end < 0 {
			return "", "", false
		}
		if column == 0 {
			addresses = rest[:end]
		}
		rest = rest[end:]
	}
	path := strings.TrimLeft(rest, " ")
	if !strings.HasPrefix(path, "/") {
		return "", "", false
	}
	entry, ok := mapFilesEntry(addresses)
	if !ok {
		return "", "", false
	}
	return entry, strings.TrimSuffix(path, deletedSuffix), true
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
