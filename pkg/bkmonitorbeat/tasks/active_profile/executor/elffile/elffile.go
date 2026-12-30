// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License");

// Package elffile 读取被采集进程的 ELF 文件：换算地址用的段、符号表的位置与大小，以及按地址查函数名。
//
// 文件由业务方提供，容器里的更是不可信输入，而读取发生在 Beat 进程里。标准库 debug/elf 按文件头写的
// 数量与大小一次性分配内存：一个 219 MB、150 万符号的业务二进制读出符号表要占约 800 MB，构造出来的
// 文件头还能让它申请几个 GB。这里头部逐条读取、只留用得到的几项，函数索引每个函数 8 字节、分配之前先由
// 调用方确认占得住，函数名查到时才从文件里读。
package elffile

import (
	"bytes"
	"context"
	"debug/elf"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path"
	"slices"
	"sort"
)

const (
	// maxLoadSegments 是保留的 PT_LOAD 段数，正常文件只有几个。
	maxLoadSegments = 1_024
	// maxNameBytes 是函数名的长度上限，更长的按没有名字处理。
	maxNameBytes = 4_096
	// readBufferBytes 是顺序读取表项时的缓冲，两种表项的大小都远小于它。
	readBufferBytes = 64 << 10
	// indexEntryBytes 是函数索引里每个函数占的字节数。
	indexEntryBytes = 8
	// maxBuildIDBytes 是 build-id 的长度上限，常见的是 20 字节。
	maxBuildIDBytes = 64
	// debugRoot 是发行版安装 debuginfo 的目录。
	debugRoot = "/usr/lib/debug"
)

// File 是一个打开的 ELF 文件，只能由一个 goroutine 使用。
type File struct {
	Type elf.Type

	reader io.ReaderAt
	closer io.Closer
	size   uint64
	order  binary.ByteOrder
	layout layout
	loads  []segment
	tables []symbolTable

	sections sectionTable
	// hasSymtab 表示文件自带 .symtab，没有被剥离。
	hasSymtab bool
}

// layout 是 32 位与 64 位 ELF 在字段位置上的差异。
type layout struct {
	wide                          bool
	header, program, section, sym int
}

var (
	layout32 = layout{header: 52, program: 32, section: 40, sym: 16}
	layout64 = layout{wide: true, header: 64, program: 56, section: 64, sym: 24}
)

// segment 是一个 PT_LOAD 段在文件里的范围与它的虚拟地址。
type segment struct {
	offset, size, address uint64
}

// sectionTable 是节区表在文件里的位置，names 是存放节区名的那个节区的序号。
type sectionTable struct {
	offset, entrySize, count, names uint64
}

// symbolTable 是一张符号表与它的字符串表在文件里的位置。
type symbolTable struct {
	offset, count      uint64
	strings, stringLen uint64
}

// Open 打开 path，只接受不超过 maxBytes 的普通文件。打开之前先确认文件类型：同一路径可能已被换成管道，
// 打开它会一直等写端。
func Open(path string, maxBytes int64) (*File, error) {
	stat, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !stat.Mode().IsRegular() {
		return nil, errors.New("ELF path is not a regular file")
	}
	raw, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	stat, err = raw.Stat()
	if err != nil {
		_ = raw.Close()
		return nil, err
	}
	if stat.Size() <= 0 || stat.Size() > maxBytes {
		_ = raw.Close()
		return nil, fmt.Errorf("ELF size %d is outside the supported range", stat.Size())
	}
	file, err := newFile(raw, uint64(stat.Size()))
	if err != nil {
		_ = raw.Close()
		return nil, err
	}
	file.closer = raw
	return file, nil
}

// Close 关闭底层文件，可重复调用。
func (f *File) Close() error {
	if f == nil || f.closer == nil {
		return nil
	}
	closer := f.closer
	f.closer = nil
	return closer.Close()
}

