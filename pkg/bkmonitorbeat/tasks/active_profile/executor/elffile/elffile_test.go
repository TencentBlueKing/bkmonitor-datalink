// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License");

package elffile

import (
	"bytes"
	"context"
	"debug/elf"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/tasks/active_profile/executor/internal/executortest"
)

func parse(t testing.TB, content []byte) *File {
	t.Helper()
	file, err := newFile(bytes.NewReader(content), uint64(len(content)))
	if err != nil {
		t.Fatalf("newFile() error = %v", err)
	}
	return file
}

func noReserve(uint64) (func(), error) { return func() {}, nil }

func index(t testing.TB, file *File) *FunctionIndex {
	t.Helper()
	functions, err := file.IndexFunctions(context.Background(), noReserve)
	if err != nil {
		t.Fatalf("IndexFunctions() error = %v", err)
	}
	return functions
}

// 四种字长与字节序的组合都要能读，并与标准库读出的符号一致。
func TestFileMatchesTheStandardLibrary(t *testing.T) {
	static := []executortest.ELFSymbol{
		executortest.ELFFunction("main", 0x401200, 0x40),
		{Name: "global_counter", Kind: elf.STT_OBJECT, Value: 0x401210, Size: 8},
		executortest.ELFFunction("helper", 0x401100, 0x20),
		executortest.ELFFunction("undefined", 0, 0),
	}
	dynamic := []executortest.ELFSymbol{executortest.ELFFunction("exported", 0x401300, 0x10)}
	for _, class := range []elf.Class{elf.ELFCLASS32, elf.ELFCLASS64} {
		for _, order := range []binary.ByteOrder{binary.LittleEndian, binary.BigEndian} {
			t.Run(fmt.Sprintf("%v %v", class, order), func(t *testing.T) {
				content := executortest.BuildELF(t, class, order, static, dynamic)
				file := parse(t, content)
				if file.Type != elf.ET_DYN {
					t.Fatalf("Type = %v", file.Type)
				}
				if address, ok := file.VirtualAddress(executortest.ELFLoadOffset + 0x234); !ok || address != executortest.ELFLoadAddress+0x234 {
					t.Fatalf("VirtualAddress() = %#x, %t", address, ok)
				}
				for _, outside := range []uint64{executortest.ELFLoadOffset - 1, executortest.ELFLoadOffset + executortest.ELFLoadSize} {
					if address, ok := file.VirtualAddress(outside); ok {
						t.Fatalf("VirtualAddress(%#x) = %#x, want it outside every segment", outside, address)
					}
				}

				reference, err := elf.NewFile(bytes.NewReader(content))
				if err != nil {
					t.Fatal(err)
				}
				symbols, err := reference.Symbols()
				if err != nil {
					t.Fatal(err)
				}
				exported, err := reference.DynamicSymbols()
				if err != nil {
					t.Fatal(err)
				}
				functions := index(t, file)
				var checked int
				for _, symbol := range append(symbols, exported...) {
					if elf.ST_TYPE(symbol.Info) != elf.STT_FUNC || symbol.Value == 0 {
						continue
					}
					checked++
					for _, address := range []uint64{symbol.Value, symbol.Value + symbol.Size - 1} {
						if name, ok := functions.Lookup(address); !ok || name != symbol.Name {
							t.Fatalf("Lookup(%#x) = %q, %t, want %q", address, name, ok, symbol.Name)
						}
					}
					if name, ok := functions.Lookup(symbol.Value + symbol.Size); ok {
						t.Fatalf("Lookup() past the end of %s = %q", symbol.Name, name)
					}
				}
				if checked != 3 || functions.Bytes() != 3*indexEntryBytes {
					t.Fatalf("checked %d functions, index takes %d bytes", checked, functions.Bytes())
				}
				entries, names := file.SymbolTableBytes()
				if want := uint64(len(static)+len(dynamic)+2) * uint64(file.layout.sym); entries != want || names == 0 {
					t.Fatalf("SymbolTableBytes() = %d, %d, want %d bytes of entries", entries, names, want)
				}
			})
		}
	}
}

