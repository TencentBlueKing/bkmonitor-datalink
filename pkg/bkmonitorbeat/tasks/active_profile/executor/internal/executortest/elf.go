// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License");

package executortest

import (
	"bytes"
	"debug/elf"
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// BuildELF 造出的文件里唯一的 PT_LOAD 段。
const (
	ELFLoadOffset  = 0x1000
	ELFLoadAddress = 0x401000
	ELFLoadSize    = 0x100000
)

// ELFSymbol 是写进符号表的一项。
type ELFSymbol struct {
	Name        string
	Kind        elf.SymType
	Value, Size uint64
}

// ELFFunction 是一个函数符号。
func ELFFunction(name string, value, size uint64) ELFSymbol {
	return ELFSymbol{Name: name, Kind: elf.STT_FUNC, Value: value, Size: size}
}

// WriteELF 把 BuildELF 的 64 位小端结果写到临时文件。
func WriteELF(t testing.TB, static ...ELFSymbol) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "libtest.so")
	if err := os.WriteFile(path, BuildELF(t, elf.ELFCLASS64, binary.LittleEndian, static, nil), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// BuildELF 造一个只有段、符号表与字符串表的动态库，节区依次为 NULL、.symtab、.strtab、.dynsym、.dynstr。
func BuildELF(t testing.TB, class elf.Class, order binary.ByteOrder, static, dynamic []ELFSymbol) []byte {
	t.Helper()
	w := elfWriter{t: t, wide: class == elf.ELFCLASS64, order: order}
	symtab, strtab := w.symbols(static)
	dynsym, dynstr := w.symbols(dynamic)
	return w.file(0, []elfSection{
		{Section64: elf.Section64{Type: uint32(elf.SHT_SYMTAB), Link: 2, Entsize: uint64(len(symtab) / (len(static) + 1))}, content: symtab},
		{Section64: elf.Section64{Type: uint32(elf.SHT_STRTAB)}, content: strtab},
		{Section64: elf.Section64{Type: uint32(elf.SHT_DYNSYM), Link: 4, Entsize: uint64(len(dynsym) / (len(dynamic) + 1))}, content: dynsym},
		{Section64: elf.Section64{Type: uint32(elf.SHT_STRTAB)}, content: dynstr},
	})
}

// BuildStrippedELF 造一个剥离过 .symtab 的动态库，节区依次为 NULL、.shstrtab、.note.gnu.build-id 与
// .gnu_debuglink，后两个分别记录 buildID 与 debuginfo 文件名 debugLink。
func BuildStrippedELF(t testing.TB, class elf.Class, order binary.ByteOrder, buildID []byte, debugLink string) []byte {
	t.Helper()
	w := elfWriter{t: t, wide: class == elf.ELFCLASS64, order: order}
	const names = "\x00.shstrtab\x00.note.gnu.build-id\x00.gnu_debuglink\x00"
	name := func(section string) uint32 { return uint32(strings.Index(names, "\x00"+section+"\x00") + 1) }
	var note bytes.Buffer
	for _, value := range []any{uint32(4), uint32(len(buildID)), uint32(3), []byte("GNU\x00"), buildID} {
		w.write(&note, value)
	}
	return w.file(1, []elfSection{
		{Section64: elf.Section64{Name: name(".shstrtab"), Type: uint32(elf.SHT_STRTAB)}, content: []byte(names)},
		{Section64: elf.Section64{Name: name(".note.gnu.build-id"), Type: uint32(elf.SHT_NOTE)}, content: note.Bytes()},
		// 文件名之后补齐到 4 字节，再跟 4 字节校验和。
		{Section64: elf.Section64{Name: name(".gnu_debuglink"), Type: uint32(elf.SHT_PROGBITS)},
			content: append([]byte(debugLink), make([]byte, 8-len(debugLink)%4)...)},
	})
}

type elfWriter struct {
	t     testing.TB
	wide  bool
	order binary.ByteOrder
}

type elfSection struct {
	elf.Section64
	content []byte
}

func (w elfWriter) write(buffer *bytes.Buffer, value any) {
	w.t.Helper()
	if err := binary.Write(buffer, w.order, value); err != nil {
		w.t.Fatal(err)
	}
}

// symbols 返回一张符号表与它的字符串表，各以一个空项开头。
func (w elfWriter) symbols(symbols []ELFSymbol) (table, names []byte) {
	var entries bytes.Buffer
	names = []byte{0}
	for _, symbol := range append([]ELFSymbol{{}}, symbols...) {
		name := uint32(0)
		if symbol.Name != "" {
			name = uint32(len(names))
			names = append(append(names, symbol.Name...), 0)
		}
		info := elf.ST_INFO(elf.STB_GLOBAL, symbol.Kind)
		if w.wide {
			w.write(&entries, elf.Sym64{Name: name, Info: info, Shndx: 1, Value: symbol.Value, Size: symbol.Size})
		} else {
			w.write(&entries, elf.Sym32{Name: name, Info: info, Shndx: 1, Value: uint32(symbol.Value), Size: uint32(symbol.Size)})
		}
	}
	return entries.Bytes(), names
}

// file 依次写出文件头、两个段、各节区的内容与节区表，nameSection 是节区名所在节区的序号。
func (w elfWriter) file(nameSection uint16, sections []elfSection) []byte {
	headerSize, programSize, sectionSize := 52, 32, 40
	class := elf.ELFCLASS32
	if w.wide {
		headerSize, programSize, sectionSize = 64, 56, 64
		class = elf.ELFCLASS64
	}
	start := headerSize + 2*programSize
	var body bytes.Buffer
	for i := range sections {
		sections[i].Off, sections[i].Size = uint64(start+body.Len()), uint64(len(sections[i].content))
		body.Write(sections[i].content)
	}
	sections = append([]elfSection{{}}, sections...)
	sectionOffset := start + body.Len()

	ident := [elf.EI_NIDENT]byte{0x7f, 'E', 'L', 'F', byte(class), byte(elf.ELFDATA2LSB), byte(elf.EV_CURRENT)}
	if w.order == binary.BigEndian {
		ident[elf.EI_DATA] = byte(elf.ELFDATA2MSB)
	}
	var out bytes.Buffer
	if w.wide {
		w.write(&out, elf.Header64{
			Ident: ident, Type: uint16(elf.ET_DYN), Machine: uint16(elf.EM_X86_64), Version: 1,
			Phoff: uint64(headerSize), Shoff: uint64(sectionOffset), Ehsize: uint16(headerSize),
			Phentsize: uint16(programSize), Phnum: 2, Shentsize: uint16(sectionSize), Shnum: uint16(len(sections)), Shstrndx: nameSection,
		})
		w.write(&out, elf.Prog64{Type: uint32(elf.PT_NOTE), Filesz: 0x10000})
		w.write(&out, elf.Prog64{Type: uint32(elf.PT_LOAD), Off: ELFLoadOffset, Vaddr: ELFLoadAddress, Filesz: ELFLoadSize})
	} else {
		w.write(&out, elf.Header32{
			Ident: ident, Type: uint16(elf.ET_DYN), Machine: uint16(elf.EM_386), Version: 1,
			Phoff: uint32(headerSize), Shoff: uint32(sectionOffset), Ehsize: uint16(headerSize),
			Phentsize: uint16(programSize), Phnum: 2, Shentsize: uint16(sectionSize), Shnum: uint16(len(sections)), Shstrndx: nameSection,
		})
		w.write(&out, elf.Prog32{Type: uint32(elf.PT_NOTE), Filesz: 0x10000})
		w.write(&out, elf.Prog32{Type: uint32(elf.PT_LOAD), Off: ELFLoadOffset, Vaddr: ELFLoadAddress, Filesz: ELFLoadSize})
	}
	out.Write(body.Bytes())
	for _, section := range sections {
		if w.wide {
			w.write(&out, section.Section64)
			continue
		}
		w.write(&out, elf.Section32{
			Name: section.Name, Type: section.Type, Off: uint32(section.Off), Size: uint32(section.Size),
			Link: section.Link, Entsize: uint32(section.Entsize),
		})
	}
	return out.Bytes()
}