func newFile(reader io.ReaderAt, size uint64) (*File, error) {
	f := &File{reader: reader, size: size}
	var ident [elf.EI_NIDENT]byte
	if _, err := reader.ReadAt(ident[:], 0); err != nil {
		return nil, fmt.Errorf("read ELF identification: %w", err)
	}
	if string(ident[:len(elf.ELFMAG)]) != elf.ELFMAG {
		return nil, errors.New("not an ELF file")
	}
	switch elf.Class(ident[elf.EI_CLASS]) {
	case elf.ELFCLASS32:
		f.layout = layout32
	case elf.ELFCLASS64:
		f.layout = layout64
	default:
		return nil, fmt.Errorf("unknown ELF class %d", ident[elf.EI_CLASS])
	}
	switch elf.Data(ident[elf.EI_DATA]) {
	case elf.ELFDATA2LSB:
		f.order = binary.LittleEndian
	case elf.ELFDATA2MSB:
		f.order = binary.BigEndian
	default:
		return nil, fmt.Errorf("unknown ELF data encoding %d", ident[elf.EI_DATA])
	}

	header := make([]byte, f.layout.header)
	if _, err := reader.ReadAt(header, 0); err != nil {
		return nil, fmt.Errorf("read ELF header: %w", err)
	}
	f.Type = elf.Type(f.order.Uint16(header[16:]))
	var programs, sections uint64
	var counts []byte // e_phentsize、e_phnum、e_shentsize、e_shnum、e_shstrndx
	if f.layout.wide {
		programs, sections, counts = f.order.Uint64(header[32:]), f.order.Uint64(header[40:]), header[54:]
	} else {
		programs, sections, counts = uint64(f.order.Uint32(header[28:])), uint64(f.order.Uint32(header[32:])), header[42:]
	}
	if err := f.readSegments(programs, f.order.Uint16(counts), f.order.Uint16(counts[2:])); err != nil {
		return nil, err
	}
	// 节区数为 0 而节区表存在，是节区超过 65279 个时的扩展编号，可执行文件与动态库不会这样，按没有节区处理。
	if entrySize := f.order.Uint16(counts[4:]); sections != 0 && int(entrySize) >= f.layout.section {
		f.sections = sectionTable{
			offset: sections, entrySize: uint64(entrySize),
			count: uint64(f.order.Uint16(counts[6:])), names: uint64(f.order.Uint16(counts[8:])),
		}
		f.readSymbolTables()
	}
	return f, nil
}

func (f *File) readSegments(offset uint64, entrySize, count uint16) error {
	if count == 0 {
		return nil
	}
	if int(entrySize) < f.layout.program {
		return fmt.Errorf("invalid ELF program header size %d", entrySize)
	}
	err := f.scan(context.Background(), offset, uint64(entrySize), uint64(count), func(_ uint64, entry []byte) bool {
		if elf.ProgType(f.order.Uint32(entry)) != elf.PT_LOAD {
			return true
		}
		if f.layout.wide {
			f.loads = append(f.loads, segment{
				offset: f.order.Uint64(entry[8:]), address: f.order.Uint64(entry[16:]), size: f.order.Uint64(entry[32:]),
			})
		} else {
			f.loads = append(f.loads, segment{
				offset:  uint64(f.order.Uint32(entry[4:])),
				address: uint64(f.order.Uint32(entry[8:])),
				size:    uint64(f.order.Uint32(entry[16:])),
			})
		}
		return len(f.loads) < maxLoadSegments
	})
	if err != nil {
		return fmt.Errorf("read ELF program headers: %w", err)
	}
	return nil
}

// section 是用得到的节区字段。
type section struct {
	name         uint32
	kind         elf.SectionType
	flags        uint64
	offset, size uint64
	link         uint32
	entrySize    uint64
}

func (f *File) parseSection(entry []byte) section {
	if f.layout.wide {
		return section{
			name: f.order.Uint32(entry), kind: elf.SectionType(f.order.Uint32(entry[4:])), flags: f.order.Uint64(entry[8:]),
			offset: f.order.Uint64(entry[24:]), size: f.order.Uint64(entry[32:]),
			link: f.order.Uint32(entry[40:]), entrySize: f.order.Uint64(entry[56:]),
		}
	}
	return section{
		name: f.order.Uint32(entry), kind: elf.SectionType(f.order.Uint32(entry[4:])), flags: uint64(f.order.Uint32(entry[8:])),
		offset: uint64(f.order.Uint32(entry[16:])), size: uint64(f.order.Uint32(entry[20:])),
		link: f.order.Uint32(entry[24:]), entrySize: uint64(f.order.Uint32(entry[36:])),
	}
}