func TestLookupBoundaries(t *testing.T) {
	functions := index(t, parse(t, executortest.BuildELF(t, elf.ELFCLASS64, binary.LittleEndian, []executortest.ELFSymbol{
		executortest.ELFFunction("sized", 0x1000, 0x10),
		// 汇编里的函数常没有大小：一直算到下一个函数。
		executortest.ELFFunction("unsized", 0x2000, 0),
		executortest.ELFFunction(strings.Repeat("n", maxNameBytes), 0x3000, 0x10),
		executortest.ELFFunction(strings.Repeat("n", maxNameBytes+1), 0x4000, 0x10),
		// 与最小地址相距 4 GB 以上，放不进索引。
		executortest.ELFFunction("far", 0x2_0000_0000, 0x10),
	}, nil)))
	for _, test := range []struct {
		address uint64
		want    string
	}{
		{0xfff, ""},
		{0x1000, "sized"},
		{0x100f, "sized"},
		{0x1010, ""},
		{0x2abc, "unsized"},
		{0x3000, strings.Repeat("n", maxNameBytes)},
		{0x4000, ""},
		{0x2_0000_0000, ""},
	} {
		if name, ok := functions.Lookup(test.address); name != test.want || ok != (test.want != "") {
			t.Errorf("Lookup(%#x) = %.20q, %t, want %.20q", test.address, name, ok, test.want)
		}
	}
	if name, ok := index(t, parse(t, executortest.BuildELF(t, elf.ELFCLASS64, binary.LittleEndian, nil, nil))).Lookup(1); ok {
		t.Errorf("Lookup() without functions = %q", name)
	}
}