// scanSections 依次交出各节区，visit 返回 false 时停止。
func (f *File) scanSections(visit func(current section) bool) error {
	return f.scan(context.Background(), f.sections.offset, f.sections.entrySize, f.sections.count, func(_ uint64, entry []byte) bool {
		return visit(f.parseSection(entry))
	})
}

// sectionAt 返回第 ordinal 个节区，内容不在文件范围内时返回 false。
func (f *File) sectionAt(ordinal uint64) (section, bool) {
	if ordinal >= f.sections.count {
		return section{}, false
	}
	entry := make([]byte, f.layout.section)
	if _, err := f.reader.ReadAt(entry, int64(f.sections.offset+ordinal*f.sections.entrySize)); err != nil {
		return section{}, false
	}
	current := f.parseSection(entry)
	return current, f.contains(current.offset, current.size)
}

// readSymbolTables 记下第一张 .symtab 与第一张 .dynsym 的位置。节区表不完整或符号表不合法时按没有
// 符号表处理：段还能用来换算地址。
func (f *File) readSymbolTables() {
	var static, dynamic *section
	err := f.scanSections(func(current section) bool {
		switch {
		case current.kind == elf.SHT_SYMTAB && static == nil:
			static = &current
		case current.kind == elf.SHT_DYNSYM && dynamic == nil:
			dynamic = &current
		}
		return static == nil || dynamic == nil
	})
	if err != nil {
		return
	}
	f.hasSymtab = static != nil
	for _, symbols := range []*section{static, dynamic} {
		if symbols == nil {
			continue
		}
		names, ok := f.sectionAt(uint64(symbols.link))
		// 压缩的节区要整段解压才能读，不支持。
		if !ok || (symbols.flags|names.flags)&uint64(elf.SHF_COMPRESSED) != 0 || names.kind != elf.SHT_STRTAB ||
			symbols.entrySize != uint64(f.layout.sym) || !f.contains(symbols.offset, symbols.size) {
			continue
		}
		f.tables = append(f.tables, symbolTable{
			offset: symbols.offset, count: symbols.size / uint64(f.layout.sym), strings: names.offset, stringLen: names.size,
		})
	}
}

func (f *File) contains(offset, size uint64) bool {
	return offset <= f.size && size <= f.size-offset
}

// scan 顺序读取一张定长表，把序号与表项交给 visit，visit 返回 false 时停止。visit 拿到的切片在下一项
// 读入后失效。只占一个固定大小的缓冲；每读一块检查一次 ctx。
func (f *File) scan(ctx context.Context, offset, entrySize, count uint64, visit func(ordinal uint64, entry []byte) bool) error {
	if count > math.MaxUint64/entrySize || !f.contains(offset, count*entrySize) {
		return errors.New("the table is outside the file")
	}
	perRead := max(readBufferBytes/entrySize, 1)
	buffer := make([]byte, min(perRead, count)*entrySize)
	for ordinal := uint64(0); ordinal < count; {
		if err := ctx.Err(); err != nil {
			return context.Cause(ctx)
		}
		chunk := buffer[:min(perRead, count-ordinal)*entrySize]
		if _, err := f.reader.ReadAt(chunk, int64(offset+ordinal*entrySize)); err != nil {
			return err
		}
		for len(chunk) > 0 {
			if !visit(ordinal, chunk[:entrySize]) {
				return nil
			}
			chunk = chunk[entrySize:]
			ordinal++
		}
	}
	return nil
}

// VirtualAddress 把文件偏移换成 ELF 虚拟地址。
func (f *File) VirtualAddress(offset uint64) (uint64, bool) {
	for _, load := range f.loads {
		if offset >= load.offset && offset-load.offset < load.size {
			return load.address + offset - load.offset, true
		}
	}
	return 0, false
}

// SymbolTableBytes 返回符号表项与字符串表的总字节数。
func (f *File) SymbolTableBytes() (entries, names uint64) {
	for _, table := range f.tables {
		entries += table.count * uint64(f.layout.sym)
		names += table.stringLen
	}
	return entries, names
}

// DebugFiles 返回 file 这个文件的 debuginfo 可能在的路径。剥离过的文件把 .symtab 留在 debuginfo 里，
// 往往比文件本身大得多；文件自带 .symtab 时返回空。位置按惯例有四个：build-id 对应的路径，以及
// .gnu_debuglink 记录的文件名在原目录、原目录的 .debug 子目录与 debugRoot 下的路径。
func (f *File) DebugFiles(file string) []string {
	names, ok := f.sectionAt(f.sections.names)
	if f.hasSymtab || !ok {
		return nil
	}
	table := make([]byte, min(names.size, readBufferBytes))
	if _, err := f.reader.ReadAt(table, int64(names.offset)); err != nil {
		return nil
	}
	var note, link *section
	if err := f.scanSections(func(current section) bool {
		name := table[min(uint64(current.name), uint64(len(table))):]
		switch {
		case note == nil && current.kind == elf.SHT_NOTE && bytes.HasPrefix(name, []byte(".note.gnu.build-id\x00")):
			note = &current
		case link == nil && current.kind == elf.SHT_PROGBITS && bytes.HasPrefix(name, []byte(".gnu_debuglink\x00")):
			link = &current
		}
		return note == nil || link == nil
	}); err != nil {
		return nil
	}
	var files []string
	if id := f.buildID(note); id != "" {
		files = append(files, debugRoot+"/.build-id/"+id[:2]+"/"+id[2:]+".debug")
	}
	if link != nil && f.contains(link.offset, link.size) {
		if name, ok := f.readString(link.offset, link.size); ok {
			dir := path.Dir(file)
			files = append(files, path.Join(dir, name), path.Join(dir, ".debug", name), path.Join(debugRoot, dir, name))
		}
	}
	return files
}

// buildID 返回 build-id 的十六进制形式，note 为空或格式不对时返回空。
func (f *File) buildID(note *section) string {
	// 依次是名字长度、内容长度、类型各 4 字节，固定的名字 "GNU\0"，之后是 build-id。
	const header = 16
	if note == nil || note.size < header || !f.contains(note.offset, note.size) {
		return ""
	}
	raw := make([]byte, min(note.size, header+maxBuildIDBytes))
	if _, err := f.reader.ReadAt(raw, int64(note.offset)); err != nil {
		return ""
	}
	length := uint64(f.order.Uint32(raw[4:]))
	if f.order.Uint32(raw) != 4 || length < 2 || length > uint64(len(raw)-header) {
		return ""
	}
	return hex.EncodeToString(raw[header : header+length])
}

// symbol 是一条符号表项里用得到的字段。
type symbol struct {
	name        uint32
	info        byte
	value, size uint64
}

func (f *File) parseSymbol(entry []byte) symbol {
	if f.layout.wide {
		return symbol{name: f.order.Uint32(entry), info: entry[4], value: f.order.Uint64(entry[8:]), size: f.order.Uint64(entry[16:])}
	}
	return symbol{
		name: f.order.Uint32(entry), value: uint64(f.order.Uint32(entry[4:])), size: uint64(f.order.Uint32(entry[8:])), info: entry[12],
	}
}

func (s symbol) isFunction() bool {
	return elf.ST_TYPE(s.info) == elf.STT_FUNC && s.value > 0 && s.name > 0
}

// functions 依次交出两张符号表里的函数符号，序号跨表连续。
func (f *File) functions(ctx context.Context, visit func(ordinal uint64, function symbol) bool) error {
	var base uint64
	for _, table := range f.tables {
		stopped := false
		err := f.scan(ctx, table.offset, uint64(f.layout.sym), table.count, func(ordinal uint64, entry []byte) bool {
			if current := f.parseSymbol(entry); current.isFunction() && !visit(base+ordinal, current) {
				stopped = true
			}
			return !stopped
		})
		if err != nil || stopped {
			return err
		}
		base += table.count
	}
	return nil
}