// 索引占用只由函数数量决定，与名字多长、符号表多大无关；调用方占不住这部分内存时不分配。
func TestIndexFunctionsOnlyAllocatesWhatItReserves(t *testing.T) {
	const count = 200_000
	symbols := make([]executortest.ELFSymbol, count)
	for i := range symbols {
		symbols[i] = executortest.ELFFunction(fmt.Sprintf("_ZN%0100d", i), uint64(0x401000+(count-i)*16), 16)
	}
	content := executortest.BuildELF(t, elf.ELFCLASS64, binary.LittleEndian, symbols, nil)
	file := parse(t, content)

	var reserved uint64
	var released bool
	allocated := allocatedBy(func() {
		functions, err := file.IndexFunctions(context.Background(), func(bytes uint64) (func(), error) {
			reserved = bytes
			return func() { released = true }, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if name, ok := functions.Lookup(0x401000 + 16*7); !ok || name != symbols[count-7].Name {
			t.Fatalf("Lookup() = %q, %t", name, ok)
		}
	})
	if reserved != count*indexEntryBytes || !released {
		t.Fatalf("reserved %d bytes, released = %t", reserved, released)
	}
	if limit := uint64(count*indexEntryBytes + 1<<20); allocated > limit {
		t.Fatalf("indexing a %d MB file allocated %d bytes, want at most %d", len(content)>>20, allocated, limit)
	}

	refused := errors.New("no memory left")
	allocated = allocatedBy(func() {
		if _, err := file.IndexFunctions(context.Background(), func(uint64) (func(), error) { return nil, refused }); !errors.Is(err, refused) {
			t.Fatalf("IndexFunctions() error = %v, want the reservation error", err)
		}
	})
	if allocated > 1<<20 {
		t.Fatalf("a refused index allocated %d bytes", allocated)
	}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := file.IndexFunctions(cancelled, noReserve); !errors.Is(err, context.Canceled) {
		t.Fatalf("IndexFunctions() error = %v after cancellation", err)
	}
}

func allocatedBy(run func()) uint64 {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	run()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

// 文件头由被采集方控制：写多大的数量都不能让 Beat 按它分配内存，也不能越界。
func TestHostileHeadersDoNotAllocate(t *testing.T) {
	valid := executortest.BuildELF(t, elf.ELFCLASS64, binary.LittleEndian, []executortest.ELFSymbol{executortest.ELFFunction("main", 0x401000, 16)}, nil)
	little := binary.LittleEndian
	sections := little.Uint64(valid[40:])
	for _, test := range []struct {
		name    string
		mutate  func(content []byte)
		wantErr bool
	}{
		// debug/elf 会按 0 号节区的大小分配整张节区表。
		{name: "extended section numbering", mutate: func(c []byte) {
			little.PutUint16(c[60:], 0)
			little.PutUint64(c[sections+32:], 1<<40)
		}},
		{name: "section count beyond the file", mutate: func(c []byte) { little.PutUint16(c[60:], 0xffff) }},
		{name: "section table beyond the file", mutate: func(c []byte) { little.PutUint64(c[40:], 1<<62) }},
		{name: "symbol table beyond the file", mutate: func(c []byte) { little.PutUint64(c[sections+64+32:], 1<<60) }},
		{name: "symbol table offset overflows", mutate: func(c []byte) { little.PutUint64(c[sections+64+24:], ^uint64(0)-8) }},
		{name: "string table beyond the file", mutate: func(c []byte) { little.PutUint64(c[sections+2*64+32:], 1<<60) }},
		{name: "link out of range", mutate: func(c []byte) { little.PutUint32(c[sections+64+40:], 0xffffffff) }},
		{name: "link to itself", mutate: func(c []byte) { little.PutUint32(c[sections+64+40:], 1) }},
		{name: "compressed symbol table", mutate: func(c []byte) { little.PutUint64(c[sections+64+8:], uint64(elf.SHF_COMPRESSED)) }},
		{name: "zero entry size", mutate: func(c []byte) { little.PutUint64(c[sections+64+56:], 0) }},
		{name: "program count beyond the file", mutate: func(c []byte) { little.PutUint16(c[56:], 0xffff) }, wantErr: true},
		{name: "tiny program header", mutate: func(c []byte) { little.PutUint16(c[54:], 1) }, wantErr: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			content := bytes.Clone(valid)
			test.mutate(content)
			allocated := allocatedBy(func() {
				file, err := newFile(bytes.NewReader(content), uint64(len(content)))
				if (err != nil) != test.wantErr {
					t.Fatalf("newFile() error = %v, wantErr = %t", err, test.wantErr)
				}
				if err != nil {
					return
				}
				functions := index(t, file)
				if name, ok := functions.Lookup(0x401000); ok {
					t.Fatalf("Lookup() = %q from a hostile symbol table", name)
				}
			})
			if allocated > 1<<20 {
				t.Fatalf("a %d byte file made the reader allocate %d bytes", len(content), allocated)
			}
		})
	}
}

// 剥离过的文件要能找到它的 debuginfo：async-profiler 会改读那里的符号表，漏算就会低估它在 JVM 里的占用。
func TestDebugFiles(t *testing.T) {
	buildID := []byte{0xab, 0xcd, 0x01, 0x23}
	want := []string{
		"/usr/lib/debug/.build-id/ab/cd0123.debug",
		"/opt/app/lib/libengine.so.debug",
		"/opt/app/lib/.debug/libengine.so.debug",
		"/usr/lib/debug/opt/app/lib/libengine.so.debug",
	}
	for _, class := range []elf.Class{elf.ELFCLASS32, elf.ELFCLASS64} {
		for _, order := range []binary.ByteOrder{binary.LittleEndian, binary.BigEndian} {
			t.Run(fmt.Sprintf("%v %v", class, order), func(t *testing.T) {
				for _, test := range []struct {
					name    string
					content []byte
					want    []string
				}{
					{"both", executortest.BuildStrippedELF(t, class, order, buildID, "libengine.so.debug"), want},
					{"build-id only", executortest.BuildStrippedELF(t, class, order, buildID, ""), want[:1]},
					{"debuglink only", executortest.BuildStrippedELF(t, class, order, nil, "libengine.so.debug"), want[1:]},
					{"build-id too long", executortest.BuildStrippedELF(t, class, order, make([]byte, maxBuildIDBytes+1), ""), nil},
					{"not stripped", executortest.BuildELF(t, class, order, nil, nil), nil},
				} {
					if got := parse(t, test.content).DebugFiles("/opt/app/lib/libengine.so"); !slices.Equal(got, test.want) {
						t.Errorf("%s: DebugFiles() = %q, want %q", test.name, got, test.want)
					}
				}
			})
		}
	}
}

func TestHostileDebugReferencesAreIgnored(t *testing.T) {
	valid := executortest.BuildStrippedELF(t, elf.ELFCLASS64, binary.LittleEndian, []byte{1, 2, 3, 4}, strings.Repeat("d", 40))
	little := binary.LittleEndian
	sections := little.Uint64(valid[40:])
	names, note, link := sections+64, sections+2*64, sections+3*64
	for _, test := range []struct {
		name   string
		mutate func(content []byte)
		want   int
	}{
		{name: "intact", mutate: func([]byte) {}, want: 4},
		{name: "section names out of range", mutate: func(c []byte) { little.PutUint16(c[62:], 0xffff) }},
		{name: "section names beyond the file", mutate: func(c []byte) { little.PutUint64(c[names+32:], 1<<60) }},
		{name: "name offsets beyond the names", mutate: func(c []byte) {
			little.PutUint32(c[note:], 0xffffffff)
			little.PutUint32(c[link:], 0xffffffff)
		}},
		{name: "note beyond the file", mutate: func(c []byte) { little.PutUint64(c[note+32:], 1<<60) }, want: 3},
		{name: "note shorter than its header", mutate: func(c []byte) { little.PutUint64(c[note+32:], 8) }, want: 3},
		{name: "build-id longer than its note", mutate: func(c []byte) { little.PutUint32(c[little.Uint64(c[note+24:])+4:], 0xffffffff) }, want: 3},
		{name: "debuglink beyond the file", mutate: func(c []byte) { little.PutUint64(c[link+32:], 1<<60) }, want: 1},
		{name: "debuglink without a terminator", mutate: func(c []byte) { little.PutUint64(c[link+32:], 20) }, want: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			content := bytes.Clone(valid)
			test.mutate(content)
			allocated := allocatedBy(func() {
				if got := parse(t, content).DebugFiles("/lib/libengine.so"); len(got) != test.want {
					t.Fatalf("DebugFiles() = %q, want %d paths", got, test.want)
				}
			})
			if allocated > 1<<20 {
				t.Fatalf("a %d byte file made the reader allocate %d bytes", len(content), allocated)
			}
		})
	}
}

func TestOpenRejectsUnsupportedFiles(t *testing.T) {
	dir := t.TempDir()
	content := executortest.BuildELF(t, elf.ELFCLASS64, binary.LittleEndian, []executortest.ELFSymbol{executortest.ELFFunction("main", 0x401000, 16)}, nil)
	write := func(name string, content []byte) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, content, 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	for name, path := range map[string]string{
		"missing":     filepath.Join(dir, "missing"),
		"directory":   dir,
		"empty":       write("empty", nil),
		"short":       write("short", content[:20]),
		"not elf":     write("script", []byte("#!/bin/sh\necho not an ELF file, long enough to be read\n")),
		"over limit":  write("large", append(bytes.Clone(content), make([]byte, 1<<20)...)),
		"wrong class": write("class", append([]byte("\x7fELF\x09\x01\x01"), make([]byte, 80)...)),
	} {
		if file, err := Open(path, 1<<20); err == nil {
			_ = file.Close()
			t.Errorf("%s: Open() succeeded", name)
		}
	}
	file, err := Open(write("valid", content), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if name, ok := index(t, file).Lookup(0x401008); !ok || name != "main" {
		t.Fatalf("Lookup() = %q, %t", name, ok)
	}
	if err := errors.Join(file.Close(), file.Close()); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
}

func FuzzFile(f *testing.F) {
	symbols := []executortest.ELFSymbol{executortest.ELFFunction("main", 0x401000, 16), executortest.ELFFunction("helper", 0x402000, 0)}
	for _, class := range []elf.Class{elf.ELFCLASS32, elf.ELFCLASS64} {
		f.Add(executortest.BuildELF(f, class, binary.LittleEndian, symbols, symbols[:1]))
		f.Add(executortest.BuildELF(f, class, binary.BigEndian, symbols, nil))
		f.Add(executortest.BuildStrippedELF(f, class, binary.LittleEndian, []byte{1, 2, 3, 4}, "libtest.so.debug"))
	}
	f.Fuzz(func(t *testing.T, content []byte) {
		file, err := newFile(bytes.NewReader(content), uint64(len(content)))
		if err != nil {
			return
		}
		file.VirtualAddress(executortest.ELFLoadOffset)
		if files := file.DebugFiles("/lib/libtest.so"); len(files) > 4 {
			t.Fatalf("DebugFiles() returned %d paths", len(files))
		}
		functions, err := file.IndexFunctions(context.Background(), noReserve)
		if err != nil {
			return
		}
		for _, address := range []uint64{0, 0x401000, 0x402001, ^uint64(0)} {
			functions.Lookup(address)
		}
	})
}