// FunctionIndex 按地址升序记录函数符号，用来查一个地址属于哪个函数。
type FunctionIndex struct {
	file *File
	// base 是最小的函数地址。
	base uint64
	// entries 的高 32 位是函数地址相对 base 的偏移，低 32 位是它在符号表里的序号。
	entries []uint64
}

// IndexFunctions 建立函数索引。先数一遍再按实际数量一次分配；reserve 在分配之前以字节数调用，返回错误时
// 放弃，返回的释放函数在索引建好之后调用。没有函数符号时返回空索引。
func (f *File) IndexFunctions(
	ctx context.Context, reserve func(bytes uint64) (release func(), err error),
) (*FunctionIndex, error) {
	index := &FunctionIndex{file: f, base: math.MaxUint64}
	var count uint64
	if err := f.functions(ctx, func(_ uint64, function symbol) bool {
		count++
		index.base = min(index.base, function.value)
		return true
	}); err != nil {
		return nil, err
	}
	if count == 0 {
		return index, nil
	}
	release, err := reserve(count * indexEntryBytes)
	if err != nil {
		return nil, err
	}
	defer release()
	index.entries = make([]uint64, 0, count)
	if err := f.functions(ctx, func(ordinal uint64, function symbol) bool {
		// 文件在两遍之间被改动时，不能超出已经分配的数量。相距 4 GB 以上的函数放不进 32 位偏移，
		// 正常的二进制没有，跳过。
		if len(index.entries) == cap(index.entries) {
			return false
		}
		if function.value >= index.base && function.value-index.base <= math.MaxUint32 && ordinal <= math.MaxUint32 {
			index.entries = append(index.entries, (function.value-index.base)<<32|ordinal)
		}
		return true
	}); err != nil {
		return nil, err
	}
	slices.Sort(index.entries)
	return index, nil
}

// Bytes 返回索引占用的字节数。
func (x *FunctionIndex) Bytes() uint64 { return uint64(cap(x.entries)) * indexEntryBytes }

// Lookup 返回 address 所在函数的名字：取地址不大于它的最后一个函数，函数有大小时还要落在范围内。
func (x *FunctionIndex) Lookup(address uint64) (string, bool) {
	if len(x.entries) == 0 || address < x.base {
		return "", false
	}
	offset := min(address-x.base, math.MaxUint32)
	position := sort.Search(len(x.entries), func(i int) bool { return x.entries[i]>>32 > offset }) - 1
	if position < 0 {
		return "", false
	}
	ordinal := x.entries[position] & math.MaxUint32
	for _, table := range x.file.tables {
		if ordinal >= table.count {
			ordinal -= table.count
			continue
		}
		entry := make([]byte, x.file.layout.sym)
		if _, err := x.file.reader.ReadAt(entry, int64(table.offset+ordinal*uint64(x.file.layout.sym))); err != nil {
			return "", false
		}
		function := x.file.parseSymbol(entry)
		if address < function.value || (function.size > 0 && address-function.value >= function.size) {
			return "", false
		}
		return x.file.name(table, function.name)
	}
	return "", false
}

// name 读取字符串表里的一个名字。
func (f *File) name(table symbolTable, offset uint32) (string, bool) {
	if uint64(offset) >= table.stringLen {
		return "", false
	}
	return f.readString(table.strings+uint64(offset), table.stringLen-uint64(offset))
}

// readString 读取 offset 处以 0 结尾的字符串，最多看 size 字节；为空、超过 maxNameBytes 或没有结尾时
// 返回 false。
func (f *File) readString(offset, size uint64) (string, bool) {
	raw := make([]byte, min(maxNameBytes+1, size))
	if _, err := f.reader.ReadAt(raw, int64(offset)); err != nil {
		return "", false
	}
	end := bytes.IndexByte(raw, 0)
	if end <= 0 {
		return "", false
	}
	return string(raw[:end]), true
}
